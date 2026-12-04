package sqlite

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
)

var _ state.AssignmentArtifactStore = (*Store)(nil)

func authorizedDispatchArtifacts(tx *sql.Tx, runID string, inputs map[string]any, liveCeiling *[]string) ([]string, error) {
	candidates := state.ArtifactDigests(inputs)
	if len(candidates) == 0 {
		return nil, nil
	}
	var callerID, authorityJSON, inputJSON string
	if err := tx.QueryRow(`SELECT COALESCE(caller_id,''),COALESCE(authority_json,''),COALESCE(input_json,'{}')
		FROM runs WHERE id=?`, runID).Scan(&callerID, &authorityJSON, &inputJSON); err != nil {
		return nil, err
	}
	approved := make(map[string]bool)
	if authorityJSON != "" {
		var authority state.ExecutionAuthority
		if err := json.Unmarshal([]byte(authorityJSON), &authority); err != nil {
			return nil, err
		}
		for _, digest := range authority.AllowedArtifactDigests {
			if liveCeiling == nil || slices.Contains(*liveCeiling, digest) {
				approved[digest] = true
			}
		}
	} else if !strings.HasPrefix(callerID, "trigger:") && !strings.HasPrefix(callerID, "schedule:") {
		var err error
		approved, err = state.ArtifactDigestsInJSON([]byte(inputJSON))
		if err != nil {
			return nil, err
		}
	}
	var allowed []string
	for digest := range candidates {
		if !approved[digest] {
			var produced bool
			if err := tx.QueryRow(`SELECT EXISTS(
				SELECT 1 FROM assignments a
				JOIN worker_results w ON w.attempt_id=a.attempt_id
				WHERE a.run_id=? AND a.state='succeeded'
				AND EXISTS(SELECT 1 FROM json_tree(w.result_json, '$.outputs') j WHERE j.key='digest' AND j.value=?)
			)`, runID, digest).Scan(&produced); err != nil {
				return nil, err
			}
			if !produced {
				continue
			}
		}
		allowed = append(allowed, digest)
	}
	sort.Strings(allowed)
	return allowed, nil
}

func verifyActiveAssignmentTx(tx *sql.Tx, scope state.AssignmentArtifactScope, now time.Time) (time.Time, string, string, error) {
	if !scope.Valid() {
		return time.Time{}, "", "", state.ErrArtifactUnauthorized
	}
	if err := checkCoordinatorEpoch(tx, scope.CoordinatorEpoch); err != nil {
		return time.Time{}, "", "", state.ErrArtifactStaleAssignment
	}
	var (
		runID, activationID, workerID, attemptID, status, leaseStr string
		generation, epoch                                          int64
	)
	err := tx.QueryRow(
		`SELECT run_id, activation_id, worker_id, attempt_id, generation, coordinator_epoch, state, lease_until FROM assignments WHERE assignment_id=?`,
		scope.AssignmentID,
	).Scan(&runID, &activationID, &workerID, &attemptID, &generation, &epoch, &status, &leaseStr)
	if err == sql.ErrNoRows {
		return time.Time{}, "", "", state.ErrArtifactUnauthorized
	}
	if err != nil {
		return time.Time{}, "", "", err
	}
	if workerID != scope.WorkerID {
		return time.Time{}, "", "", state.ErrArtifactUnauthorized
	}
	if (scope.RunID != "" && scope.RunID != runID) || (scope.ActivationID != "" && scope.ActivationID != activationID) {
		return time.Time{}, "", "", state.ErrArtifactUnauthorized
	}
	if attemptID != scope.AttemptID || generation != scope.Generation || epoch != scope.CoordinatorEpoch || status != "active" {
		return time.Time{}, "", "", state.ErrArtifactStaleAssignment
	}
	leaseUntil, parseErr := time.Parse(time.RFC3339Nano, leaseStr)
	if parseErr != nil || !now.Before(leaseUntil) {
		return time.Time{}, "", "", state.ErrArtifactStaleAssignment
	}
	var cancelled int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM runs WHERE id=? AND state='cancelled'`, runID).Scan(&cancelled); err != nil {
		return time.Time{}, "", "", err
	}
	if cancelled != 0 {
		return time.Time{}, "", "", state.ErrArtifactStaleAssignment
	}
	return leaseUntil, runID, activationID, nil
}

// AuthorizeAssignmentArtifactRead verifies active assignment fencing and ensures
// digest is referenced by the assignment's declared inputs (or was committed by
// this exact assignment generation). Unrelated digests return ErrArtifactUnauthorized
// without probing global CAS existence.
func (s *Store) AuthorizeAssignmentArtifactRead(scope state.AssignmentArtifactScope, digest string, now time.Time) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()

	leaseUntil, _, _, err := verifyActiveAssignmentTx(tx, scope, now)
	if err != nil {
		return time.Time{}, err
	}
	var requestJSON []byte
	if err := tx.QueryRow(`SELECT request_json FROM dispatches WHERE attempt_id=?`, scope.AttemptID).Scan(&requestJSON); err != nil {
		if err == sql.ErrNoRows {
			return time.Time{}, state.ErrArtifactUnauthorized
		}
		return time.Time{}, err
	}
	allowed := state.AssignmentArtifactInputs(requestJSON)
	if !allowed[digest] {
		var committed int
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM assignment_artifact_uploads WHERE assignment_id=? AND generation=? AND worker_id=? AND digest=? AND state='committed'`,
			scope.AssignmentID, scope.Generation, scope.WorkerID, digest,
		).Scan(&committed); err != nil {
			return time.Time{}, err
		}
		if committed == 0 {
			return time.Time{}, state.ErrArtifactUnauthorized
		}
	}
	grantExpiry := now.Add(state.DefaultAssignmentUploadGrantTTL)
	if leaseUntil.Before(grantExpiry) && leaseUntil.After(now.Add(15*time.Second)) {
		grantExpiry = leaseUntil
	}
	return grantExpiry, nil
}

// ReserveAssignmentArtifactUpload transactionally checks assignment fencing and
// aggregate byte/object quotas before authorizing an upload grant. Replayed
// declarations for the same (assignment_id, generation, digest) with matching
// declared_size are idempotent and do not double-count quota.
func (s *Store) ReserveAssignmentArtifactUpload(
	scope state.AssignmentArtifactScope,
	digest, mime, stageID, tokenHash string,
	declaredSize int64,
	quota state.AssignmentArtifactQuota,
	now time.Time,
) (*state.AssignmentArtifactUpload, error) {
	quota = quota.Normalized()
	if declaredSize < 0 || declaredSize > quota.MaxBytes {
		return nil, state.ErrArtifactQuotaExceeded
	}
	if stageID == "" || tokenHash == "" {
		return nil, fmt.Errorf("staging id and token hash are required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	_, runID, activationID, err := verifyActiveAssignmentTx(tx, scope, now)
	if err != nil {
		return nil, err
	}
	expiresAt := now.Add(quota.GrantTTL)
	nowStr := leaseTimestamp(now)
	expStr := leaseTimestamp(expiresAt)

	var (
		existingSize                       int64
		existingStage, existingState, cStr string
	)
	rowErr := tx.QueryRow(
		`SELECT declared_size, stage_id, state, created_at FROM assignment_artifact_uploads WHERE assignment_id=? AND generation=? AND digest=?`,
		scope.AssignmentID, scope.Generation, digest,
	).Scan(&existingSize, &existingStage, &existingState, &cStr)
	if rowErr != nil && rowErr != sql.ErrNoRows {
		return nil, rowErr
	}

	if rowErr == nil && existingState != "aborted" {
		if existingSize != declaredSize {
			return nil, state.ErrArtifactSizeConflict
		}
		// Idempotent replay on the same assignment generation: refresh token & expiry
		// without double counting object or byte quota!
		reuseStage := existingStage
		nextState := existingState
		cleaned := 0
		if existingState == "committed" {
			// Keep committed state while still allowing safe upload/finalize replay.
			reuseStage = stageID
			cleaned = 0
		}
		if reuseStage == "" {
			reuseStage = stageID
		}
		if _, err := tx.Exec(
			`UPDATE assignment_artifact_uploads SET stage_id=?, upload_token_hash=?, mime=CASE WHEN ? != '' THEN ? ELSE mime END, staging_cleaned=?, expires_at=?, updated_at=? WHERE assignment_id=? AND generation=? AND digest=?`,
			reuseStage, tokenHash, mime, mime, cleaned, expStr, nowStr, scope.AssignmentID, scope.Generation, digest,
		); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		createdAt, _ := time.Parse(time.RFC3339Nano, cStr)
		return &state.AssignmentArtifactUpload{
			AssignmentID:     scope.AssignmentID,
			AttemptID:        scope.AttemptID,
			RunID:            runID,
			ActivationID:     activationID,
			WorkerID:         scope.WorkerID,
			Generation:       scope.Generation,
			CoordinatorEpoch: scope.CoordinatorEpoch,
			Digest:           digest,
			DeclaredSize:     declaredSize,
			Mime:             mime,
			StageID:          reuseStage,
			State:            nextState,
			ExpiresAt:        expiresAt,
			CreatedAt:        createdAt,
			UpdatedAt:        now,
		}, nil
	}

	var usedObjects int
	var usedBytes int64
	if err := tx.QueryRow(
		`SELECT COUNT(*), COALESCE(SUM(declared_size), 0) FROM assignment_artifact_uploads WHERE assignment_id=? AND generation=? AND state != 'aborted'`,
		scope.AssignmentID, scope.Generation,
	).Scan(&usedObjects, &usedBytes); err != nil {
		return nil, err
	}
	if usedObjects+1 > quota.MaxObjects || usedBytes+declaredSize > quota.MaxBytes {
		return nil, state.ErrArtifactQuotaExceeded
	}

	if _, err := tx.Exec(
		`INSERT INTO assignment_artifact_uploads(assignment_id, attempt_id, run_id, activation_id, worker_id, generation, coordinator_epoch, digest, declared_size, mime, stage_id, upload_token_hash, state, staging_cleaned, expires_at, created_at, updated_at)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,'reserved',0,?,?,?)
		 ON CONFLICT(assignment_id, generation, digest) DO UPDATE SET
		   attempt_id=excluded.attempt_id,
		   run_id=excluded.run_id,
		   activation_id=excluded.activation_id,
		   worker_id=excluded.worker_id,
		   coordinator_epoch=excluded.coordinator_epoch,
		   declared_size=excluded.declared_size,
		   mime=excluded.mime,
		   stage_id=excluded.stage_id,
		   upload_token_hash=excluded.upload_token_hash,
		   state='reserved',
		   staging_cleaned=0,
		   expires_at=excluded.expires_at,
		   updated_at=excluded.updated_at`,
		scope.AssignmentID, scope.AttemptID, runID, activationID, scope.WorkerID, scope.Generation, scope.CoordinatorEpoch,
		digest, declaredSize, mime, stageID, tokenHash, expStr, nowStr, nowStr,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &state.AssignmentArtifactUpload{
		AssignmentID:     scope.AssignmentID,
		AttemptID:        scope.AttemptID,
		RunID:            runID,
		ActivationID:     activationID,
		WorkerID:         scope.WorkerID,
		Generation:       scope.Generation,
		CoordinatorEpoch: scope.CoordinatorEpoch,
		Digest:           digest,
		DeclaredSize:     declaredSize,
		Mime:             mime,
		StageID:          stageID,
		State:            "reserved",
		ExpiresAt:        expiresAt,
		CreatedAt:        now,
		UpdatedAt:        now,
	}, nil
}

// Preserve uploads for the exact managed assignment generations being fenced.
func prepareArtifactFenceTx(tx *sql.Tx, runID, attemptID string, now time.Time) error {
	nowStr := leaseTimestamp(now)
	rows, err := tx.Query(`SELECT u.assignment_id, u.generation, u.run_id, u.activation_id, u.attempt_id,
		u.digest, u.mime, u.declared_size, u.state, e.artifact_transfer_grace_seconds,
		CASE WHEN u.state='committed' THEN EXISTS(
		  SELECT 1 FROM events ev WHERE ev.run_id=u.run_id AND ev.subject_id=u.attempt_id
		  AND ev.type=? AND json_extract(ev.payload_json, '$.snapshot.digest')=u.digest) ELSE 0 END
		FROM assignment_artifact_uploads u
		JOIN assignments a ON a.assignment_id=u.assignment_id AND a.worker_id=u.worker_id
		  AND a.run_id=u.run_id AND a.activation_id=u.activation_id AND a.attempt_id=u.attempt_id
		  AND a.generation=u.generation AND a.coordinator_epoch=u.coordinator_epoch
		JOIN managed_environments e ON e.id=(
		  SELECT latest.id FROM managed_environments latest
		  WHERE latest.run_id=u.run_id AND latest.worker_id=u.worker_id
		    AND latest.state IN ('ready','cleaning_up','cleanup_pending','retaining')
		  ORDER BY latest.generation DESC LIMIT 1)
		WHERE (?='' OR u.run_id=?) AND (?='' OR u.attempt_id=?) AND a.state IN ('active','uncertain')
		  AND (u.state='committed' OR (u.state IN ('reserved','staged') AND u.drain_until IS NULL
		    AND u.expires_at>? AND e.artifact_transfer_grace_seconds>0 AND a.state='active' AND a.lease_until>?))`,
		state.EventArtifactSnapshot, runID, runID, attemptID, attemptID, nowStr, nowStr)
	if err != nil {
		return err
	}
	type fencedUpload struct {
		state.AssignmentArtifactUpload
		hasSnapshot  bool
		graceSeconds int
	}
	var uploads []fencedUpload
	for rows.Next() {
		var upload fencedUpload
		if err := rows.Scan(&upload.AssignmentID, &upload.Generation, &upload.RunID, &upload.ActivationID,
			&upload.AttemptID, &upload.Digest, &upload.Mime, &upload.DeclaredSize, &upload.State, &upload.graceSeconds,
			&upload.hasSnapshot); err != nil {
			rows.Close()
			return err
		}
		uploads = append(uploads, upload)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}

	for _, upload := range uploads {
		if upload.State == "committed" {
			if !upload.hasSnapshot {
				if err := appendRetainedArtifact(tx, &upload.AssignmentArtifactUpload); err != nil {
					return err
				}
			}
			_, err = tx.Exec(`UPDATE assignment_artifact_uploads SET state='retained', updated_at=?
				WHERE assignment_id=? AND generation=? AND digest=?`, nowStr, upload.AssignmentID, upload.Generation, upload.Digest)
		} else {
			deadline := leaseTimestamp(now.Add(time.Duration(upload.graceSeconds) * time.Second))
			_, err = tx.Exec(`UPDATE assignment_artifact_uploads SET drain_until=MIN(expires_at, ?)
				WHERE assignment_id=? AND generation=? AND digest=?`, deadline, upload.AssignmentID, upload.Generation, upload.Digest)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func appendRetainedArtifact(tx *sql.Tx, rec *state.AssignmentArtifactUpload) error {
	return appendEvent(tx, rec.RunID, state.EventArtifactSnapshot, rec.AttemptID, map[string]any{
		"activationId": rec.ActivationID, "attemptId": rec.AttemptID, "retainedDuringCleanup": true,
		"snapshot": state.ArtifactSnapshot{Name: rec.Digest, Digest: rec.Digest, Mime: rec.Mime, Size: rec.DeclaredSize},
	})
}

func verifyArtifactUploadTx(tx *sql.Tx, scope state.AssignmentArtifactScope, rec *state.AssignmentArtifactUpload, now time.Time) (bool, error) {
	if (scope.RunID != "" && scope.RunID != rec.RunID) || (scope.ActivationID != "" && scope.ActivationID != rec.ActivationID) {
		return false, state.ErrArtifactUnauthorized
	}
	if _, _, _, err := verifyActiveAssignmentTx(tx, scope, now); err != state.ErrArtifactStaleAssignment {
		return false, err
	}
	var permitted bool
	err := tx.QueryRow(`SELECT EXISTS(
		SELECT 1 FROM assignment_artifact_uploads u JOIN assignments a ON a.assignment_id=u.assignment_id
		WHERE u.assignment_id=? AND u.generation=? AND u.digest=? AND u.drain_until>?
		  AND a.state IN ('cancelled','failed') AND a.generation=u.generation+1
		  AND a.worker_id=u.worker_id AND a.attempt_id=u.attempt_id AND a.coordinator_epoch=u.coordinator_epoch
	)`, scope.AssignmentID, scope.Generation, rec.Digest, leaseTimestamp(now)).Scan(&permitted)
	if err != nil {
		return false, err
	}
	if !permitted {
		return false, state.ErrArtifactStaleAssignment
	}
	return true, nil
}

// MarkAssignmentArtifactStaged validates grant token, expiry, size, and active
// assignment fencing before accepting proxy-staged bytes.
func (s *Store) MarkAssignmentArtifactStaged(
	scope state.AssignmentArtifactScope,
	digest, tokenHash string,
	actualSize int64,
	now time.Time,
) (*state.AssignmentArtifactUpload, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rec, err := loadAssignmentUploadTx(tx, scope, digest)
	if err != nil {
		return nil, artifactUploadLookupError(tx, scope, now, err)
	}
	if _, err := verifyArtifactUploadTx(tx, scope, rec, now); err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(tokenHash), []byte(rec.TokenHash)) != 1 || !now.Before(rec.ExpiresAt) || rec.State == "aborted" {
		return nil, state.ErrArtifactGrantExpired
	}
	if actualSize >= 0 && actualSize != rec.DeclaredSize {
		return nil, state.ErrArtifactSizeConflict
	}
	nextState := "staged"
	if rec.State == "committed" || rec.State == "retained" {
		nextState = rec.State
	}
	if _, err := tx.Exec(
		`UPDATE assignment_artifact_uploads SET state=?, updated_at=? WHERE assignment_id=? AND generation=? AND digest=?`,
		nextState, leaseTimestamp(now), scope.AssignmentID, scope.Generation, digest,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	rec.State = nextState
	rec.UpdatedAt = now
	return rec, nil
}

// FinalizeAssignmentArtifactUpload verifies the grant, promotes the staged object
// without holding the store lock, and checks the fence again before committing it.
func (s *Store) FinalizeAssignmentArtifactUpload(
	scope state.AssignmentArtifactScope,
	digest, tokenHash string,
	promote func(stageID string, declaredSize int64, mime string) error,
	now time.Time,
) (*state.AssignmentArtifactUpload, error) {
	started := time.Now()
	before, err := s.checkArtifactFinalization(scope, digest, tokenHash, now, nil)
	if err != nil || before.State == "committed" || before.State == "retained" {
		return before, err
	}
	if promote != nil {
		if err := promote(before.StageID, before.DeclaredSize, before.Mime); err != nil {
			return nil, err
		}
	}
	return s.checkArtifactFinalization(scope, digest, tokenHash, now.Add(time.Since(started)), before)
}

func (s *Store) checkArtifactFinalization(scope state.AssignmentArtifactScope, digest, tokenHash string, now time.Time, promoted *state.AssignmentArtifactUpload) (*state.AssignmentArtifactUpload, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rec, err := loadAssignmentUploadTx(tx, scope, digest)
	if err != nil {
		return nil, artifactUploadLookupError(tx, scope, now, err)
	}
	draining, err := verifyArtifactUploadTx(tx, scope, rec, now)
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(tokenHash), []byte(rec.TokenHash)) != 1 || !now.Before(rec.ExpiresAt) || rec.State == "aborted" {
		return nil, state.ErrArtifactGrantExpired
	}
	if promoted == nil || rec.State == "committed" || rec.State == "retained" {
		return rec, nil
	}
	if rec.StageID != promoted.StageID || rec.DeclaredSize != promoted.DeclaredSize {
		return nil, state.ErrArtifactGrantExpired
	}
	nextState := "committed"
	if draining {
		nextState = "retained"
		if err := appendRetainedArtifact(tx, rec); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(
		`UPDATE assignment_artifact_uploads SET state=?, updated_at=? WHERE assignment_id=? AND generation=? AND digest=?`,
		nextState, leaseTimestamp(now), scope.AssignmentID, scope.Generation, digest,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	rec.State = nextState
	rec.UpdatedAt = now
	return rec, nil
}

func artifactUploadLookupError(tx *sql.Tx, scope state.AssignmentArtifactScope, now time.Time, lookupErr error) error {
	if lookupErr == state.ErrArtifactGrantExpired {
		if _, _, _, err := verifyActiveAssignmentTx(tx, scope, now); err != nil {
			return err
		}
	}
	return lookupErr
}

func loadAssignmentUploadTx(tx *sql.Tx, scope state.AssignmentArtifactScope, digest string) (*state.AssignmentArtifactUpload, error) {
	var (
		rec                state.AssignmentArtifactUpload
		expStr, cStr, uStr string
	)
	err := tx.QueryRow(
		`SELECT assignment_id, attempt_id, run_id, activation_id, worker_id, generation, coordinator_epoch, digest, declared_size, mime, stage_id, upload_token_hash, state, expires_at, created_at, updated_at
		 FROM assignment_artifact_uploads WHERE assignment_id=? AND generation=? AND digest=?`,
		scope.AssignmentID, scope.Generation, digest,
	).Scan(&rec.AssignmentID, &rec.AttemptID, &rec.RunID, &rec.ActivationID, &rec.WorkerID, &rec.Generation, &rec.CoordinatorEpoch, &rec.Digest, &rec.DeclaredSize, &rec.Mime, &rec.StageID, &rec.TokenHash, &rec.State, &expStr, &cStr, &uStr)
	if err == sql.ErrNoRows {
		return nil, state.ErrArtifactGrantExpired
	}
	if err != nil {
		return nil, err
	}
	if rec.WorkerID != scope.WorkerID {
		return nil, state.ErrArtifactUnauthorized
	}
	if rec.AttemptID != scope.AttemptID || rec.CoordinatorEpoch != scope.CoordinatorEpoch {
		return &rec, state.ErrArtifactStaleAssignment
	}
	rec.ExpiresAt, _ = time.Parse(time.RFC3339Nano, expStr)
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, cStr)
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, uStr)
	return &rec, nil
}

// VerifyAssignmentCommittedArtifacts ensures every artifact digest published by
// a scoped worker on snapshot or completion was either committed by this exact
// assignment generation or authorized in its input references.
func (s *Store) VerifyAssignmentCommittedArtifacts(workerID, assignmentID string, generation int64, digests []string) error {
	if len(digests) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var attemptID string
	var requestJSON []byte
	if err := tx.QueryRow(
		`SELECT a.attempt_id, d.request_json FROM assignments a JOIN dispatches d ON d.attempt_id=a.attempt_id WHERE a.assignment_id=? AND a.worker_id=? AND (a.generation=? OR (a.generation=?+1 AND a.state IN ('uncertain','cancelled','failed')))`,
		assignmentID, workerID, generation, generation,
	).Scan(&attemptID, &requestJSON); err != nil {
		if err == sql.ErrNoRows {
			return state.ErrArtifactStaleAssignment
		}
		return err
	}
	allowedInputs := state.AssignmentArtifactInputs(requestJSON)

	rows, err := tx.Query(
		`SELECT digest FROM assignment_artifact_uploads WHERE assignment_id=? AND generation=? AND worker_id=? AND state='committed'`,
		assignmentID, generation, workerID,
	)
	if err != nil {
		return err
	}
	committed := make(map[string]bool)
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			rows.Close()
			return err
		}
		committed[d] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, d := range digests {
		if !committed[d] && !allowedInputs[d] {
			return fmt.Errorf("%w: %s was not uploaded under assignment %s generation %d", state.ErrArtifactUnauthorized, d, assignmentID, generation)
		}
	}
	return nil
}

// ReconcileIncompleteArtifactTransfers aborts expired/orphaned uploads and returns
// staging object IDs that still require deletion from the artifact driver.
func (s *Store) ReconcileIncompleteArtifactTransfers(now time.Time) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	nowStr := leaseTimestamp(now)
	if _, err := tx.Exec(
		`UPDATE assignment_artifact_uploads SET state='aborted', updated_at=?
		 WHERE state IN ('reserved','staged') AND (drain_until IS NULL OR drain_until<=?) AND (
		   drain_until IS NOT NULL OR expires_at <= ?
		   OR coordinator_epoch != COALESCE((SELECT value FROM coordinator_meta WHERE key='epoch'), 0)
		   OR NOT EXISTS (
		     SELECT 1 FROM assignments a
		     WHERE a.assignment_id = assignment_artifact_uploads.assignment_id
		       AND a.generation = assignment_artifact_uploads.generation
		       AND a.worker_id = assignment_artifact_uploads.worker_id
		       AND a.state = 'active'
		       AND a.lease_until > ?
		   )
		 )`,
		nowStr, nowStr, nowStr, nowStr,
	); err != nil {
		return nil, err
	}

	rows, err := tx.Query(`SELECT stage_id FROM assignment_artifact_uploads
		WHERE (state='aborted' OR (state IN ('committed','retained') AND expires_at <= ?))
		  AND staging_cleaned=0 AND stage_id != '' LIMIT 256`, nowStr)
	if err != nil {
		return nil, err
	}
	var stageIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		stageIDs = append(stageIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return stageIDs, nil
}

func (s *Store) ConfirmArtifactStagingCleaned(stageID string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE assignment_artifact_uploads SET staging_cleaned=1
		WHERE stage_id=? AND (state='aborted' OR (state IN ('committed','retained') AND expires_at <= ?))`, stageID, leaseTimestamp(now))
	return err
}

// ArtifactDrainStatus reports outstanding and lost uploads for the managed worker.
func (s *Store) ArtifactDrainStatus(runID, workerID string, now time.Time, force bool) (time.Time, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var deadline sql.NullString
	var lost bool
	nowStr := leaseTimestamp(now)
	if force {
		if _, err := s.db.Exec(`UPDATE assignment_artifact_uploads SET state='aborted', updated_at=?
			WHERE run_id=? AND worker_id=? AND drain_until IS NOT NULL AND state IN ('reserved','staged')`, nowStr, runID, workerID); err != nil {
			return time.Time{}, false, err
		}
	}
	err := s.db.QueryRow(`SELECT MAX(CASE WHEN state IN ('reserved','staged') AND drain_until>? THEN drain_until END),
		COALESCE(MAX(state='aborted' OR (state IN ('reserved','staged') AND (drain_until IS NULL OR drain_until<=?))),0)
		FROM assignment_artifact_uploads WHERE run_id=? AND worker_id=?`, nowStr, nowStr, runID, workerID).Scan(&deadline, &lost)
	if err != nil || !deadline.Valid {
		return time.Time{}, lost, err
	}
	until, err := time.Parse(time.RFC3339Nano, deadline.String)
	return until, lost, err
}
