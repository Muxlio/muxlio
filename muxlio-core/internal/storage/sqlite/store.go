// Package sqlite implements the durable coordinator Store using SQLite WAL.
// Current-state rows and the matching history event are committed in one
// transaction so a restart cannot observe a completed event with a stale row.
package sqlite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/coordinatorlog"
	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
	_ "modernc.org/sqlite"
)

var schemaStmts = []string{
	`CREATE TABLE IF NOT EXISTS automation_switches (kind TEXT NOT NULL,id TEXT NOT NULL,enabled INTEGER NOT NULL,PRIMARY KEY(kind,id))`,
	`CREATE TABLE IF NOT EXISTS operational_reports (id TEXT PRIMARY KEY,kind TEXT NOT NULL,name TEXT NOT NULL,imported_at TEXT NOT NULL,document BLOB NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS retention_pins (kind TEXT NOT NULL, id TEXT NOT NULL, PRIMARY KEY(kind,id))`,
	`CREATE TABLE IF NOT EXISTS run_retention (run_id TEXT PRIMARY KEY REFERENCES runs(id), parent_id TEXT REFERENCES runs(id), retained_until TEXT)`,
	`CREATE TABLE IF NOT EXISTS event_watermarks (run_id TEXT PRIMARY KEY REFERENCES runs(id), seq INTEGER NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS subscriptions (id TEXT PRIMARY KEY, definition_json BLOB NOT NULL, secret TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS subscription_deliveries (id TEXT PRIMARY KEY, subscription_id TEXT NOT NULL, state TEXT NOT NULL, due INTEGER NOT NULL, record_json BLOB NOT NULL)`,
	`CREATE INDEX IF NOT EXISTS idx_subscription_due ON subscription_deliveries(state, due)`,
	`CREATE TABLE IF NOT EXISTS subscription_cursors (id TEXT PRIMARY KEY, seq INTEGER NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS schedules (id TEXT PRIMARY KEY, definition_json BLOB NOT NULL, plan_json BLOB NOT NULL, next_fire TEXT)`,
	`CREATE TABLE IF NOT EXISTS schedule_fires (schedule_id TEXT NOT NULL, due_at TEXT NOT NULL, through_at TEXT, state TEXT NOT NULL, run_id TEXT, PRIMARY KEY(schedule_id, due_at), FOREIGN KEY(schedule_id) REFERENCES schedules(id), FOREIGN KEY(run_id) REFERENCES runs(id))`,
	`CREATE TABLE IF NOT EXISTS run_collections (run_id TEXT NOT NULL REFERENCES runs(id), name TEXT NOT NULL, collection_json BLOB NOT NULL, PRIMARY KEY(run_id, name))`,
	`CREATE TABLE IF NOT EXISTS session_input_queues (run_id TEXT NOT NULL, session_id TEXT NOT NULL, revision INTEGER NOT NULL, queue_json BLOB NOT NULL, PRIMARY KEY(run_id, session_id), FOREIGN KEY(run_id) REFERENCES runs(id))`,
	`CREATE TABLE IF NOT EXISTS session_bindings (
		run_id TEXT NOT NULL REFERENCES runs(id),
		logical_key TEXT NOT NULL,
		affinity_id TEXT NOT NULL DEFAULT '',
		policy TEXT NOT NULL DEFAULT 'reuse',
		generation INTEGER NOT NULL DEFAULT 1,
		state TEXT NOT NULL DEFAULT 'pending',
		reason TEXT NOT NULL DEFAULT '',
		selected_executor TEXT NOT NULL DEFAULT '',
		owner_worker TEXT NOT NULL DEFAULT '',
		owner_environment TEXT NOT NULL DEFAULT '',
		runner_version TEXT NOT NULL DEFAULT '',
		effective_model TEXT NOT NULL DEFAULT '',
		compatibility_fingerprint TEXT NOT NULL DEFAULT '',
		handle_json BLOB,
		last_committed_turn INTEGER NOT NULL DEFAULT 0,
		last_attempt_id TEXT NOT NULL DEFAULT '',
		in_flight_attempt_id TEXT NOT NULL DEFAULT '',
		in_flight_assignment_id TEXT NOT NULL DEFAULT '',
		in_flight_generation INTEGER NOT NULL DEFAULT 0,
		prior_inputs_json BLOB,
		history_json BLOB,
		updated_at TEXT NOT NULL,
		PRIMARY KEY(run_id, logical_key)
	)`,
	`CREATE TABLE IF NOT EXISTS session_turn_receipts (
		attempt_id TEXT PRIMARY KEY,
		run_id TEXT NOT NULL REFERENCES runs(id),
		activation_id TEXT NOT NULL DEFAULT '',
		logical_key TEXT NOT NULL DEFAULT '',
		session_generation INTEGER NOT NULL DEFAULT 0,
		turn_number INTEGER NOT NULL DEFAULT 0,
		mode TEXT NOT NULL DEFAULT '',
		assignment_id TEXT NOT NULL DEFAULT '',
		assignment_generation INTEGER NOT NULL DEFAULT 0,
		coordinator_epoch INTEGER NOT NULL DEFAULT 0,
		worker_id TEXT NOT NULL DEFAULT '',
		executor TEXT NOT NULL DEFAULT '',
		handle_json BLOB,
		provider_completed INTEGER NOT NULL DEFAULT 0,
		not_started INTEGER NOT NULL DEFAULT 0,
		output_validated INTEGER NOT NULL DEFAULT 0,
		output_digests_json BLOB,
		input_digests_json BLOB,
		accounting_hash TEXT NOT NULL DEFAULT '',
		first_output_at TEXT,
		recorded_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_session_turn_receipts_run ON session_turn_receipts(run_id, logical_key, session_generation, turn_number)`,
	`CREATE TABLE IF NOT EXISTS assignment_artifact_uploads (
		assignment_id TEXT NOT NULL,
		attempt_id TEXT NOT NULL,
		run_id TEXT NOT NULL,
		activation_id TEXT NOT NULL DEFAULT '',
		worker_id TEXT NOT NULL,
		generation INTEGER NOT NULL,
		coordinator_epoch INTEGER NOT NULL,
		digest TEXT NOT NULL,
		declared_size INTEGER NOT NULL,
		mime TEXT NOT NULL DEFAULT '',
		stage_id TEXT NOT NULL DEFAULT '',
		upload_token_hash TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL DEFAULT 'reserved',
		staging_cleaned INTEGER NOT NULL DEFAULT 0,
		expires_at TEXT NOT NULL,
		drain_until TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		PRIMARY KEY(assignment_id, generation, digest)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_assignment_uploads_attempt ON assignment_artifact_uploads(attempt_id, generation, state)`,
	`CREATE TABLE IF NOT EXISTS worker_enrollments (
		enrollment_id TEXT PRIMARY KEY,
		worker_id TEXT NOT NULL UNIQUE,
		bootstrap_verifier_hash TEXT NOT NULL DEFAULT '',
		bootstrap_expires_at TEXT NOT NULL,
		redeemed_at TEXT,
		redemption_nonce_hash TEXT NOT NULL DEFAULT '',
		credential_verifier_hash TEXT NOT NULL DEFAULT '',
		previous_verifier_hash TEXT NOT NULL DEFAULT '',
		previous_verifier_until TEXT,
		credential_expires_at TEXT,
		authority_json BLOB NOT NULL,
		revoked INTEGER NOT NULL DEFAULT 0,
		revoked_at TEXT,
		revoke_reason TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_worker_enrollments_cred ON worker_enrollments(credential_verifier_hash)`,
	`CREATE TABLE IF NOT EXISTS worker_revocations (
		worker_id TEXT PRIMARY KEY,
		reason TEXT NOT NULL DEFAULT '',
		revoked_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS worker_audit_events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		timestamp TEXT NOT NULL,
		event_type TEXT NOT NULL,
		worker_id TEXT NOT NULL,
		enrollment_id TEXT NOT NULL DEFAULT '',
		actor_id TEXT NOT NULL DEFAULT '',
		details_json BLOB NOT NULL DEFAULT '{}'
	)`,
	`CREATE INDEX IF NOT EXISTS idx_worker_audit_worker ON worker_audit_events(worker_id, id)`,
	`CREATE TABLE IF NOT EXISTS principal_revocations (
		principal_id TEXT PRIMARY KEY,
		actor_id TEXT NOT NULL DEFAULT '',
		reason TEXT NOT NULL DEFAULT '',
		revoked_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS managed_environments (
		id TEXT PRIMARY KEY,
		run_id TEXT NOT NULL,
		generation INTEGER NOT NULL,
		profile_name TEXT NOT NULL,
		profile_revision TEXT NOT NULL,
		provider TEXT NOT NULL,
		provider_resource_id TEXT NOT NULL DEFAULT '',
		sandbox_name TEXT NOT NULL,
		ownership_marker TEXT NOT NULL,
		source_workspace_id TEXT NOT NULL DEFAULT '',
		bound_workspace_id TEXT NOT NULL DEFAULT '',
		source_mode TEXT NOT NULL,
		sandbox_workspace_path TEXT NOT NULL DEFAULT '',
		worker_id TEXT NOT NULL,
		bootstrap_id TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL,
		last_error TEXT NOT NULL DEFAULT '',
		lost_outputs INTEGER NOT NULL DEFAULT 0,
		cleanup_attempts INTEGER NOT NULL DEFAULT 0,
		artifact_transfer_grace_seconds INTEGER NOT NULL DEFAULT 30,
		next_cleanup_at TEXT,
		expires_at TEXT NOT NULL,
		retain_until TEXT,
		created_at TEXT NOT NULL,
		ready_at TEXT,
		destroyed_at TEXT,
		updated_at TEXT NOT NULL,
		UNIQUE(run_id, generation)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_managed_environments_profile_state ON managed_environments(profile_name, state)`,
	`CREATE TABLE IF NOT EXISTS protected_effects (
		effect_key TEXT PRIMARY KEY,
		run_id TEXT NOT NULL,
		activation_id TEXT NOT NULL,
		attempt_id TEXT NOT NULL DEFAULT '',
		profile_name TEXT NOT NULL,
		profile_revision TEXT NOT NULL,
		caller_id TEXT NOT NULL DEFAULT '',
		plan_digest TEXT NOT NULL DEFAULT '',
		auth_revision TEXT NOT NULL DEFAULT '',
		payload_digest TEXT NOT NULL,
		value_units INTEGER NOT NULL DEFAULT 0,
		approval_request_id TEXT NOT NULL DEFAULT '',
		approver_id TEXT NOT NULL DEFAULT '',
		approved_at TEXT,
		state TEXT NOT NULL,
		receipt_json TEXT,
		last_error TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_protected_effects_run_profile ON protected_effects(run_id, profile_name, state)`,
	`CREATE INDEX IF NOT EXISTS idx_protected_effects_caller_profile ON protected_effects(caller_id, profile_name, state)`,
	`CREATE TABLE IF NOT EXISTS exclusive_resources (resource_key TEXT PRIMARY KEY, attempt_id TEXT NOT NULL, activation_id TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS admission_config (id INTEGER PRIMARY KEY CHECK(id=1), config_json TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS admission_reservations (activation_id TEXT PRIMARY KEY, slots INTEGER NOT NULL, executor TEXT NOT NULL, operator_key TEXT NOT NULL, provider_key TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS admission_turns (run_id TEXT PRIMARY KEY, turn INTEGER NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS agent_selection_turns (executor TEXT PRIMARY KEY, turn INTEGER NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS admission_buckets (provider_key TEXT PRIMARY KEY, tokens REAL NOT NULL, updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS admission_queue (activation_id TEXT PRIMARY KEY, reason TEXT NOT NULL)`,
	// Executor unavailability is keyed by worker+executor only; that is the
	// trustworthy identity a worker can establish without inventing account scopes.
	`CREATE TABLE IF NOT EXISTS executor_unavailability (
		worker_id TEXT NOT NULL,
		executor TEXT NOT NULL,
		reason TEXT NOT NULL,
		message TEXT NOT NULL DEFAULT '',
		retry_at TEXT,
		provider_reset_at TEXT,
		retry_source TEXT NOT NULL DEFAULT '',
		observed_at TEXT,
		updated_at TEXT NOT NULL,
		recheck_held_until TEXT,
		PRIMARY KEY(worker_id, executor)
	)`,
	`CREATE TABLE IF NOT EXISTS runs (
  id TEXT PRIMARY KEY,
  workflow_name TEXT NOT NULL,
  state TEXT NOT NULL,
  input_json TEXT,
  output_json TEXT,
  error TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  auth_revision TEXT NOT NULL DEFAULT '',
  authority_json TEXT NOT NULL DEFAULT '',
  environment_profile TEXT NOT NULL DEFAULT ''
)`,
	`CREATE TABLE IF NOT EXISTS activations (
  id TEXT PRIMARY KEY,
  run_id TEXT NOT NULL,
  scope_path_json TEXT NOT NULL DEFAULT '[]',
  node_id TEXT NOT NULL,
  occurrence INTEGER NOT NULL DEFAULT 0,
  attempt_base INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL,
  outputs_json TEXT,
  error TEXT NOT NULL DEFAULT '',
  UNIQUE(run_id, scope_path_json, node_id, occurrence),
  FOREIGN KEY(run_id) REFERENCES runs(id)
)`,
	`CREATE TABLE IF NOT EXISTS events (
  run_id TEXT NOT NULL,
  seq INTEGER NOT NULL,
  timestamp TEXT NOT NULL,
  type TEXT NOT NULL,
  subject_id TEXT NOT NULL DEFAULT '',
  payload_json TEXT,
  PRIMARY KEY(run_id, seq),
  FOREIGN KEY(run_id) REFERENCES runs(id)
)`,
	`CREATE INDEX IF NOT EXISTS idx_activations_run ON activations(run_id)`,
	`CREATE INDEX IF NOT EXISTS idx_events_run ON events(run_id, seq)`,
	`CREATE INDEX IF NOT EXISTS idx_events_subject_type ON events(run_id, subject_id, type)`,
	`CREATE TABLE IF NOT EXISTS assignments (activation_id TEXT PRIMARY KEY, run_id TEXT NOT NULL, worker_id TEXT NOT NULL, generation INTEGER NOT NULL, lease_until TEXT NOT NULL, state TEXT NOT NULL, assignment_id TEXT NOT NULL DEFAULT '', attempt_id TEXT NOT NULL DEFAULT '', FOREIGN KEY(run_id) REFERENCES runs(id))`,
	`CREATE TABLE IF NOT EXISTS workers (id TEXT PRIMARY KEY, capacity INTEGER NOT NULL, capabilities_json TEXT NOT NULL, labels_json TEXT NOT NULL DEFAULT '{}', authority_json TEXT NOT NULL DEFAULT '', last_seen TEXT NOT NULL, draining INTEGER NOT NULL DEFAULT 0)`,
	`CREATE TABLE IF NOT EXISTS dispatches (assignment_id TEXT PRIMARY KEY, run_id TEXT NOT NULL, activation_id TEXT NOT NULL UNIQUE, attempt_id TEXT NOT NULL, executor TEXT NOT NULL, request_json TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'pending', FOREIGN KEY(run_id) REFERENCES runs(id))`,
	`CREATE TABLE IF NOT EXISTS worker_results (attempt_id TEXT PRIMARY KEY, result_json BLOB NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS worker_diagnostics (id INTEGER PRIMARY KEY AUTOINCREMENT, attempt_id TEXT NOT NULL, payload_json BLOB NOT NULL, recorded_at TEXT NOT NULL)`,
	`CREATE INDEX IF NOT EXISTS idx_worker_diagnostics_attempt ON worker_diagnostics(attempt_id,id)`,
	`CREATE TABLE IF NOT EXISTS coordinator_meta (key TEXT PRIMARY KEY, value INTEGER NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS timers (id TEXT PRIMARY KEY, run_id TEXT NOT NULL, activation_id TEXT NOT NULL DEFAULT '', due_at TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'pending', payload_json TEXT, FOREIGN KEY(run_id) REFERENCES runs(id))`,
	`CREATE INDEX IF NOT EXISTS idx_timers_due ON timers(state, due_at)`,
	`CREATE TABLE IF NOT EXISTS signals (run_id TEXT NOT NULL, name TEXT NOT NULL, seq INTEGER NOT NULL, payload_json TEXT, timestamp TEXT NOT NULL, PRIMARY KEY(run_id,name,seq), FOREIGN KEY(run_id) REFERENCES runs(id))`,
	`CREATE TABLE IF NOT EXISTS input_requests (run_id TEXT NOT NULL, request_id TEXT NOT NULL, activation_id TEXT NOT NULL DEFAULT '', name TEXT NOT NULL, schema_json TEXT, expires_at TEXT, permissions_json TEXT NOT NULL DEFAULT '[]', state TEXT NOT NULL DEFAULT 'pending', response_json TEXT, responder_id TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, fulfilled_at TEXT, idempotency_key TEXT NOT NULL DEFAULT '', PRIMARY KEY(run_id, request_id), FOREIGN KEY(run_id) REFERENCES runs(id))`,
	`CREATE INDEX IF NOT EXISTS idx_input_requests_run ON input_requests(run_id, state)`,
	`CREATE TABLE IF NOT EXISTS log_chunks (run_id TEXT NOT NULL, activation_id TEXT NOT NULL, stream TEXT NOT NULL, seq INTEGER NOT NULL, data BLOB NOT NULL, timestamp TEXT NOT NULL, PRIMARY KEY(activation_id,stream,seq), FOREIGN KEY(run_id) REFERENCES runs(id))`,
	`CREATE TABLE IF NOT EXISTS execution_attempts (id TEXT PRIMARY KEY, run_id TEXT NOT NULL, activation_id TEXT NOT NULL, retry_number INTEGER NOT NULL, executor TEXT NOT NULL, state TEXT NOT NULL, started_at TEXT NOT NULL, finished_at TEXT NOT NULL, failure TEXT NOT NULL DEFAULT '', execution_duration_ms INTEGER, accounting_json TEXT, accounting_revision INTEGER NOT NULL DEFAULT 0, accounting_final INTEGER NOT NULL DEFAULT 0, accounting_hash TEXT, accounting_assignment TEXT, accounting_generation INTEGER, remote_accounting_revision TEXT, remote_accounting_hash TEXT, operation_attempt_id TEXT NOT NULL DEFAULT '', operation_action TEXT NOT NULL DEFAULT '', auth_revision TEXT NOT NULL DEFAULT '', retry_not_before TEXT, FOREIGN KEY(run_id) REFERENCES runs(id))`,
	`CREATE TABLE IF NOT EXISTS worker_execution_timings (attempt_id TEXT NOT NULL, assignment_id TEXT NOT NULL, generation INTEGER NOT NULL, run_id TEXT NOT NULL, activation_id TEXT NOT NULL, worker_id TEXT NOT NULL, duration_ms INTEGER CHECK(duration_ms>=0), PRIMARY KEY(attempt_id,assignment_id,generation))`,
	`CREATE INDEX IF NOT EXISTS idx_execution_attempts_run ON execution_attempts(run_id, activation_id, retry_number)`,
	`CREATE TABLE IF NOT EXISTS outbox (id TEXT PRIMARY KEY, kind TEXT NOT NULL, payload_json TEXT NOT NULL, created_at TEXT NOT NULL, published_at TEXT)`,
	`CREATE INDEX IF NOT EXISTS idx_outbox_unpublished ON outbox(published_at, created_at)`,
	`CREATE TABLE IF NOT EXISTS workflow_versions (digest TEXT PRIMARY KEY, plan_json BLOB NOT NULL, created_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS named_workflows (
		id TEXT PRIMARY KEY,
		current_digest TEXT NOT NULL REFERENCES workflow_versions(digest),
		current_revision INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_named_workflows_current_digest ON named_workflows(current_digest)`,
	`CREATE TABLE IF NOT EXISTS named_workflow_versions (
		workflow_id TEXT NOT NULL REFERENCES named_workflows(id),
		digest TEXT NOT NULL REFERENCES workflow_versions(digest),
		publication_revision INTEGER NOT NULL,
		published_at TEXT NOT NULL,
		PRIMARY KEY(workflow_id, digest),
		UNIQUE(workflow_id, publication_revision)
	)`,
	`CREATE TABLE IF NOT EXISTS triggers (id TEXT PRIMARY KEY, definition_json BLOB NOT NULL, secret TEXT NOT NULL, created_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS trigger_deliveries (id INTEGER PRIMARY KEY AUTOINCREMENT, trigger_id TEXT NOT NULL, idempotency_key TEXT NOT NULL DEFAULT '', run_id TEXT, workflow_digest TEXT NOT NULL DEFAULT '', state TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', timestamp TEXT NOT NULL, body_digest TEXT NOT NULL DEFAULT '', dedup_until TEXT NOT NULL DEFAULT '', original_delivery_id INTEGER, FOREIGN KEY(trigger_id) REFERENCES triggers(id), FOREIGN KEY(run_id) REFERENCES runs(id))`,
	`CREATE INDEX IF NOT EXISTS idx_trigger_deliveries_dedup ON trigger_deliveries(trigger_id, idempotency_key, state, timestamp)`,
	`CREATE INDEX IF NOT EXISTS idx_trigger_deliveries_run ON trigger_deliveries(run_id)`,
	`CREATE INDEX IF NOT EXISTS idx_events_operational_type ON events(type,timestamp)`,
	`CREATE INDEX IF NOT EXISTS idx_attempts_operational_state ON execution_attempts(state,started_at)`,
	// Caller-scoped idempotency for run submission.
	// (workspace_id, key) scopes keys to the authorized workspace identity so
	// different principals do not collide. plan_digest and input_digest bind
	// the key to an exact payload so reuse with a different payload returns conflict.
	// created_at is used for bounded retention: entries are pruned when the
	// associated run falls outside the run retention window.
	`CREATE TABLE IF NOT EXISTS run_idempotency_keys (
  workspace_id TEXT NOT NULL DEFAULT '',
  key TEXT NOT NULL,
  plan_digest TEXT NOT NULL DEFAULT '',
  input_digest TEXT NOT NULL DEFAULT '',
  run_id TEXT NOT NULL,
  created_at TEXT NOT NULL,
  PRIMARY KEY(workspace_id, key),
  FOREIGN KEY(run_id) REFERENCES runs(id)
)`,
	`CREATE INDEX IF NOT EXISTS idx_run_idempotency_keys_run ON run_idempotency_keys(run_id)`,
	`CREATE TABLE IF NOT EXISTS subscription_revisions (
		subscription_id TEXT NOT NULL,
		revision INTEGER NOT NULL,
		definition_json BLOB NOT NULL,
		secret TEXT NOT NULL,
		created_at TEXT NOT NULL,
		PRIMARY KEY(subscription_id, revision)
	)`,
	`CREATE TABLE IF NOT EXISTS run_correlations (
		namespace TEXT NOT NULL,
		external_key TEXT NOT NULL,
		generation INTEGER NOT NULL DEFAULT 1,
		run_id TEXT NOT NULL,
		trigger_id TEXT NOT NULL DEFAULT '',
		trigger_revision INTEGER NOT NULL DEFAULT 1,
		workflow_digest TEXT NOT NULL DEFAULT '',
		effective_plan_digest TEXT NOT NULL DEFAULT '',
		auth_revision TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL DEFAULT 'active',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		expires_at TEXT,
		PRIMARY KEY(namespace, external_key)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_run_correlations_run ON run_correlations(run_id)`,
	`CREATE TABLE IF NOT EXISTS run_correlation_history (
		namespace TEXT NOT NULL,
		external_key TEXT NOT NULL,
		generation INTEGER NOT NULL,
		run_id TEXT NOT NULL,
		trigger_id TEXT NOT NULL DEFAULT '',
		trigger_revision INTEGER NOT NULL DEFAULT 1,
		workflow_digest TEXT NOT NULL DEFAULT '',
		effective_plan_digest TEXT NOT NULL DEFAULT '',
		auth_revision TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL DEFAULT 'active',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		expires_at TEXT,
		PRIMARY KEY(namespace, external_key, generation)
	)`,
	`CREATE TABLE IF NOT EXISTS automation_deployments (
		name TEXT PRIMARY KEY,
		revision INTEGER NOT NULL DEFAULT 1,
		manifest_digest TEXT NOT NULL,
		manifest_json BLOB NOT NULL,
		resources_json BLOB NOT NULL,
		state TEXT NOT NULL DEFAULT 'active',
		caller_id TEXT NOT NULL DEFAULT '',
		auth_revision TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
}

var _ state.Store = (*Store)(nil)

// Store is a SQLite-backed state.Store.
type Store struct {
	db   *sql.DB
	path string
	mu   sync.RWMutex
}

// Open opens or creates a coordinator database at path.
func Open(path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("muxlio: creating data dir: %w", err)
	}
	db, err := sql.Open("sqlite", sqliteDSN(path, "rwc"))
	if err != nil {
		return nil, fmt.Errorf("muxlio: opening sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := initializeSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, path: path}, nil
}

// StoreIdentity returns the stable database file path identifying this store
// instance. It is empty for in-memory databases, which have no stable on-disk
// identity.
func (s *Store) StoreIdentity() string {
	if s.path == "" || filepath.Base(s.path) == ":memory:" {
		return ""
	}
	return s.path
}

func initializeSchema(db *sql.DB) error {
	version, err := compatibleSchemaVersion(db)
	if err != nil {
		return err
	}
	for _, stmt := range []string{
		`PRAGMA journal_mode = WAL`,
		`PRAGMA busy_timeout = 5000`,
		`PRAGMA foreign_keys = ON`,
		`PRAGMA synchronous = NORMAL`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}
	if version == schemaVersion {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	version, err = compatibleSchemaVersion(tx)
	if err != nil {
		return err
	}
	if version == schemaVersion {
		return nil
	}
	if version == 0 {
		if err := migrateSchemaV1(tx); err != nil {
			return fmt.Errorf("muxlio: migrating SQLite schema to 1: %w", err)
		}
	}
	if _, err := tx.Exec(`ALTER TABLE execution_attempts ADD COLUMN archived_execution INTEGER NOT NULL DEFAULT 0`); err != nil && !isDuplicateColumn(err) {
		return fmt.Errorf("muxlio: migrating SQLite schema to 2: %w", err)
	}
	if _, err := tx.Exec(`UPDATE execution_attempts SET archived_execution=1 WHERE id GLOB 'worker-execution-*'`); err != nil {
		return fmt.Errorf("muxlio: backfilling archived executions: %w", err)
	}
	if _, err := tx.Exec(`PRAGMA user_version = 2`); err != nil {
		return err
	}
	return tx.Commit()
}

// Version 1 upgrades existing unversioned stores using additive changes.
func migrateSchemaV1(tx *sql.Tx) error {
	for _, stmt := range schemaStmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("applying sqlite schema: %w", err)
		}
	}
	// Older databases predate the assignment identity columns.
	for _, stmt := range []string{
		`ALTER TABLE executor_unavailability ADD COLUMN provider_reset_at TEXT`,
		`ALTER TABLE executor_unavailability ADD COLUMN retry_source TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE executor_unavailability ADD COLUMN observed_at TEXT`,
		`ALTER TABLE workflow_versions ADD COLUMN retired INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE runs ADD COLUMN workspace_id TEXT`,
		`ALTER TABLE runs ADD COLUMN origin_label TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN caller_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN auth_revision TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN authority_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN environment_profile TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN fork_json BLOB`,
		`ALTER TABLE runs ADD COLUMN plan_json BLOB`,
		`ALTER TABLE runs ADD COLUMN plan_digest TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE assignments ADD COLUMN assignment_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE assignments ADD COLUMN attempt_id TEXT NOT NULL DEFAULT ''`,
		// Signal idempotency key: allows callers to deduplicate retried deliveries.
		`ALTER TABLE signals ADD COLUMN idempotency_key TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workers ADD COLUMN instance_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE workers ADD COLUMN labels_json TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE workers ADD COLUMN authority_json TEXT NOT NULL DEFAULT ''`,
		// Attempt-level token usage reported by the executor/adapter.
		`ALTER TABLE execution_attempts ADD COLUMN result_json TEXT`,
		`ALTER TABLE execution_attempts ADD COLUMN execution_duration_ms INTEGER`,
		`ALTER TABLE activations ADD COLUMN attempt_base INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE activations ADD COLUMN inputs_json BLOB`,
		// Drain mode: worker is finishing current assignments but takes no new ones.
		`ALTER TABLE workers ADD COLUMN draining INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE log_chunks ADD COLUMN attempt_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE log_chunks ADD COLUMN generation INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE assignments ADD COLUMN coordinator_epoch INTEGER NOT NULL DEFAULT 0`,
		// Effect policy classification for each attempt; empty means unclassified.
		`ALTER TABLE execution_attempts ADD COLUMN effect TEXT NOT NULL DEFAULT ''`,
		// Stable idempotency key for idempotency-key effect attempts.
		`ALTER TABLE execution_attempts ADD COLUMN idempotency_key TEXT NOT NULL DEFAULT ''`,
		// Adapter-returned operation reference (JSON), for reconciliation.
		`ALTER TABLE execution_attempts ADD COLUMN operation_ref_json TEXT`,
		// Reason an attempt is held pending explicit operator reconciliation.
		`ALTER TABLE execution_attempts ADD COLUMN await_reconciliation_reason TEXT NOT NULL DEFAULT ''`,
		// Wall time of successful worker process/invocation start; distinct from admit started_at.
		`ALTER TABLE execution_attempts ADD COLUMN worker_started_at TEXT`,
		`ALTER TABLE execution_attempts ADD COLUMN auth_revision TEXT NOT NULL DEFAULT ''`,
		// Absolute earliest dispatch time for the automatic retry after a
		// failed attempt; persisted once so restarts cannot restart backoff.
		`ALTER TABLE execution_attempts ADD COLUMN retry_not_before TEXT`,
		`ALTER TABLE trigger_deliveries ADD COLUMN dedup_until TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE trigger_deliveries ADD COLUMN original_delivery_id INTEGER`,
		`ALTER TABLE trigger_deliveries ADD COLUMN body_digest TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE triggers ADD COLUMN effective_plan_json BLOB`,
		`ALTER TABLE triggers ADD COLUMN previous_secret TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE triggers ADD COLUMN previous_secret_until TEXT`,
		`ALTER TABLE trigger_deliveries ADD COLUMN revision INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE trigger_deliveries ADD COLUMN event_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE trigger_deliveries ADD COLUMN route_mode TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE trigger_deliveries ADD COLUMN correlation_namespace TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE trigger_deliveries ADD COLUMN correlation_key TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE trigger_deliveries ADD COLUMN correlation_generation INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE trigger_deliveries ADD COLUMN signal_name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE trigger_deliveries ADD COLUMN collection_name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE trigger_deliveries ADD COLUMN item_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE assignment_artifact_uploads ADD COLUMN drain_until TEXT`,
		`ALTER TABLE managed_environments ADD COLUMN artifact_transfer_grace_seconds INTEGER NOT NULL DEFAULT 30`,
		`ALTER TABLE schedules ADD COLUMN effective_plan_json BLOB`,
		`ALTER TABLE schedule_fires ADD COLUMN revision INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE schedule_fires ADD COLUMN trigger_kind TEXT NOT NULL DEFAULT 'scheduled'`,
		`ALTER TABLE schedule_fires ADD COLUMN reason TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := tx.Exec(stmt); err != nil && !isDuplicateColumn(err) {
			return fmt.Errorf("muxlio: migrating sqlite schema: %w", err)
		}
	}
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_runs_discovery_workspace ON runs(COALESCE(workspace_id,json_extract(NULLIF(plan_json,''),'$.workspaceId'),''),` + runTimestamp("created_at") + `,id)`,
		`CREATE INDEX IF NOT EXISTS idx_runs_discovery_digest ON runs(plan_digest,` + runTimestamp("created_at") + `,id)`,
		`CREATE INDEX IF NOT EXISTS idx_runs_discovery_caller ON runs(caller_id,` + runTimestamp("created_at") + `,id)`,
		`CREATE INDEX IF NOT EXISTS idx_runs_discovery_created ON runs(` + runTimestamp("created_at") + `,id)`,
		`CREATE INDEX IF NOT EXISTS idx_runs_discovery_state ON runs(state,` + runTimestamp("created_at") + `,id)`,
		`CREATE INDEX IF NOT EXISTS idx_trigger_deliveries_event_id ON trigger_deliveries(trigger_id, event_id, state, timestamp)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE executor_unavailability
		SET retry_at=strftime('%Y-%m-%dT%H:%M:%fZ', updated_at, '+1 hour'), retry_source=?
		WHERE reason=? AND retry_source='' AND (retry_at IS NULL OR
			julianday(retry_at)>julianday(updated_at, '+1 hour'))`,
		state.RetrySourceCooldown, contract.AvailabilityQuotaExhausted); err != nil {
		return fmt.Errorf("muxlio: migrating executor quota cooldowns: %w", err)
	}
	if err := installAttemptHistory(tx); err != nil {
		return fmt.Errorf("muxlio: migrating attempt history: %w", err)
	}
	if err := normalizeLeaseTimestamps(tx); err != nil {
		return fmt.Errorf("muxlio: migrating lease timestamps: %w", err)
	}
	return nil
}

func isDuplicateColumn(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "duplicate column name") || strings.Contains(err.Error(), "already exists"))
}

func decodeWorkerCapabilities(raw string) ([]state.WorkerCapability, error) {
	var caps []state.WorkerCapability
	if err := json.Unmarshal([]byte(raw), &caps); err == nil {
		if len(caps) == 0 {
			return caps, nil
		}
		if caps[0].Name != "" {
			return caps, nil
		}
	}
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return nil, err
	}
	caps = make([]state.WorkerCapability, len(names))
	for i, name := range names {
		caps[i] = state.WorkerCapability{Name: name}
	}
	return caps, nil
}

// CoordinatorEpoch advances once for every coordinator process using this database.
func (s *Store) CoordinatorEpoch() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO coordinator_meta(key,value) VALUES('epoch',1) ON CONFLICT(key) DO UPDATE SET value=value+1`)
	if err != nil {
		return 0, err
	}
	var epoch int64
	err = s.db.QueryRow(`SELECT value FROM coordinator_meta WHERE key='epoch'`).Scan(&epoch)
	return epoch, err
}

// StartCoordinator advances the fencing epoch and reconciles leases from the
// previous process. Pure requests can replay; all other requests remain held
// for manual reconciliation because their side effects are unknowable.
func (s *Store) StartCoordinator() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO coordinator_meta(key,value) VALUES('epoch',1) ON CONFLICT(key) DO UPDATE SET value=value+1`); err != nil {
		return 0, err
	}
	if err := reconcileFencedRunWork(tx); err != nil {
		return 0, err
	}
	if _, err = tx.Exec(`UPDATE assignments SET state='uncertain' WHERE state='active'`); err != nil {
		return 0, err
	}
	if _, err = tx.Exec(`UPDATE assignment_artifact_uploads SET state='aborted', updated_at=? WHERE state IN ('reserved','staged') AND (drain_until IS NULL OR drain_until<=?)`, leaseTimestamp(time.Now()), leaseTimestamp(time.Now())); err != nil {
		return 0, err
	}
	if _, err = tx.Exec(`UPDATE dispatches SET state='uncertain' WHERE state='assigned' AND activation_id IN (SELECT activation_id FROM assignments WHERE state='uncertain')`); err != nil {
		return 0, err
	}
	if err = recoverLostDispatches(tx); err != nil {
		return 0, err
	}
	var epoch int64
	if err = tx.QueryRow(`SELECT value FROM coordinator_meta WHERE key='epoch'`).Scan(&epoch); err != nil {
		return 0, err
	}
	return epoch, tx.Commit()
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// ClaimAssignment atomically advances the fencing generation for an activation.
func (s *Store) ClaimAssignment(a state.Assignment) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := checkRunWorkOpen(tx, a.RunID); err != nil {
		return 0, err
	}
	var generation int64
	err = tx.QueryRow(`SELECT generation FROM assignments WHERE activation_id=?`, a.ActivationID).Scan(&generation)
	if err != nil && err != sql.ErrNoRows {
		return 0, err
	}
	generation++
	_, err = tx.Exec(`INSERT INTO assignments(activation_id,run_id,worker_id,generation,lease_until,state,assignment_id,attempt_id) VALUES(?,?,?,?,?,'active',?,?) ON CONFLICT(activation_id) DO UPDATE SET run_id=excluded.run_id,worker_id=excluded.worker_id,generation=excluded.generation,lease_until=excluded.lease_until,state='active',assignment_id=excluded.assignment_id,attempt_id=excluded.attempt_id`, a.ActivationID, a.RunID, a.WorkerID, generation, leaseTimestamp(a.LeaseUntil), a.AssignmentID, a.AttemptID)
	if err != nil {
		return 0, err
	}
	if err := checkCoordinatorEpoch(tx, a.CoordinatorEpoch); err != nil {
		return 0, err
	}
	if _, err = tx.Exec(`UPDATE assignments SET coordinator_epoch=? WHERE activation_id=?`, a.CoordinatorEpoch, a.ActivationID); err != nil {
		return 0, err
	}
	if err := registerWorkerTiming(tx, a, generation); err != nil {
		return 0, err
	}
	return generation, tx.Commit()
}

// CompleteAssignment accepts a result only from the current fencing generation.
func (s *Store) CompleteAssignment(activationID string, generation int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE assignments SET state='completed' WHERE activation_id=? AND generation=? AND state='active'`, activationID, generation)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// CompleteWorkerAssignment atomically validates complete assignment identity
// and lease validity before accepting an acknowledgement.
func (s *Store) CompleteWorkerAssignment(a state.Assignment, terminalState string, now time.Time, result ...[]byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE assignments SET state=state WHERE 0`); err != nil {
		return false, err
	}
	if terminalState != "succeeded" && terminalState != "failed" && terminalState != "cancelled" {
		return false, fmt.Errorf("invalid worker completion state %q", terminalState)
	}
	if err := checkCoordinatorEpoch(tx, a.CoordinatorEpoch); err != nil {
		return false, err
	}
	// Use storage admission time if the caller waited behind another writer.
	if current := time.Now(); current.After(now) {
		now = current
	}
	var requestJSON string
	var req workers.ExecuteRequest
	requestErr := tx.QueryRow(`SELECT d.request_json FROM dispatches d JOIN assignments a ON a.attempt_id=d.attempt_id WHERE a.attempt_id=? AND a.assignment_id=? AND a.worker_id=? AND a.run_id=? AND a.activation_id=? AND a.generation=? AND a.coordinator_epoch=?`, a.AttemptID, a.AssignmentID, a.WorkerID, a.RunID, a.ActivationID, a.Generation, a.CoordinatorEpoch).Scan(&requestJSON)
	if requestErr != nil && requestErr != sql.ErrNoRows {
		return false, requestErr
	}
	if requestErr == nil {
		if err := decodePersistedValue(requestJSON, &req); err != nil {
			return false, err
		}
		if (req.ExecutionDeadline != nil && !now.Before(*req.ExecutionDeadline)) || (req.Deadline != nil && !now.Before(*req.Deadline)) {
			if err := prepareArtifactFenceTx(tx, a.RunID, a.AttemptID, now); err != nil {
				return false, err
			}
			if _, err := tx.Exec(`UPDATE assignments SET state='cancelled',generation=generation+1 WHERE attempt_id=? AND state='active'`, a.AttemptID); err != nil {
				return false, err
			}
			if _, err := tx.Exec(`UPDATE dispatches SET state='cancelled' WHERE attempt_id=? AND state='assigned'`, a.AttemptID); err != nil {
				return false, err
			}
			return false, tx.Commit()
		}
	}
	var logicalSessionKey string
	if req.Session != nil && req.SessionLogicalKey != "" {
		err := tx.QueryRow(`SELECT logical_key FROM session_bindings WHERE run_id=? AND generation=?
			AND in_flight_attempt_id=? AND in_flight_assignment_id=? AND in_flight_generation=? AND logical_key=?`,
			a.RunID, req.Session.Generation, a.AttemptID, a.AssignmentID, a.Generation, req.SessionLogicalKey).Scan(&logicalSessionKey)
		if err != nil && err != sql.ErrNoRows {
			return false, err
		}
		if err == sql.ErrNoRows {
			var active int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM assignments WHERE assignment_id=? AND generation=? AND state='active'`, a.AssignmentID, a.Generation).Scan(&active); err != nil {
				return false, err
			}
			if active != 0 {
				return false, nil
			}
		}
	}
	var cancelled int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM runs WHERE id=? AND state IN ('cancelled','failed','succeeded')`, a.RunID).Scan(&cancelled); err != nil {
		return false, err
	}
	if cancelled != 0 {
		return false, nil
	}
	res, err := tx.Exec(`UPDATE assignments SET state=? WHERE activation_id=? AND run_id=? AND worker_id=? AND generation=? AND assignment_id=? AND attempt_id=? AND state='active' AND lease_until>? AND coordinator_epoch=?`, terminalState, a.ActivationID, a.RunID, a.WorkerID, a.Generation, a.AssignmentID, a.AttemptID, leaseTimestamp(now), a.CoordinatorEpoch)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n != 1 {
		var status string
		err = tx.QueryRow(`SELECT state FROM assignments WHERE activation_id=? AND run_id=? AND worker_id=? AND generation=? AND assignment_id=? AND attempt_id=?`, a.ActivationID, a.RunID, a.WorkerID, a.Generation, a.AssignmentID, a.AttemptID).Scan(&status)
		if err == sql.ErrNoRows {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if status != terminalState {
			return false, nil
		}
		var saved []byte
		err = tx.QueryRow(`SELECT result_json FROM worker_results WHERE attempt_id=?`, a.AttemptID).Scan(&saved)
		if err == sql.ErrNoRows {
			return len(result) == 0, nil
		}
		if err != nil {
			return false, err
		}
		return len(result) > 0 && bytes.Equal(saved, result[0]), nil
	}
	if len(result) > 0 {
		var completion workers.ExecuteResult
		if err := decodePersistedValue(string(result[0]), &completion); err != nil {
			return false, err
		}
		if completion.Accounting != nil {
			if err := recordWorkerAccountingTx(tx, a, *completion.Accounting); err != nil {
				return false, err
			}
		}
		if requestErr == nil && req.Executor != "" {
			if err := completeExecutorAvailability(tx, a.WorkerID, req, terminalState, result[0], now); err != nil {
				return false, err
			}
		}
		if _, err = tx.Exec(`INSERT INTO worker_results(attempt_id,result_json) VALUES(?,?) ON CONFLICT(attempt_id) DO NOTHING`, a.AttemptID, result[0]); err != nil {
			return false, err
		}
		if logicalSessionKey != "" {
			if err := recordSessionTurnReceiptTx(tx, state.SessionTurnReceipt{
				AttemptID: a.AttemptID, RunID: a.RunID, ActivationID: a.ActivationID,
				LogicalKey: logicalSessionKey, SessionGeneration: req.Session.Generation, TurnNumber: req.Session.TurnNumber,
				Mode: req.Session.Mode, AssignmentID: a.AssignmentID, AssignmentGeneration: a.Generation, CoordinatorEpoch: a.CoordinatorEpoch,
				WorkerID: a.WorkerID, Executor: req.Executor, Handle: completion.Session,
				ProviderCompleted: completion.Session != nil && (completion.TurnCompleted || terminalState == "succeeded"),
				NotStarted:        completion.WorkerStartedAt == nil && completion.Session == nil && terminalState == "failed",
				FirstOutputAt:     completion.FirstOutputAt, RecordedAt: now,
			}); err != nil {
				return false, err
			}
		}
	}
	if _, err = tx.Exec(`DELETE FROM exclusive_resources WHERE attempt_id=?`, a.AttemptID); err != nil {
		return false, err
	}
	if _, err = tx.Exec(`UPDATE dispatches SET state='completed' WHERE activation_id=?`, a.ActivationID); err != nil {
		return false, err
	}
	var executor string
	if scanErr := tx.QueryRow(`SELECT executor FROM dispatches WHERE activation_id=?`, a.ActivationID).Scan(&executor); scanErr != nil {
		// Best-effort: the dispatch row may be absent in tests or after a schema
		// migration. Log with an empty executor rather than aborting the commit.
		_ = scanErr
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	coordinatorlog.WorkerCompleted(a.RunID, a.ActivationID, a.WorkerID, executor, a.AttemptID, terminalState)
	return true, nil
}

// RegisterWorker persists the worker's current capacity and capabilities.
func (s *Store) RegisterWorker(w state.Worker) error {
	raw, err := json.Marshal(w.Capabilities)
	if err != nil {
		return err
	}
	labels := w.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	labelsRaw, err := json.Marshal(labels)
	if err != nil {
		return err
	}
	authRaw := ""
	if w.Authority != nil {
		b, err := json.Marshal(w.Authority)
		if err != nil {
			return err
		}
		authRaw = string(b)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var revokedCount int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM worker_revocations WHERE worker_id=?`, w.ID).Scan(&revokedCount); err != nil {
		return err
	}
	if revokedCount > 0 {
		return state.ErrEnrollmentRevoked
	}
	var previous string
	err = tx.QueryRow(`SELECT instance_id FROM workers WHERE id=?`, w.ID).Scan(&previous)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	// A new process cannot inherit the old process's leases. Its attempts may
	// have performed effects, so fence their results and retain uncertainty.
	if err == nil && previous != w.InstanceID {
		if _, err = tx.Exec(`UPDATE dispatches SET state='uncertain' WHERE state='assigned' AND assignment_id IN (SELECT assignment_id FROM assignments WHERE worker_id=? AND state='active')`, w.ID); err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE assignments SET state='uncertain',generation=generation+1 WHERE worker_id=? AND state='active'`, w.ID); err != nil {
			return err
		}
	}
	if err = recoverLostDispatches(tx); err != nil {
		return err
	}
	// Once a worker instance registers, finalize single-use bootstrap state so
	// lost-response recovery can no longer be invoked.
	if _, err = tx.Exec(`UPDATE worker_enrollments SET bootstrap_verifier_hash='', redemption_nonce_hash='' WHERE worker_id=?`, w.ID); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO workers(id,instance_id,capacity,capabilities_json,labels_json,authority_json,last_seen,draining) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET instance_id=excluded.instance_id,capacity=excluded.capacity,capabilities_json=excluded.capabilities_json,labels_json=excluded.labels_json,authority_json=excluded.authority_json,last_seen=excluded.last_seen,draining=excluded.draining`, w.ID, w.InstanceID, w.Capacity, string(raw), string(labelsRaw), authRaw, rfc3339(w.LastSeen), boolToInt(w.Draining))
	if err != nil {
		return err
	}
	return tx.Commit()
}

// ListWorkers returns workers that have sent a heartbeat within the given duration.
func (s *Store) ListWorkers(since time.Time) ([]state.Worker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id,instance_id,capacity,capabilities_json,labels_json,authority_json,last_seen,draining FROM workers WHERE `+runTimestamp("last_seen")+`>=? ORDER BY id`, leaseTimestamp(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []state.Worker
	for rows.Next() {
		var w state.Worker
		var raw, labelsRaw, authRaw, seen string
		var draining int
		if err := rows.Scan(&w.ID, &w.InstanceID, &w.Capacity, &raw, &labelsRaw, &authRaw, &seen, &draining); err != nil {
			return nil, err
		}
		w.Capabilities, err = decodeWorkerCapabilities(raw)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(labelsRaw), &w.Labels); err != nil {
			return nil, err
		}
		if authRaw != "" {
			var auth state.WorkerAuthority
			if err := json.Unmarshal([]byte(authRaw), &auth); err != nil {
				return nil, err
			}
			w.Authority = &auth
		}
		w.LastSeen, err = time.Parse(time.RFC3339Nano, seen)
		if err != nil {
			return nil, err
		}
		w.Draining = draining != 0
		result = append(result, w)
	}
	return result, rows.Err()
}

// EnqueueDispatch durably records an execute envelope for worker polling.
func (s *Store) EnqueueDispatch(d state.Dispatch) error {
	var request workers.ExecuteRequest
	if err := decodePersistedValue(string(d.Request), &request); err != nil {
		return err
	}
	if err := workers.ValidateDispatchWorkspace(request); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkRunWorkOpen(tx, d.RunID); err != nil {
		return err
	}
	var retired bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM dispatch_history WHERE run_id=? AND activation_id=? AND attempt_id=?)`,
		d.RunID, d.ActivationID, d.AttemptID).Scan(&retired); err != nil {
		return err
	}
	if retired {
		return fmt.Errorf("dispatch for attempt %q is retired", d.AttemptID)
	}
	authorized, err := authorizedDispatchArtifacts(tx, d.RunID, request.Inputs, d.ArtifactInputCeiling)
	if err != nil {
		return err
	}
	if len(authorized) > 0 || len(request.AuthorizedArtifactInputs) > 0 {
		request.AuthorizedArtifactInputs = authorized
		d.Request, err = json.Marshal(request)
		if err != nil {
			return err
		}
	}
	// A cancelled attempt yields its slot once its assignment is fenced. Active
	// or uncertain assignments may still be performing side effects.
	_, err = tx.Exec(`INSERT INTO dispatches(assignment_id,run_id,activation_id,attempt_id,executor,request_json,state) VALUES(?,?,?,?,?,?,'pending') ON CONFLICT(activation_id) DO UPDATE SET assignment_id=excluded.assignment_id,attempt_id=excluded.attempt_id,executor=excluded.executor,request_json=excluded.request_json,state='pending' WHERE dispatches.attempt_id<>excluded.attempt_id AND (dispatches.state IN ('completed','queue_expired') OR (dispatches.state='cancelled' AND NOT EXISTS (SELECT 1 FROM assignments WHERE attempt_id=dispatches.attempt_id AND state IN ('active','uncertain'))) OR (dispatches.state='pending' AND NOT EXISTS (SELECT 1 FROM assignments WHERE activation_id=dispatches.activation_id AND attempt_id=dispatches.attempt_id)))`, d.AssignmentID, d.RunID, d.ActivationID, d.AttemptID, d.Executor, string(d.Request))
	if err != nil {
		return err
	}
	// Existing pending dispatches survive coordinator restarts. Backfill older
	// requests that lack a queue deadline without resetting their original wait.
	var pendingJSON string
	err = tx.QueryRow(`SELECT request_json FROM dispatches WHERE attempt_id=? AND state='pending' AND NOT EXISTS (SELECT 1 FROM assignments WHERE attempt_id=?)`, d.AttemptID, d.AttemptID).Scan(&pendingJSON)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil && request.QueueDeadline != nil {
		var pending workers.ExecuteRequest
		if err := decodePersistedValue(pendingJSON, &pending); err != nil {
			return err
		}
		if pending.QueueDeadline == nil {
			if pending.QueuedAt == nil {
				queuedAt := time.Now()
				pending.QueuedAt = &queuedAt
			}
			seconds := workers.EffectiveQueueTimeoutSeconds(pending.QueueTimeoutSeconds)
			pending.QueueTimeoutSeconds = &seconds
			deadline := pending.QueuedAt.Add(time.Duration(seconds * float64(time.Second)))
			pending.QueueDeadline = &deadline
			raw, err := json.Marshal(pending)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE dispatches SET request_json=? WHERE attempt_id=? AND state='pending'`, string(raw), d.AttemptID); err != nil {
				return err
			}
		}
	}
	updated, err := tx.Exec(`UPDATE activations SET state='queued' WHERE id=? AND state='running' AND EXISTS (SELECT 1 FROM dispatches WHERE attempt_id=? AND state='pending')`, d.ActivationID, d.AttemptID)
	if err != nil {
		return err
	}
	if n, err := updated.RowsAffected(); err != nil {
		return err
	} else if n > 0 {
		if err := appendEvent(tx, d.RunID, state.EventTypeForActivationState("queued"), d.ActivationID, nil); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UnclaimedDispatch proves a request never reached a worker. An expired,
// completed or uncertain assignment prevents automatic interpreter replay.
func (s *Store) UnclaimedDispatch(activationID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM dispatches d WHERE d.activation_id=? AND d.state='pending' AND NOT EXISTS (SELECT 1 FROM assignments a WHERE a.activation_id=d.activation_id AND a.attempt_id=d.attempt_id)`, activationID).Scan(&count)
	return count == 1, err
}

// ReconcileUncertainDispatch releases an uncertain dispatch only after its
// old assignment has been explicitly marked terminal by the coordinator.
func (s *Store) ReconcileUncertainDispatch(activationID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var assignmentState, dispatchState string
	err = tx.QueryRow(`SELECT state FROM assignments WHERE activation_id=?`, activationID).Scan(&assignmentState)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == sql.ErrNoRows {
		assignmentState = ""
	}
	if assignmentState != "" && assignmentState != "completed" && assignmentState != "failed" && assignmentState != "cancelled" {
		return fmt.Errorf("muxlio: activation %q assignment is not reconciled", activationID)
	}
	if err = tx.QueryRow(`SELECT state FROM dispatches WHERE activation_id=?`, activationID).Scan(&dispatchState); err != nil {
		return err
	}
	if dispatchState == "uncertain" {
		if assignmentState == "" {
			return fmt.Errorf("muxlio: activation %q has no reconciled assignment", activationID)
		}
		if _, err = tx.Exec(`DELETE FROM exclusive_resources WHERE activation_id=?`, activationID); err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE dispatches SET state='pending' WHERE activation_id=? AND state='uncertain'`, activationID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ClaimDispatch reserves all budgets and claims one request atomically.
// Least-recently-served runs rotate fairly; FIFO is used within each run.
// Only one request is prefetched per worker poll.
func (s *Store) ClaimDispatch(workerID string, lease time.Time) (*state.Dispatch, int64, error) {
	return s.ClaimDispatchForEpoch(workerID, lease, 0)
}

func (s *Store) ClaimDispatchForEpoch(workerID string, lease time.Time, epoch int64) (*state.Dispatch, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	if err = checkCoordinatorEpoch(tx, epoch); err != nil {
		return nil, 0, err
	}
	if err = recoverLostDispatches(tx); err != nil {
		return nil, 0, err
	}
	// Capacity is a concurrency limit, not merely an advertised hint. Count
	// only unexpired active leases so a worker can recover after a coordinator
	// outage without waiting for an explicit cleanup pass.
	var capacity int
	var capRaw, labelsRaw, authRaw string
	if err = tx.QueryRow(`SELECT capacity,capabilities_json,labels_json,authority_json FROM workers WHERE id=? AND draining=0`, workerID).Scan(&capacity, &capRaw, &labelsRaw, &authRaw); err != nil {
		if err == sql.ErrNoRows {
			return nil, 0, tx.Commit()
		}
		return nil, 0, err
	}
	caps, err := decodeWorkerCapabilities(capRaw)
	if err != nil {
		return nil, 0, err
	}
	var workerLabels map[string]string
	if err := json.Unmarshal([]byte(labelsRaw), &workerLabels); err != nil {
		return nil, 0, err
	}
	var workerAuth *state.WorkerAuthority
	if authRaw != "" {
		var a state.WorkerAuthority
		if err := json.Unmarshal([]byte(authRaw), &a); err != nil {
			return nil, 0, err
		}
		workerAuth = &a
	}
	cfg, err := readAdmissionConfig(tx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := tx.Query(`SELECT d.assignment_id,d.run_id,d.activation_id,d.attempt_id,d.executor,d.request_json FROM dispatches d LEFT JOIN admission_turns t ON t.run_id=d.run_id WHERE d.state='pending' AND NOT (` + environmentWorkClosedSQL + `) AND d.run_id IN (SELECT id FROM runs WHERE state IN ('created','running','waiting')) ORDER BY COALESCE(t.turn,0),d.rowid`)
	if err != nil {
		return nil, 0, err
	}
	var selected *state.Dispatch
	var demand state.AdmissionDemand
	selectedAny := false
	for rows.Next() {
		var d state.Dispatch
		var raw string
		if err = rows.Scan(&d.AssignmentID, &d.RunID, &d.ActivationID, &d.AttemptID, &d.Executor, &raw); err != nil {
			rows.Close()
			return nil, 0, err
		}
		var envelope workers.ExecuteRequest
		if err := decodePersistedValue(raw, &envelope); err != nil {
			rows.Close()
			return nil, 0, err
		}
		now := time.Now()
		if (envelope.QueueDeadline != nil && !now.Before(*envelope.QueueDeadline)) || (envelope.Deadline != nil && !now.Before(*envelope.Deadline)) {
			continue
		}
		wasAny := workers.IsAnyAgent(d.Executor)
		if wasAny {
			resolved, ready, resolveErr := selectAnyDispatch(tx, cfg, d, envelope, workerID, now)
			if resolveErr != nil {
				rows.Close()
				return nil, 0, resolveErr
			}
			if !ready {
				continue
			}
			d = resolved
			raw = string(d.Request)
			if err := decodePersistedValue(raw, &envelope); err != nil {
				rows.Close()
				return nil, 0, err
			}
		}
		if !workers.AuthorityPermitsDispatch(workerAuth, d.RunID, envelope) {
			continue
		}
		if !workers.MatchWorkerDispatch(workerID, d.Executor, []byte(raw), caps, workerLabels) {
			continue
		}
		if blocked, blockErr := executorUnavailableLocked(tx, workerID, d.Executor, now); blockErr != nil {
			rows.Close()
			return nil, 0, blockErr
		} else if blocked {
			if _, err = tx.Exec(`INSERT INTO admission_queue(activation_id,reason) VALUES(?,?) ON CONFLICT(activation_id) DO UPDATE SET reason=excluded.reason`, d.ActivationID, "executor_unavailable"); err != nil {
				rows.Close()
				return nil, 0, err
			}
			continue
		}
		demand = admissionDemand(cfg, d.Executor)
		d.Request = []byte(raw)
		reason, checkErr := admissionReason(tx, cfg, d, demand, workerID, capacity, time.Now())
		if checkErr != nil {
			rows.Close()
			return nil, 0, checkErr
		}
		if _, err = tx.Exec(`INSERT INTO admission_queue(activation_id,reason) VALUES(?,?) ON CONFLICT(activation_id) DO UPDATE SET reason=excluded.reason`, d.ActivationID, reason); err != nil {
			rows.Close()
			return nil, 0, err
		}
		if reason != "" {
			continue
		}
		hadAvailabilityTrial := envelope.AvailabilityTrial != nil
		envelope.AvailabilityTrial, err = availabilityTrial(tx, workerID, d.Executor)
		if err != nil {
			rows.Close()
			return nil, 0, err
		}
		if envelope.TimeoutSeconds != nil && *envelope.TimeoutSeconds > 0 {
			deadline := time.Now().Add(time.Duration(*envelope.TimeoutSeconds * float64(time.Second)))
			envelope.ExecutionDeadline = &deadline
		}
		if envelope.ExecutionDeadline != nil || envelope.AvailabilityTrial != nil || hadAvailabilityTrial {
			encoded, err := json.Marshal(envelope)
			if err != nil {
				rows.Close()
				return nil, 0, err
			}
			raw = string(encoded)
			if !wasAny {
				if _, err := tx.Exec(`UPDATE dispatches SET request_json=? WHERE attempt_id=?`, raw, d.AttemptID); err != nil {
					rows.Close()
					return nil, 0, err
				}
			}
		}
		d.Request = []byte(raw)
		selected = &d
		selectedAny = wasAny
		break
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, 0, err
	}
	if selected == nil {
		return nil, 0, tx.Commit()
	}
	var selectedRequest workers.ExecuteRequest
	if err := decodePersistedValue(string(selected.Request), &selectedRequest); err != nil {
		return nil, 0, err
	}
	var generation int64
	err = tx.QueryRow(`SELECT generation FROM assignments WHERE activation_id=?`, selected.ActivationID).Scan(&generation)
	if err != nil && err != sql.ErrNoRows {
		return nil, 0, err
	}
	if blocked, err := prepareWorkerReplay(tx, *selected, generation); err != nil {
		return nil, 0, err
	} else if blocked {
		return nil, 0, tx.Commit()
	}
	if session := selectedRequest.Session; session != nil && selectedRequest.SessionLogicalKey != "" {
		bound, err := tx.Exec(`UPDATE session_bindings SET in_flight_assignment_id=?,in_flight_generation=?
			WHERE run_id=? AND generation=? AND in_flight_attempt_id=? AND in_flight_assignment_id='' AND logical_key=?`,
			selected.AssignmentID, generation+1, selected.RunID, session.Generation, selected.AttemptID, selectedRequest.SessionLogicalKey)
		if err != nil {
			return nil, 0, err
		}
		n, err := bound.RowsAffected()
		if err != nil {
			return nil, 0, err
		}
		if n != 1 {
			if _, err := tx.Exec(`UPDATE dispatches SET state='cancelled' WHERE assignment_id=? AND state='pending'`, selected.AssignmentID); err != nil {
				return nil, 0, err
			}
			return nil, 0, tx.Commit()
		}
	}
	if err = reserveAdmission(tx, cfg, *selected, demand, time.Now()); err != nil {
		return nil, 0, err
	}
	if selectedAny {
		if _, err = tx.Exec(`UPDATE dispatches SET executor=?,request_json=? WHERE assignment_id=?`, selected.Executor, string(selected.Request), selected.AssignmentID); err != nil {
			return nil, 0, err
		}
		if _, err = tx.Exec(`UPDATE execution_attempts SET executor=? WHERE id=? AND executor IN ('any','agent/any')`, selected.Executor, selected.AttemptID); err != nil {
			return nil, 0, err
		}
		if _, err = tx.Exec(`INSERT INTO agent_selection_turns(executor,turn) VALUES(?,(SELECT COALESCE(MAX(turn),0)+1 FROM agent_selection_turns)) ON CONFLICT(executor) DO UPDATE SET turn=excluded.turn`, selected.Executor); err != nil {
			return nil, 0, err
		}
	}
	generation++
	if _, err = tx.Exec(`INSERT INTO assignments(activation_id,run_id,worker_id,generation,lease_until,state,assignment_id,attempt_id) VALUES(?,?,?,?,?,'active',?,?) ON CONFLICT(activation_id) DO UPDATE SET run_id=excluded.run_id,worker_id=excluded.worker_id,generation=excluded.generation,lease_until=excluded.lease_until,state='active',assignment_id=excluded.assignment_id,attempt_id=excluded.attempt_id`, selected.ActivationID, selected.RunID, workerID, generation, leaseTimestamp(lease), selected.AssignmentID, selected.AttemptID); err != nil {
		return nil, 0, err
	}
	if _, err = tx.Exec(`UPDATE assignments SET coordinator_epoch=? WHERE activation_id=?`, epoch, selected.ActivationID); err != nil {
		return nil, 0, err
	}
	startedAttempt, err := tx.Exec(`UPDATE execution_attempts SET state='running' WHERE id=? AND state='queued'`, selected.AttemptID)
	if err != nil {
		return nil, 0, err
	}
	var retryNumber int
	if n, err := startedAttempt.RowsAffected(); err != nil {
		return nil, 0, err
	} else if n > 0 {
		if err := tx.QueryRow(`SELECT retry_number FROM execution_attempts WHERE id=?`, selected.AttemptID).Scan(&retryNumber); err != nil {
			return nil, 0, err
		}
		if err := appendEvent(tx, selected.RunID, state.EventExecutionAttempt, selected.ActivationID, map[string]any{"attemptId": selected.AttemptID, "executor": selected.Executor, "state": "running", "retryNumber": retryNumber}); err != nil {
			return nil, 0, err
		}
	}
	updated, err := tx.Exec(`UPDATE activations SET state='running' WHERE id=? AND state='queued'`, selected.ActivationID)
	if err != nil {
		return nil, 0, err
	}
	if n, err := updated.RowsAffected(); err != nil {
		return nil, 0, err
	} else if n > 0 {
		if err := appendEvent(tx, selected.RunID, state.EventActivationRunning, selected.ActivationID, nil); err != nil {
			return nil, 0, err
		}
	}
	if err := registerWorkerTiming(tx, state.Assignment{AttemptID: selected.AttemptID, AssignmentID: selected.AssignmentID, RunID: selected.RunID, ActivationID: selected.ActivationID, WorkerID: workerID}, generation); err != nil {
		return nil, 0, err
	}
	if _, err = tx.Exec(`UPDATE dispatches SET state='assigned' WHERE assignment_id=?`, selected.AssignmentID); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	if retryNumber > 0 {
		coordinatorlog.AttemptStarted(selected.RunID, selected.ActivationID, selected.Executor, retryNumber)
	}
	coordinatorlog.WorkerAssigned(selected.RunID, selected.ActivationID, workerID, selected.Executor, selected.AttemptID)
	return selected, generation, nil
}

// AppendLogChunk persists one bounded log chunk; sequence numbers are per stream.
func (s *Store) AppendLogChunk(c state.LogChunk) error {
	if len(c.Data) > 64*1024 {
		return fmt.Errorf("muxlio: log chunk exceeds 64 KiB")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := persistProgress(tx, c); err != nil {
		return err
	}
	return tx.Commit()
}

// ScheduleTimer durably records a timer.
func (s *Store) ScheduleTimer(id, runID, activationID string, due time.Time, payload any) error {
	raw, err := marshalJSON(payload)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(`INSERT INTO timers(id,run_id,activation_id,due_at,state,payload_json) VALUES(?,?,?,?,CASE WHEN EXISTS (SELECT 1 FROM runs WHERE id=? AND state='cancelled')
		OR EXISTS (SELECT 1 FROM activations WHERE id=? AND run_id=? AND state='cancelled')
		THEN 'cancelled' ELSE 'pending' END,?) ON CONFLICT(id) DO NOTHING`,
		id, runID, activationID, rfc3339(due), runID, activationID, runID, raw)
	return err
}

// GetTimer reads a durable deadline without consuming its wakeup.
func (s *Store) GetTimer(id string) (*state.Timer, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var timer state.Timer
	var due string
	var payload []byte
	err := s.db.QueryRow(`SELECT id,run_id,activation_id,due_at,state,payload_json FROM timers WHERE id=?`, id).Scan(&timer.ID, &timer.RunID, &timer.ActivationID, &due, &timer.State, &payload)
	if err != nil {
		return nil, err
	}
	timer.DueAt, err = time.Parse(time.RFC3339Nano, due)
	if err != nil {
		return nil, err
	}
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &timer.Payload); err != nil {
			return nil, err
		}
	}
	return &timer, nil
}

// DueTimers returns pending timers due at now and marks them fired transactionally.
func (s *Store) DueTimers(now time.Time) ([]state.Timer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id, run_id, activation_id, due_at, payload_json FROM timers WHERE state='pending' AND `+runTimestamp("due_at")+`<=? ORDER BY `+runTimestamp("due_at"), leaseTimestamp(now))
	if err != nil {
		return nil, err
	}
	var timers []state.Timer
	for rows.Next() {
		var t state.Timer
		var due, payload sql.NullString
		if err = rows.Scan(&t.ID, &t.RunID, &t.ActivationID, &due, &payload); err != nil {
			rows.Close()
			return nil, err
		}
		t.DueAt, _ = time.Parse(time.RFC3339Nano, due.String)
		t.State = "fired"
		if payload.Valid && payload.String != "" {
			t.Payload = map[string]any{}
			_ = json.Unmarshal([]byte(payload.String), &t.Payload)
		}
		timers = append(timers, t)
	}
	rows.Close()
	for _, t := range timers {
		if _, err = tx.Exec(`UPDATE timers SET state='fired' WHERE id=?`, t.ID); err != nil {
			return nil, err
		}
	}
	return timers, tx.Commit()
}

// CancelTimer marks a timer as cancelled.
func (s *Store) CancelTimer(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE timers SET state='cancelled' WHERE id=? AND state='pending'`, id)
	return err
}

// SendSignal appends a durable signal for a run.
// If an idempotencyKey is supplied, a second call with the same key for the
// same run+name is a no-op (the first delivery wins).
func (s *Store) SendSignal(runID, name string, payload any, idempotencyKey ...string) error {
	raw, err := marshalJSON(payload)
	if err != nil {
		return err
	}
	ikey := ""
	if len(idempotencyKey) > 0 {
		ikey = idempotencyKey[0]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return errors.New("store closed")
	}
	// Deduplicate by idempotency key when provided.
	if ikey != "" {
		var existing int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM signals WHERE run_id=? AND name=? AND idempotency_key=?`, runID, name, ikey).Scan(&existing); err != nil {
			return err
		}
		if existing > 0 {
			return nil
		}
	}
	_, err = s.db.Exec(`INSERT INTO signals(run_id,name,seq,payload_json,timestamp,idempotency_key) SELECT ?,?,?,?,?,?`, runID, name, nextSignalSeq(s.db, runID, name), raw, rfc3339(time.Now()), ikey)
	return err
}
func nextSignalSeq(db *sql.DB, runID, name string) int {
	var n int
	_ = db.QueryRow(`SELECT COALESCE(MAX(seq),0)+1 FROM signals WHERE run_id=? AND name=?`, runID, name).Scan(&n)
	return n
}

// ConsumeSignals returns all signals for a run+name pair.
func (s *Store) ConsumeSignals(runID, name string) ([]state.Signal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT run_id, name, seq, payload_json, timestamp, idempotency_key FROM signals WHERE run_id=? AND name=? ORDER BY seq`, runID, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sigs []state.Signal
	for rows.Next() {
		var sig state.Signal
		var ts, payload, ikey sql.NullString
		if err := rows.Scan(&sig.RunID, &sig.Name, &sig.Seq, &payload, &ts, &ikey); err != nil {
			return nil, err
		}
		sig.Timestamp, _ = time.Parse(time.RFC3339Nano, ts.String)
		if payload.Valid && payload.String != "" {
			sig.Payload = map[string]any{}
			_ = json.Unmarshal([]byte(payload.String), &sig.Payload)
		}
		sig.IdempotencyKey = ikey.String
		sigs = append(sigs, sig)
	}
	return sigs, rows.Err()
}

// --- input requests ---

func scanInputRequest(row interface {
	Scan(dest ...any) error
}) (state.InputRequest, error) {
	var req state.InputRequest
	var createdAt string
	var schema, response, permissions, expiresAt, fulfilledAt sql.NullString
	if err := row.Scan(&req.RunID, &req.RequestID, &req.ActivationID, &req.Name, &schema, &expiresAt, &permissions, &req.State, &response, &req.ResponderID, &createdAt, &fulfilledAt, &req.IdempotencyKey); err != nil {
		return req, err
	}
	var err error
	req.CreatedAt, err = time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return req, err
	}
	if schema.Valid {
		req.Schema = json.RawMessage(schema.String)
	}
	if expiresAt.Valid {
		if t, err := time.Parse(time.RFC3339Nano, expiresAt.String); err == nil {
			req.ExpiresAt = &t
		}
	}
	if permissions.Valid && permissions.String != "" {
		_ = json.Unmarshal([]byte(permissions.String), &req.Permissions)
	}
	if response.Valid && response.String != "" {
		decoder := json.NewDecoder(strings.NewReader(response.String))
		decoder.UseNumber()
		if err := decoder.Decode(&req.Response); err != nil {
			return req, err
		}
	}
	if fulfilledAt.Valid {
		if t, err := time.Parse(time.RFC3339Nano, fulfilledAt.String); err == nil {
			req.FulfilledAt = &t
		}
	}
	return req, nil
}

// CreateInputRequest is idempotent: recreating a request for an existing run
// and request ID is a no-op (INSERT OR IGNORE), so run retries preserve an
// already-accepted response.
func (s *Store) CreateInputRequest(req *state.InputRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.State == "" {
		req.State = state.InputRequestPending
	}
	if req.CreatedAt.IsZero() {
		req.CreatedAt = time.Now()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	permJSON, _ := json.Marshal(req.Permissions)
	var expiresAt any
	if req.ExpiresAt != nil {
		expiresAt = rfc3339(*req.ExpiresAt)
	}
	// Fence late creation in the INSERT itself, including across connections.
	// Retain a cancelled identity for explicit retry to renew.
	result, err := tx.Exec(`INSERT OR IGNORE INTO input_requests(run_id,request_id,activation_id,name,schema_json,expires_at,permissions_json,state,response_json,responder_id,created_at,fulfilled_at,idempotency_key) VALUES(?,?,?,?,?,?,?,CASE WHEN ?='pending' AND EXISTS (SELECT 1 FROM runs WHERE id=? AND state='cancelled') THEN 'cancelled' ELSE ? END,?,?,?,NULL,?)`,
		req.RunID, req.RequestID, req.ActivationID, req.Name, nullableJSON(req.Schema), expiresAt, string(permJSON), req.State, req.RunID, req.State, nullableJSON(nil), req.ResponderID, rfc3339(req.CreatedAt), req.IdempotencyKey)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	var actualState string
	if err := tx.QueryRow(`SELECT state FROM input_requests WHERE run_id=? AND request_id=?`, req.RunID, req.RequestID).Scan(&actualState); err != nil {
		return err
	}
	if inserted > 0 && actualState == state.InputRequestPending {
		if err := appendEvent(tx, req.RunID, state.EventInputRequired, req.ActivationID, map[string]any{"requestId": req.RequestID}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func nullableJSON(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	return string(raw)
}

func (s *Store) GetInputRequest(runID, requestID string) (*state.InputRequest, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	row := s.db.QueryRow(`SELECT run_id, request_id, activation_id, name, schema_json, expires_at, permissions_json, state, response_json, responder_id, created_at, fulfilled_at, idempotency_key FROM input_requests WHERE run_id=? AND request_id=?`, runID, requestID)
	req, err := scanInputRequest(row)
	if err != nil {
		return nil, fmt.Errorf("muxlio: input request %q not found for run %q: %w", requestID, runID, err)
	}
	return &req, nil
}

func (s *Store) ListInputRequests(runID string) ([]state.InputRequest, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT run_id, request_id, activation_id, name, schema_json, expires_at, permissions_json, state, response_json, responder_id, created_at, fulfilled_at, idempotency_key FROM input_requests WHERE run_id=? ORDER BY `+runTimestamp("created_at")+`, request_id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []state.InputRequest
	for rows.Next() {
		req, err := scanInputRequest(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, req)
	}
	return result, rows.Err()
}

// SubmitInputResponse delivers a response at most once. The first submission
// with a given idempotency key fulfills the request; a second call with the
// same key returns the already-accepted request (accepted=false). A request
// already fulfilled with a different key, or expired/cancelled, is rejected.
func (s *Store) SubmitInputResponse(runID, requestID string, response any, responderID, idempotencyKey string) (*state.InputRequest, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRow(`SELECT run_id, request_id, activation_id, name, schema_json, expires_at, permissions_json, state, response_json, responder_id, created_at, fulfilled_at, idempotency_key FROM input_requests WHERE run_id=? AND request_id=?`, runID, requestID)
	req, err := scanInputRequest(row)
	if err != nil {
		return nil, false, fmt.Errorf("muxlio: input request %q not found for run %q: %w", requestID, runID, err)
	}
	if req.State == state.InputRequestFulfilled {
		if idempotencyKey != "" && req.IdempotencyKey == idempotencyKey {
			return &req, false, nil // idempotent replay
		}
		return nil, false, state.ErrInputRequestNotAccepting
	}
	if req.State == state.InputRequestPending && req.ExpiresAt != nil && !req.ExpiresAt.After(time.Now()) {
		if _, err := s.db.Exec(`UPDATE input_requests SET state='expired' WHERE run_id=? AND request_id=? AND state='pending'`, runID, requestID); err != nil {
			return nil, false, err
		}
		req.State = state.InputRequestExpired
	}
	if req.State != state.InputRequestPending {
		return nil, false, state.ErrInputRequestNotAccepting
	}
	respJSON, err := json.Marshal(response)
	if err != nil {
		return nil, false, err
	}
	now := time.Now()
	// The run-state predicate makes first acceptance atomic with durable
	// cancellation across connections. Already accepted replay remains valid.
	res, err := s.db.Exec(`UPDATE input_requests SET state='fulfilled', response_json=?, responder_id=?, fulfilled_at=?, idempotency_key=? WHERE run_id=? AND request_id=? AND state='pending' AND (expires_at IS NULL OR muxlio_time_after(expires_at, ?)=1) AND EXISTS (SELECT 1 FROM runs WHERE id=? AND state<>'cancelled')`,
		string(respJSON), responderID, rfc3339(now), idempotencyKey, runID, requestID, rfc3339(now), runID)
	if err != nil {
		return nil, false, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, false, err
	} else if n != 1 {
		current, err := scanInputRequest(s.db.QueryRow(`SELECT run_id, request_id, activation_id, name, schema_json, expires_at, permissions_json, state, response_json, responder_id, created_at, fulfilled_at, idempotency_key FROM input_requests WHERE run_id=? AND request_id=?`, runID, requestID))
		if err != nil {
			return nil, false, err
		}
		if current.State == state.InputRequestFulfilled && idempotencyKey != "" && current.IdempotencyKey == idempotencyKey {
			return &current, false, nil
		}
		return nil, false, state.ErrInputRequestNotAccepting
	}
	req.State = state.InputRequestFulfilled
	req.Response = response
	req.ResponderID = responderID
	req.IdempotencyKey = idempotencyKey
	req.FulfilledAt = &now
	return &req, true, nil
}

func (s *Store) ExpireInputRequests(now time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE input_requests SET state='expired' WHERE state='pending' AND expires_at IS NOT NULL AND muxlio_time_after(expires_at, ?)=0`, rfc3339(now))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}
func (s *Store) GetLogChunks(runID, activationID string) ([]state.LogChunk, error) {
	return s.GetLogChunkPage(runID, activationID, 0, -1)
}

func (s *Store) GetLogChunkPage(runID, activationID string, offset, limit int) ([]state.LogChunk, error) {
	return s.GetAttemptLogPage(runID, activationID, "", false, offset, limit)
}

func (s *Store) GetAttemptLogPage(runID, activationID, attemptID string, current bool, offset, limit int) ([]state.LogChunk, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	query := `SELECT run_id, activation_id, attempt_id, generation, stream, seq, data, timestamp FROM log_chunks l WHERE run_id=?`
	args := []any{runID}
	if activationID != "" {
		query += ` AND activation_id=?`
		args = append(args, activationID)
	}
	if attemptID != "" {
		query += ` AND attempt_id=?`
		args = append(args, attemptID)
	} else if current {
		query += ` AND (attempt_id=(
			SELECT e.id FROM execution_attempts e LEFT JOIN activations a ON a.id=e.activation_id
			WHERE e.run_id=l.run_id AND e.activation_id=l.activation_id
			AND (COALESCE(a.attempt_base,0)=0 OR e.retry_number>a.attempt_base OR e.state='succeeded')
			ORDER BY e.retry_number DESC,e.archived_execution,e.rowid DESC LIMIT 1
		) OR (attempt_id='' AND NOT EXISTS (
			SELECT 1 FROM activations a WHERE a.id=l.activation_id AND a.attempt_base>0
		)))`
	}
	query += ` ORDER BY activation_id, stream, seq LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var chunks []state.LogChunk
	for rows.Next() {
		var c state.LogChunk
		var ts string
		if err := rows.Scan(&c.RunID, &c.ActivationID, &c.AttemptID, &c.Generation, &c.Stream, &c.Seq, &c.Data, &ts); err != nil {
			return nil, err
		}
		c.Timestamp, _ = time.Parse(time.RFC3339Nano, ts)
		chunks = append(chunks, c)
	}
	return chunks, rows.Err()
}

// HasActiveAssignments reports whether any claimed worker execution still holds a live lease.
func (s *Store) HasActiveAssignments() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var active bool
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM assignments WHERE state='active' AND lease_until>?)`, leaseTimestamp(time.Now())).Scan(&active)
	return active, err
}

func (s *Store) ListAssignments(runID string) ([]state.Assignment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT run_id, activation_id, worker_id, generation, lease_until, state, assignment_id, attempt_id, coordinator_epoch FROM assignments WHERE run_id=? ORDER BY activation_id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]state.Assignment, 0)
	for rows.Next() {
		var a state.Assignment
		var lease string
		if err := rows.Scan(&a.RunID, &a.ActivationID, &a.WorkerID, &a.Generation, &lease, &a.State, &a.AssignmentID, &a.AttemptID, &a.CoordinatorEpoch); err != nil {
			return nil, err
		}
		a.LeaseUntil, _ = time.Parse(time.RFC3339Nano, lease)
		result = append(result, a)
	}
	return result, rows.Err()
}

func (s *Store) CancelRunWork(runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := cancelRunWorkTx(tx, runID, time.Now()); err != nil {
		return err
	}
	return tx.Commit()
}

// cancelRunWorkTx fences all outstanding work for a run inside an existing
// transaction. The caller is responsible for locking and committing.
func cancelRunWorkTx(tx *sql.Tx, runID string, now time.Time) error {
	if _, err := holdUncertainAttempts(tx, runID, true); err != nil {
		return err
	}
	if err := prepareArtifactFenceTx(tx, runID, "", now); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE assignments SET state='cancelled', generation=generation+1 WHERE run_id=? AND state IN ('active','uncertain')`, runID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE dispatches SET state='cancelled' WHERE run_id=? AND state IN ('pending','assigned','uncertain')`, runID); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT id FROM activations WHERE run_id=? AND state NOT IN ('succeeded','failed','cancelled')`, runID)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE activations SET state='cancelled' WHERE id=?`, id); err != nil {
			return err
		}
		if err := appendEvent(tx, runID, state.EventActivationCancelled, id, map[string]any{"termination": "unconfirmed", "externalEffects": "completion unknown"}); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE timers SET state='cancelled' WHERE run_id=? AND state='pending'`, runID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE input_requests SET state='cancelled' WHERE run_id=? AND state='pending'`, runID); err != nil {
		return err
	}
	return nil
}

func (s *Store) RecordExecutionAttempt(a state.ExecutionAttempt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var priorRevision int64
	var priorFinal int
	var priorHash sql.NullString
	var prior state.ExecutionAttempt
	var priorRef sql.NullString
	readErr := tx.QueryRow(`SELECT accounting_revision,accounting_final,accounting_hash,run_id,activation_id,executor,operation_attempt_id,operation_action,operation_ref_json,await_reconciliation_reason,state FROM execution_attempts WHERE id=?`, a.ID).Scan(&priorRevision, &priorFinal, &priorHash, &prior.RunID, &prior.ActivationID, &prior.Executor, &prior.OperationAttemptID, &prior.OperationAction, &priorRef, &prior.AwaitReconciliationReason, &prior.State)
	if readErr != nil && readErr != sql.ErrNoRows {
		return readErr
	}
	if priorRef.Valid {
		if err := json.Unmarshal([]byte(priorRef.String), &prior.OperationRef); err != nil {
			return err
		}
	}
	if err := state.ValidateAttemptOwnership(prior, a); err != nil {
		return err
	}
	if a.State == "cancelled" && (prior.State == "running" || prior.State == "queued") {
		var committed bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM worker_results WHERE attempt_id=?)`, a.ID).Scan(&committed); err != nil {
			return err
		}
		if committed {
			return nil
		}
	}
	if a.State == "cancelled" && a.AwaitReconciliationReason == "" {
		a.AwaitReconciliationReason = prior.AwaitReconciliationReason
	}
	var resultJSON any
	var accountingJSON, accountingHash any
	accountingRevision, accountingFinal := int64(0), 0
	if a.Accounting != nil {
		if err := a.Accounting.Validate(); err != nil {
			return err
		}
		raw, marshalErr := contract.CanonicalAccounting(*a.Accounting)
		if marshalErr != nil {
			return marshalErr
		}
		hash := fmt.Sprintf("%x", sha256.Sum256(raw))
		if priorFinal != 0 && int64(a.Accounting.Revision) > priorRevision {
			return fmt.Errorf("accounting snapshot is already final")
		} else if int64(a.Accounting.Revision) < priorRevision {
			accountingJSON = nil
			accountingHash = nil
			accountingRevision = 0
			accountingFinal = 0
		} else if int64(a.Accounting.Revision) == priorRevision && priorRevision > 0 {
			if !priorHash.Valid || priorHash.String != hash {
				return fmt.Errorf("accounting revision conflict")
			}
			accountingJSON = nil
			accountingHash = nil
			accountingRevision = 0
			accountingFinal = 0
		} else {
			accountingJSON, accountingHash, accountingRevision = string(raw), hash, int64(a.Accounting.Revision)
			if a.Accounting.Final {
				accountingFinal = 1
			}
		}
	}
	if a.Result != nil {
		raw, marshalErr := json.Marshal(a.Result)
		if marshalErr != nil {
			return marshalErr
		}
		resultJSON = string(raw)
	}
	var operationRefJSON any
	if a.OperationRef != nil {
		raw, marshalErr := json.Marshal(a.OperationRef)
		if marshalErr != nil {
			return marshalErr
		}
		operationRefJSON = string(raw)
	}
	_, err = tx.Exec(`INSERT INTO execution_attempts(id,run_id,activation_id,retry_number,executor,state,started_at,finished_at,failure,result_json,execution_duration_ms,effect,idempotency_key,operation_ref_json,await_reconciliation_reason,accounting_json,accounting_revision,accounting_final,accounting_hash,operation_attempt_id,operation_action,worker_started_at,auth_revision,retry_not_before) VALUES(?,?,?,?,?,?,?,?,?,?,COALESCE((SELECT SUM(duration_ms) FROM worker_execution_timings WHERE attempt_id=?),?),?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET state=excluded.state,finished_at=excluded.finished_at,failure=excluded.failure,result_json=COALESCE(excluded.result_json,execution_attempts.result_json),execution_duration_ms=COALESCE((SELECT SUM(duration_ms) FROM worker_execution_timings WHERE attempt_id=excluded.id),excluded.execution_duration_ms,execution_attempts.execution_duration_ms),effect=COALESCE(NULLIF(execution_attempts.effect,''),excluded.effect),idempotency_key=COALESCE(NULLIF(execution_attempts.idempotency_key,''),excluded.idempotency_key),operation_ref_json=COALESCE(excluded.operation_ref_json,execution_attempts.operation_ref_json),await_reconciliation_reason=CASE WHEN excluded.state IN ('failed','succeeded','cancelled','resolved') THEN excluded.await_reconciliation_reason WHEN excluded.await_reconciliation_reason<>'' THEN excluded.await_reconciliation_reason ELSE execution_attempts.await_reconciliation_reason END,accounting_json=COALESCE(excluded.accounting_json,execution_attempts.accounting_json),accounting_revision=CASE WHEN excluded.accounting_revision>execution_attempts.accounting_revision THEN excluded.accounting_revision ELSE execution_attempts.accounting_revision END,accounting_final=MAX(execution_attempts.accounting_final,excluded.accounting_final),accounting_hash=COALESCE(excluded.accounting_hash,execution_attempts.accounting_hash),operation_attempt_id=COALESCE(NULLIF(execution_attempts.operation_attempt_id,''),excluded.operation_attempt_id),operation_action=COALESCE(NULLIF(execution_attempts.operation_action,''),excluded.operation_action),worker_started_at=COALESCE(execution_attempts.worker_started_at,excluded.worker_started_at),auth_revision=COALESCE(NULLIF(execution_attempts.auth_revision,''),excluded.auth_revision),retry_not_before=COALESCE(execution_attempts.retry_not_before,excluded.retry_not_before)`, a.ID, a.RunID, a.ActivationID, a.RetryNumber, a.Executor, a.State, rfc3339(a.StartedAt), rfc3339(a.FinishedAt), a.Failure, resultJSON, a.ID, a.ExecutionDurationMS, a.Effect, a.IdempotencyKey, operationRefJSON, a.AwaitReconciliationReason, accountingJSON, accountingRevision, accountingFinal, accountingHash, a.OperationAttemptID, a.OperationAction, optionalRFC3339(a.WorkerStartedAt), a.AuthRevision, optionalRFC3339(a.RetryNotBefore))
	if err != nil {
		return err
	}
	var recordedDuration sql.NullInt64
	if err := tx.QueryRow(`SELECT execution_duration_ms FROM execution_attempts WHERE id=?`, a.ID).Scan(&recordedDuration); err != nil {
		return err
	}
	if recordedDuration.Valid {
		a.ExecutionDurationMS = &recordedDuration.Int64
	}
	payload := map[string]any{"attemptId": a.ID, "retryNumber": a.RetryNumber, "executor": a.Executor, "state": a.State, "startedAt": a.StartedAt, "finishedAt": a.FinishedAt, "failure": a.Failure}
	if a.Result != nil {
		payload["result"] = a.Result
	}

	if a.ExecutionDurationMS != nil {
		payload["executionDurationMs"] = *a.ExecutionDurationMS
	}
	if a.WorkerStartedAt != nil {
		payload["workerStartedAt"] = *a.WorkerStartedAt
	}
	if a.Effect != "" {
		payload["effect"] = a.Effect
	}
	if a.IdempotencyKey != "" {
		payload["idempotencyKey"] = a.IdempotencyKey
	}
	if a.OperationRef != nil {
		payload["operationRef"] = a.OperationRef
	}
	if a.AwaitReconciliationReason != "" {
		payload["awaitReconciliationReason"] = a.AwaitReconciliationReason
	}
	if a.RetryNotBefore != nil {
		payload["retryNotBefore"] = a.RetryNotBefore
	}
	if err := appendEvent(tx, a.RunID, state.EventExecutionAttempt, a.ActivationID, payload); err != nil {
		return err
	}
	if prior.AwaitReconciliationReason == "" && prior.State != "awaiting_reconciliation" && (a.AwaitReconciliationReason != "" || a.State == "awaiting_reconciliation") {
		if err := appendEvent(tx, a.RunID, state.EventReconciliationRequired, a.ActivationID, map[string]any{"attemptId": a.ID}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	switch a.State {
	case "running":
		coordinatorlog.AttemptStarted(a.RunID, a.ActivationID, a.Executor, a.RetryNumber)
	case "succeeded", "failed", "cancelled":
		coordinatorlog.AttemptFinished(a.RunID, a.ActivationID, a.Executor, a.RetryNumber, a.State, a.Failure)
	}
	return nil
}

func (s *Store) RecordAccountingSnapshot(attemptID string, snapshot contract.Accounting) error {
	raw, err := contract.CanonicalAccounting(snapshot)
	if err != nil {
		return err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(raw))
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var revision int64
	var final int
	var priorHash sql.NullString
	var runID, activationID string
	err = tx.QueryRow(`SELECT accounting_revision,accounting_final,accounting_hash,run_id,activation_id FROM execution_attempts WHERE id=?`, attemptID).Scan(&revision, &final, &priorHash, &runID, &activationID)
	if err == sql.ErrNoRows {
		return fmt.Errorf("accounting attempt does not exist")
	}
	if err != nil {
		return err
	}
	if int64(snapshot.Revision) < revision {
		return fmt.Errorf("stale accounting revision")
	}
	if int64(snapshot.Revision) == revision {
		if priorHash.Valid && priorHash.String == hash {
			return tx.Commit()
		}
		return fmt.Errorf("accounting revision conflict")
	}
	if final != 0 {
		return fmt.Errorf("accounting snapshot is already final")
	}
	res, err := tx.Exec(`UPDATE execution_attempts SET accounting_json=?,accounting_revision=?,accounting_final=?,accounting_hash=? WHERE id=? AND accounting_revision=? AND accounting_final=0`, string(raw), snapshot.Revision, boolInt(snapshot.Final), hash, attemptID, revision)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("accounting snapshot compare-and-swap failed")
	}
	if err := appendEvent(tx, runID, state.EventAccountingUpdated, activationID, map[string]any{"attemptId": attemptID, "revision": snapshot.Revision, "hash": hash}); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ListExecutionAttempts(runID, activationID string) ([]state.ExecutionAttempt, error) {
	return s.ListExecutionAttemptPage(runID, activationID, 0, -1, true)
}

func (s *Store) ListExecutionAttemptPage(runID, activationID string, offset, limit int, details bool) ([]state.ExecutionAttempt, error) {
	return s.listExecutionAttemptPage(runID, activationID, offset, limit, details, "")
}

func (s *Store) listExecutionAttemptPage(runID, activationID string, offset, limit int, details bool, attemptID string) ([]state.ExecutionAttempt, error) {
	return s.listExecutionAttemptPageOrdered(runID, activationID, offset, limit, details, attemptID, false)
}

func (s *Store) listExecutionAttemptPageOrdered(runID, activationID string, offset, limit int, details bool, attemptID string, analyticsOrder bool) ([]state.ExecutionAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	query := `SELECT id,run_id,activation_id,retry_number,executor,state,started_at,finished_at,failure,result_json,execution_duration_ms,effect,idempotency_key,operation_ref_json,await_reconciliation_reason,accounting_json,operation_attempt_id,operation_action,worker_started_at,COALESCE((SELECT COALESCE(workspace_id,json_extract(NULLIF(plan_json,''),'$.workspaceId')) FROM runs WHERE runs.id=execution_attempts.run_id),''),auth_revision,retry_not_before FROM execution_attempts WHERE run_id=?`
	args := []any{runID}
	if activationID != "" {
		query += ` AND activation_id=?`
		args = append(args, activationID)
	}
	if attemptID != "" {
		query += ` AND id=?`
		args = append(args, attemptID)
	}
	if !details && limit < 0 {
		query = strings.Replace(query, "failure,result_json", "'',NULL", 1)
		query = strings.Replace(query, "operation_ref_json", "NULL", 1)
	} else if !details {
		query = strings.Replace(query, "result_json", "json_remove(result_json,'$.outputs','$.validationFailure.actual','$.validationFailure.expected')", 1)
	}
	if analyticsOrder {
		query += ` ORDER BY activation_id,retry_number,` + workerReplayArchiveOrder + ` LIMIT ? OFFSET ?`
	} else if limit >= 0 {
		query += ` ORDER BY (await_reconciliation_reason<>'') DESC,activation_id,retry_number,` + workerReplayArchiveOrder + ` LIMIT ? OFFSET ?`
	} else {
		query += ` ORDER BY activation_id,retry_number,` + workerReplayArchiveOrder + ` LIMIT ? OFFSET ?`
	}
	args = append(args, limit, offset)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []state.ExecutionAttempt
	for rows.Next() {
		var a state.ExecutionAttempt
		var started, finished string
		var workerStarted sql.NullString
		var resultJSON, accountingJSON sql.NullString
		var execDuration sql.NullInt64
		var operationRefJSON, effect, idempotencyKey, awaitReconciliation sql.NullString
		var retryNotBefore sql.NullString
		if err := rows.Scan(&a.ID, &a.RunID, &a.ActivationID, &a.RetryNumber, &a.Executor, &a.State, &started, &finished, &a.Failure, &resultJSON, &execDuration, &effect, &idempotencyKey, &operationRefJSON, &awaitReconciliation, &accountingJSON, &a.OperationAttemptID, &a.OperationAction, &workerStarted, &a.WorkspaceID, &a.AuthRevision, &retryNotBefore); err != nil {
			return nil, err
		}
		a.StartedAt, err = time.Parse(time.RFC3339Nano, started)
		if err != nil {
			return nil, err
		}
		a.FinishedAt, err = time.Parse(time.RFC3339Nano, finished)
		if err != nil {
			return nil, err
		}
		if workerStarted.Valid && workerStarted.String != "" {
			t, parseErr := time.Parse(time.RFC3339Nano, workerStarted.String)
			if parseErr != nil {
				return nil, parseErr
			}
			a.WorkerStartedAt = &t
		}
		if resultJSON.Valid {
			if err := decodePersistedValue(resultJSON.String, &a.Result); err != nil {
				return nil, err
			}
		}
		if accountingJSON.Valid {
			if err := json.Unmarshal([]byte(accountingJSON.String), &a.Accounting); err != nil {
				return nil, err
			}
		}
		if execDuration.Valid {
			value := execDuration.Int64
			a.ExecutionDurationMS = &value
		}

		if effect.Valid {
			a.Effect = effect.String
		}
		if idempotencyKey.Valid {
			a.IdempotencyKey = idempotencyKey.String
		}
		if operationRefJSON.Valid && operationRefJSON.String != "" {
			var ref contract.RemoteTaskReference
			if err := json.Unmarshal([]byte(operationRefJSON.String), &ref); err != nil {
				return nil, err
			}
			a.OperationRef = &ref
		}
		if awaitReconciliation.Valid {
			a.AwaitReconciliationReason = awaitReconciliation.String
		}
		if retryNotBefore.Valid && retryNotBefore.String != "" {
			t, parseErr := time.Parse(time.RFC3339Nano, retryNotBefore.String)
			if parseErr != nil {
				return nil, parseErr
			}
			a.RetryNotBefore = &t
		}
		if err != nil {
			return nil, err
		}
		result = append(result, a)
	}
	return result, rows.Err()
}

// insertRunRow reports a collision on the run ID alone. Other constraints
// still fail normally and abort the surrounding transaction.
func insertRunRow(tx *sql.Tx, query string, args ...any) error {
	result, err := tx.Exec(query+" ON CONFLICT(id) DO NOTHING", args...)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return identity.ErrConflict
	}
	return nil
}

func allocateRunRow(tx *sql.Tx, query string, args ...any) (string, error) {
	return identity.Allocate(func(id string) error {
		return insertRunRow(tx, query, append([]any{id}, args...)...)
	})
}

func (s *Store) CreateRun(run *state.Run) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run.CreatedAt.IsZero() {
		run.CreatedAt = time.Now()
	}
	run.UpdatedAt = run.CreatedAt
	run.State = "created"

	forkJSON, err := json.Marshal(run.Fork)
	if err != nil {
		return err
	}
	inputJSON, err := marshalJSON(run.Input)
	if err != nil {
		return err
	}

	authJSON := ""
	if run.Authority != nil {
		b, mErr := json.Marshal(run.Authority.Normalized())
		if mErr != nil {
			return mErr
		}
		authJSON = string(b)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	err = insertRunRow(tx,
		`INSERT INTO runs (id, workflow_name, state, input_json, error, created_at, updated_at, plan_json, plan_digest, fork_json, workspace_id, origin_label, caller_id, auth_revision, authority_json, environment_profile)
		 VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, NULLIF(?,''), ?, ?, ?, ?, ?)`,
		run.ID, run.WorkflowName, run.State, inputJSON, rfc3339(run.CreatedAt), rfc3339(run.UpdatedAt), []byte(run.PlanJSON), run.PlanDigest, forkJSON, run.WorkspaceID, run.OriginLabel, run.CallerID, run.AuthRevision, authJSON, run.EnvironmentProfile,
	)
	if err != nil {
		return fmt.Errorf("muxlio: inserting run: %w", err)
	}
	if run.Pinned {
		if _, err := tx.Exec(`INSERT INTO retention_pins(kind,id) VALUES('run',?)`, run.ID); err != nil {
			return err
		}
	}
	if run.Fork != nil || run.RetainedUntil != nil {
		var parent, until any
		if run.Fork != nil {
			parent = run.Fork.SourceRunID
		}
		if run.RetainedUntil != nil {
			until = rfc3339(*run.RetainedUntil)
		}
		if _, err := tx.Exec(`INSERT INTO run_retention(run_id,parent_id,retained_until) VALUES(?,?,?)`, run.ID, parent, until); err != nil {
			return err
		}
	}
	if err := appendEvent(tx, run.ID, state.EventRunCreated, run.ID, nil); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetRun(id string) (*state.Run, error) { return s.getRun(id, true) }

// CreateRunIdempotent creates a run bound to an opaque caller idempotency key.
// The key is scoped to (planDigest, inputDigest, workspaceID) so that:
//   - an identical retry (same key + same binding) returns the original run ID without creating a new run;
//   - a reuse with different bindings returns state.ErrIdempotencyKeyConflict.
//
// When idempotencyKey is empty the call falls back to plain CreateRun.
// The write lock is held across the dedup check and the run INSERT so concurrent
// duplicate submissions create exactly one run.
func (s *Store) CreateRunIdempotent(run *state.Run, idempotencyKey, inputDigest string) (string, bool, error) {
	if idempotencyKey == "" {
		return run.ID, false, s.CreateRun(run)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if run.CreatedAt.IsZero() {
		run.CreatedAt = time.Now()
	}
	run.UpdatedAt = run.CreatedAt
	run.State = "created"

	tx, err := s.db.Begin()
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()

	// Take the database write lock before reading, including across Store instances.
	if _, err := tx.Exec(`UPDATE coordinator_meta SET value=value WHERE key='epoch'`); err != nil {
		return "", false, err
	}

	// Check whether this key was already used in this workspace.
	var existingRunID, existingPlanDigest, existingInputDigest string
	queryErr := tx.QueryRow(
		`SELECT run_id, plan_digest, input_digest FROM run_idempotency_keys WHERE workspace_id=? AND key=?`,
		run.WorkspaceID, idempotencyKey,
	).Scan(&existingRunID, &existingPlanDigest, &existingInputDigest)
	if queryErr != nil && queryErr != sql.ErrNoRows {
		return "", false, queryErr
	}
	if queryErr == nil {
		// Key exists in this workspace – check binding fields.
		if existingPlanDigest == run.PlanDigest &&
			existingInputDigest == inputDigest {
			// Identical retry: return the original run.
			_ = tx.Rollback()
			return existingRunID, true, nil
		}
		// Different payload: conflict.
		_ = tx.Rollback()
		return "", false, state.ErrIdempotencyKeyConflict
	}

	// Key is new – create the run.
	forkJSON, err := json.Marshal(run.Fork)
	if err != nil {
		return "", false, err
	}
	inputJSON, err := marshalJSON(run.Input)
	if err != nil {
		return "", false, err
	}
	authJSON := ""
	if run.Authority != nil {
		b, mErr := json.Marshal(run.Authority.Normalized())
		if mErr != nil {
			return "", false, mErr
		}
		authJSON = string(b)
	}
	err = insertRunRow(tx,
		`INSERT INTO runs (id, workflow_name, state, input_json, error, created_at, updated_at, plan_json, plan_digest, fork_json, workspace_id, origin_label, caller_id, auth_revision, authority_json, environment_profile)
		 VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, NULLIF(?,''), ?, ?, ?, ?, ?)`,
		run.ID, run.WorkflowName, run.State, inputJSON, rfc3339(run.CreatedAt), rfc3339(run.UpdatedAt), []byte(run.PlanJSON), run.PlanDigest, forkJSON, run.WorkspaceID, run.OriginLabel, run.CallerID, run.AuthRevision, authJSON, run.EnvironmentProfile,
	)
	if err != nil {
		return "", false, fmt.Errorf("muxlio: inserting run: %w", err)
	}
	if run.Pinned {
		if _, err := tx.Exec(`INSERT INTO retention_pins(kind,id) VALUES('run',?)`, run.ID); err != nil {
			return "", false, err
		}
	}
	if run.Fork != nil || run.RetainedUntil != nil {
		var parent, until any
		if run.Fork != nil {
			parent = run.Fork.SourceRunID
		}
		if run.RetainedUntil != nil {
			until = rfc3339(*run.RetainedUntil)
		}
		if _, err := tx.Exec(`INSERT INTO run_retention(run_id,parent_id,retained_until) VALUES(?,?,?)`, run.ID, parent, until); err != nil {
			return "", false, err
		}
	}
	if err := appendEvent(tx, run.ID, state.EventRunCreated, run.ID, nil); err != nil {
		return "", false, err
	}
	_, err = tx.Exec(
		`INSERT INTO run_idempotency_keys(workspace_id, key, plan_digest, input_digest, run_id, created_at) VALUES (?,?,?,?,?,?)`,
		run.WorkspaceID, idempotencyKey, run.PlanDigest, inputDigest, run.ID, rfc3339(run.CreatedAt),
	)
	if err != nil {
		return "", false, fmt.Errorf("muxlio: inserting idempotency key: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", false, err
	}
	return run.ID, false, nil
}

func (s *Store) getRun(id string, details bool) (*state.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	contents := "input_json, output_json"
	if !details {
		contents = "NULL,NULL"
	}
	row := s.db.QueryRow(
		`SELECT id, workflow_name, state, `+contents+`, error, created_at, updated_at, plan_json, plan_digest,
   EXISTS(SELECT 1 FROM retention_pins WHERE kind='run' AND id=runs.id),
   (SELECT retained_until FROM run_retention WHERE run_id=runs.id), fork_json, COALESCE(workspace_id,json_extract(NULLIF(plan_json,''),'$.workspaceId'),''), origin_label, caller_id, auth_revision, authority_json, environment_profile
   FROM runs WHERE id = ?`, id)
	return scanRun(row)
}

func (s *Store) SetRunState(id, st string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	res, err := tx.Exec(`UPDATE runs SET state = ?, updated_at = ? WHERE id = ?`, st, rfc3339(time.Now()), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("muxlio: run %q not found", id)
	}
	if eventType := state.EventTypeForRunState(st); eventType != "" {
		if err := appendEvent(tx, id, eventType, id, nil); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) TransitionRunState(id string, expected []string, next string) (bool, error) {
	if len(expected) == 0 {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var current string
	if err := tx.QueryRow(`SELECT state FROM runs WHERE id=?`, id).Scan(&current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("muxlio: run %q not found", id)
		}
		return false, err
	}
	allowed := false
	for _, state := range expected {
		if current == state {
			allowed = true
			break
		}
	}
	if !allowed {
		return false, nil
	}
	if _, err := tx.Exec(`UPDATE runs SET state=?, updated_at=? WHERE id=?`, next, rfc3339(time.Now()), id); err != nil {
		return false, err
	}
	if eventType := state.EventTypeForRunState(next); eventType != "" {
		if err := appendEvent(tx, id, eventType, id, nil); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	coordinatorlog.RunStateChanged(id, current, next)
	return true, nil
}

// RetryRun atomically requeues incomplete activations and restarts a terminal run.
func (s *Store) RetryRun(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current string
	if err := tx.QueryRow(`SELECT state FROM runs WHERE id=?`, id).Scan(&current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("muxlio: run %q not found", id)
		}
		return err
	}
	if current != "failed" && current != "cancelled" {
		return fmt.Errorf("muxlio: run %q cannot be retried from state %q", id, current)
	}
	var held int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM execution_attempts WHERE run_id=? AND await_reconciliation_reason<>''`, id).Scan(&held); err != nil {
		return err
	}
	if held > 0 {
		return fmt.Errorf("run has attempts awaiting reconciliation; resolve their external outcomes before retrying")
	}
	if held, err := holdUncertainAttempts(tx, id, false); err != nil {
		return err
	} else if held {
		if err := tx.Commit(); err != nil {
			return err
		}
		return fmt.Errorf("run has attempts awaiting reconciliation; resolve their external outcomes before retrying")
	}
	rows, err := tx.Query(`SELECT id, node_id, scope_path_json,
		EXISTS (SELECT 1 FROM dispatches d JOIN execution_attempts e ON e.id=d.attempt_id
		        WHERE d.activation_id=activations.id AND (e.state='detached' OR (e.state IN ('queued','running')
		        AND (d.state='pending' OR EXISTS (SELECT 1 FROM worker_results w WHERE w.attempt_id=d.attempt_id)))))
		FROM activations WHERE run_id=? AND state!='succeeded'`, id)
	if err != nil {
		return err
	}
	type queuedActivation struct {
		id, node     string
		scope        []string
		keepDispatch bool
	}
	var queued []queuedActivation
	for rows.Next() {
		var a queuedActivation
		var scopeJSON string
		if err := rows.Scan(&a.id, &a.node, &scopeJSON, &a.keepDispatch); err != nil {
			rows.Close()
			return err
		}
		if err := json.Unmarshal([]byte(scopeJSON), &a.scope); err != nil {
			rows.Close()
			return err
		}
		queued = append(queued, a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	// Renew cancelled waits in the same transaction as requeuing activations.
	inputRows, err := tx.Query(`SELECT run_id, request_id, activation_id, name, schema_json, expires_at, permissions_json, state, response_json, responder_id, created_at, fulfilled_at, idempotency_key FROM input_requests WHERE run_id=?`, id)
	if err != nil {
		return err
	}
	var requests []state.InputRequest
	for inputRows.Next() {
		req, err := scanInputRequest(inputRows)
		if err != nil {
			inputRows.Close()
			return err
		}
		requests = append(requests, req)
	}
	if err := inputRows.Err(); err != nil {
		inputRows.Close()
		return err
	}
	inputRows.Close()
	incomplete := make(map[string]bool, len(queued))
	for _, act := range queued {
		incomplete[act.id] = true
	}
	renewed, superseded := state.RenewClosedInputs(requests, incomplete, time.Now())
	for _, requestID := range superseded {
		if _, err := tx.Exec(`UPDATE input_requests SET state='cancelled' WHERE run_id=? AND request_id=?`, id, requestID); err != nil {
			return err
		}
	}
	for _, req := range renewed {
		permissions, err := json.Marshal(req.Permissions)
		if err != nil {
			return err
		}
		var expiresAt any
		if req.ExpiresAt != nil {
			expiresAt = rfc3339(*req.ExpiresAt)
		}
		if _, err := tx.Exec(`INSERT INTO input_requests(run_id,request_id,activation_id,name,schema_json,expires_at,permissions_json,state,created_at) VALUES(?,?,?,?,?,?,?,?,?)`, req.RunID, req.RequestID, req.ActivationID, req.Name, nullableJSON(req.Schema), expiresAt, string(permissions), req.State, rfc3339(req.CreatedAt)); err != nil {
			return err
		}
		if err := appendEvent(tx, req.RunID, state.EventInputRequired, req.ActivationID, map[string]any{"requestId": req.RequestID}); err != nil {
			return err
		}
	}
	var reset []string
	for _, a := range queued {
		if a.keepDispatch {
			continue
		}
		reset = append(reset, a.id)
		if _, err := tx.Exec(`UPDATE activations SET attempt_base=MAX(attempt_base, COALESCE((SELECT MAX(retry_number) FROM execution_attempts WHERE activation_id=?),0)) WHERE id=?`, a.id, a.id); err != nil {
			return err
		}
	}
	if err := retireRetryWork(tx, id, reset); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE activations SET state='queued', error='' WHERE run_id=? AND state!='succeeded'`, id); err != nil {
		return err
	}
	for _, a := range queued {
		if err := appendEvent(tx, id, state.EventActivationQueued, a.id, map[string]any{"nodeId": a.node, "scopePath": a.scope}); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE runs SET state='running', error='', updated_at=? WHERE id=?`, rfc3339(time.Now()), id); err != nil {
		return err
	}
	if err := appendEvent(tx, id, state.EventRunRunning, id, nil); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	coordinatorlog.RunRetry(id)
	coordinatorlog.RunStateChanged(id, current, "running")
	return nil
}

func retireRetryWork(tx *sql.Tx, runID string, activationIDs []string) error {
	for _, actID := range activationIDs {
		if _, err := tx.Exec(`DELETE FROM dispatches WHERE run_id=? AND activation_id=?`, runID, actID); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE assignments SET state='cancelled', generation=generation+1 WHERE run_id=? AND activation_id=? AND state='active'`, runID, actID); err != nil {
			return err
		}
		// Scheduling is insert-only, so a wait cancelled with its run must be
		// removed for the retried activation to schedule a fresh deadline.
		if _, err := tx.Exec(`DELETE FROM timers WHERE run_id=? AND activation_id=? AND state='cancelled'`, runID, actID); err != nil {
			return err
		}
	}
	return nil
}

// holdUncertainAttempts marks unfinished attempts whose assignment outcome is
// uncertain and whose effect is not replay-safe as awaiting reconciliation.
// Retrying them under a new attempt identity could repeat an external effect.
func holdUncertainAttempts(tx *sql.Tx, runID string, fencing bool) (bool, error) {
	rows, err := tx.Query(`SELECT e.id,e.activation_id,e.effect,e.idempotency_key,d.request_json
		FROM execution_attempts e JOIN assignments a ON a.attempt_id=e.id AND a.activation_id=e.activation_id
		LEFT JOIN dispatches d ON d.attempt_id=e.id
		WHERE e.run_id=? AND (a.state='uncertain' OR (? AND a.state IN ('active','cancelled')))
		AND e.await_reconciliation_reason=''
		AND e.state NOT IN ('succeeded','failed','cancelled','resolved','detached')
		AND NOT EXISTS (SELECT 1 FROM worker_results w WHERE w.attempt_id=e.id)`, runID, fencing)
	if err != nil {
		return false, err
	}
	type heldAttempt struct{ id, activationID string }
	var held []heldAttempt
	for rows.Next() {
		var a heldAttempt
		var effect, key string
		var raw sql.NullString
		if err := rows.Scan(&a.id, &a.activationID, &effect, &key, &raw); err != nil {
			rows.Close()
			return false, err
		}
		var req workers.ExecuteRequest
		valid := !raw.Valid || decodePersistedValue(raw.String, &req) == nil
		if !valid || req.Session != nil || len(workers.ExclusiveDispatchKeys(req)) > 0 || !state.ReplaySafeEffect(effect, key) {
			held = append(held, a)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	for _, a := range held {
		if _, err := tx.Exec(`UPDATE execution_attempts SET await_reconciliation_reason=? WHERE id=?`, state.UncertainRetryReason, a.id); err != nil {
			return false, err
		}
		if err := appendEvent(tx, runID, state.EventReconciliationRequired, a.activationID, map[string]any{"attemptId": a.id}); err != nil {
			return false, err
		}
	}
	return len(held) > 0, nil
}

func (s *Store) SetRunOutput(id string, output any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := marshalJSON(output)
	if err != nil {
		return err
	}
	res, err := s.db.Exec(`UPDATE runs SET output_json = ?, updated_at = ? WHERE id = ? AND state<>'cancelled'`, raw, rfc3339(time.Now()), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var current string
		err := s.db.QueryRow(`SELECT state FROM runs WHERE id=?`, id).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("muxlio: run %q not found", id)
		}
		if err != nil {
			return err
		}
		if current == "cancelled" {
			return nil
		}
		return fmt.Errorf("muxlio: run %q not found", id)
	}
	return nil
}

func (s *Store) UpdateRunPlan(id string, planJSON json.RawMessage, digest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var pinned []byte
	var pinnedDigest string
	if err := s.db.QueryRow(`SELECT plan_json, plan_digest FROM runs WHERE id=?`, id).Scan(&pinned, &pinnedDigest); err != nil {
		return err
	}
	if pinnedDigest != digest || !bytes.Equal(pinned, planJSON) {
		return fmt.Errorf("muxlio: run %q has an immutable plan; create a new run", id)
	}
	return nil
}

func (s *Store) SetRunError(id string, runErr error) error {
	return s.setRunError(id, runErr, false)
}

// SetRunErrorWithWork fails the run and fences its outstanding work atomically.
func (s *Store) SetRunErrorWithWork(id string, runErr error) error {
	return s.setRunError(id, runErr, true)
}

func (s *Store) setRunError(id string, runErr error, fence bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current string
	if err := tx.QueryRow(`SELECT state FROM runs WHERE id=?`, id).Scan(&current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("muxlio: run %q not found", id)
		}
		return err
	}
	if current == "cancelled" || current == "succeeded" {
		return nil
	}
	res, err := tx.Exec(
		`UPDATE runs SET error = ?, state = 'failed', updated_at = ? WHERE id = ?`,
		runErr.Error(), rfc3339(time.Now()), id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("muxlio: run %q not found", id)
	}
	if err := appendEvent(tx, id, state.EventRunFailed, id, map[string]any{"error": runErr.Error()}); err != nil {
		return err
	}
	if fence {
		if err := cancelRunWorkTx(tx, id, time.Now()); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	coordinatorlog.RunStateChanged(id, current, "failed")
	coordinatorlog.RunFailed(id, runErr.Error())
	return nil
}

func (s *Store) ListRuns() ([]*state.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT id, workflow_name, state, input_json, output_json, error, created_at, updated_at, plan_json, plan_digest,
   EXISTS(SELECT 1 FROM retention_pins WHERE kind='run' AND id=runs.id),
   (SELECT retained_until FROM run_retention WHERE run_id=runs.id), fork_json, COALESCE(workspace_id,json_extract(NULLIF(plan_json,''),'$.workspaceId'),''), origin_label, caller_id, auth_revision, authority_json, environment_profile
   FROM runs ORDER BY ` + runTimestamp("created_at"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []*state.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

func (s *Store) CreateActivation(a *state.Activation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	scopeJSON, err := marshalJSON(a.ScopePath)
	if err != nil {
		return err
	}
	if a.ScopePath == nil {
		scopeJSON = []byte("[]")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var cancelled int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM runs WHERE id=? AND state='cancelled'`, a.RunID).Scan(&cancelled); err != nil {
		return err
	}
	if cancelled != 0 {
		return context.Canceled
	}

	_, err = tx.Exec(
		`INSERT INTO activations (id, run_id, scope_path_json, node_id, occurrence, state, attempt_base, inputs_json, error)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, '')`,
		a.ID, a.RunID, string(scopeJSON), a.NodeID, a.Occurrence, a.State, a.AttemptBase, []byte(a.Inputs),
	)
	if err != nil {
		return fmt.Errorf("muxlio: inserting activation: %w", err)
	}
	if err := appendEvent(tx, a.RunID, state.EventActivationQueued, a.ID, map[string]any{
		"nodeId":    a.NodeID,
		"scopePath": a.ScopePath,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetActivation(id string) (*state.Activation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRow(
		`SELECT id, run_id, scope_path_json, node_id, occurrence, state, outputs_json, error, attempt_base, inputs_json
		 FROM activations WHERE id = ?`, id)
	return scanActivation(row)
}

func (s *Store) ListActivations(runID string) ([]state.Activation, error) {
	return s.ListActivationPage(runID, 0, -1, true)
}

func (s *Store) ListActivationPage(runID string, offset, limit int, details bool) ([]state.Activation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	columns := "outputs_json, error, attempt_base, inputs_json"
	if !details {
		columns = "NULL, error, attempt_base, NULL"
	}
	rows, err := s.db.Query(`SELECT id, run_id, scope_path_json, node_id, occurrence, state, `+columns+` FROM activations WHERE run_id=? ORDER BY rowid LIMIT ? OFFSET ?`, runID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]state.Activation, 0)
	for rows.Next() {
		a, err := scanActivation(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, *a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	reasons, err := s.db.Query(`SELECT d.activation_id, COALESCE(NULLIF(q.reason,''),'Waiting for worker') FROM dispatches d LEFT JOIN admission_queue q ON q.activation_id=d.activation_id WHERE d.run_id=? AND d.state='pending'`, runID)
	if err != nil {
		return nil, err
	}
	defer reasons.Close()
	byID := make(map[string]string)
	for reasons.Next() {
		var id, reason string
		if err := reasons.Scan(&id, &reason); err != nil {
			return nil, err
		}
		byID[id] = reason
	}
	if err := reasons.Err(); err != nil {
		return nil, err
	}
	for i := range result {
		result[i].QueueReason = byID[result[i].ID]
	}
	return result, nil
}

func (s *Store) SetActivationState(id, st string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var runID string
	if err := tx.QueryRow(`SELECT run_id FROM activations WHERE id = ?`, id).Scan(&runID); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("muxlio: activation %q not found", id)
		}
		return err
	}
	var current string
	if err := tx.QueryRow(`SELECT state FROM activations WHERE id=?`, id).Scan(&current); err != nil {
		return err
	}
	if current == "cancelled" {
		return nil
	}
	if _, err := tx.Exec(`UPDATE activations SET state = ? WHERE id = ?`, st, id); err != nil {
		return err
	}
	if eventType := state.EventTypeForActivationState(st); eventType != "" {
		if err := appendEvent(tx, runID, eventType, id, nil); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	switch st {
	case "running":
		coordinatorlog.ActivationStarted(runID, id)
	case "succeeded", "failed", "cancelled":
		coordinatorlog.ActivationFinished(runID, id, st)
	}
	return nil
}

func (s *Store) SetActivationOutputs(id string, outputs map[string]any) error {
	return s.setActivationOutputs(id, outputs, "succeeded")
}

func (s *Store) CheckpointActivation(id string, outputs map[string]any) error {
	return s.setActivationOutputs(id, outputs, "waiting")
}

func (s *Store) PersistActivationOutputs(id string, outputs map[string]any) error {
	return s.setActivationOutputs(id, outputs, "")
}

func (s *Store) setActivationOutputs(id string, outputs map[string]any, next string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := marshalJSON(outputs)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var cancelled int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM runs WHERE id=(SELECT run_id FROM activations WHERE id=?) AND state='cancelled'`, id).Scan(&cancelled); err != nil {
		return err
	}
	if cancelled != 0 {
		return context.Canceled
	}

	var runID string
	if err := tx.QueryRow(`SELECT run_id FROM activations WHERE id = ?`, id).Scan(&runID); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("muxlio: activation %q not found", id)
		}
		return err
	}
	var current string
	if err := tx.QueryRow(`SELECT state FROM activations WHERE id=?`, id).Scan(&current); err != nil {
		return err
	}
	if current == "cancelled" || current == "succeeded" || current == "failed" {
		return nil
	}
	if next == "" {
		if _, err := tx.Exec(`UPDATE activations SET outputs_json = ? WHERE id = ?`, raw, id); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, err := tx.Exec(`UPDATE activations SET outputs_json = ?, state = ? WHERE id = ?`, raw, next, id); err != nil {
		return err
	}
	if err := appendEvent(tx, runID, state.EventTypeForActivationState(next), id, map[string]any{
		"ports": stateKeys(outputs),
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if next == "succeeded" {
		coordinatorlog.ActivationFinished(runID, id, next)
	}
	return nil
}

func (s *Store) SetActivationError(id string, actErr error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var runID string
	if err := tx.QueryRow(`SELECT run_id FROM activations WHERE id = ?`, id).Scan(&runID); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("muxlio: activation %q not found", id)
		}
		return err
	}
	var current string
	if err := tx.QueryRow(`SELECT state FROM activations WHERE id=?`, id).Scan(&current); err != nil {
		return err
	}
	if current == "cancelled" || current == "succeeded" || current == "failed" {
		return nil
	}
	if _, err := tx.Exec(`UPDATE activations SET error = ?, state = 'failed' WHERE id = ?`, actErr.Error(), id); err != nil {
		return err
	}
	if err := appendEvent(tx, runID, state.EventActivationFailed, id, map[string]any{"error": actErr.Error()}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	coordinatorlog.ActivationFinished(runID, id, "failed")
	return nil
}

func (s *Store) GetEvents(runID string, after int, limit int) ([]state.Event, error) {
	return s.GetSubjectEvents(runID, "", after, limit)
}

func (s *Store) GetSubjectEvents(runID, subjectID string, after, limit int) ([]state.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := `SELECT run_id, seq, timestamp, type, subject_id, payload_json FROM events WHERE run_id = ? AND seq > ?`
	args := []any{runID, after}
	if subjectID != "" {
		q += ` AND subject_id = ?`
		args = append(args, subjectID)
	}
	q += ` ORDER BY seq`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []state.Event
	for rows.Next() {
		var e state.Event
		var ts string
		var payload sql.NullString
		if err := rows.Scan(&e.RunID, &e.Seq, &ts, &e.Type, &e.SubjectID, &payload); err != nil {
			return nil, err
		}
		e.Timestamp, _ = time.Parse(time.RFC3339Nano, ts)
		if payload.Valid && payload.String != "" {
			payloadMap := map[string]any{}
			dec := json.NewDecoder(strings.NewReader(payload.String))
			dec.UseNumber()
			if err := dec.Decode(&payloadMap); err != nil {
				return nil, err
			}
			e.Payload = payloadMap
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

func (s *Store) AppendEvent(runID, eventType, subjectID string, payload map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return errors.New("store closed")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := appendEvent(tx, runID, eventType, subjectID, payload); err != nil {
		return err
	}
	return tx.Commit()
}

func appendEvent(tx *sql.Tx, runID, eventType, subjectID string, payload map[string]any) error {
	var seq int
	if err := tx.QueryRow(`SELECT MAX(COALESCE((SELECT MAX(seq) FROM events WHERE run_id = ?),0), COALESCE((SELECT seq FROM event_watermarks WHERE run_id = ?),0))`, runID, runID).Scan(&seq); err != nil {
		return err
	}
	seq++
	raw, err := marshalJSON(payload)
	if err != nil {
		return err
	}
	var payloadArg any
	if payload != nil {
		payloadArg = string(raw)
	}
	_, err = tx.Exec(
		`INSERT INTO events (run_id, seq, timestamp, type, subject_id, payload_json) VALUES (?, ?, ?, ?, ?, ?)`,
		runID, seq, rfc3339(time.Now()), eventType, subjectID, payloadArg,
	)
	return err
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRun(row rowScanner) (*state.Run, error) {
	var r state.Run
	var pinned, fork []byte
	var input, output sql.NullString
	var created, updated, authRaw string
	var until sql.NullString
	if err := row.Scan(&r.ID, &r.WorkflowName, &r.State, &input, &output, &r.Error, &created, &updated, &pinned, &r.PlanDigest, &r.Pinned, &until, &fork, &r.WorkspaceID, &r.OriginLabel, &r.CallerID, &r.AuthRevision, &authRaw, &r.EnvironmentProfile); err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("muxlio: run not found")
		}
		return nil, err
	}
	if authRaw != "" {
		var auth state.ExecutionAuthority
		if err := json.Unmarshal([]byte(authRaw), &auth); err != nil {
			return nil, err
		}
		r.Authority = &auth
	}
	if until.Valid {
		t, err := time.Parse(time.RFC3339Nano, until.String)
		if err != nil {
			return nil, err
		}
		r.RetainedUntil = &t
	}
	if len(fork) > 0 {
		if err := json.Unmarshal(fork, &r.Fork); err != nil {
			return nil, err
		}
	}
	r.PlanJSON = pinned
	var workspace struct {
		WorkspaceID string `json:"workspaceId"`
	}
	if err := json.Unmarshal(pinned, &workspace); len(pinned) > 0 && err != nil {
		return nil, err
	}
	r.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	r.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
	if input.Valid && input.String != "" {
		if err := decodePersistedValue(input.String, &r.Input); err != nil {
			return nil, err
		}
	}
	if output.Valid && output.String != "" {
		if err := decodePersistedValue(output.String, &r.Output); err != nil {
			return nil, err
		}
	}
	return &r, nil
}

func scanActivation(row rowScanner) (*state.Activation, error) {
	var a state.Activation
	var scope, outputs sql.NullString
	var inputs []byte
	if err := row.Scan(&a.ID, &a.RunID, &scope, &a.NodeID, &a.Occurrence, &a.State, &outputs, &a.Error, &a.AttemptBase, &inputs); err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("muxlio: activation not found")
		}
		return nil, err
	}
	a.Inputs = inputs
	if scope.Valid && scope.String != "" {
		if err := json.Unmarshal([]byte(scope.String), &a.ScopePath); err != nil {
			return nil, err
		}
	}
	if outputs.Valid && outputs.String != "" {
		if err := decodePersistedValue(outputs.String, &a.Outputs); err != nil {
			return nil, err
		}
	}
	return &a, nil
}

// decodePersistedValue preserves the full JSON number range in arbitrary run,
// activation and execution-attempt values. Validate the entire document before decoding so trailing
// JSON or malformed data cannot be silently accepted by Decoder.Decode.
func decodePersistedValue(raw string, dest any) error {
	if !json.Valid([]byte(raw)) {
		return fmt.Errorf("muxlio: invalid persisted value JSON")
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(dest)
}

func marshalJSON(v any) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	return json.Marshal(v)
}

func rfc3339(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func optionalRFC3339(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return rfc3339(*t)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func stateKeys(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

func (s *Store) WorkerResult(id string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw []byte
	err := s.db.QueryRow(`SELECT result_json FROM worker_results WHERE attempt_id=?`, id).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return raw, err
}

func (s *Store) LookupWorkerAssignment(workerID, assignmentID string) (*state.Assignment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var a state.Assignment
	var lease string
	err := s.db.QueryRow(`SELECT run_id, activation_id, worker_id, generation, lease_until, state, assignment_id, attempt_id, coordinator_epoch FROM assignments WHERE assignment_id=? AND worker_id=?`, assignmentID, workerID).Scan(&a.RunID, &a.ActivationID, &a.WorkerID, &a.Generation, &lease, &a.State, &a.AssignmentID, &a.AttemptID, &a.CoordinatorEpoch)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.LeaseUntil, _ = time.Parse(time.RFC3339Nano, lease)
	return &a, nil
}

func (s *Store) RecordWorkerDiagnostic(attemptID string, payload []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return recordWorkerDiagnostic(s.db, attemptID, payload)
}

func recordWorkerDiagnostic(db interface {
	Exec(string, ...any) (sql.Result, error)
}, attemptID string, payload []byte) error {
	_, err := db.Exec(`INSERT INTO worker_diagnostics(attempt_id,payload_json,recorded_at) SELECT ?,?,?
		WHERE NOT EXISTS (SELECT 1 FROM worker_diagnostics WHERE attempt_id=? AND payload_json=?)`, attemptID, payload, rfc3339(time.Now()), attemptID, payload)
	return err
}

func (s *Store) WorkerDiagnostic(attemptID string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw []byte
	err := s.db.QueryRow(`SELECT payload_json FROM worker_diagnostics WHERE attempt_id=? ORDER BY id LIMIT 1`, attemptID).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return raw, err
}

// AckWorkerCompletionWithoutResult finalizes a revoked or stale assignment without
// recording an activation result.
func (s *Store) AckWorkerCompletionWithoutResult(a state.Assignment, terminalState string, workerGeneration int64) (bool, error) {
	return s.recordFencedWorkerCompletion(a, terminalState, workerGeneration, nil, true)
}

// RecordFencedWorkerCompletion keeps diagnostic evidence and any release of
// executor-owned resources in the same commit.
func (s *Store) RecordFencedWorkerCompletion(a state.Assignment, terminalState string, payload []byte, executorReturned bool) error {
	_, err := s.recordFencedWorkerCompletion(a, terminalState, a.Generation, payload, executorReturned)
	return err
}

func (s *Store) recordFencedWorkerCompletion(a state.Assignment, terminalState string, workerGeneration int64, payload []byte, executorReturned bool) (bool, error) {
	if terminalState != "succeeded" && terminalState != "failed" && terminalState != "cancelled" {
		return false, fmt.Errorf("invalid worker completion state %q", terminalState)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var retired bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM dispatch_history WHERE run_id=? AND activation_id=? AND attempt_id=? AND assignment_id=?)`,
		a.RunID, a.ActivationID, a.AttemptID, a.AssignmentID).Scan(&retired); err != nil {
		return false, err
	}
	if retired {
		if payload != nil {
			if err := recordWorkerDiagnostic(tx, a.AttemptID, payload); err != nil {
				return false, err
			}
		}
		return false, tx.Commit()
	}
	if payload != nil {
		if err := recordWorkerDiagnostic(tx, a.AttemptID, payload); err != nil {
			return false, err
		}
		var completion workers.ExecuteResult
		if err := decodePersistedValue(string(payload), &completion); err != nil {
			return false, err
		}
		if ref := completion.RemoteTask; ref != nil && ref.Pending {
			raw, err := json.Marshal(ref)
			if err != nil {
				return false, err
			}
			// A detached operation can outlive the returning executor. Keep its
			// reference and hold a fresh invocation until the outcome is known.
			if _, err := tx.Exec(`UPDATE execution_attempts SET
				operation_ref_json=COALESCE(operation_ref_json,?),
				await_reconciliation_reason=COALESCE(NULLIF(await_reconciliation_reason,''),?)
				WHERE id=? AND run_id=? AND activation_id=? AND operation_attempt_id=''
				AND state NOT IN ('detached','succeeded','failed','resolved')
				AND NOT EXISTS (SELECT 1 FROM worker_results WHERE attempt_id=execution_attempts.id)`,
				string(raw), state.UncertainRetryReason, a.AttemptID, a.RunID, a.ActivationID); err != nil {
				return false, err
			}
		}
	}
	if !executorReturned {
		return false, tx.Commit()
	}
	res, err := tx.Exec(`UPDATE assignments SET state=? WHERE activation_id=? AND run_id=? AND worker_id=? AND assignment_id=? AND attempt_id=? AND generation=? AND state='cancelled'`, terminalState, a.ActivationID, a.RunID, a.WorkerID, a.AssignmentID, a.AttemptID, workerGeneration+1)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		res, err = tx.Exec(`UPDATE assignments SET state=? WHERE activation_id=? AND run_id=? AND worker_id=? AND assignment_id=? AND attempt_id=? AND generation=? AND state='cancelled'`, terminalState, a.ActivationID, a.RunID, a.WorkerID, a.AssignmentID, a.AttemptID, workerGeneration)
		if err != nil {
			return false, err
		}
		n, err = res.RowsAffected()
		if err != nil {
			return false, err
		}
	}
	if n != 1 {
		return false, tx.Commit()
	}
	// Cancellation and worker return can both commit before the interpreter
	// records the attempt's final state. Close a stopped, side-effect-free
	// attempt in the acknowledgement transaction without accepting its result.
	finishedAt := rfc3339(time.Now())
	const failure = "Run cancelled and worker termination confirmed"
	var retryNumber int
	var executor, startedAt string
	err = tx.QueryRow(`UPDATE execution_attempts SET state='cancelled', finished_at=?, failure=?
		WHERE id=? AND run_id=? AND activation_id=? AND state IN ('queued','running')
		  AND effect IN ('none','pure') AND await_reconciliation_reason=''
		  AND operation_ref_json IS NULL AND operation_attempt_id=''
		  AND NOT EXISTS (SELECT 1 FROM worker_results WHERE attempt_id=execution_attempts.id)
		  AND EXISTS (SELECT 1 FROM runs WHERE id=execution_attempts.run_id AND state='cancelled')
		RETURNING retry_number,executor,started_at`, finishedAt, failure, a.AttemptID, a.RunID, a.ActivationID).
		Scan(&retryNumber, &executor, &startedAt)
	if err != nil && err != sql.ErrNoRows {
		return false, err
	}
	if err == nil {
		if err := appendEvent(tx, a.RunID, state.EventExecutionAttempt, a.ActivationID, map[string]any{
			"attemptId": a.AttemptID, "retryNumber": retryNumber, "executor": executor, "state": "cancelled",
			"startedAt": startedAt, "finishedAt": finishedAt, "failure": failure,
		}); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(`DELETE FROM exclusive_resources WHERE attempt_id=?`, a.AttemptID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) EnqueueOutbox(id, kind string, payload any) error {
	var payloadJSON string
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("muxlio: marshaling outbox payload: %w", err)
		}
		payloadJSON = string(raw)
	} else {
		payloadJSON = "{}"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO outbox(id, kind, payload_json, created_at) VALUES(?, ?, ?, ?)`,
		id, kind, payloadJSON, rfc3339(time.Now()))
	return err
}

// ListUnpublishedOutbox returns unpublished messages ordered by creation time.
func (s *Store) ListUnpublishedOutbox(limit int) ([]state.OutboxRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// Stored timestamps are UTC RFC3339Nano with variable-width fractions. Strip
	// the trailing Z for ordering so a fractional prefix sorts before its longer
	// successor (e.g. .619Z before .619022Z). Break equal timestamps by insertion.
	query := `SELECT id, kind, payload_json, created_at, published_at FROM outbox WHERE published_at IS NULL ORDER BY rtrim(created_at, 'Z') ASC, rowid ASC`
	var rows *sql.Rows
	var err error
	if limit > 0 {
		query += ` LIMIT ?`
		rows, err = s.db.Query(query, limit)
	} else {
		rows, err = s.db.Query(query)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var records []state.OutboxRecord
	for rows.Next() {
		var r state.OutboxRecord
		var rawPayload, createdAtStr string
		var publishedAtStr sql.NullString
		if err := rows.Scan(&r.ID, &r.Kind, &rawPayload, &createdAtStr, &publishedAtStr); err != nil {
			return nil, err
		}
		if createdAt, err := time.Parse(time.RFC3339Nano, createdAtStr); err == nil {
			r.CreatedAt = createdAt
		}
		if publishedAtStr.Valid {
			if pub, err := time.Parse(time.RFC3339Nano, publishedAtStr.String); err == nil {
				r.PublishedAt = &pub
			}
		}
		if rawPayload != "" {
			var p any
			if err := json.Unmarshal([]byte(rawPayload), &p); err == nil {
				r.Payload = p
			}
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// MarkOutboxPublished records when an outbox message was published.
func (s *Store) MarkOutboxPublished(id string, publishedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE outbox SET published_at=? WHERE id=?`, rfc3339(publishedAt), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("muxlio: outbox record %q not found", id)
	}
	return nil
}

func (s *Store) SaveWorkflowVersion(digest string, planJSON []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := saveWorkflowVersion(tx, digest, planJSON); err != nil {
		return err
	}
	return tx.Commit()
}

func saveWorkflowVersion(tx *sql.Tx, digest string, planJSON []byte) (retired bool, err error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.Exec(`INSERT INTO workflow_versions (digest, plan_json, created_at) VALUES (?, ?, ?)
		ON CONFLICT(digest) DO NOTHING`, digest, planJSON, now); err != nil {
		return false, err
	}
	var existing []byte
	if err := tx.QueryRow(`SELECT plan_json, retired FROM workflow_versions WHERE digest=?`, digest).Scan(&existing, &retired); err != nil {
		return false, err
	}
	if !bytes.Equal(existing, planJSON) {
		return false, fmt.Errorf("muxlio: workflow version %q is immutable", digest)
	}
	return retired, nil
}

func (s *Store) GetWorkflowVersion(digest string) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var raw []byte
	var retired bool
	err := s.db.QueryRow(`SELECT plan_json, retired FROM workflow_versions WHERE digest = ?`, digest).Scan(&raw, &retired)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("workflow version %q: %w", digest, errors.New("not found"))
		}
		return nil, err
	}
	if retired {
		return nil, state.ErrWorkflowVersionRetired
	}
	return raw, nil
}

func (s *Store) RetireWorkflowVersion(digest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var pins int
	if err := tx.QueryRow(`SELECT
		(SELECT COUNT(*) FROM schedules WHERE json_extract(CAST(definition_json AS TEXT), '$.workflowDigest') = ? AND COALESCE(json_extract(CAST(definition_json AS TEXT), '$.archived'), 0) = 0) +
		(SELECT COUNT(*) FROM triggers WHERE json_extract(CAST(definition_json AS TEXT), '$.workflowDigest') = ? AND COALESCE(json_extract(CAST(definition_json AS TEXT), '$.archived'), 0) = 0)`, digest, digest).Scan(&pins); err != nil {
		return err
	}
	if pins > 0 {
		return fmt.Errorf("%w: %d active schedule(s)/trigger(s) pin digest %q", state.ErrWorkflowVersionPinned, pins, digest)
	}
	result, err := tx.Exec(`UPDATE workflow_versions SET retired=1 WHERE digest=?
		AND NOT EXISTS (SELECT 1 FROM named_workflows WHERE current_digest=?)`, digest, digest)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM named_workflows WHERE current_digest=?)`, digest).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return state.ErrWorkflowVersionCurrent
		}
		return fmt.Errorf("workflow version %q not found", digest)
	}
	return tx.Commit()
}

func (s *Store) ListWorkflowVersions() ([]state.WorkflowVersionSummary, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT p.digest, p.plan_json, p.created_at, p.retired, COALESCE(b.workflows, '[]')
		FROM workflow_versions p LEFT JOIN (
			SELECT h.digest, json_group_array(json_object(
				'workflowId', h.workflow_id,
				'current', json(CASE WHEN w.current_digest=h.digest THEN 'true' ELSE 'false' END)
			)) AS workflows
			FROM named_workflow_versions h JOIN named_workflows w ON w.id=h.workflow_id
			GROUP BY h.digest
		) b ON b.digest=p.digest
		ORDER BY ` + runTimestamp("p.created_at") + ` DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []state.WorkflowVersionSummary
	for rows.Next() {
		var version state.WorkflowVersionSummary
		var bindings string
		var raw []byte
		if err := rows.Scan(&version.Digest, &raw, &version.CreatedAt, &version.Retired, &bindings); err != nil {
			return nil, err
		}
		var p struct {
			Name      string `json:"name"`
			IRVersion string `json:"irVersion"`
		}
		_ = json.Unmarshal(raw, &p)
		version.Name = p.Name
		version.IRVersion = p.IRVersion
		if err := json.Unmarshal([]byte(bindings), &version.Workflows); err != nil {
			return nil, err
		}
		list = append(list, version)
	}
	return list, rows.Err()
}

// RecordWorkerExecutionDuration retains a measurement even if the interpreter has
// stopped waiting (cancellation or recovery). A receipt is unique per worker
// assignment generation, so completion replay cannot add it twice.
func (s *Store) RecordWorkerExecutionDuration(a state.Assignment, duration int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Existing assignments from before the timing migration may have no receipt.
	if _, err = tx.Exec(`INSERT INTO worker_execution_timings(attempt_id,assignment_id,generation,run_id,activation_id,worker_id)
 SELECT attempt_id,assignment_id,?,run_id,activation_id,worker_id FROM assignments WHERE run_id=? AND activation_id=? AND worker_id=? AND assignment_id=? AND attempt_id=? AND (generation=? OR (generation=? AND state IN ('uncertain','cancelled'))) ON CONFLICT DO NOTHING`, a.Generation, a.RunID, a.ActivationID, a.WorkerID, a.AssignmentID, a.AttemptID, a.Generation, a.Generation+1); err != nil {
		return err
	}
	res, err := tx.Exec(`UPDATE worker_execution_timings SET duration_ms=? WHERE attempt_id=? AND assignment_id=? AND generation=? AND run_id=? AND activation_id=? AND worker_id=? AND duration_ms IS NULL`, duration, a.AttemptID, a.AssignmentID, a.Generation, a.RunID, a.ActivationID, a.WorkerID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	// An unknown identity or a replay must not mutate an attempt, including
	// clearing a measurement recorded by a local worker or a previous version.
	if n == 0 {
		return nil
	}
	var retryNumber int
	var executor, attemptState, started, finished, failure string
	var total int64
	err = tx.QueryRow(`UPDATE execution_attempts SET execution_duration_ms=(SELECT SUM(duration_ms) FROM worker_execution_timings WHERE attempt_id=?) WHERE id=? AND run_id=? AND activation_id=? RETURNING retry_number,executor,state,started_at,finished_at,failure,execution_duration_ms`, a.AttemptID, a.AttemptID, a.RunID, a.ActivationID).Scan(&retryNumber, &executor, &attemptState, &started, &finished, &failure, &total)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil {
		payload := map[string]any{"attemptId": a.AttemptID, "retryNumber": retryNumber, "executor": executor, "state": attemptState, "startedAt": started, "finishedAt": finished, "failure": failure, "executionDurationMs": total}
		if err := appendEvent(tx, a.RunID, state.EventExecutionAttempt, a.ActivationID, payload); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Keep assignment identity after a retry replaces the current assignment, so a
// late worker can still report the time it actually spent on the old attempt.
func registerWorkerTiming(tx *sql.Tx, a state.Assignment, generation int64) error {
	if a.AttemptID == "" || a.AssignmentID == "" {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO worker_execution_timings(attempt_id,assignment_id,generation,run_id,activation_id,worker_id) VALUES(?,?,?,?,?,?) ON CONFLICT DO NOTHING`, a.AttemptID, a.AssignmentID, generation, a.RunID, a.ActivationID, a.WorkerID)
	return err
}

// CheckWriteAccess tests the coordinator's write path without committing data.
func (s *Store) CheckWriteAccess(ctx context.Context) error {
	s.mu.RLock()
	db := s.db
	s.mu.RUnlock()
	if db == nil {
		return errors.New("coordinator database is closed")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `UPDATE coordinator_meta SET value=value WHERE key='epoch'`)
	return err
}
