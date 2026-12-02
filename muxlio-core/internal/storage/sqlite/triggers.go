package sqlite

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/trigger"
)

var (
	_ trigger.Store      = (*Store)(nil)
	_ trigger.AdminStore = (*Store)(nil)
)

func triggerSummaryBytes(t trigger.Trigger) ([]byte, error) {
	// Secret and PreviousSecret carry json:"-" on trigger.Trigger so marshaling
	// t directly never includes secret material while preserving all F13-F16 fields.
	if t.Revision <= 0 {
		t.Revision = 1
	}
	return json.Marshal(t)
}

func decodeTriggerRow(raw []byte, secret, prevSecret string, prevUntil sql.NullString) (trigger.Trigger, error) {
	var t trigger.Trigger
	if err := json.Unmarshal(raw, &t); err != nil {
		return trigger.Trigger{}, err
	}
	if t.Revision <= 0 {
		t.Revision = 1
	}
	t.Secret = secret
	t.PreviousSecret = prevSecret
	if prevUntil.Valid && prevUntil.String != "" {
		if ts, err := time.Parse(time.RFC3339Nano, prevUntil.String); err == nil {
			t.PreviousSecretUntil = &ts
		}
	}
	return t, nil
}

// CreateTrigger persists a normalized trigger. The secret is stored in a
// dedicated column so it never appears in definition_json or API responses.
func (s *Store) CreateTrigger(t trigger.Trigger) error {
	return s.CreateTriggerWithEffectivePlan(t, nil)
}

// CreateTriggerWithEffectivePlan persists a normalized trigger along with its
// optional workspace-bound effective plan bytes (F14).
func (s *Store) CreateTriggerWithEffectivePlan(t trigger.Trigger, effectivePlanJSON []byte) error {
	if err := t.Normalize(); err != nil {
		return err
	}
	t.Revision = 1
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := triggerSummaryBytes(t)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(
		`INSERT INTO triggers(id, definition_json, secret, created_at, effective_plan_json) VALUES (?,?,?,?,?)`,
		t.ID, raw, t.Secret, rfc3339(time.Now().UTC()), effectivePlanJSON,
	)
	if err != nil {
		return fmt.Errorf("muxlio: trigger %q already exists or cannot be stored: %w", t.ID, err)
	}
	return nil
}

func (s *Store) GetTriggerEffectivePlan(id string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var eff []byte
	err := s.db.QueryRow(`SELECT effective_plan_json FROM triggers WHERE id=?`, id).Scan(&eff)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("muxlio: trigger %q not found", id)
	}
	return eff, err
}

func (s *Store) GetTrigger(id string) (trigger.Trigger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return getTriggerQuery(s.db, id)
}

func getTriggerQuery(q interface {
	QueryRow(string, ...any) *sql.Row
}, id string) (trigger.Trigger, error) {
	var raw []byte
	var secret, prevSecret, created string
	var prevUntil sql.NullString
	err := q.QueryRow(`SELECT definition_json, secret, COALESCE(previous_secret,''), previous_secret_until, created_at FROM triggers WHERE id=?`, id).Scan(&raw, &secret, &prevSecret, &prevUntil, &created)
	if err == sql.ErrNoRows {
		return trigger.Trigger{}, fmt.Errorf("muxlio: trigger %q not found", id)
	}
	if err != nil {
		return trigger.Trigger{}, err
	}
	return decodeTriggerRow(raw, secret, prevSecret, prevUntil)
}

func (s *Store) ListTriggers() ([]trigger.Trigger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT definition_json, secret, COALESCE(previous_secret,''), previous_secret_until FROM triggers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []trigger.Trigger
	for rows.Next() {
		var raw []byte
		var secret, prevSecret string
		var prevUntil sql.NullString
		if err := rows.Scan(&raw, &secret, &prevSecret, &prevUntil); err != nil {
			return nil, err
		}
		t, err := decodeTriggerRow(raw, secret, prevSecret, prevUntil)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) UpdateTrigger(updated trigger.Trigger, expectedRevision int64, effectivePlanJSON []byte) (trigger.Trigger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return trigger.Trigger{}, err
	}
	defer tx.Rollback()
	cur, err := getTriggerQuery(tx, updated.ID)
	if err != nil {
		return trigger.Trigger{}, err
	}
	if cur.Archived {
		return trigger.Trigger{}, state.ErrAutomationArchived
	}
	if expectedRevision > 0 && cur.Revision != expectedRevision {
		return trigger.Trigger{}, fmt.Errorf("%w: trigger %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, updated.ID, cur.Revision, expectedRevision)
	}
	if updated.Secret == "" {
		updated.Secret = cur.Secret
	}
	updated.PreviousSecret = cur.PreviousSecret
	updated.PreviousSecretUntil = cur.PreviousSecretUntil
	if err := updated.Normalize(); err != nil {
		return trigger.Trigger{}, err
	}
	updated.Revision = cur.Revision + 1
	raw, err := triggerSummaryBytes(updated)
	if err != nil {
		return trigger.Trigger{}, err
	}
	if _, err := tx.Exec(`UPDATE triggers SET definition_json=?, secret=?, effective_plan_json=? WHERE id=?`, raw, updated.Secret, effectivePlanJSON, updated.ID); err != nil {
		return trigger.Trigger{}, err
	}
	if err := tx.Commit(); err != nil {
		return trigger.Trigger{}, err
	}
	return updated, nil
}

func (s *Store) SetTriggerEnabledCAS(id string, enabled bool, expectedRevision int64) (trigger.Trigger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return trigger.Trigger{}, err
	}
	defer tx.Rollback()
	cur, err := getTriggerQuery(tx, id)
	if err != nil {
		return trigger.Trigger{}, err
	}
	if cur.Archived {
		return trigger.Trigger{}, state.ErrAutomationArchived
	}
	if expectedRevision > 0 && cur.Revision != expectedRevision {
		return trigger.Trigger{}, fmt.Errorf("%w: trigger %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, id, cur.Revision, expectedRevision)
	}
	cur.Enabled = enabled
	cur.Revision++
	raw, err := triggerSummaryBytes(cur)
	if err != nil {
		return trigger.Trigger{}, err
	}
	if _, err := tx.Exec(`UPDATE triggers SET definition_json=? WHERE id=?`, raw, id); err != nil {
		return trigger.Trigger{}, err
	}
	if err := tx.Commit(); err != nil {
		return trigger.Trigger{}, err
	}
	return cur, nil
}

func (s *Store) RotateTriggerSecret(id, newSecret string, graceSeconds int, expectedRevision int64) (trigger.Trigger, error) {
	if len([]byte(newSecret)) < trigger.MinSecretBytes {
		return trigger.Trigger{}, fmt.Errorf("muxlio: secret must be at least %d bytes", trigger.MinSecretBytes)
	}
	if graceSeconds < 0 || graceSeconds > 3600 {
		return trigger.Trigger{}, errors.New("muxlio: graceSeconds must be between 0 and 3600")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return trigger.Trigger{}, err
	}
	defer tx.Rollback()
	cur, err := getTriggerQuery(tx, id)
	if err != nil {
		return trigger.Trigger{}, err
	}
	if cur.Archived {
		return trigger.Trigger{}, state.ErrAutomationArchived
	}
	if expectedRevision > 0 && cur.Revision != expectedRevision {
		return trigger.Trigger{}, fmt.Errorf("%w: trigger %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, id, cur.Revision, expectedRevision)
	}
	now := time.Now().UTC()
	var prevSec string
	var prevUntil any
	var prevUntilPtr *time.Time
	if graceSeconds > 0 && cur.Secret != "" && cur.Secret != newSecret {
		prevSec = cur.Secret
		u := now.Add(time.Duration(graceSeconds) * time.Second)
		prevUntil = rfc3339(u)
		prevUntilPtr = &u
	}
	cur.Secret = newSecret
	cur.PreviousSecret = prevSec
	cur.PreviousSecretUntil = prevUntilPtr
	cur.Revision++
	raw, err := triggerSummaryBytes(cur)
	if err != nil {
		return trigger.Trigger{}, err
	}
	if _, err := tx.Exec(`UPDATE triggers SET definition_json=?, secret=?, previous_secret=?, previous_secret_until=? WHERE id=?`, raw, newSecret, prevSec, prevUntil, id); err != nil {
		return trigger.Trigger{}, err
	}
	if err := tx.Commit(); err != nil {
		return trigger.Trigger{}, err
	}
	return cur, nil
}

func (s *Store) ArchiveTrigger(id string, expectedRevision int64) (trigger.Trigger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return trigger.Trigger{}, err
	}
	defer tx.Rollback()
	cur, err := getTriggerQuery(tx, id)
	if err != nil {
		return trigger.Trigger{}, err
	}
	if expectedRevision > 0 && cur.Revision != expectedRevision {
		return trigger.Trigger{}, fmt.Errorf("%w: trigger %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, id, cur.Revision, expectedRevision)
	}
	if cur.Archived {
		return cur, nil
	}
	now := time.Now().UTC()
	cur.Archived = true
	cur.ArchivedAt = &now
	cur.Enabled = false
	cur.PreviousSecret = ""
	cur.PreviousSecretUntil = nil
	cur.Revision++
	raw, err := triggerSummaryBytes(cur)
	if err != nil {
		return trigger.Trigger{}, err
	}
	if _, err := tx.Exec(`UPDATE triggers SET definition_json=?, previous_secret='', previous_secret_until=NULL WHERE id=?`, raw, id); err != nil {
		return trigger.Trigger{}, err
	}
	if err := tx.Commit(); err != nil {
		return trigger.Trigger{}, err
	}
	return cur, nil
}

func newWebhookRunID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("webhook_%d", time.Now().UnixNano())
	}
	return "webhook_" + hex.EncodeToString(b[:])
}

// DeliverWebhook preserves the legacy trigger.Store start-mode entry point by
// delegating to RouteWebhook.
func (s *Store) DeliverWebhook(req trigger.WebhookDeliveryRequest) (trigger.WebhookDeliveryResult, error) {
	res, err := s.RouteWebhook(trigger.RoutedWebhookRequest{
		TriggerID:            req.TriggerID,
		TriggerRevision:      1,
		DedupMode:            trigger.DedupModeLegacy,
		IdempotencyKey:       req.IdempotencyKey,
		BodyDigest:           req.BodyDigest,
		DeduplicationSeconds: req.DeduplicationSeconds,
		RouteMode:            trigger.RouteModeStart,
		WorkflowDigest:       req.WorkflowDigest,
		EffectivePlanDigest:  req.WorkflowDigest,
		WorkflowName:         req.WorkflowName,
		PlanJSON:             req.PlanJSON,
		StartInput:           req.Input,
		Authority:            req.Authority,
	})
	if err != nil {
		return trigger.WebhookDeliveryResult{}, err
	}
	return trigger.WebhookDeliveryResult{
		RunID:          res.RunID,
		WorkflowDigest: res.WorkflowDigest,
		Duplicate:      res.Duplicate,
	}, nil
}

// RouteWebhook atomically deduplicates, checks F14 backpressure, resolves or
// reserves F16 run correlations, and commits F15 start/signal/append mutations
// in a single SQLite write transaction.
func (s *Store) RouteWebhook(req trigger.RoutedWebhookRequest) (trigger.RoutedWebhookResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()

	recordOutcomeOnly := func(st, reason string) {
		rev := req.TriggerRevision
		if rev <= 0 {
			rev = 1
		}
		_, _ = s.db.Exec(
			`INSERT INTO trigger_deliveries(trigger_id, revision, event_id, idempotency_key, run_id, workflow_digest, route_mode, correlation_namespace, correlation_key, correlation_generation, signal_name, collection_name, item_id, state, reason, timestamp, body_digest)
			 VALUES (?,?,?,?,NULLIF(?,''),?,?,?,?,?,?,?,?,?,?,?,?)`,
			req.TriggerID, rev, req.EventID, req.IdempotencyKey, "", req.WorkflowDigest, req.RouteMode,
			req.CorrelationNamespace, req.CorrelationKey, int64(0), req.SignalName, req.CollectionName, "",
			st, reason, rfc3339(now), req.BodyDigest,
		)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return trigger.RoutedWebhookResult{}, err
	}
	defer tx.Rollback()

	rev := req.TriggerRevision
	if rev > 0 {
		current, err := getTriggerQuery(tx, req.TriggerID)
		if err != nil {
			return trigger.RoutedWebhookResult{}, err
		}
		if current.Revision != rev || current.Archived || (!current.Enabled && !req.Manual) {
			return trigger.RoutedWebhookResult{}, state.ErrAutomationRevisionConflict
		}
	}
	if rev <= 0 {
		rev = 1
	}
	mode := req.RouteMode
	if mode == "" {
		mode = trigger.RouteModeStart
	}
	dedupSecs := req.DeduplicationSeconds
	if dedupSecs <= 0 {
		dedupSecs = trigger.DefaultDedupSeconds
	}
	nowStamp := leaseTimestamp(now)
	dedupUntil := leaseTimestamp(now.Add(time.Duration(dedupSecs) * time.Second))

	recordDupTx := func(orig trigger.RoutedWebhookResult, originalID int64, eventID string) (trigger.RoutedWebhookResult, error) {
		orig.Duplicate = true
		orig.State = trigger.DeliveryDuplicate
		_, err := tx.Exec(
			`INSERT INTO trigger_deliveries(trigger_id, revision, event_id, idempotency_key, run_id, workflow_digest, route_mode, correlation_namespace, correlation_key, correlation_generation, signal_name, collection_name, item_id, state, reason, timestamp, body_digest, original_delivery_id)
			 VALUES (?,?,?,?,NULLIF(?,''),?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			req.TriggerID, rev, eventID, req.IdempotencyKey, orig.RunID, orig.WorkflowDigest, orig.RouteMode,
			orig.CorrelationNamespace, orig.CorrelationKey, orig.CorrelationGeneration, orig.SignalName, orig.CollectionName, orig.ItemID,
			trigger.DeliveryDuplicate, "", rfc3339(now), req.BodyDigest, originalID,
		)
		if err != nil {
			return trigger.RoutedWebhookResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return trigger.RoutedWebhookResult{}, err
		}
		return orig, nil
	}

	// Look up the original accepted delivery under its pinned deadline before routing.
	queryReplay := func(fromWhere string, args ...any) (trigger.RoutedWebhookResult, int64, string, string, error) {
		var orig trigger.RoutedWebhookResult
		var id int64
		var bodyDigest, originalEventID string
		err := tx.QueryRow(`SELECT COALESCE(origin.run_id,''), origin.workflow_digest, origin.route_mode,
			origin.correlation_namespace, origin.correlation_key, origin.correlation_generation, origin.signal_name,
			origin.collection_name, origin.item_id, origin.revision, origin.id, origin.body_digest, origin.event_id `+fromWhere,
			args...).Scan(&orig.RunID, &orig.WorkflowDigest, &orig.RouteMode, &orig.CorrelationNamespace,
			&orig.CorrelationKey, &orig.CorrelationGeneration, &orig.SignalName, &orig.CollectionName,
			&orig.ItemID, &orig.Revision, &id, &bodyDigest, &originalEventID)
		return orig, id, bodyDigest, originalEventID, err
	}
	replayExactBody := func() (trigger.RoutedWebhookResult, bool, error) {
		if req.BodyDigest == "" {
			return trigger.RoutedWebhookResult{}, false, nil
		}
		orig, id, _, originalEventID, err := queryReplay(
			`FROM trigger_deliveries origin WHERE origin.trigger_id=? AND origin.body_digest=?
			  AND origin.dedup_until>? AND origin.state IN ('delivered','ignored') ORDER BY origin.id DESC LIMIT 1`,
			req.TriggerID, req.BodyDigest, nowStamp)
		if err == sql.ErrNoRows {
			return trigger.RoutedWebhookResult{}, false, nil
		}
		if err != nil {
			return trigger.RoutedWebhookResult{}, false, err
		}
		// Record the original signed identity. A changed pointer must not
		// claim an alias belonging to another accepted delivery.
		replay, err := recordDupTx(orig, id, originalEventID)
		return replay, true, err
	}
	if req.DedupMode == trigger.DedupModeEventID {
		if replay, found, err := replayExactBody(); found || err != nil {
			return replay, err
		}
	}

	var identityQuery, identity, conflict string
	if req.DedupMode == trigger.DedupModeEventID && req.EventID != "" {
		identityQuery = `FROM trigger_deliveries d
			JOIN trigger_deliveries origin ON origin.id=COALESCE(d.original_delivery_id,d.id) AND origin.trigger_id=d.trigger_id
			WHERE d.trigger_id=? AND d.event_id=? AND origin.dedup_until>?
			  AND origin.state IN ('delivered','ignored') ORDER BY d.id DESC LIMIT 1`
		identity, conflict = req.EventID, "signed eventId reused with a different webhook body"
	} else if req.DedupMode != trigger.DedupModeEventID && req.IdempotencyKey != "" {
		identityQuery = `FROM trigger_deliveries d
			JOIN trigger_deliveries origin ON origin.id=COALESCE(d.original_delivery_id,d.id) AND origin.trigger_id=d.trigger_id
			WHERE d.trigger_id=? AND d.idempotency_key=? AND origin.dedup_until>?
			  AND origin.state IN ('delivered','ignored') ORDER BY d.id DESC LIMIT 1`
		identity, conflict = req.IdempotencyKey, "idempotency key was reused with a different webhook body"
	}
	if identityQuery != "" {
		orig, id, bodyDigest, _, err := queryReplay(identityQuery, req.TriggerID, identity, nowStamp)
		if err == nil {
			if req.BodyDigest != "" && bodyDigest != "" && req.BodyDigest != bodyDigest {
				_ = tx.Rollback()
				recordOutcomeOnly(trigger.DeliveryConflict, conflict)
				return trigger.RoutedWebhookResult{}, trigger.ErrIdempotencyConflict
			}
			return recordDupTx(orig, id, req.EventID)
		}
		if err != sql.ErrNoRows {
			return trigger.RoutedWebhookResult{}, err
		}
	}
	if req.DedupMode != trigger.DedupModeEventID {
		if replay, found, err := replayExactBody(); found || err != nil {
			return replay, err
		}
	}
	if req.ProbeReplay {
		return trigger.RoutedWebhookResult{}, nil
	}

	callerID := "trigger:" + req.TriggerID
	authRev := state.ComputeAuthRevision(callerID, req.Authority == nil, req.Authority)
	grantID := ""
	if req.Authority != nil {
		grantID = req.Authority.GrantID
	}
	var revokedCount int
	if err := tx.QueryRow(`SELECT count(*) FROM principal_revocations
		WHERE principal_id=? OR (? != '' AND principal_id IN (?,?))`, callerID, grantID, grantID, "grant:"+grantID).Scan(&revokedCount); err != nil {
		return trigger.RoutedWebhookResult{}, err
	}
	if revokedCount != 0 {
		return trigger.RoutedWebhookResult{}, state.ErrPrincipalRevoked
	}
	lookupCorrelation := func(runID *string, generation *int64, runState *string) error {
		var originTrigger, workflowDigest, effectiveDigest, revision, workspace, profile string
		err := tx.QueryRow(`SELECT rc.run_id, rc.generation, r.state, rc.trigger_id, rc.workflow_digest,
			rc.effective_plan_digest, rc.auth_revision, COALESCE(r.workspace_id,''), COALESCE(r.environment_profile,'') FROM run_correlations rc JOIN runs r ON r.id=rc.run_id
			WHERE rc.namespace=? AND rc.external_key=?`, req.CorrelationNamespace, req.CorrelationKey).
			Scan(runID, generation, runState, &originTrigger, &workflowDigest, &effectiveDigest, &revision, &workspace, &profile)
		if err != nil {
			return err
		}
		if req.Authority != nil && (!req.Authority.PermitsWorkspace(workspace) ||
			!req.Authority.PermitsEnvironmentProfile(profile) ||
			(originTrigger != req.TriggerID && !req.Authority.PermitsWorkflowDigest(workflowDigest))) {
			return state.ErrAuthorityDenied
		}
		if !state.IsTerminalState(*runState) && ((req.WorkflowDigest != "" && req.WorkflowDigest != workflowDigest) ||
			(req.EffectivePlanDigest != "" && req.EffectivePlanDigest != effectiveDigest) ||
			(originTrigger == req.TriggerID && revision != authRev)) {
			return state.ErrAuthorityDenied
		}
		return nil
	}
	nextRetainedGeneration := func() (int64, error) {
		var generation int64
		err := tx.QueryRow(`SELECT COALESCE(MAX(generation),0)+1 FROM run_correlation_history
			WHERE namespace=? AND external_key=?`, req.CorrelationNamespace, req.CorrelationKey).Scan(&generation)
		return generation, err
	}

	authJSON := ""
	if req.Authority != nil {
		if b, mErr := json.Marshal(req.Authority.Normalized()); mErr == nil {
			authJSON = string(b)
		}
	}
	effDigest := req.EffectivePlanDigest
	if effDigest == "" {
		effDigest = req.WorkflowDigest
	}

	// 2. Sync & prune correlations if correlated.
	if req.CorrelationNamespace != "" {
		minHorizon := now.Add(-time.Duration(dedupSecs) * time.Second)
		if err := syncAndPruneCorrelationsTx(tx, req.CorrelationNamespace, minHorizon, now); err != nil {
			return trigger.RoutedWebhookResult{}, err
		}
	}

	commitIgnored := func(reason string) (trigger.RoutedWebhookResult, error) {
		res := trigger.RoutedWebhookResult{
			State:                trigger.DeliveryIgnored,
			RouteMode:            mode,
			WorkflowDigest:       req.WorkflowDigest,
			EffectivePlanDigest:  effDigest,
			Revision:             rev,
			CorrelationNamespace: req.CorrelationNamespace,
			CorrelationKey:       req.CorrelationKey,
		}
		_, err := tx.Exec(
			`INSERT INTO trigger_deliveries(trigger_id, revision, event_id, idempotency_key, run_id, workflow_digest, route_mode, correlation_namespace, correlation_key, correlation_generation, signal_name, collection_name, item_id, state, reason, timestamp, body_digest, dedup_until)
			 VALUES (?,?,?,?,NULL,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			req.TriggerID, rev, req.EventID, req.IdempotencyKey, req.WorkflowDigest, mode,
			req.CorrelationNamespace, req.CorrelationKey, int64(0), req.SignalName, req.CollectionName, "",
			trigger.DeliveryIgnored, reason, rfc3339(now), req.BodyDigest, dedupUntil,
		)
		if err != nil {
			return trigger.RoutedWebhookResult{}, err
		}
		return res, tx.Commit()
	}

	createRunTx := func(corrGen int64) (string, error) {
		if req.StartError != nil {
			return "", req.StartError
		}
		if req.CorrelationNamespace != "" && req.MaxActiveKeys > 0 {
			var activeKeys int
			if err := tx.QueryRow(
				`SELECT COUNT(*) FROM run_correlations rc JOIN runs r ON r.id=rc.run_id
				 WHERE rc.namespace=? AND r.state NOT IN ('succeeded','failed','cancelled')`,
				req.CorrelationNamespace,
			).Scan(&activeKeys); err != nil {
				return "", err
			}
			if activeKeys >= req.MaxActiveKeys {
				return "", fmt.Errorf("%w: namespace %q active keys (%d) reached maxActiveKeys (%d)", state.ErrCorrelationCapacity, req.CorrelationNamespace, activeKeys, req.MaxActiveKeys)
			}
		}
		if err := checkAutomationBackpressureTx(tx, callerID, req.TriggerID, req.Backpressure, now); err != nil {
			return "", err
		}
		runID := newWebhookRunID()
		startInput := req.StartInput
		if len(startInput) == 0 {
			startInput = json.RawMessage(`{}`)
		}
		var wsArg any
		if req.WorkspaceID != "" {
			wsArg = req.WorkspaceID
		}
		_, err := tx.Exec(
			`INSERT INTO runs(id, workflow_name, state, input_json, error, created_at, updated_at, plan_json, plan_digest, workspace_id, environment_profile, origin_label, caller_id, auth_revision, authority_json)
			 VALUES (?,?,'created',?,'',?,?,?,?,?,?,?,?,?,?)`,
			runID, req.WorkflowName, string(startInput), rfc3339(now), rfc3339(now),
			req.PlanJSON, effDigest, wsArg, req.EnvironmentProfile, req.OriginLabel, callerID, authRev, authJSON,
		)
		if err != nil {
			return "", err
		}
		evPayload := map[string]any{
			"triggerId":           req.TriggerID,
			"triggerRevision":     rev,
			"workflowDigest":      req.WorkflowDigest,
			"effectivePlanDigest": effDigest,
		}
		if req.WorkflowID != "" {
			evPayload["workflowId"] = req.WorkflowID
		}
		if req.IdempotencyKey != "" {
			evPayload["idempotencyKey"] = req.IdempotencyKey
		}
		if req.EventID != "" {
			evPayload["eventId"] = req.EventID
		}
		if req.CorrelationKey != "" {
			evPayload["correlationNamespace"] = req.CorrelationNamespace
			evPayload["correlationKey"] = req.CorrelationKey
			evPayload["correlationGeneration"] = corrGen
		}
		if err := appendEvent(tx, runID, state.EventRunCreated, runID, evPayload); err != nil {
			return "", err
		}
		if req.CorrelationNamespace != "" && req.CorrelationKey != "" {
			retSecs := req.RetentionSeconds
			if retSecs < dedupSecs {
				retSecs = dedupSecs
			}
			exp := rfc3339(now.Add(time.Duration(retSecs) * time.Second))
			_, err = tx.Exec(
				`INSERT INTO run_correlations(namespace, external_key, generation, run_id, trigger_id, trigger_revision, workflow_digest, effective_plan_digest, auth_revision, state, created_at, updated_at, expires_at)
				 VALUES (?,?,?,?,?,?,?,?,?,'active',?,?,?)
				 ON CONFLICT(namespace, external_key) DO UPDATE SET
					generation=excluded.generation,
					run_id=excluded.run_id,
					trigger_id=excluded.trigger_id,
					trigger_revision=excluded.trigger_revision,
					workflow_digest=excluded.workflow_digest,
					effective_plan_digest=excluded.effective_plan_digest,
					auth_revision=excluded.auth_revision,
					state='active',
					updated_at=excluded.updated_at,
					expires_at=excluded.expires_at`,
				req.CorrelationNamespace, req.CorrelationKey, corrGen, runID, req.TriggerID, rev, req.WorkflowDigest, effDigest, authRev, rfc3339(now), rfc3339(now), exp,
			)
			if err != nil {
				return "", err
			}
			_, err = tx.Exec(
				`INSERT INTO run_correlation_history(namespace, external_key, generation, run_id, trigger_id, trigger_revision, workflow_digest, effective_plan_digest, auth_revision, state, created_at, updated_at, expires_at)
				 VALUES (?,?,?,?,?,?,?,?,?,'active',?,?,?)`,
				req.CorrelationNamespace, req.CorrelationKey, corrGen, runID, req.TriggerID, rev, req.WorkflowDigest, effDigest, authRev, rfc3339(now), rfc3339(now), exp,
			)
			if err != nil {
				return "", err
			}
		}
		return runID, nil
	}

	deliverSignalTx := func(targetRunID string) error {
		payload := req.RoutedPayload
		if req.ResolveSignal != nil {
			var err error
			payload, err = req.ResolveSignal()
			if err != nil {
				return err
			}
		}
		var seq int
		_ = tx.QueryRow(`SELECT COALESCE(MAX(seq),0)+1 FROM signals WHERE run_id=? AND name=?`, targetRunID, req.SignalName).Scan(&seq)
		sigIkey := req.EventID
		if sigIkey == "" {
			sigIkey = req.IdempotencyKey
		}
		payloadStr := string(payload)
		if payloadStr == "" {
			payloadStr = "{}"
		}
		if _, err := tx.Exec(`INSERT INTO signals(run_id, name, seq, payload_json, timestamp, idempotency_key) VALUES (?,?,?,?,?,?)`,
			targetRunID, req.SignalName, seq, payloadStr, rfc3339(now), sigIkey); err != nil {
			return err
		}
		return appendEvent(tx, targetRunID, "signal.received", req.SignalName, map[string]any{
			"name":      req.SignalName,
			"seq":       seq,
			"triggerId": req.TriggerID,
		})
	}

	loadRunHeaderForSpecTx := func(targetRunID string) (*state.Run, error) {
		var r state.Run
		var planRaw []byte
		var inputStr, createdStr, updatedStr string
		err := tx.QueryRow(`SELECT id, workflow_name, state, COALESCE(input_json,'{}'), plan_json, created_at, updated_at FROM runs WHERE id=?`, targetRunID).
			Scan(&r.ID, &r.WorkflowName, &r.State, &inputStr, &planRaw, &createdStr, &updatedStr)
		if err != nil {
			return nil, err
		}
		r.PlanJSON = planRaw
		_ = json.Unmarshal([]byte(inputStr), &r.Input)
		r.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
		r.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedStr)
		return &r, nil
	}

	deliverAppendTx := func(targetRunID string) (bool, string, error) {
		if req.ResolveCollection == nil {
			return false, "", errors.New("collection item resolver unavailable")
		}
		runHdr, err := loadRunHeaderForSpecTx(targetRunID)
		if err != nil {
			return false, "", err
		}
		spec, action, err := req.ResolveCollection(runHdr)
		if err != nil {
			return false, "", err
		}
		var rawCol []byte
		err = tx.QueryRow(`SELECT collection_json FROM run_collections WHERE run_id=? AND name=?`, targetRunID, spec.Seed.Name).Scan(&rawCol)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, "", err
		}
		collection := spec.Seed
		if rawCol != nil {
			collection = state.RunCollection{}
			if err := json.Unmarshal(rawCol, &collection); err != nil {
				return false, "", err
			}
		}
		changed, accepted, actionErr := action.Apply(&collection, spec, runHdr.State, now)
		if actionErr != nil {
			return false, "", actionErr
		}
		if changed || rawCol == nil {
			encoded, err := json.Marshal(collection)
			if err != nil {
				return false, "", err
			}
			if _, err := tx.Exec(`INSERT INTO run_collections(run_id, name, collection_json) VALUES (?,?,?)
				ON CONFLICT(run_id, name) DO UPDATE SET collection_json=excluded.collection_json`,
				targetRunID, collection.Name, encoded); err != nil {
				return false, "", err
			}
		}
		return accepted, action.Append.ID, nil
	}

	var result trigger.RoutedWebhookResult
	result.State = trigger.DeliveryDelivered
	result.RouteMode = mode
	result.WorkflowDigest = req.WorkflowDigest
	result.EffectivePlanDigest = effDigest
	result.Revision = rev
	result.CorrelationNamespace = req.CorrelationNamespace
	result.CorrelationKey = req.CorrelationKey

	isTerminalState := func(st string) bool {
		return st == "succeeded" || st == "failed" || st == "cancelled"
	}

	switch mode {
	case trigger.RouteModeStart:
		var corrGen int64
		if req.CorrelationNamespace != "" && req.CorrelationKey != "" {
			var existingRunID, existingRunState string
			var existingGen int64
			err := lookupCorrelation(&existingRunID, &existingGen, &existingRunState)
			if err == nil {
				if !isTerminalState(existingRunState) {
					result.RunID = existingRunID
					result.CorrelationGeneration = existingGen
					goto recordSuccess
				}
				corrGen = existingGen + 1
			} else if err == sql.ErrNoRows {
				corrGen, err = nextRetainedGeneration()
				if err != nil {
					return trigger.RoutedWebhookResult{}, err
				}
			} else {
				return trigger.RoutedWebhookResult{}, err
			}
		}
		runID, cErr := createRunTx(corrGen)
		if cErr != nil {
			_ = tx.Rollback()
			if errors.Is(cErr, state.ErrAutomationBackpressure) || errors.Is(cErr, state.ErrCorrelationCapacity) {
				recordOutcomeOnly(trigger.DeliveryCapacityDenied, cErr.Error())
			}
			return trigger.RoutedWebhookResult{}, cErr
		}
		result.CreatedRun = true
		result.RunID = runID
		result.CorrelationGeneration = corrGen

	case trigger.RouteModeSignal, trigger.RouteModeAppend:
		// Check ingress rate backpressure even on routed events if configured.
		if req.Backpressure != nil && req.Backpressure.MaxDeliveriesPerMinute > 0 {
			if bpErr := checkAutomationBackpressureTx(tx, callerID, req.TriggerID, &state.AutomationBackpressure{
				MaxDeliveriesPerMinute: req.Backpressure.MaxDeliveriesPerMinute,
			}, now); bpErr != nil {
				_ = tx.Rollback()
				recordOutcomeOnly(trigger.DeliveryCapacityDenied, bpErr.Error())
				return trigger.RoutedWebhookResult{}, bpErr
			}
		}
		targetRunID := req.TargetRunID
		var corrGen int64
		var runState string
		if targetRunID == "" && req.CorrelationNamespace != "" {
			err := lookupCorrelation(&targetRunID, &corrGen, &runState)
			if err != nil && err != sql.ErrNoRows {
				return trigger.RoutedWebhookResult{}, err
			}
		}
		if targetRunID != "" && runState == "" {
			var planDigest, workspace, profile string
			err = tx.QueryRow(`SELECT state,COALESCE(plan_digest,''),COALESCE(workspace_id,''),COALESCE(environment_profile,'')
				FROM runs WHERE id=?`, targetRunID).Scan(&runState, &planDigest, &workspace, &profile)
			if errors.Is(err, sql.ErrNoRows) {
				targetRunID = ""
			} else if err != nil {
				return trigger.RoutedWebhookResult{}, err
			} else if req.Authority != nil && (!req.Authority.PermitsWorkflowDigest(planDigest) ||
				!req.Authority.PermitsWorkspace(workspace) || !req.Authority.PermitsEnvironmentProfile(profile)) {
				return trigger.RoutedWebhookResult{}, state.ErrAuthorityDenied
			}
		}
		if targetRunID == "" {
			if req.OnMissingTarget == "ignore" {
				return commitIgnored("missing target run ignored by policy")
			}
			_ = tx.Rollback()
			recordOutcomeOnly(trigger.DeliveryTargetMissing, "target run not found")
			return trigger.RoutedWebhookResult{}, state.ErrWebhookTargetMissing
		}
		if isTerminalState(runState) {
			if req.OnClosedTarget == "ignore" {
				return commitIgnored("terminal target run ignored by policy")
			}
			_ = tx.Rollback()
			recordOutcomeOnly(trigger.DeliveryTargetClosed, fmt.Sprintf("target run %q is %s", targetRunID, runState))
			return trigger.RoutedWebhookResult{}, state.ErrWebhookTargetClosed
		}
		result.RunID = targetRunID
		result.CorrelationGeneration = corrGen
		if mode == trigger.RouteModeSignal {
			if err := deliverSignalTx(targetRunID); err != nil {
				return trigger.RoutedWebhookResult{}, err
			}
			result.RoutedSignal = true
			result.SignalName = req.SignalName
		} else {
			accepted, itemID, aErr := deliverAppendTx(targetRunID)
			if aErr != nil {
				if errors.Is(aErr, state.ErrCollectionClosed) {
					if req.OnClosedTarget == "ignore" {
						return commitIgnored("closed target collection ignored by policy")
					}
					_ = tx.Rollback()
					recordOutcomeOnly(trigger.DeliveryTargetClosed, aErr.Error())
					return trigger.RoutedWebhookResult{}, state.ErrWebhookTargetClosed
				}
				_ = tx.Rollback()
				if errors.Is(aErr, state.ErrCollectionConflict) {
					recordOutcomeOnly(trigger.DeliveryConflict, aErr.Error())
				} else if errors.Is(aErr, state.ErrCollectionCapacity) {
					recordOutcomeOnly(trigger.DeliveryCapacityDenied, aErr.Error())
				}
				return trigger.RoutedWebhookResult{}, aErr
			}
			result.RoutedAppend = true
			result.AcceptedItem = accepted
			result.CollectionName = req.CollectionName
			result.ItemID = itemID
		}

	case trigger.RouteModeStartOrSignal, trigger.RouteModeStartOrAppend:
		var existingRunID, existingRunState string
		var existingGen int64
		err := lookupCorrelation(&existingRunID, &existingGen, &existingRunState)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return trigger.RoutedWebhookResult{}, err
		}
		needCreate := false
		var nextGen int64 = 1
		if errors.Is(err, sql.ErrNoRows) {
			needCreate = true
			nextGen, err = nextRetainedGeneration()
			if err != nil {
				return trigger.RoutedWebhookResult{}, err
			}
		} else if isTerminalState(existingRunState) {
			switch req.OnClosedTarget {
			case "new-generation":
				needCreate = true
				nextGen = existingGen + 1
			case "ignore":
				return commitIgnored("terminal correlated run ignored by policy")
			default:
				_ = tx.Rollback()
				recordOutcomeOnly(trigger.DeliveryTargetClosed, fmt.Sprintf("correlated run %q is %s", existingRunID, existingRunState))
				return trigger.RoutedWebhookResult{}, state.ErrWebhookTargetClosed
			}
		}

		if !needCreate {
			// Route to active correlated run!
			if req.Backpressure != nil && req.Backpressure.MaxDeliveriesPerMinute > 0 {
				if bpErr := checkAutomationBackpressureTx(tx, callerID, req.TriggerID, &state.AutomationBackpressure{
					MaxDeliveriesPerMinute: req.Backpressure.MaxDeliveriesPerMinute,
				}, now); bpErr != nil {
					_ = tx.Rollback()
					recordOutcomeOnly(trigger.DeliveryCapacityDenied, bpErr.Error())
					return trigger.RoutedWebhookResult{}, bpErr
				}
			}
			if mode == trigger.RouteModeStartOrSignal {
				if err := deliverSignalTx(existingRunID); err != nil {
					return trigger.RoutedWebhookResult{}, err
				}
				result.RunID = existingRunID
				result.CorrelationGeneration = existingGen
				result.RoutedSignal = true
				result.SignalName = req.SignalName
			} else {
				accepted, itemID, aErr := deliverAppendTx(existingRunID)
				if errors.Is(aErr, state.ErrCollectionClosed) {
					switch req.OnClosedTarget {
					case "new-generation":
						// Mark previous correlation generation terminal and fall through to create nextGen!
						_, _ = tx.Exec(`UPDATE run_correlation_history SET state='terminal', updated_at=? WHERE namespace=? AND external_key=? AND generation=?`,
							rfc3339(now), req.CorrelationNamespace, req.CorrelationKey, existingGen)
						needCreate = true
						nextGen = existingGen + 1
					case "ignore":
						return commitIgnored("closed correlated collection ignored by policy")
					default:
						_ = tx.Rollback()
						recordOutcomeOnly(trigger.DeliveryTargetClosed, aErr.Error())
						return trigger.RoutedWebhookResult{}, state.ErrWebhookTargetClosed
					}
				} else if aErr != nil {
					_ = tx.Rollback()
					if errors.Is(aErr, state.ErrCollectionConflict) {
						recordOutcomeOnly(trigger.DeliveryConflict, aErr.Error())
					} else if errors.Is(aErr, state.ErrCollectionCapacity) {
						recordOutcomeOnly(trigger.DeliveryCapacityDenied, aErr.Error())
					}
					return trigger.RoutedWebhookResult{}, aErr
				} else {
					result.RunID = existingRunID
					result.CorrelationGeneration = existingGen
					result.RoutedAppend = true
					result.AcceptedItem = accepted
					result.CollectionName = req.CollectionName
					result.ItemID = itemID
				}
			}
		}

		if needCreate {
			runID, cErr := createRunTx(nextGen)
			if cErr != nil {
				_ = tx.Rollback()
				if errors.Is(cErr, state.ErrAutomationBackpressure) || errors.Is(cErr, state.ErrCorrelationCapacity) {
					recordOutcomeOnly(trigger.DeliveryCapacityDenied, cErr.Error())
				}
				return trigger.RoutedWebhookResult{}, cErr
			}
			result.CreatedRun = true
			result.RunID = runID
			result.CorrelationGeneration = nextGen
			if req.FirstEventPolicy == "input-and-route" {
				if mode == trigger.RouteModeStartOrSignal {
					if err := deliverSignalTx(runID); err != nil {
						return trigger.RoutedWebhookResult{}, err
					}
					result.RoutedSignal = true
					result.SignalName = req.SignalName
				} else {
					accepted, itemID, aErr := deliverAppendTx(runID)
					if aErr != nil {
						return trigger.RoutedWebhookResult{}, aErr
					}
					result.RoutedAppend = true
					result.AcceptedItem = accepted
					result.CollectionName = req.CollectionName
					result.ItemID = itemID
				}
			}
		}
	}

recordSuccess:
	_, err = tx.Exec(
		`INSERT INTO trigger_deliveries(trigger_id, revision, event_id, idempotency_key, run_id, workflow_digest, route_mode, correlation_namespace, correlation_key, correlation_generation, signal_name, collection_name, item_id, state, reason, timestamp, body_digest, dedup_until)
		 VALUES (?,?,?,?,NULLIF(?,''),?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		req.TriggerID, rev, req.EventID, req.IdempotencyKey, result.RunID, req.WorkflowDigest, mode,
		result.CorrelationNamespace, result.CorrelationKey, result.CorrelationGeneration,
		result.SignalName, result.CollectionName, result.ItemID,
		trigger.DeliveryDelivered, "", rfc3339(now), req.BodyDigest, dedupUntil,
	)
	if err != nil {
		return trigger.RoutedWebhookResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return trigger.RoutedWebhookResult{}, err
	}
	return result, nil
}

// RecordDelivery records a non-creating delivery (a rejected or filtered
// attempt) for audit without creating a run.
func (s *Store) RecordDelivery(d trigger.Delivery) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.Timestamp.IsZero() {
		d.Timestamp = time.Now().UTC()
	}
	if d.Revision <= 0 {
		d.Revision = 1
	}
	_, err := s.db.Exec(
		`INSERT INTO trigger_deliveries(trigger_id, revision, event_id, idempotency_key, run_id, workflow_digest, route_mode, correlation_namespace, correlation_key, correlation_generation, signal_name, collection_name, item_id, state, reason, timestamp)
		 VALUES (?,?,?,?,NULLIF(?,''),?,?,?,?,?,?,?,?,?,?,?)`,
		d.TriggerID, d.Revision, d.EventID, d.IdempotencyKey, d.RunID, d.WorkflowDigest, d.RouteMode,
		d.CorrelationNamespace, d.CorrelationKey, d.CorrelationGeneration, d.SignalName, d.CollectionName, d.ItemID,
		d.State, d.Reason, rfc3339(d.Timestamp),
	)
	return err
}

// ListDeliveries returns the most recent deliveries, newest first. Older
// history is available through AutomationHistoryPage.
func (s *Store) ListDeliveries(triggerID string) ([]trigger.Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT revision, event_id, idempotency_key, COALESCE(run_id,''), workflow_digest, route_mode, correlation_namespace, correlation_key, correlation_generation, signal_name, collection_name, item_id, state, reason, timestamp
		 FROM trigger_deliveries WHERE trigger_id=? ORDER BY id DESC LIMIT ?`,
		triggerID, subscriptionLimit(0),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []trigger.Delivery{}
	for rows.Next() {
		var d trigger.Delivery
		var ts string
		if err := rows.Scan(
			&d.Revision, &d.EventID, &d.IdempotencyKey, &d.RunID, &d.WorkflowDigest, &d.RouteMode,
			&d.CorrelationNamespace, &d.CorrelationKey, &d.CorrelationGeneration,
			&d.SignalName, &d.CollectionName, &d.ItemID, &d.State, &d.Reason, &ts,
		); err != nil {
			return nil, err
		}
		d.TriggerID = triggerID
		d.Timestamp, err = time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
