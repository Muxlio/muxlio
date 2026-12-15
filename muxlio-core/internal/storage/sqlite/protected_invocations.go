package sqlite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
)

const protectedEffectColumns = `effect_key, run_id, activation_id, attempt_id, profile_name, profile_revision, caller_id, plan_digest, auth_revision, payload_digest, value_units, approval_request_id, approver_id, approved_at, state, receipt_json, last_error, created_at, updated_at`

func scanProtectedEffect(row rowScanner) (state.ProtectedEffectRecord, error) {
	var rec state.ProtectedEffectRecord
	var approvedAtStr, receiptStr sql.NullString
	var createdStr, updatedStr string
	err := row.Scan(
		&rec.EffectKey,
		&rec.RunID,
		&rec.ActivationID,
		&rec.AttemptID,
		&rec.ProfileName,
		&rec.ProfileRevision,
		&rec.CallerID,
		&rec.PlanDigest,
		&rec.AuthRevision,
		&rec.PayloadDigest,
		&rec.ValueUnits,
		&rec.ApprovalRequestID,
		&rec.ApproverID,
		&approvedAtStr,
		&rec.State,
		&receiptStr,
		&rec.LastError,
		&createdStr,
		&updatedStr,
	)
	if err != nil {
		return state.ProtectedEffectRecord{}, err
	}
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedStr)
	if approvedAtStr.Valid && approvedAtStr.String != "" {
		if t, pErr := time.Parse(time.RFC3339Nano, approvedAtStr.String); pErr == nil {
			rec.ApprovedAt = &t
		}
	}
	if receiptStr.Valid && receiptStr.String != "" {
		rec.Receipt = json.RawMessage(receiptStr.String)
	}
	return rec, nil
}

func nullableTimeStr(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func nullableJSONStr(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	return string(raw)
}

func (s *Store) SaveProtectedEffect(rec state.ProtectedEffectRecord) error {
	if rec.EffectKey == "" || rec.RunID == "" || rec.ProfileName == "" {
		return errors.New("protected effect requires effectKey, runId, and profileName")
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = now
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`INSERT INTO protected_effects (`+protectedEffectColumns+`)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(effect_key) DO UPDATE SET
		   attempt_id = excluded.attempt_id,
		   profile_revision = excluded.profile_revision,
		   caller_id = excluded.caller_id,
		   plan_digest = excluded.plan_digest,
		   auth_revision = excluded.auth_revision,
		   payload_digest = excluded.payload_digest,
		   value_units = excluded.value_units,
		   approval_request_id = excluded.approval_request_id,
		   approver_id = excluded.approver_id,
		   approved_at = excluded.approved_at,
		   state = excluded.state,
		   receipt_json = excluded.receipt_json,
		   last_error = excluded.last_error,
		   updated_at = excluded.updated_at
		 WHERE protected_effects.state NOT IN ('reserved','uncertain','succeeded')`,
		rec.EffectKey,
		rec.RunID,
		rec.ActivationID,
		rec.AttemptID,
		rec.ProfileName,
		rec.ProfileRevision,
		rec.CallerID,
		rec.PlanDigest,
		rec.AuthRevision,
		rec.PayloadDigest,
		rec.ValueUnits,
		rec.ApprovalRequestID,
		rec.ApproverID,
		nullableTimeStr(rec.ApprovedAt),
		rec.State,
		nullableJSONStr(rec.Receipt),
		rec.LastError,
		rec.CreatedAt.UTC().Format(time.RFC3339Nano),
		rec.UpdatedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

func (s *Store) ReserveProtectedEffect(rec state.ProtectedEffectRecord, quota state.ProtectedQuotaSpec, replayOf string) (state.ProtectedEffectRecord, error) {
	if rec.EffectKey == "" || rec.RunID == "" || rec.ProfileName == "" || rec.AttemptID == "" {
		return state.ProtectedEffectRecord{}, errors.New("protected reservation requires effectKey, runId, profileName, and attemptId")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return state.ProtectedEffectRecord{}, err
	}
	defer tx.Rollback()

	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now

	existing, scanErr := scanProtectedEffect(tx.QueryRow(`SELECT `+protectedEffectColumns+` FROM protected_effects WHERE effect_key=?`, rec.EffectKey))
	if scanErr != nil && scanErr != sql.ErrNoRows {
		return state.ProtectedEffectRecord{}, scanErr
	}
	if scanErr == nil {
		switch existing.State {
		case state.ProtectedEffectSucceeded:
			return existing, nil
		case state.ProtectedEffectUncertain:
			return existing, fmt.Errorf("%w: effect %q (attempt %s)", state.ErrProtectedEffectUncertain, existing.EffectKey, existing.AttemptID)
		case state.ProtectedEffectReserved:
			if !existing.MatchesAuthorization(rec) || (existing.AttemptID != rec.AttemptID && (replayOf == "" || existing.AttemptID != replayOf)) {
				return existing, fmt.Errorf("%w: effect %q (attempt %s)", state.ErrProtectedEffectUncertain, existing.EffectKey, existing.AttemptID)
			}
			if existing.AttemptID != rec.AttemptID {
				if _, err := tx.Exec(`UPDATE protected_effects SET attempt_id=?, updated_at=? WHERE effect_key=?`,
					rec.AttemptID, now.Format(time.RFC3339Nano), rec.EffectKey); err != nil {
					return existing, err
				}
				existing.AttemptID, existing.UpdatedAt = rec.AttemptID, now
				return existing, tx.Commit()
			}
			return existing, nil
		}
		rec.CreatedAt = existing.CreatedAt
	}

	const quotaStates = `('reserved','uncertain','succeeded')`
	var runCount int
	var runValue int64
	if err := tx.QueryRow(
		`SELECT COUNT(*), COALESCE(SUM(value_units), 0) FROM protected_effects WHERE run_id=? AND profile_name=? AND effect_key<>? AND state IN `+quotaStates,
		rec.RunID, rec.ProfileName, rec.EffectKey,
	).Scan(&runCount, &runValue); err != nil {
		return state.ProtectedEffectRecord{}, err
	}
	if quota.MaxPerRun > 0 && runCount >= quota.MaxPerRun {
		return state.ProtectedEffectRecord{}, fmt.Errorf("%w: profile %q run limit (%d) reached", state.ErrProtectedQuotaExceeded, rec.ProfileName, quota.MaxPerRun)
	}
	if quota.MaxValuePerRun > 0 && runValue+rec.ValueUnits > quota.MaxValuePerRun {
		return state.ProtectedEffectRecord{}, fmt.Errorf("%w: profile %q run value limit (%d) exceeded (%d + %d)", state.ErrProtectedQuotaExceeded, rec.ProfileName, quota.MaxValuePerRun, runValue, rec.ValueUnits)
	}
	if quota.MaxPerPrincipal > 0 && rec.CallerID != "" {
		var principalCount int
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM protected_effects WHERE caller_id=? AND profile_name=? AND effect_key<>? AND state IN `+quotaStates,
			rec.CallerID, rec.ProfileName, rec.EffectKey,
		).Scan(&principalCount); err != nil {
			return state.ProtectedEffectRecord{}, err
		}
		if principalCount >= quota.MaxPerPrincipal {
			return state.ProtectedEffectRecord{}, fmt.Errorf("%w: profile %q principal limit (%d) reached for %q", state.ErrProtectedQuotaExceeded, rec.ProfileName, quota.MaxPerPrincipal, rec.CallerID)
		}
	}

	rec.State = state.ProtectedEffectReserved
	if _, err := tx.Exec(
		`INSERT INTO protected_effects (`+protectedEffectColumns+`)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(effect_key) DO UPDATE SET
		   attempt_id = excluded.attempt_id,
		   profile_revision = excluded.profile_revision,
		   caller_id = excluded.caller_id,
		   plan_digest = excluded.plan_digest,
		   auth_revision = excluded.auth_revision,
		   payload_digest = excluded.payload_digest,
		   value_units = excluded.value_units,
		   approval_request_id = excluded.approval_request_id,
		   approver_id = excluded.approver_id,
		   approved_at = excluded.approved_at,
		   state = excluded.state,
		   receipt_json = excluded.receipt_json,
		   last_error = excluded.last_error,
		   updated_at = excluded.updated_at`,
		rec.EffectKey,
		rec.RunID,
		rec.ActivationID,
		rec.AttemptID,
		rec.ProfileName,
		rec.ProfileRevision,
		rec.CallerID,
		rec.PlanDigest,
		rec.AuthRevision,
		rec.PayloadDigest,
		rec.ValueUnits,
		rec.ApprovalRequestID,
		rec.ApproverID,
		nullableTimeStr(rec.ApprovedAt),
		rec.State,
		nullableJSONStr(rec.Receipt),
		rec.LastError,
		rec.CreatedAt.UTC().Format(time.RFC3339Nano),
		rec.UpdatedAt.UTC().Format(time.RFC3339Nano),
	); err != nil {
		return state.ProtectedEffectRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return state.ProtectedEffectRecord{}, err
	}
	return rec, nil
}

func (s *Store) FinalizeProtectedEffect(effectKey, attemptID, nextState string, receipt json.RawMessage, errMsg string, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(
		`UPDATE protected_effects
		 SET state = ?,
		     receipt_json = COALESCE(?, receipt_json),
		     last_error = ?,
		     updated_at = ?
		 WHERE effect_key = ? AND ((? = '' AND state = 'pending_approval')
		  OR (? <> '' AND attempt_id = ? AND state IN ('reserved','uncertain')))`,
		nextState, nullableJSONStr(receipt), errMsg, now.UTC().Format(time.RFC3339Nano), effectKey, attemptID, attemptID, attemptID,
	)
	return err
}

func (s *Store) GetProtectedEffect(effectKey string) (*state.ProtectedEffectRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := scanProtectedEffect(s.db.QueryRow(`SELECT `+protectedEffectColumns+` FROM protected_effects WHERE effect_key=?`, effectKey))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *Store) ListProtectedEffects(runID string) ([]state.ProtectedEffectRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		rows *sql.Rows
		err  error
	)
	if runID != "" {
		rows, err = s.db.Query(`SELECT `+protectedEffectColumns+` FROM protected_effects WHERE run_id=? ORDER BY `+runTimestamp("created_at")+` ASC, effect_key ASC`, runID)
	} else {
		rows, err = s.db.Query(`SELECT ` + protectedEffectColumns + ` FROM protected_effects ORDER BY ` + runTimestamp("created_at") + ` ASC, effect_key ASC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []state.ProtectedEffectRecord
	for rows.Next() {
		rec, sErr := scanProtectedEffect(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func reconcileProtectedEffectTx(tx *sql.Tx, runID, attemptID string, r state.AttemptResolution, now time.Time) error {
	nowStr := now.UTC().Format(time.RFC3339Nano)
	if r.Outcome == "completed" {
		var receiptStr any
		if r.Result != nil && len(r.Result.Outputs) > 0 {
			if raw, err := json.Marshal(r.Result.Outputs); err == nil {
				receiptStr = string(raw)
			}
		}
		_, err := tx.Exec(
			`UPDATE protected_effects SET state='succeeded', receipt_json=COALESCE(?, receipt_json), last_error='', updated_at=? WHERE run_id=? AND attempt_id=? AND state IN ('reserved','uncertain')`,
			receiptStr, nowStr, runID, attemptID,
		)
		return err
	}
	if r.Outcome == "not-applied" {
		_, err := tx.Exec(
			`UPDATE protected_effects SET state='not_applied', last_error=?, updated_at=? WHERE run_id=? AND attempt_id=? AND state IN ('reserved','uncertain')`,
			r.Reason, nowStr, runID, attemptID,
		)
		return err
	}
	return nil
}
