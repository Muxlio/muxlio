package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
)

const (
	defaultBootstrapTTLSeconds  = 600       // 10 minutes
	maxBootstrapTTLSeconds      = 3600      // 1 hour
	defaultCredentialTTLSeconds = 86400     // 24 hours
	maxCredentialTTLSeconds     = 7 * 86400 // 7 days
	credentialOverlapGrace      = 30 * time.Second
)

type storeBoundRouter struct {
	http.Handler
	store state.Store
}

func (r storeBoundRouter) enrollmentStore() state.WorkerEnrollmentStore {
	if r.store == nil {
		return nil
	}
	es, _ := r.store.(state.WorkerEnrollmentStore)
	return es
}

func (r storeBoundRouter) principalAuthorityStore() state.PrincipalAuthorityStore {
	if r.store == nil {
		return nil
	}
	ps, _ := r.store.(state.PrincipalAuthorityStore)
	return ps
}

func hashWorkerBootstrapToken(tok string) string {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("muxlio-worker-bootstrap-v1:" + tok))
	return hex.EncodeToString(sum[:])
}

func hashWorkerCredential(tok string) string {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("muxlio-worker-credential-v1:" + tok))
	return hex.EncodeToString(sum[:])
}

func hashRecoveryNonce(nonce string) string {
	nonce = strings.TrimSpace(nonce)
	if nonce == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("muxlio-worker-recovery-v1:" + nonce))
	return hex.EncodeToString(sum[:])
}

func generateOpaqueSecret(prefix string) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf), nil
}

type issueWorkerEnrollmentRequest struct {
	WorkerID            string                `json:"workerId"`
	Authority           state.WorkerAuthority `json:"authority"`
	BootstrapTTLSeconds int                   `json:"bootstrapTtlSeconds,omitempty"`
	ReplaceExisting     bool                  `json:"replaceExisting,omitempty"`
}

type redeemWorkerEnrollmentRequest struct {
	WorkerID             string `json:"workerId"`
	BootstrapToken       string `json:"bootstrapToken,omitempty"`
	RecoveryNonce        string `json:"recoveryNonce,omitempty"`
	CredentialTTLSeconds int    `json:"credentialTtlSeconds,omitempty"`
}

type renewWorkerCredentialRequest struct {
	CredentialTTLSeconds int `json:"credentialTtlSeconds,omitempty"`
}

type revokeWorkerRequest struct {
	Reason string `json:"reason,omitempty"`
}

func registerWorkerEnrollmentRoutes(mux *http.ServeMux, store state.Store, workerProtocol http.Handler) {
	mux.HandleFunc("/v1/workers/enroll", func(w http.ResponseWriter, r *http.Request) {
		handleWorkerEnrollIssue(w, r, store)
	})
	mux.HandleFunc("/v1/workers/enroll/redeem", func(w http.ResponseWriter, r *http.Request) {
		handleWorkerEnrollRedeem(w, r, store)
	})
	mux.HandleFunc("/v1/workers/enrollments", func(w http.ResponseWriter, r *http.Request) {
		handleWorkerEnrollmentsList(w, r, store)
	})
	mux.HandleFunc("/v1/workers/audit", func(w http.ResponseWriter, r *http.Request) {
		handleWorkerAuditList(w, r, store)
	})

	mux.HandleFunc("/v1/workers/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/v1/workers/")
		parts := strings.Split(rest, "/")
		if len(parts) == 3 && parts[0] != "" && parts[1] == "credentials" && parts[2] == "renew" {
			handleWorkerCredentialRenew(w, r, store, parts[0])
			return
		}
		if len(parts) == 2 && parts[0] != "" && parts[1] == "revoke" {
			handleWorkerRevoke(w, r, store, parts[0])
			return
		}
		if workerProtocol != nil {
			workerProtocol.ServeHTTP(w, r)
			return
		}
		writeError(w, http.StatusServiceUnavailable, CodeWorkerProtocolError, "worker protocol is not configured")
	})
}

func requireEnrollmentStore(w http.ResponseWriter, store state.Store) (state.WorkerEnrollmentStore, bool) {
	es, ok := store.(state.WorkerEnrollmentStore)
	if !ok || es == nil {
		writeError(w, http.StatusServiceUnavailable, CodeWorkerProtocolError, "worker enrollment storage is not configured")
		return nil, false
	}
	return es, true
}

func validateWorkerAuthoritySpec(auth state.WorkerAuthority) error {
	if auth.MaxCapacity < 0 || auth.MaxCapacity > MaxWorkerCapacity {
		return fmt.Errorf("authority.maxCapacity must be between 0 and %d", MaxWorkerCapacity)
	}
	seen := make(map[string]bool, len(auth.AllowedCapabilities))
	for _, capName := range auth.AllowedCapabilities {
		trimmed := strings.TrimSpace(capName)
		if trimmed == "" || trimmed != capName {
			return errors.New("authority.allowedCapabilities entries must be non-empty trimmed capability names")
		}
		if seen[trimmed] {
			return errors.New("authority.allowedCapabilities must not contain duplicates")
		}
		seen[trimmed] = true
	}
	if auth.SupervisorIsolation != "" &&
		auth.SupervisorIsolation != state.SupervisorIsolationEnforced &&
		auth.SupervisorIsolation != state.SupervisorIsolationTrustedSandboxOnly {
		return fmt.Errorf("authority.supervisorIsolation must be %q or %q", state.SupervisorIsolationEnforced, state.SupervisorIsolationTrustedSandboxOnly)
	}
	return nil
}

func handleWorkerEnrollIssue(w http.ResponseWriter, r *http.Request, store state.Store) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
		return
	}
	caller := CallerFromRequest(r)
	if caller.ID != "" && !caller.IsAdmin && !caller.HasPermission("workers:admin") {
		writeError(w, http.StatusForbidden, CodeUnauthorized, "workers:admin permission is required to issue worker enrollments")
		return
	}
	es, ok := requireEnrollmentStore(w, store)
	if !ok {
		return
	}
	var req issueWorkerEnrollmentRequest
	if !decodeWorkerJSON(w, r, &req) {
		return
	}
	if err := ValidateWorkerID(req.WorkerID); err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRegistration, err.Error())
		return
	}
	if err := validateWorkerAuthoritySpec(req.Authority); err != nil {
		writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
		return
	}
	ttl := req.BootstrapTTLSeconds
	if ttl <= 0 {
		ttl = defaultBootstrapTTLSeconds
	}
	if ttl > maxBootstrapTTLSeconds {
		writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("bootstrapTtlSeconds must not exceed %d", maxBootstrapTTLSeconds))
		return
	}
	enrollmentID, err := generateOpaqueSecret("enr_")
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeCoordinatorError, "failed to generate enrollment identifier")
		return
	}
	enrollmentID = enrollmentID[:20]
	bootstrapToken, err := generateOpaqueSecret("muxlio_wboot_")
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeCoordinatorError, "failed to generate bootstrap token")
		return
	}
	now := time.Now().UTC()
	actor := caller.ID
	if actor == "" {
		actor = "operator"
	}
	rec, err := es.IssueWorkerEnrollment(
		enrollmentID,
		req.WorkerID,
		hashWorkerBootstrapToken(bootstrapToken),
		actor,
		req.Authority,
		now.Add(time.Duration(ttl)*time.Second),
		now,
		req.ReplaceExisting,
	)
	if err != nil {
		if errors.Is(err, state.ErrEnrollmentAlreadyRedeemed) {
			writeError(w, http.StatusConflict, CodeEnrollmentConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, CodeStoreError, "failed to persist worker enrollment")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{
		"enrollment":     rec,
		"bootstrapToken": bootstrapToken,
	})
}

func handleWorkerEnrollRedeem(w http.ResponseWriter, r *http.Request, store state.Store) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
		return
	}
	es, ok := requireEnrollmentStore(w, store)
	if !ok {
		return
	}
	var req redeemWorkerEnrollmentRequest
	if !decodeWorkerJSON(w, r, &req) {
		return
	}
	if err := ValidateWorkerID(req.WorkerID); err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRegistration, err.Error())
		return
	}
	bootTok := bearerCredential(r)
	if bootTok == "" {
		bootTok = strings.TrimSpace(req.BootstrapToken)
	}
	if bootTok == "" {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized, "bootstrap token is required")
		return
	}
	ttl := req.CredentialTTLSeconds
	if ttl <= 0 {
		ttl = defaultCredentialTTLSeconds
	}
	if ttl > maxCredentialTTLSeconds {
		writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("credentialTtlSeconds must not exceed %d", maxCredentialTTLSeconds))
		return
	}
	workerTok, err := generateOpaqueSecret("muxlio_wcred_")
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeCoordinatorError, "failed to generate worker credential")
		return
	}
	now := time.Now().UTC()
	rec, recovered, err := es.RedeemWorkerEnrollment(
		req.WorkerID,
		hashWorkerBootstrapToken(bootTok),
		hashRecoveryNonce(req.RecoveryNonce),
		hashWorkerCredential(workerTok),
		time.Duration(ttl)*time.Second,
		now,
	)
	if err != nil {
		switch {
		case errors.Is(err, state.ErrEnrollmentAlreadyRedeemed):
			writeError(w, http.StatusConflict, CodeEnrollmentConflict, err.Error())
		case errors.Is(err, state.ErrEnrollmentRevoked):
			writeError(w, http.StatusUnauthorized, CodeWorkerRevoked, err.Error())
		case errors.Is(err, state.ErrEnrollmentExpired), errors.Is(err, state.ErrEnrollmentUnauthorized):
			writeError(w, http.StatusUnauthorized, CodeUnauthorized, "invalid or expired worker bootstrap token")
		default:
			writeError(w, http.StatusInternalServerError, CodeStoreError, "failed to redeem worker enrollment")
		}
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var expiresAt string
	if rec.CredentialExpiresAt != nil {
		expiresAt = rec.CredentialExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enrollment":  rec,
		"workerToken": workerTok,
		"expiresAt":   expiresAt,
		"recovered":   recovered,
	})
}

func handleWorkerCredentialRenew(w http.ResponseWriter, r *http.Request, store state.Store, workerID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
		return
	}
	es, ok := requireEnrollmentStore(w, store)
	if !ok {
		return
	}
	if err := ValidateWorkerID(workerID); err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRegistration, err.Error())
		return
	}
	caller := CallerFromRequest(r)
	if caller.WorkerID != "" && caller.WorkerID != workerID {
		writeError(w, http.StatusForbidden, CodeUnauthorized, "worker credential cannot renew another workerId")
		return
	}
	curTok := bearerCredential(r)
	if curTok == "" {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized, "current worker credential is required")
		return
	}
	var req renewWorkerCredentialRequest
	if r.ContentLength != 0 {
		if !decodeWorkerJSON(w, r, &req) {
			return
		}
	}
	ttl := req.CredentialTTLSeconds
	if ttl <= 0 {
		ttl = defaultCredentialTTLSeconds
	}
	if ttl > maxCredentialTTLSeconds {
		writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("credentialTtlSeconds must not exceed %d", maxCredentialTTLSeconds))
		return
	}
	newTok, err := generateOpaqueSecret("muxlio_wcred_")
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeCoordinatorError, "failed to generate renewed worker credential")
		return
	}
	now := time.Now().UTC()
	rec, err := es.RenewWorkerCredential(
		workerID,
		hashWorkerCredential(curTok),
		hashWorkerCredential(newTok),
		time.Duration(ttl)*time.Second,
		credentialOverlapGrace,
		now,
	)
	if err != nil {
		switch {
		case errors.Is(err, state.ErrEnrollmentRevoked):
			writeError(w, http.StatusUnauthorized, CodeWorkerRevoked, err.Error())
		case errors.Is(err, state.ErrEnrollmentExpired), errors.Is(err, state.ErrEnrollmentUnauthorized):
			writeError(w, http.StatusUnauthorized, CodeUnauthorized, "invalid or expired worker credential")
		default:
			writeError(w, http.StatusInternalServerError, CodeStoreError, "failed to renew worker credential")
		}
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var expiresAt string
	if rec.CredentialExpiresAt != nil {
		expiresAt = rec.CredentialExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enrollment":  rec,
		"workerToken": newTok,
		"expiresAt":   expiresAt,
	})
}

func handleWorkerRevoke(w http.ResponseWriter, r *http.Request, store state.Store, workerID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use POST")
		return
	}
	caller := CallerFromRequest(r)
	if caller.ID != "" && !caller.IsAdmin && !caller.HasPermission("workers:admin") {
		writeError(w, http.StatusForbidden, CodeUnauthorized, "workers:admin permission is required to revoke workers")
		return
	}
	es, ok := requireEnrollmentStore(w, store)
	if !ok {
		return
	}
	if err := ValidateWorkerID(workerID); err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRegistration, err.Error())
		return
	}
	var req revokeWorkerRequest
	if r.ContentLength != 0 {
		if !decodeWorkerJSON(w, r, &req) {
			return
		}
	}
	actor := caller.ID
	if actor == "" {
		actor = "operator"
	}
	now := time.Now().UTC()
	if err := es.RevokeWorkerIdentity(workerID, actor, strings.TrimSpace(req.Reason), now); err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, "failed to revoke worker identity")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"workerId":  workerID,
		"revoked":   true,
		"revokedAt": now.Format(time.RFC3339Nano),
	})
}

func handleWorkerEnrollmentsList(w http.ResponseWriter, r *http.Request, store state.Store) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
		return
	}
	caller := CallerFromRequest(r)
	if caller.ID != "" && !caller.IsAdmin && !caller.HasPermission("workers:admin") && !caller.HasPermission("read") {
		writeError(w, http.StatusForbidden, CodeUnauthorized, "workers:admin or read permission is required")
		return
	}
	es, ok := requireEnrollmentStore(w, store)
	if !ok {
		return
	}
	list, err := es.ListWorkerEnrollments()
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enrollments": list})
}

func handleWorkerAuditList(w http.ResponseWriter, r *http.Request, store state.Store) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
		return
	}
	caller := CallerFromRequest(r)
	if caller.ID != "" && !caller.IsAdmin && !caller.HasPermission("workers:admin") && !caller.HasPermission("read") {
		writeError(w, http.StatusForbidden, CodeUnauthorized, "workers:admin or read permission is required")
		return
	}
	es, ok := requireEnrollmentStore(w, store)
	if !ok {
		return
	}
	limit := 100
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		if parsed, err := strconv.Atoi(rawLimit); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	events, err := es.ListWorkerAuditEvents(r.URL.Query().Get("workerId"), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}
