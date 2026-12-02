package sqlite

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/state"
)

func scanSessionBindingRow(scanner interface{ Scan(...any) error }) (state.SessionBinding, error) {
	var b state.SessionBinding
	var handleRaw, priorInputsRaw, historyRaw []byte
	var updatedStr string
	err := scanner.Scan(
		&b.RunID,
		&b.LogicalKey,
		&b.AffinityID,
		&b.Policy,
		&b.Generation,
		&b.State,
		&b.Reason,
		&b.SelectedExecutor,
		&b.OwnerWorker,
		&b.OwnerEnvironment,
		&b.RunnerVersion,
		&b.EffectiveModel,
		&b.CompatibilityFingerprint,
		&handleRaw,
		&b.LastCommittedTurn,
		&b.LastAttemptID,
		&b.InFlightAttemptID,
		&b.InFlightAssignmentID,
		&b.InFlightGeneration,
		&priorInputsRaw,
		&historyRaw,
		&updatedStr,
	)
	if err != nil {
		return state.SessionBinding{}, err
	}
	if len(handleRaw) > 0 {
		var h contract.SessionHandle
		if err := json.Unmarshal(handleRaw, &h); err != nil {
			return state.SessionBinding{}, fmt.Errorf("decode session handle: %w", err)
		}
		b.Handle = &h
	}
	if len(priorInputsRaw) > 0 {
		if err := json.Unmarshal(priorInputsRaw, &b.PriorInputDigests); err != nil {
			return state.SessionBinding{}, fmt.Errorf("decode prior inputs: %w", err)
		}
	}
	if len(historyRaw) > 0 {
		if err := json.Unmarshal(historyRaw, &b.InvalidatedGenerations); err != nil {
			return state.SessionBinding{}, fmt.Errorf("decode session invalidations: %w", err)
		}
	}
	if t, parseErr := time.Parse(time.RFC3339Nano, updatedStr); parseErr == nil {
		b.UpdatedAt = t
	}
	return b, nil
}

const sessionBindingColumns = `run_id,logical_key,affinity_id,policy,generation,state,reason,selected_executor,owner_worker,owner_environment,runner_version,effective_model,compatibility_fingerprint,handle_json,last_committed_turn,last_attempt_id,in_flight_attempt_id,in_flight_assignment_id,in_flight_generation,prior_inputs_json,history_json,updated_at`

func upsertSessionBindingTx(tx *sql.Tx, b state.SessionBinding) error {
	if b.RunID == "" || b.LogicalKey == "" {
		return fmt.Errorf("session binding requires runId and logicalKey")
	}
	if b.Generation <= 0 {
		b.Generation = 1
	}
	if b.UpdatedAt.IsZero() {
		b.UpdatedAt = time.Now().UTC()
	}
	var handleRaw, priorInputsRaw, historyRaw []byte
	var err error
	if b.Handle != nil {
		if handleRaw, err = json.Marshal(b.Handle); err != nil {
			return err
		}
	}
	if len(b.PriorInputDigests) > 0 {
		if priorInputsRaw, err = json.Marshal(b.PriorInputDigests); err != nil {
			return err
		}
	}
	if len(b.InvalidatedGenerations) > 0 {
		if historyRaw, err = json.Marshal(b.InvalidatedGenerations); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`
		INSERT INTO session_bindings(`+sessionBindingColumns+`)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(run_id, logical_key) DO UPDATE SET
			affinity_id=excluded.affinity_id,
			policy=excluded.policy,
			generation=excluded.generation,
			state=excluded.state,
			reason=excluded.reason,
			selected_executor=excluded.selected_executor,
			owner_worker=excluded.owner_worker,
			owner_environment=excluded.owner_environment,
			runner_version=excluded.runner_version,
			effective_model=excluded.effective_model,
			compatibility_fingerprint=excluded.compatibility_fingerprint,
			handle_json=excluded.handle_json,
			last_committed_turn=excluded.last_committed_turn,
			last_attempt_id=excluded.last_attempt_id,
			in_flight_attempt_id=excluded.in_flight_attempt_id,
			in_flight_assignment_id=excluded.in_flight_assignment_id,
			in_flight_generation=excluded.in_flight_generation,
			prior_inputs_json=excluded.prior_inputs_json,
			history_json=excluded.history_json,
			updated_at=excluded.updated_at
	`,
		b.RunID,
		b.LogicalKey,
		b.AffinityID,
		b.Policy,
		b.Generation,
		b.State,
		b.Reason,
		b.SelectedExecutor,
		b.OwnerWorker,
		b.OwnerEnvironment,
		b.RunnerVersion,
		b.EffectiveModel,
		b.CompatibilityFingerprint,
		handleRaw,
		b.LastCommittedTurn,
		b.LastAttemptID,
		b.InFlightAttemptID,
		b.InFlightAssignmentID,
		b.InFlightGeneration,
		priorInputsRaw,
		historyRaw,
		leaseTimestamp(b.UpdatedAt),
	)
	return err
}

func (s *Store) GetSessionBinding(runID, logicalKey string) (*state.SessionBinding, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	row := s.db.QueryRow(`SELECT `+sessionBindingColumns+` FROM session_bindings WHERE run_id=? AND logical_key=?`, runID, logicalKey)
	b, err := scanSessionBindingRow(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

func (s *Store) ListSessionBindings(runID string) ([]state.SessionBinding, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	query := `SELECT ` + sessionBindingColumns + ` FROM session_bindings`
	var args []any
	if runID != "" {
		query += ` WHERE run_id=?`
		args = append(args, runID)
	}
	query += ` ORDER BY run_id, logical_key`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []state.SessionBinding
	for rows.Next() {
		b, scanErr := scanSessionBindingRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) SaveSessionBinding(binding state.SessionBinding) error {
	return s.saveSessionBinding(binding, nil, false)
}

func (s *Store) CompareAndSaveSessionBinding(binding state.SessionBinding, expected *state.SessionBinding) error {
	return s.saveSessionBinding(binding, expected, true)
}

func (s *Store) saveSessionBinding(binding state.SessionBinding, expected *state.SessionBinding, compare bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if compare {
		row := tx.QueryRow(`SELECT `+sessionBindingColumns+` FROM session_bindings WHERE run_id=? AND logical_key=?`, binding.RunID, binding.LogicalKey)
		current, err := scanSessionBindingRow(row)
		switch err {
		case nil:
			if !current.MatchesVersion(expected) {
				return state.ErrSessionBindingChanged
			}
		case sql.ErrNoRows:
			if expected != nil {
				return state.ErrSessionBindingChanged
			}
		default:
			return err
		}
	}
	if err := upsertSessionBindingTx(tx, binding); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ResetSessionBinding(runID, logicalKey, reason, operatorID string) (*state.SessionBinding, error) {
	if reason == "" {
		reason = "operator_reset"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	row := tx.QueryRow(`SELECT `+sessionBindingColumns+` FROM session_bindings WHERE run_id=? AND logical_key=?`, runID, logicalKey)
	b, err := scanSessionBindingRow(row)
	if err == sql.ErrNoRows {
		return nil, state.ErrSessionBindingNotFound
	}
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if b.InFlightAssignmentID != "" {
		var active int
		if err := tx.QueryRow(`SELECT count(*) FROM assignments WHERE assignment_id=? AND generation=?
			AND state='active' AND lease_until>?`, b.InFlightAssignmentID, b.InFlightGeneration, leaseTimestamp(now)).Scan(&active); err != nil {
			return nil, err
		}
		if active != 0 {
			return nil, state.ErrSessionBindingChanged
		}
	}
	prevGen := b.Generation
	b.InvalidatedGenerations = append(b.InvalidatedGenerations, state.SessionInvalidation{
		Generation:    prevGen,
		Reason:        reason,
		OperatorID:    operatorID,
		LastAttemptID: b.LastAttemptID,
		InvalidatedAt: now,
	})
	b.Generation = prevGen + 1
	b.State = state.SessionBindingPending
	b.Reason = reason
	b.Handle = nil
	b.OwnerWorker = ""
	b.OwnerEnvironment = ""
	b.RunnerVersion = ""
	b.LastCommittedTurn = 0
	b.InFlightAttemptID = ""
	b.InFlightAssignmentID = ""
	b.InFlightGeneration = 0
	b.PriorInputDigests = nil
	b.UpdatedAt = now
	if err := upsertSessionBindingTx(tx, b); err != nil {
		return nil, err
	}
	if err := appendEvent(tx, runID, state.EventSessionReset, logicalKey, map[string]any{
		"logicalKey":         logicalKey,
		"affinityId":         b.AffinityID,
		"previousGeneration": prevGen,
		"newGeneration":      b.Generation,
		"reason":             reason,
		"operatorId":         operatorID,
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &b, nil
}

const sessionReceiptColumns = `attempt_id,run_id,activation_id,logical_key,session_generation,turn_number,mode,assignment_id,assignment_generation,coordinator_epoch,worker_id,executor,handle_json,provider_completed,not_started,output_validated,output_digests_json,input_digests_json,accounting_hash,first_output_at,recorded_at`

func scanSessionReceiptRow(scanner interface{ Scan(...any) error }) (state.SessionTurnReceipt, error) {
	var r state.SessionTurnReceipt
	var handleRaw, outputDigestsRaw, inputDigestsRaw []byte
	var providerCompleted, notStarted, outputValidated int
	var firstOutputAt sql.NullString
	var recordedStr string
	err := scanner.Scan(
		&r.AttemptID,
		&r.RunID,
		&r.ActivationID,
		&r.LogicalKey,
		&r.SessionGeneration,
		&r.TurnNumber,
		&r.Mode,
		&r.AssignmentID,
		&r.AssignmentGeneration,
		&r.CoordinatorEpoch,
		&r.WorkerID,
		&r.Executor,
		&handleRaw,
		&providerCompleted,
		&notStarted,
		&outputValidated,
		&outputDigestsRaw,
		&inputDigestsRaw,
		&r.AccountingHash,
		&firstOutputAt,
		&recordedStr,
	)
	if err != nil {
		return state.SessionTurnReceipt{}, err
	}
	r.ProviderCompleted = providerCompleted != 0
	r.NotStarted = notStarted != 0
	r.OutputValidated = outputValidated != 0
	if len(handleRaw) > 0 {
		var h contract.SessionHandle
		if err := json.Unmarshal(handleRaw, &h); err != nil {
			return state.SessionTurnReceipt{}, err
		}
		r.Handle = &h
	}
	if len(outputDigestsRaw) > 0 {
		if err := json.Unmarshal(outputDigestsRaw, &r.OutputPortDigests); err != nil {
			return state.SessionTurnReceipt{}, err
		}
	}
	if len(inputDigestsRaw) > 0 {
		if err := json.Unmarshal(inputDigestsRaw, &r.InputDigests); err != nil {
			return state.SessionTurnReceipt{}, err
		}
	}
	if firstOutputAt.Valid && firstOutputAt.String != "" {
		if t, parseErr := time.Parse(time.RFC3339Nano, firstOutputAt.String); parseErr == nil {
			r.FirstOutputAt = &t
		}
	}
	if t, parseErr := time.Parse(time.RFC3339Nano, recordedStr); parseErr == nil {
		r.RecordedAt = t
	}
	return r, nil
}

func (s *Store) RecordSessionTurnReceipt(r state.SessionTurnReceipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := recordSessionTurnReceiptTx(tx, r); err != nil {
		return err
	}
	return tx.Commit()
}

func recordSessionTurnReceiptTx(tx *sql.Tx, r state.SessionTurnReceipt) error {
	if r.AttemptID == "" || r.RunID == "" {
		return fmt.Errorf("session turn receipt requires attemptId and runId")
	}
	if r.RecordedAt.IsZero() {
		r.RecordedAt = time.Now().UTC()
	}
	var err error

	row := tx.QueryRow(`SELECT `+sessionReceiptColumns+` FROM session_turn_receipts WHERE attempt_id=?`, r.AttemptID)
	existing, scanErr := scanSessionReceiptRow(row)
	if scanErr != nil && scanErr != sql.ErrNoRows {
		return scanErr
	}
	if scanErr == nil {
		if r.LogicalKey == "" {
			r.LogicalKey = existing.LogicalKey
		}
		if r.AssignmentGeneration == 0 {
			r.AssignmentID = existing.AssignmentID
			r.AssignmentGeneration = existing.AssignmentGeneration
			r.CoordinatorEpoch = existing.CoordinatorEpoch
		} else if existing.AssignmentGeneration > r.AssignmentGeneration {
			return fmt.Errorf("stale session turn receipt generation")
		}
		if existing.ProviderCompleted && !r.ProviderCompleted {
			return nil
		}
		if existing.Handle != nil && r.Handle != nil && !existing.Handle.Equal(*r.Handle) {
			return fmt.Errorf("conflicting session turn handles")
		}
		if r.OutputPortDigests == nil {
			r.OutputPortDigests = existing.OutputPortDigests
		}
		if r.InputDigests == nil {
			r.InputDigests = existing.InputDigests
		}
		if r.AccountingHash == "" {
			r.AccountingHash = existing.AccountingHash
		}
		r.OutputValidated = r.OutputValidated || existing.OutputValidated
	}

	var handleRaw, outputDigestsRaw, inputDigestsRaw []byte
	if r.Handle != nil {
		if handleRaw, err = json.Marshal(r.Handle); err != nil {
			return err
		}
	}
	if len(r.OutputPortDigests) > 0 {
		if outputDigestsRaw, err = json.Marshal(r.OutputPortDigests); err != nil {
			return err
		}
	}
	if len(r.InputDigests) > 0 {
		if inputDigestsRaw, err = json.Marshal(r.InputDigests); err != nil {
			return err
		}
	}
	var firstOutputStr any
	if r.FirstOutputAt != nil {
		firstOutputStr = leaseTimestamp(r.FirstOutputAt.UTC())
	}
	boolInt := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	_, err = tx.Exec(`
		INSERT INTO session_turn_receipts(`+sessionReceiptColumns+`)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(attempt_id) DO UPDATE SET
			logical_key=excluded.logical_key,
			session_generation=excluded.session_generation,
			turn_number=excluded.turn_number,
			mode=excluded.mode,
			assignment_id=excluded.assignment_id,
			assignment_generation=excluded.assignment_generation,
			coordinator_epoch=excluded.coordinator_epoch,
			worker_id=excluded.worker_id,
			executor=excluded.executor,
			handle_json=excluded.handle_json,
			provider_completed=excluded.provider_completed,
			not_started=excluded.not_started,
			output_validated=excluded.output_validated,
			output_digests_json=excluded.output_digests_json,
			input_digests_json=excluded.input_digests_json,
			accounting_hash=excluded.accounting_hash,
			first_output_at=COALESCE(excluded.first_output_at, session_turn_receipts.first_output_at),
			recorded_at=excluded.recorded_at
	`,
		r.AttemptID,
		r.RunID,
		r.ActivationID,
		r.LogicalKey,
		r.SessionGeneration,
		r.TurnNumber,
		r.Mode,
		r.AssignmentID,
		r.AssignmentGeneration,
		r.CoordinatorEpoch,
		r.WorkerID,
		r.Executor,
		handleRaw,
		boolInt(r.ProviderCompleted),
		boolInt(r.NotStarted),
		boolInt(r.OutputValidated),
		outputDigestsRaw,
		inputDigestsRaw,
		r.AccountingHash,
		firstOutputStr,
		leaseTimestamp(r.RecordedAt),
	)
	return err
}

func (s *Store) GetSessionTurnReceipt(attemptID string) (*state.SessionTurnReceipt, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	row := s.db.QueryRow(`SELECT `+sessionReceiptColumns+` FROM session_turn_receipts WHERE attempt_id=?`, attemptID)
	r, err := scanSessionReceiptRow(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (s *Store) ListSessionTurnReceipts(runID string) ([]state.SessionTurnReceipt, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	query := `SELECT ` + sessionReceiptColumns + ` FROM session_turn_receipts`
	var args []any
	if runID != "" {
		query += ` WHERE run_id=?`
		args = append(args, runID)
	}
	query += ` ORDER BY recorded_at, attempt_id`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []state.SessionTurnReceipt
	for rows.Next() {
		r, scanErr := scanSessionReceiptRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func reconcileSessionBindingTx(tx *sql.Tx, runID, attemptID string, r state.AttemptResolution, now time.Time) error {
	rows, err := tx.Query(`SELECT `+sessionBindingColumns+` FROM session_bindings WHERE run_id=? AND in_flight_attempt_id=?`, runID, attemptID)
	if err != nil {
		return err
	}
	var matched []state.SessionBinding
	for rows.Next() {
		b, scanErr := scanSessionBindingRow(rows)
		if scanErr != nil {
			rows.Close()
			return scanErr
		}
		matched = append(matched, b)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, b := range matched {
		if state.ApplyResolutionToSessionBinding(&b, attemptID, r, now) {
			if err := upsertSessionBindingTx(tx, b); err != nil {
				return err
			}
		}
	}
	return nil
}
