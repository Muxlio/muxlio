package sqlite

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
)

var _ state.EnvironmentStore = (*Store)(nil)

const managedEnvCols = `id,run_id,generation,profile_name,profile_revision,provider,provider_resource_id,sandbox_name,ownership_marker,source_workspace_id,bound_workspace_id,source_mode,sandbox_workspace_path,worker_id,bootstrap_id,state,last_error,lost_outputs,cleanup_attempts,artifact_transfer_grace_seconds,next_cleanup_at,expires_at,retain_until,created_at,ready_at,destroyed_at,updated_at`

func scanManagedEnv(row rowScanner) (*state.ManagedEnvironment, error) {
	var e state.ManagedEnvironment
	var lostInt int
	var nextCleanup, retainUntil, readyAt, destroyedAt sql.NullString
	var expiresAt, createdAt, updatedAt string
	err := row.Scan(
		&e.ID, &e.RunID, &e.Generation, &e.ProfileName, &e.ProfileRevision,
		&e.Provider, &e.ProviderResourceID, &e.SandboxName, &e.OwnershipMarker,
		&e.SourceWorkspaceID, &e.BoundWorkspaceID, &e.SourceMode, &e.SandboxWorkspacePath,
		&e.WorkerID, &e.BootstrapID, &e.State, &e.LastError, &lostInt, &e.CleanupAttempts, &e.ArtifactTransferGraceSeconds,
		&nextCleanup, &expiresAt, &retainUntil, &createdAt, &readyAt, &destroyedAt, &updatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e.LostOutputs = lostInt != 0
	if t, pErr := time.Parse(time.RFC3339Nano, expiresAt); pErr == nil {
		e.ExpiresAt = t
	}
	if t, pErr := time.Parse(time.RFC3339Nano, createdAt); pErr == nil {
		e.CreatedAt = t
	}
	if t, pErr := time.Parse(time.RFC3339Nano, updatedAt); pErr == nil {
		e.UpdatedAt = t
	}
	parseOpt := func(ns sql.NullString) *time.Time {
		if !ns.Valid || ns.String == "" {
			return nil
		}
		if t, pErr := time.Parse(time.RFC3339Nano, ns.String); pErr == nil {
			return &t
		}
		return nil
	}
	e.NextCleanupAt = parseOpt(nextCleanup)
	e.RetainUntil = parseOpt(retainUntil)
	e.ReadyAt = parseOpt(readyAt)
	e.DestroyedAt = parseOpt(destroyedAt)
	return &e, nil
}

func (s *Store) ReserveEnvironment(env state.ManagedEnvironment, maxConcurrent int) (state.ManagedEnvironment, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return state.ManagedEnvironment{}, false, err
	}
	defer tx.Rollback()

	existing, err := scanManagedEnv(tx.QueryRow(`SELECT `+managedEnvCols+` FROM managed_environments WHERE run_id=? AND generation=?`, env.RunID, env.Generation))
	if err != nil {
		return state.ManagedEnvironment{}, false, err
	}
	if existing != nil {
		return *existing, true, nil
	}

	if maxConcurrent > 0 {
		var active int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM managed_environments WHERE profile_name=? AND state IN ('provisioning','ready','retaining','cleaning_up','cleanup_pending')`, env.ProfileName).Scan(&active); err != nil {
			return state.ManagedEnvironment{}, false, err
		}
		if active >= maxConcurrent {
			return state.ManagedEnvironment{}, false, fmt.Errorf("managed environment concurrency quota exceeded for profile %q (%d/%d)", env.ProfileName, active, maxConcurrent)
		}
	}

	lost := 0
	if env.LostOutputs {
		lost = 1
	}
	_, err = tx.Exec(
		`INSERT INTO managed_environments (`+managedEnvCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		env.ID, env.RunID, env.Generation, env.ProfileName, env.ProfileRevision,
		env.Provider, env.ProviderResourceID, env.SandboxName, env.OwnershipMarker,
		env.SourceWorkspaceID, env.BoundWorkspaceID, env.SourceMode, env.SandboxWorkspacePath,
		env.WorkerID, env.BootstrapID, env.State, env.LastError, lost, env.CleanupAttempts, env.ArtifactTransferGraceSeconds,
		optionalRFC3339(env.NextCleanupAt), rfc3339(env.ExpiresAt), optionalRFC3339(env.RetainUntil),
		rfc3339(env.CreatedAt), optionalRFC3339(env.ReadyAt), optionalRFC3339(env.DestroyedAt), rfc3339(env.UpdatedAt),
	)
	if err != nil {
		return state.ManagedEnvironment{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return state.ManagedEnvironment{}, false, err
	}
	return env, false, nil
}

func (s *Store) SaveEnvironment(env state.ManagedEnvironment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return saveEnvironment(s.db, env)
}

func (s *Store) SaveEnvironmentWithWorkFence(env state.ManagedEnvironment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveEnvironment(tx, env); err != nil {
		return err
	}
	if err := cancelRunWorkTx(tx, env.RunID, env.UpdatedAt); err != nil {
		return err
	}
	return tx.Commit()
}

func saveEnvironment(db interface {
	Exec(string, ...any) (sql.Result, error)
}, env state.ManagedEnvironment) error {
	lost := 0
	if env.LostOutputs {
		lost = 1
	}
	_, err := db.Exec(
		`INSERT INTO managed_environments (`+managedEnvCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET
		 provider_resource_id=excluded.provider_resource_id,
		 bound_workspace_id=excluded.bound_workspace_id,
		 sandbox_workspace_path=excluded.sandbox_workspace_path,
		 worker_id=excluded.worker_id,
		 bootstrap_id=excluded.bootstrap_id,
		 state=excluded.state,
		 last_error=excluded.last_error,
		 lost_outputs=excluded.lost_outputs,
		 cleanup_attempts=excluded.cleanup_attempts,
		 next_cleanup_at=excluded.next_cleanup_at,
		 expires_at=excluded.expires_at,
		 retain_until=excluded.retain_until,
		 ready_at=excluded.ready_at,
		 destroyed_at=excluded.destroyed_at,
		 updated_at=excluded.updated_at`,
		env.ID, env.RunID, env.Generation, env.ProfileName, env.ProfileRevision,
		env.Provider, env.ProviderResourceID, env.SandboxName, env.OwnershipMarker,
		env.SourceWorkspaceID, env.BoundWorkspaceID, env.SourceMode, env.SandboxWorkspacePath,
		env.WorkerID, env.BootstrapID, env.State, env.LastError, lost, env.CleanupAttempts, env.ArtifactTransferGraceSeconds,
		optionalRFC3339(env.NextCleanupAt), rfc3339(env.ExpiresAt), optionalRFC3339(env.RetainUntil),
		rfc3339(env.CreatedAt), optionalRFC3339(env.ReadyAt), optionalRFC3339(env.DestroyedAt), rfc3339(env.UpdatedAt),
	)
	return err
}

func (s *Store) GetEnvironment(id string) (*state.ManagedEnvironment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scanManagedEnv(s.db.QueryRow(`SELECT `+managedEnvCols+` FROM managed_environments WHERE id=?`, id))
}

func (s *Store) GetRunEnvironment(runID string, generation int) (*state.ManagedEnvironment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if generation > 0 {
		return scanManagedEnv(s.db.QueryRow(`SELECT `+managedEnvCols+` FROM managed_environments WHERE run_id=? AND generation=?`, runID, generation))
	}
	return scanManagedEnv(s.db.QueryRow(`SELECT `+managedEnvCols+` FROM managed_environments WHERE run_id=? ORDER BY generation DESC LIMIT 1`, runID))
}

func (s *Store) ListEnvironments(profileName string, activeOnly bool) ([]state.ManagedEnvironment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	query := `SELECT ` + managedEnvCols + ` FROM managed_environments WHERE 1=1`
	var args []any
	if profileName != "" {
		query += ` AND profile_name=?`
		args = append(args, profileName)
	}
	if activeOnly {
		query += ` AND state IN ('provisioning','ready','retaining','cleaning_up','cleanup_pending')`
	}
	query += ` ORDER BY ` + runTimestamp("created_at") + `, id`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []state.ManagedEnvironment
	for rows.Next() {
		item, sErr := scanManagedEnv(rows)
		if sErr != nil {
			return nil, sErr
		}
		if item != nil {
			out = append(out, *item)
		}
	}
	return out, rows.Err()
}

func (s *Store) CountActiveEnvironments(profileName string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	var err error
	if profileName == "" {
		err = s.db.QueryRow(`SELECT COUNT(*) FROM managed_environments WHERE state IN ('provisioning','ready','retaining','cleaning_up','cleanup_pending')`).Scan(&n)
	} else {
		err = s.db.QueryRow(`SELECT COUNT(*) FROM managed_environments WHERE profile_name=? AND state IN ('provisioning','ready','retaining','cleaning_up','cleanup_pending')`, profileName).Scan(&n)
	}
	return n, err
}
