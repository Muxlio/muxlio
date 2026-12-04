package sqlite

import (
	"database/sql"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
)

// Archive displaced scheduling rows in the write transaction that replaces
// them. The request moves with the dispatch so late receipts can still be
// validated against the original envelope.
func installAttemptHistory(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS dispatch_history (
			assignment_id TEXT NOT NULL, attempt_id TEXT NOT NULL, run_id TEXT NOT NULL,
			activation_id TEXT NOT NULL, executor TEXT NOT NULL, request_json TEXT NOT NULL,
			state TEXT NOT NULL, PRIMARY KEY (assignment_id,attempt_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_dispatch_history_attempt ON dispatch_history(attempt_id)`,
		`CREATE TABLE IF NOT EXISTS assignment_history (
			assignment_id TEXT NOT NULL, attempt_id TEXT NOT NULL, run_id TEXT NOT NULL,
			activation_id TEXT NOT NULL, worker_id TEXT NOT NULL, generation INTEGER NOT NULL,
			coordinator_epoch INTEGER NOT NULL, lease_until TEXT NOT NULL, state TEXT NOT NULL,
			PRIMARY KEY (assignment_id,attempt_id,generation)
		)`,
		`CREATE TRIGGER IF NOT EXISTS archive_deleted_dispatch BEFORE DELETE ON dispatches BEGIN
			INSERT OR IGNORE INTO dispatch_history SELECT OLD.assignment_id,OLD.attempt_id,OLD.run_id,
				OLD.activation_id,OLD.executor,OLD.request_json,OLD.state;
		END`,
		`CREATE TRIGGER IF NOT EXISTS archive_replaced_dispatch BEFORE UPDATE ON dispatches
			WHEN OLD.attempt_id<>NEW.attempt_id OR OLD.assignment_id<>NEW.assignment_id BEGIN
			INSERT OR IGNORE INTO dispatch_history SELECT OLD.assignment_id,OLD.attempt_id,OLD.run_id,
				OLD.activation_id,OLD.executor,OLD.request_json,OLD.state;
		END`,
		`CREATE TRIGGER IF NOT EXISTS archive_replaced_assignment BEFORE UPDATE ON assignments
			WHEN OLD.assignment_id<>'' AND OLD.generation<>NEW.generation BEGIN
			INSERT OR IGNORE INTO assignment_history SELECT OLD.assignment_id,OLD.attempt_id,OLD.run_id,
				OLD.activation_id,OLD.worker_id,OLD.generation,OLD.coordinator_epoch,OLD.lease_until,OLD.state;
		END`,
		`CREATE INDEX IF NOT EXISTS idx_log_chunks_attempt ON log_chunks(run_id,attempt_id,activation_id,stream,seq)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LookupCompletionAssignment can recognize a retired worker for receipt replay.
// Lease and progress checks continue to use only the scheduling tables.
func (s *Store) LookupCompletionAssignment(identity state.Assignment) (*state.Assignment, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var a state.Assignment
	var lease string
	var retired bool
	err := s.db.QueryRow(`SELECT run_id,activation_id,worker_id,generation,lease_until,state,assignment_id,attempt_id,coordinator_epoch,
		NOT current OR EXISTS (SELECT 1 FROM dispatch_history h WHERE h.assignment_id=x.assignment_id AND h.attempt_id=x.attempt_id)
		FROM (
			SELECT activation_id,run_id,worker_id,generation,lease_until,state,assignment_id,attempt_id,coordinator_epoch,1 AS current FROM assignments
			UNION ALL
			SELECT activation_id,run_id,worker_id,generation,lease_until,state,assignment_id,attempt_id,coordinator_epoch,0 FROM assignment_history
		) x WHERE run_id=? AND activation_id=? AND worker_id=? AND assignment_id=? AND attempt_id=? AND coordinator_epoch=?
		AND (generation=? OR (current AND generation=? AND state IN ('uncertain','cancelled','failed')))
		ORDER BY current DESC LIMIT 1`,
		identity.RunID, identity.ActivationID, identity.WorkerID, identity.AssignmentID, identity.AttemptID, identity.CoordinatorEpoch,
		identity.Generation, identity.Generation+1).
		Scan(&a.RunID, &a.ActivationID, &a.WorkerID, &a.Generation, &lease, &a.State, &a.AssignmentID, &a.AttemptID, &a.CoordinatorEpoch, &retired)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	a.LeaseUntil, _ = time.Parse(time.RFC3339Nano, lease)
	return &a, retired, nil
}

func (s *Store) ArchivedAssignmentRequest(identity state.Assignment) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var raw []byte
	err := s.db.QueryRow(`SELECT request_json FROM dispatch_history WHERE assignment_id=? AND attempt_id=? AND run_id=? AND activation_id=?`,
		identity.AssignmentID, identity.AttemptID, identity.RunID, identity.ActivationID).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return raw, err
}
