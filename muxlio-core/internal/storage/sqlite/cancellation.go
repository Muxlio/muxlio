package sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/muxlio/muxlio-core/internal/coordinatorlog"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

// CancelRunWithWork atomically transitions a run to "cancelled" and fences all
// outstanding work in a single transaction. It is idempotent: if the run is
// already cancelled it re-applies fencing so a crash between the original
// state transition and work revocation is healed. Returns false when the
// current state does not permit cancellation.
func (s *Store) CancelRunWithWork(runID string, from []string) (bool, error) {
	return s.TransitionRunStateWithWork(runID, from, "cancelled")
}

func (s *Store) TransitionRunStateWithWork(runID string, from []string, next string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return false, errors.New("store closed")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Acquire the write lock before reading so a separate Store cannot commit
	// a claim or a completion between the read and the write-lock upgrade.
	if _, err := tx.Exec(`UPDATE runs SET state=state WHERE 0`); err != nil {
		return false, err
	}

	var current string
	if err := tx.QueryRow(`SELECT state FROM runs WHERE id=?`, runID).Scan(&current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("muxlio: run %q not found", runID)
		}
		return false, err
	}

	if current != next && state.IsTerminalState(current) {
		return false, nil
	}

	if current != next {
		allowed := false
		for _, f := range from {
			if current == f {
				allowed = true
				break
			}
		}
		if !allowed {
			return false, nil
		}
		if _, err := tx.Exec(`UPDATE runs SET state=?, updated_at=? WHERE id=?`, next, rfc3339(time.Now()), runID); err != nil {
			return false, err
		}
		if event := state.EventTypeForRunState(next); event != "" {
			if err := appendEvent(tx, runID, event, runID, nil); err != nil {
				return false, err
			}
		}
	}

	if err := cancelRunWorkTx(tx, runID, time.Now()); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if current != next {
		coordinatorlog.RunStateChanged(runID, current, next)
	}
	return true, nil
}

// CancelAttemptWork fences one attempt without revoking siblings or claiming
// that the worker process or its external effects have stopped.
func (s *Store) CancelAttemptWork(attemptID string) error {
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
	if err := prepareArtifactFenceTx(tx, "", attemptID, time.Now()); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE assignments SET state='cancelled',generation=generation+1 WHERE attempt_id=? AND state IN ('active','uncertain')`, attemptID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE dispatches SET state='cancelled' WHERE attempt_id=? AND state IN ('pending','assigned','uncertain')`, attemptID); err != nil {
		return err
	}
	return tx.Commit()
}

// FenceLostAttempt retires a lost assignment and saves the interruption in the
// same transaction. The saved result lets a restarted coordinator finish the
// old attempt without reusing its dispatch identity.
func (s *Store) FenceLostAttempt(attemptID string, epoch int64, result []byte) error {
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
	if err := checkCoordinatorEpoch(tx, epoch); err != nil {
		return err
	}
	var lost bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM assignments a JOIN dispatches d ON a.attempt_id=d.attempt_id
		WHERE a.attempt_id=? AND a.state='uncertain' AND d.state='uncertain'
		AND NOT EXISTS (SELECT 1 FROM session_turn_receipts WHERE attempt_id=a.attempt_id AND provider_completed=1))`, attemptID).Scan(&lost); err != nil || !lost {
		return err
	}
	if err := prepareArtifactFenceTx(tx, "", attemptID, time.Now()); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE assignments SET state='cancelled',generation=generation+1 WHERE attempt_id=?`, attemptID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE dispatches SET state='completed' WHERE attempt_id=? AND state='uncertain'`, attemptID); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO worker_results(attempt_id,result_json) VALUES(?,?)`, attemptID, result); err != nil {
		return err
	}
	return tx.Commit()
}

// ExpireQueuedAttempt serializes the queue timeout with admission and reports
// an expiry already recorded by an earlier coordinator.
func (s *Store) ExpireQueuedAttempt(attemptID string, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return false, errors.New("store closed")
	}
	var raw, dispatchState string
	err := s.db.QueryRow(`SELECT request_json,state FROM dispatches WHERE attempt_id=? AND state IN ('pending','queue_expired')`, attemptID).Scan(&raw, &dispatchState)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if dispatchState == "queue_expired" {
		return true, nil
	}
	var req workers.ExecuteRequest
	if err := decodePersistedValue(raw, &req); err != nil {
		return false, err
	}
	if req.ExecutionDeadline != nil || req.QueueDeadline == nil || now.Before(*req.QueueDeadline) {
		return false, nil
	}
	res, err := s.db.Exec(`UPDATE dispatches SET state='queue_expired' WHERE attempt_id=? AND state='pending'`, attemptID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ExpireExecutingAttempt fences a timed-out remote attempt even if the worker
// cannot interrupt its executor. Later completion remains diagnostic only.
func (s *Store) ExpireExecutingAttempt(attemptID string, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return false, errors.New("store closed")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var raw string
	err = tx.QueryRow(`SELECT request_json FROM dispatches WHERE attempt_id=? AND state IN ('assigned','uncertain','cancelled')`, attemptID).Scan(&raw)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var req workers.ExecuteRequest
	if err := decodePersistedValue(raw, &req); err != nil {
		return false, err
	}
	if req.ExecutionDeadline == nil || now.Before(*req.ExecutionDeadline) {
		return false, nil
	}
	res, err := tx.Exec(`UPDATE dispatches SET state='cancelled' WHERE attempt_id=? AND state IN ('assigned','uncertain')`, attemptID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		// A late completion already lost the deadline check and cancelled this
		// dispatch without storing a result. The waiter still has to observe
		// the timeout. A queued cancel does not use this path, so it cannot
		// become a retryable queue timeout.
		return true, nil
	}
	if err := prepareArtifactFenceTx(tx, "", attemptID, now); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`UPDATE assignments SET state='cancelled',generation=generation+1 WHERE attempt_id=? AND state IN ('active','uncertain')`, attemptID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// Cleanup state prevents a stale engine from enqueueing work after its fence.
const environmentWorkClosedSQL = `COALESCE((SELECT state IN ('cleaning_up','cleanup_pending','retaining','destroyed')
	FROM managed_environments WHERE run_id=d.run_id ORDER BY generation DESC LIMIT 1),0)`

func checkRunWorkOpen(tx *sql.Tx, runID string) error {
	var closed bool
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM runs WHERE id=d.run_id AND state IN ('cancelled','failed','succeeded'))
		OR `+environmentWorkClosedSQL+` FROM (SELECT ? AS run_id) d`, runID).Scan(&closed); err != nil {
		return err
	}
	if closed {
		return fmt.Errorf("muxlio: work is fenced for run %q", runID)
	}
	return nil
}

func reconcileFencedRunWork(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT d.run_id FROM (SELECT id AS run_id,state FROM runs) d WHERE d.state='cancelled' OR ` + environmentWorkClosedSQL)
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
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := cancelRunWorkTx(tx, id, time.Now()); err != nil {
			return err
		}
	}
	return nil
}
