package sqlite

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/state"
)

var _ state.WorkerEnrollmentStore = (*Store)(nil)

func appendWorkerAuditTx(tx *sql.Tx, ts time.Time, eventType, workerID, enrollmentID, actorID string, details map[string]any) error {
	if details == nil {
		details = map[string]any{}
	}
	raw, err := json.Marshal(details)
	if err != nil {
		return err
	}
	_, err = tx.Exec(
		`INSERT INTO worker_audit_events(timestamp, event_type, worker_id, enrollment_id, actor_id, details_json) VALUES(?,?,?,?,?,?)`,
		leaseTimestamp(ts), eventType, workerID, enrollmentID, actorID, raw,
	)
	return err
}

func fenceWorkerActiveWorkTx(tx *sql.Tx, workerID string, now time.Time) error {
	if _, err := tx.Exec(
		`UPDATE dispatches SET state='uncertain' WHERE state='assigned' AND assignment_id IN (SELECT assignment_id FROM assignments WHERE worker_id=? AND state='active')`,
		workerID,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`UPDATE assignments SET state='uncertain', generation=generation+1 WHERE worker_id=? AND state='active'`,
		workerID,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`UPDATE assignment_artifact_uploads SET state='aborted', updated_at=? WHERE worker_id=? AND state IN ('reserved','staged')`,
		leaseTimestamp(now), workerID,
	); err != nil {
		return err
	}
	return recoverLostDispatches(tx)
}

func (s *Store) IssueWorkerEnrollment(
	enrollmentID, workerID, bootstrapHash, actorID string,
	authority state.WorkerAuthority,
	bootstrapExpiresAt, now time.Time,
	replaceExisting bool,
) (*state.WorkerEnrollment, error) {
	if enrollmentID == "" || workerID == "" || bootstrapHash == "" {
		return nil, fmt.Errorf("enrollmentId, workerId, and bootstrap verifier hash are required")
	}
	norm := authority.Normalized()
	authRaw, err := json.Marshal(norm)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var existingID string
	var existingRevoked int
	err = tx.QueryRow(`SELECT enrollment_id, revoked FROM worker_enrollments WHERE worker_id=?`, workerID).Scan(&existingID, &existingRevoked)
	if err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	if existingID != "" && !replaceExisting && existingRevoked == 0 {
		return nil, fmt.Errorf("%w: worker %q is already enrolled; set replaceExisting to re-enroll", state.ErrEnrollmentAlreadyRedeemed, workerID)
	}
	var enrollmentIDTaken bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM worker_enrollments WHERE enrollment_id=?)`, enrollmentID).Scan(&enrollmentIDTaken); err != nil {
		return nil, err
	}
	if enrollmentIDTaken {
		return nil, identity.ErrConflict
	}
	if existingID != "" {
		if err := fenceWorkerActiveWorkTx(tx, workerID, now); err != nil {
			return nil, err
		}
		// Reset instance & authority on existing workers row so old process cannot continue.
		if _, err := tx.Exec(`DELETE FROM workers WHERE id=?`, workerID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`DELETE FROM worker_revocations WHERE worker_id=?`, workerID); err != nil {
			return nil, err
		}
	}

	nowStr := leaseTimestamp(now)
	expStr := leaseTimestamp(bootstrapExpiresAt)
	if _, err := tx.Exec(
		`INSERT INTO worker_enrollments(
			enrollment_id, worker_id, bootstrap_verifier_hash, bootstrap_expires_at,
			redeemed_at, redemption_nonce_hash, credential_verifier_hash,
			previous_verifier_hash, previous_verifier_until, credential_expires_at,
			authority_json, revoked, revoked_at, revoke_reason, created_at, updated_at
		) VALUES(?,?,?,?,NULL,'','','',NULL,NULL,?,0,NULL,'',?,?)
		ON CONFLICT(worker_id) DO UPDATE SET
			enrollment_id=excluded.enrollment_id,
			bootstrap_verifier_hash=excluded.bootstrap_verifier_hash,
			bootstrap_expires_at=excluded.bootstrap_expires_at,
			redeemed_at=NULL,
			redemption_nonce_hash='',
			credential_verifier_hash='',
			previous_verifier_hash='',
			previous_verifier_until=NULL,
			credential_expires_at=NULL,
			authority_json=excluded.authority_json,
			revoked=0,
			revoked_at=NULL,
			revoke_reason='',
			updated_at=excluded.updated_at`,
		enrollmentID, workerID, bootstrapHash, expStr, authRaw, nowStr, nowStr,
	); err != nil {
		return nil, err
	}

	if err := appendWorkerAuditTx(tx, now, "worker.enrollment.issued", workerID, enrollmentID, actorID, map[string]any{
		"bootstrapExpiresAt":  bootstrapExpiresAt.UTC().Format(time.RFC3339),
		"maxCapacity":         norm.MaxCapacity,
		"allowedCapabilities": norm.AllowedCapabilities,
		"allowedWorkspaces":   norm.AllowedWorkspaces,
		"supervisorIsolation": norm.SupervisorIsolation,
		"replacedExisting":    existingID != "",
	}); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &state.WorkerEnrollment{
		EnrollmentID:       enrollmentID,
		WorkerID:           workerID,
		BootstrapExpiresAt: bootstrapExpiresAt,
		Authority:          norm,
		CreatedAt:          now,
		UpdatedAt:          now,
	}, nil
}

// RedeemWorkerEnrollment transactionally redeems a single-use bootstrap token
// into a scoped renewable worker credential. If the original HTTP response was
// lost, retrying within bootstrapExpiresAt with the identical recoveryNonceHash
// before any worker instance has registered safely rotates and returns a fresh
// credential for the same worker identity without creating duplicates.
func (s *Store) RedeemWorkerEnrollment(
	workerID, bootstrapHash, recoveryNonceHash, newCredHash string,
	credentialTTL time.Duration,
	now time.Time,
) (*state.WorkerEnrollment, bool, error) {
	if workerID == "" || bootstrapHash == "" || newCredHash == "" {
		return nil, false, state.ErrEnrollmentUnauthorized
	}
	if credentialTTL <= 0 {
		credentialTTL = 24 * time.Hour
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()

	var (
		rec                                    state.WorkerEnrollment
		storedBootHash, storedNonceHash, bExpS string
		redeemedNull                           sql.NullString
		authRaw                                []byte
		revokedInt                             int
		cStr                                   string
	)
	err = tx.QueryRow(
		`SELECT enrollment_id, worker_id, bootstrap_verifier_hash, bootstrap_expires_at, redeemed_at, redemption_nonce_hash, authority_json, revoked, created_at
		 FROM worker_enrollments WHERE worker_id=?`,
		workerID,
	).Scan(&rec.EnrollmentID, &rec.WorkerID, &storedBootHash, &bExpS, &redeemedNull, &storedNonceHash, &authRaw, &revokedInt, &cStr)
	if err == sql.ErrNoRows {
		return nil, false, state.ErrEnrollmentUnauthorized
	}
	if err != nil {
		return nil, false, err
	}
	if revokedInt != 0 {
		return nil, false, state.ErrEnrollmentRevoked
	}
	if !constantEqualHex(bootstrapHash, storedBootHash) {
		return nil, false, state.ErrEnrollmentUnauthorized
	}
	rec.BootstrapExpiresAt, _ = time.Parse(time.RFC3339Nano, bExpS)
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, cStr)
	if !now.Before(rec.BootstrapExpiresAt) {
		return nil, false, state.ErrEnrollmentExpired
	}
	if err := json.Unmarshal(authRaw, &rec.Authority); err != nil {
		return nil, false, err
	}

	recovered := false
	if redeemedNull.Valid && redeemedNull.String != "" {
		// Already redeemed once: allow ONLY explicit safe recovery when the caller
		// proves the identical client-generated recoveryNonce AND no worker instance
		// has registered yet!
		if recoveryNonceHash == "" || storedNonceHash == "" || !constantEqualHex(recoveryNonceHash, storedNonceHash) {
			return nil, false, state.ErrEnrollmentAlreadyRedeemed
		}
		var registeredCount int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM workers WHERE id=?`, workerID).Scan(&registeredCount); err != nil {
			return nil, false, err
		}
		if registeredCount > 0 {
			return nil, false, state.ErrEnrollmentAlreadyRedeemed
		}
		recovered = true
	}

	credExpires := now.Add(credentialTTL)
	nowStr := leaseTimestamp(now)
	credExpStr := leaseTimestamp(credExpires)
	// Clear bootstrap_verifier_hash once recoveryNonce is absent; when recoveryNonce
	// is supplied, keep bootstrap_verifier_hash only until bootstrap_expires_at or first RegisterWorker!
	nextBootHash := ""
	if recoveryNonceHash != "" {
		nextBootHash = storedBootHash
	}

	if _, err := tx.Exec(
		`UPDATE worker_enrollments
		 SET bootstrap_verifier_hash=?, redeemed_at=?, redemption_nonce_hash=?, credential_verifier_hash=?, previous_verifier_hash='', previous_verifier_until=NULL, credential_expires_at=?, updated_at=?
		 WHERE enrollment_id=?`,
		nextBootHash, nowStr, recoveryNonceHash, newCredHash, credExpStr, nowStr, rec.EnrollmentID,
	); err != nil {
		return nil, false, err
	}

	auditKind := "worker.enrollment.redeemed"
	if recovered {
		auditKind = "worker.enrollment.recovered"
	}
	if err := appendWorkerAuditTx(tx, now, auditKind, workerID, rec.EnrollmentID, "worker:"+workerID, map[string]any{
		"credentialExpiresAt": credExpires.UTC().Format(time.RFC3339),
		"recovered":           recovered,
	}); err != nil {
		return nil, false, err
	}

	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	rec.RedeemedAt = &now
	rec.CredentialExpiresAt = &credExpires
	rec.UpdatedAt = now
	return &rec, recovered, nil
}

func (s *Store) AuthenticateEnrolledWorker(credHash string, now time.Time) (*state.WorkerEnrollment, error) {
	if credHash == "" {
		return nil, state.ErrEnrollmentUnauthorized
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var (
		rec                                             state.WorkerEnrollment
		curHash, prevHash, bExpS, cStr, uStr            string
		redeemedNull, prevUntilNull, credExpNull, revAt sql.NullString
		authRaw                                         []byte
		revokedInt                                      int
	)
	err := s.db.QueryRow(
		`SELECT enrollment_id, worker_id, credential_verifier_hash, previous_verifier_hash, previous_verifier_until,
		        bootstrap_expires_at, redeemed_at, credential_expires_at, authority_json, revoked, revoked_at, revoke_reason, created_at, updated_at
		 FROM worker_enrollments
		 WHERE credential_verifier_hash=? OR (previous_verifier_hash=? AND previous_verifier_hash != '')`,
		credHash, credHash,
	).Scan(&rec.EnrollmentID, &rec.WorkerID, &curHash, &prevHash, &prevUntilNull, &bExpS, &redeemedNull, &credExpNull, &authRaw, &revokedInt, &revAt, &rec.RevokeReason, &cStr, &uStr)
	if err == sql.ErrNoRows {
		return nil, state.ErrEnrollmentUnauthorized
	}
	if err != nil {
		return nil, err
	}
	if revokedInt != 0 {
		return nil, state.ErrEnrollmentRevoked
	}
	var globalRevoked int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM worker_revocations WHERE worker_id=?`, rec.WorkerID).Scan(&globalRevoked); err == nil && globalRevoked > 0 {
		return nil, state.ErrEnrollmentRevoked
	}

	matchedCurrent := constantEqualHex(credHash, curHash)
	matchedPrev := false
	if !matchedCurrent && prevHash != "" && constantEqualHex(credHash, prevHash) && prevUntilNull.Valid {
		if prevUntil, pErr := time.Parse(time.RFC3339Nano, prevUntilNull.String); pErr == nil && now.Before(prevUntil) {
			matchedPrev = true
		}
	}
	if !matchedCurrent && !matchedPrev {
		return nil, state.ErrEnrollmentUnauthorized
	}
	if !credExpNull.Valid || credExpNull.String == "" {
		return nil, state.ErrEnrollmentExpired
	}
	credExp, err := time.Parse(time.RFC3339Nano, credExpNull.String)
	if err != nil || !now.Before(credExp) {
		return nil, state.ErrEnrollmentExpired
	}
	if err := json.Unmarshal(authRaw, &rec.Authority); err != nil {
		return nil, err
	}
	rec.Authority = rec.Authority.Normalized()
	rec.BootstrapExpiresAt, _ = time.Parse(time.RFC3339Nano, bExpS)
	if redeemedNull.Valid {
		t, _ := time.Parse(time.RFC3339Nano, redeemedNull.String)
		rec.RedeemedAt = &t
	}
	rec.CredentialExpiresAt = &credExp
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, cStr)
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, uStr)
	return &rec, nil
}

func (s *Store) RenewWorkerCredential(
	workerID, currentCredHash, newCredHash string,
	credentialTTL, overlapGrace time.Duration,
	now time.Time,
) (*state.WorkerEnrollment, error) {
	if workerID == "" || currentCredHash == "" || newCredHash == "" {
		return nil, state.ErrEnrollmentUnauthorized
	}
	if credentialTTL <= 0 {
		credentialTTL = 24 * time.Hour
	}
	if overlapGrace < 0 {
		overlapGrace = 0
	}
	if overlapGrace > 2*time.Minute {
		overlapGrace = 2 * time.Minute
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var (
		rec                      state.WorkerEnrollment
		curHash, bExpS, cStr     string
		redeemedNull, credExpStr sql.NullString
		authRaw                  []byte
		revokedInt               int
	)
	err = tx.QueryRow(
		`SELECT enrollment_id, worker_id, credential_verifier_hash, bootstrap_expires_at, redeemed_at, credential_expires_at, authority_json, revoked, created_at
		 FROM worker_enrollments WHERE worker_id=?`,
		workerID,
	).Scan(&rec.EnrollmentID, &rec.WorkerID, &curHash, &bExpS, &redeemedNull, &credExpStr, &authRaw, &revokedInt, &cStr)
	if err == sql.ErrNoRows {
		return nil, state.ErrEnrollmentUnauthorized
	}
	if err != nil {
		return nil, err
	}
	if revokedInt != 0 {
		return nil, state.ErrEnrollmentRevoked
	}
	if !constantEqualHex(currentCredHash, curHash) {
		return nil, state.ErrEnrollmentUnauthorized
	}
	if !credExpStr.Valid {
		return nil, state.ErrEnrollmentExpired
	}
	oldExp, err := time.Parse(time.RFC3339Nano, credExpStr.String)
	if err != nil || !now.Before(oldExp) {
		return nil, state.ErrEnrollmentExpired
	}
	if err := json.Unmarshal(authRaw, &rec.Authority); err != nil {
		return nil, err
	}
	rec.Authority = rec.Authority.Normalized()

	newExp := now.Add(credentialTTL)
	prevUntil := now.Add(overlapGrace)
	if oldExp.Before(prevUntil) {
		prevUntil = oldExp
	}
	nowStr := leaseTimestamp(now)
	if _, err := tx.Exec(
		`UPDATE worker_enrollments
		 SET bootstrap_verifier_hash='', redemption_nonce_hash='', previous_verifier_hash=?, previous_verifier_until=?, credential_verifier_hash=?, credential_expires_at=?, updated_at=?
		 WHERE enrollment_id=?`,
		curHash, leaseTimestamp(prevUntil), newCredHash, leaseTimestamp(newExp), nowStr, rec.EnrollmentID,
	); err != nil {
		return nil, err
	}
	if err := appendWorkerAuditTx(tx, now, "worker.credential.renewed", workerID, rec.EnrollmentID, "worker:"+workerID, map[string]any{
		"credentialExpiresAt": newExp.UTC().Format(time.RFC3339),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	rec.BootstrapExpiresAt, _ = time.Parse(time.RFC3339Nano, bExpS)
	if redeemedNull.Valid {
		t, _ := time.Parse(time.RFC3339Nano, redeemedNull.String)
		rec.RedeemedAt = &t
	}
	rec.CredentialExpiresAt = &newExp
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, cStr)
	rec.UpdatedAt = now
	return &rec, nil
}

func (s *Store) RevokeWorkerIdentity(workerID, actorID, reason string, now time.Time) error {
	if workerID == "" {
		return fmt.Errorf("workerId is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	nowStr := leaseTimestamp(now)
	var enrollmentID string
	_ = tx.QueryRow(`SELECT enrollment_id FROM worker_enrollments WHERE worker_id=?`, workerID).Scan(&enrollmentID)

	if _, err := tx.Exec(
		`UPDATE worker_enrollments
		 SET revoked=1, revoked_at=?, revoke_reason=?, bootstrap_verifier_hash='', redemption_nonce_hash='', updated_at=?
		 WHERE worker_id=?`,
		nowStr, reason, nowStr, workerID,
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO worker_revocations(worker_id, reason, revoked_at) VALUES(?,?,?)
		 ON CONFLICT(worker_id) DO UPDATE SET reason=excluded.reason, revoked_at=excluded.revoked_at`,
		workerID, reason, nowStr,
	); err != nil {
		return err
	}
	// Remove from live eligible workers and fence any active assignments immediately.
	if _, err := tx.Exec(`DELETE FROM workers WHERE id=?`, workerID); err != nil {
		return err
	}
	if err := fenceWorkerActiveWorkTx(tx, workerID, now); err != nil {
		return err
	}
	if err := appendWorkerAuditTx(tx, now, "worker.revoked", workerID, enrollmentID, actorID, map[string]any{
		"reason": reason,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) IsWorkerRevoked(workerID string) (bool, error) {
	if workerID == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM worker_revocations WHERE worker_id=?`, workerID).Scan(&count); err != nil {
		return false, err
	}
	if count > 0 {
		return true, nil
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM worker_enrollments WHERE worker_id=? AND revoked=1`, workerID).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *Store) ListWorkerEnrollments() ([]state.WorkerEnrollment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT enrollment_id, worker_id, bootstrap_expires_at, redeemed_at, credential_expires_at, authority_json, revoked, revoked_at, revoke_reason, created_at, updated_at
		 FROM worker_enrollments ORDER BY worker_id`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []state.WorkerEnrollment{}
	for rows.Next() {
		var (
			rec                          state.WorkerEnrollment
			bExpS, cStr, uStr            string
			redNull, credExpNull, revAtS sql.NullString
			authRaw                      []byte
			revokedInt                   int
		)
		if err := rows.Scan(&rec.EnrollmentID, &rec.WorkerID, &bExpS, &redNull, &credExpNull, &authRaw, &revokedInt, &revAtS, &rec.RevokeReason, &cStr, &uStr); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(authRaw, &rec.Authority)
		rec.Authority = rec.Authority.Normalized()
		rec.BootstrapExpiresAt, _ = time.Parse(time.RFC3339Nano, bExpS)
		if redNull.Valid && redNull.String != "" {
			t, _ := time.Parse(time.RFC3339Nano, redNull.String)
			rec.RedeemedAt = &t
		}
		if credExpNull.Valid && credExpNull.String != "" {
			t, _ := time.Parse(time.RFC3339Nano, credExpNull.String)
			rec.CredentialExpiresAt = &t
		}
		rec.Revoked = revokedInt != 0
		if revAtS.Valid && revAtS.String != "" {
			t, _ := time.Parse(time.RFC3339Nano, revAtS.String)
			rec.RevokedAt = &t
		}
		rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, cStr)
		rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, uStr)
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) ListWorkerAuditEvents(workerID string, limit int) ([]state.WorkerAuditEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows *sql.Rows
	var err error
	if workerID != "" {
		rows, err = s.db.Query(
			`SELECT id, timestamp, event_type, worker_id, enrollment_id, actor_id, details_json
			 FROM worker_audit_events WHERE worker_id=? ORDER BY id DESC LIMIT ?`,
			workerID, limit,
		)
	} else {
		rows, err = s.db.Query(
			`SELECT id, timestamp, event_type, worker_id, enrollment_id, actor_id, details_json
			 FROM worker_audit_events ORDER BY id DESC LIMIT ?`,
			limit,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []state.WorkerAuditEvent{}
	for rows.Next() {
		var ev state.WorkerAuditEvent
		var tsStr string
		var detailsRaw []byte
		if err := rows.Scan(&ev.ID, &tsStr, &ev.EventType, &ev.WorkerID, &ev.EnrollmentID, &ev.ActorID, &detailsRaw); err != nil {
			return nil, err
		}
		ev.Timestamp, _ = time.Parse(time.RFC3339Nano, tsStr)
		if len(detailsRaw) > 0 {
			_ = json.Unmarshal(detailsRaw, &ev.Details)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

func constantEqualHex(a, b string) bool {
	if a == "" || b == "" || len(a) != len(b) {
		return false
	}
	var diff byte
	for i := 0; i < len(a); i++ {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}
