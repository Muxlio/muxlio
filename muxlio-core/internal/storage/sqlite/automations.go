package sqlite

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
)

// checkAutomationBackpressureTx enforces F14 outstanding-run, ingress-rate,
// and active/retained managed-environment caps inside an active write tx.
func checkAutomationBackpressureTx(tx *sql.Tx, callerID, triggerID string, bp *state.AutomationBackpressure, now time.Time) error {
	if bp == nil {
		return nil
	}
	if bp.MaxOutstandingRuns > 0 {
		states := bp.EffectiveCountStates()
		placeholders := make([]string, len(states))
		args := make([]any, 0, len(states)+1)
		args = append(args, callerID)
		for i, st := range states {
			placeholders[i] = "?"
			args = append(args, st)
		}
		var count int
		q := `SELECT COUNT(*) FROM runs WHERE caller_id=? AND state IN (` + strings.Join(placeholders, ",") + `)`
		if err := tx.QueryRow(q, args...).Scan(&count); err != nil {
			return err
		}
		if count >= bp.MaxOutstandingRuns {
			return fmt.Errorf("%w: outstanding runs (%d) reached limit (%d) for %s", state.ErrAutomationBackpressure, count, bp.MaxOutstandingRuns, callerID)
		}
	}
	if bp.MaxDeliveriesPerMinute > 0 && triggerID != "" {
		windowStart := rfc3339(now.Add(-time.Minute))
		var recent int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM trigger_deliveries WHERE trigger_id=? AND state='delivered' AND timestamp>=?`, triggerID, windowStart).Scan(&recent); err != nil {
			return err
		}
		if recent >= bp.MaxDeliveriesPerMinute {
			return fmt.Errorf("%w: trigger %q ingress rate (%d/min) reached limit (%d/min)", state.ErrAutomationBackpressure, triggerID, recent, bp.MaxDeliveriesPerMinute)
		}
	}
	if bp.MaxActiveEnvironments > 0 {
		var envCount int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM managed_environments WHERE state IN (?,?,?,?,?)`,
			state.EnvStateProvisioning, state.EnvStateReady, state.EnvStateRetaining, state.EnvStateCleaningUp, state.EnvStateCleanupPending).Scan(&envCount); err != nil {
			return err
		}
		if envCount >= bp.MaxActiveEnvironments {
			return fmt.Errorf("%w: active/retained managed environments (%d) reached limit (%d)", state.ErrAutomationBackpressure, envCount, bp.MaxActiveEnvironments)
		}
	}
	return nil
}

func syncAndPruneCorrelationsTx(tx *sql.Tx, namespace string, minHorizon time.Time, now time.Time) error {
	// Transition correlations whose target run has reached a terminal state.
	rows, err := tx.Query(`SELECT rc.external_key, rc.generation, rc.run_id, r.state
		FROM run_correlations rc
		JOIN runs r ON r.id = rc.run_id
		WHERE rc.namespace = ? AND rc.state = 'active' AND r.state IN ('succeeded','failed','cancelled')`, namespace)
	if err != nil {
		return err
	}
	type termRow struct {
		key string
		gen int64
	}
	var toTerm []termRow
	for rows.Next() {
		var item termRow
		var runID, runState string
		if err := rows.Scan(&item.key, &item.gen, &runID, &runState); err != nil {
			rows.Close()
			return err
		}
		toTerm = append(toTerm, item)
	}
	rows.Close()
	for _, item := range toTerm {
		_, _ = tx.Exec(`UPDATE run_correlations SET state='terminal', updated_at=? WHERE namespace=? AND external_key=? AND generation=?`,
			rfc3339(now), namespace, item.key, item.gen)
		_, _ = tx.Exec(`UPDATE run_correlation_history SET state='terminal', updated_at=? WHERE namespace=? AND external_key=? AND generation=?`,
			rfc3339(now), namespace, item.key, item.gen)
	}
	// Prune terminal correlation mappings whose expires_at has passed AND that
	// are older than the deduplication horizon.
	cutoff := rfc3339(minHorizon)
	nowStr := rfc3339(now)
	_, err = tx.Exec(`DELETE FROM run_correlations WHERE namespace=? AND state='terminal' AND expires_at IS NOT NULL AND expires_at < ? AND updated_at < ?`,
		namespace, nowStr, cutoff)
	return err
}

func scanCorrelationRow(scanner interface{ Scan(...any) error }) (state.CorrelationRecord, error) {
	var rec state.CorrelationRecord
	var createdAt, updatedAt string
	var expiresAt sql.NullString
	err := scanner.Scan(
		&rec.Namespace, &rec.ExternalKey, &rec.Generation, &rec.RunID,
		&rec.TriggerID, &rec.TriggerRevision, &rec.WorkflowDigest, &rec.EffectivePlanDigest,
		&rec.AuthRevision, &rec.State, &createdAt, &updatedAt, &expiresAt,
	)
	if err != nil {
		return state.CorrelationRecord{}, err
	}
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedAt)
	if expiresAt.Valid && expiresAt.String != "" {
		if t, pErr := time.Parse(time.RFC3339Nano, expiresAt.String); pErr == nil {
			rec.ExpiresAt = &t
		}
	}
	return rec, nil
}

func (s *Store) GetCorrelation(namespace, key string) (state.CorrelationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return state.CorrelationRecord{}, err
	}
	defer tx.Rollback()
	_ = syncAndPruneCorrelationsTx(tx, namespace, time.Now().UTC().Add(-24*time.Hour), time.Now().UTC())
	row := tx.QueryRow(`SELECT namespace, external_key, generation, run_id, trigger_id, trigger_revision, workflow_digest, effective_plan_digest, auth_revision, state, created_at, updated_at, expires_at
		FROM run_correlations WHERE namespace=? AND external_key=?`, namespace, key)
	rec, err := scanCorrelationRow(row)
	if err == sql.ErrNoRows {
		return state.CorrelationRecord{}, fmt.Errorf("muxlio: correlation %q/%q not found", namespace, key)
	}
	if err != nil {
		return state.CorrelationRecord{}, err
	}
	_ = tx.Commit()
	return rec, nil
}

func (s *Store) ListCorrelations(namespace string) ([]state.CorrelationRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if namespace != "" {
		_ = syncAndPruneCorrelationsTx(tx, namespace, time.Now().UTC().Add(-24*time.Hour), time.Now().UTC())
	}
	query := `SELECT namespace, external_key, generation, run_id, trigger_id, trigger_revision, workflow_digest, effective_plan_digest, auth_revision, state, created_at, updated_at, expires_at FROM run_correlations`
	var args []any
	if namespace != "" {
		query += ` WHERE namespace=?`
		args = append(args, namespace)
	}
	query += ` ORDER BY namespace, external_key`
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var out []state.CorrelationRecord
	for rows.Next() {
		rec, sErr := scanCorrelationRow(rows)
		if sErr != nil {
			rows.Close()
			return nil, sErr
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if out == nil {
		out = []state.CorrelationRecord{}
	}
	return out, nil
}

// --- F17 Deployment persistence ---

func (s *Store) GetDeployment(name string) (state.DeploymentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rec state.DeploymentRecord
	var manifestRaw, resourcesRaw []byte
	var createdAt, updatedAt string
	err := s.db.QueryRow(`SELECT name, revision, manifest_digest, manifest_json, resources_json, state, caller_id, auth_revision, created_at, updated_at
		FROM automation_deployments WHERE name=?`, name).Scan(
		&rec.Name, &rec.Revision, &rec.ManifestDigest, &manifestRaw, &resourcesRaw,
		&rec.State, &rec.CallerID, &rec.AuthRevision, &createdAt, &updatedAt,
	)
	if err == sql.ErrNoRows {
		return state.DeploymentRecord{}, fmt.Errorf("muxlio: deployment %q not found", name)
	}
	if err != nil {
		return state.DeploymentRecord{}, err
	}
	rec.ManifestJSON = json.RawMessage(manifestRaw)
	_ = json.Unmarshal(resourcesRaw, &rec.Resources)
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedAt)
	return rec, nil
}

func (s *Store) ListDeployments() ([]state.DeploymentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT name, revision, manifest_digest, manifest_json, resources_json, state, caller_id, auth_revision, created_at, updated_at
		FROM automation_deployments ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []state.DeploymentRecord{}
	for rows.Next() {
		var rec state.DeploymentRecord
		var manifestRaw, resourcesRaw []byte
		var createdAt, updatedAt string
		if err := rows.Scan(&rec.Name, &rec.Revision, &rec.ManifestDigest, &manifestRaw, &resourcesRaw, &rec.State, &rec.CallerID, &rec.AuthRevision, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		rec.ManifestJSON = json.RawMessage(manifestRaw)
		_ = json.Unmarshal(resourcesRaw, &rec.Resources)
		rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
		rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedAt)
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) SaveDeployment(rec state.DeploymentRecord, expectedRevision int64) (state.DeploymentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return state.DeploymentRecord{}, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	var curRev int64
	var createdStr string
	err = tx.QueryRow(`SELECT revision, created_at FROM automation_deployments WHERE name=?`, rec.Name).Scan(&curRev, &createdStr)
	if err != nil && err != sql.ErrNoRows {
		return state.DeploymentRecord{}, err
	}
	exists := err == nil
	if expectedRevision > 0 && (!exists || curRev != expectedRevision) {
		return state.DeploymentRecord{}, fmt.Errorf("%w: deployment %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, rec.Name, curRev, expectedRevision)
	}
	if !exists {
		rec.Revision = 1
		rec.CreatedAt = now
	} else {
		rec.Revision = curRev + 1
		rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	}
	rec.UpdatedAt = now
	if rec.State == "" {
		rec.State = "active"
	}
	resBytes, err := json.Marshal(rec.Resources)
	if err != nil {
		return state.DeploymentRecord{}, err
	}
	manifestBytes := rec.ManifestJSON
	if len(manifestBytes) == 0 {
		manifestBytes = json.RawMessage(`{}`)
	}
	_, err = tx.Exec(`INSERT INTO automation_deployments(name, revision, manifest_digest, manifest_json, resources_json, state, caller_id, auth_revision, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET
			revision=excluded.revision,
			manifest_digest=excluded.manifest_digest,
			manifest_json=excluded.manifest_json,
			resources_json=excluded.resources_json,
			state=excluded.state,
			caller_id=excluded.caller_id,
			auth_revision=excluded.auth_revision,
			updated_at=excluded.updated_at`,
		rec.Name, rec.Revision, rec.ManifestDigest, manifestBytes, resBytes, rec.State, rec.CallerID, rec.AuthRevision, rfc3339(rec.CreatedAt), rfc3339(rec.UpdatedAt),
	)
	if err != nil {
		return state.DeploymentRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return state.DeploymentRecord{}, err
	}
	return rec, nil
}
