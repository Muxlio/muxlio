package state

import (
	"errors"
	"strings"
	"time"
)

const (
	SupervisorIsolationEnforced           = "enforced"
	SupervisorIsolationTrustedSandboxOnly = "trusted-sandbox-only"
	SupervisorIsolationLabel              = "muxlio.dev/supervisor-isolation"
	sessionEnvironmentLabelConst          = "muxlio.dev/session-environment"
	workspaceIdentityPrefixConst          = "muxlio.dev/workspace-id/"
	workspaceDigestPrefixConst            = "muxlio.dev/workspace-digest/"
)

var (
	ErrEnrollmentNotFound        = errors.New("worker enrollment not found")
	ErrEnrollmentAlreadyRedeemed = errors.New("worker bootstrap credential has already been redeemed")
	ErrEnrollmentExpired         = errors.New("worker bootstrap or scoped credential has expired")
	ErrEnrollmentRevoked         = errors.New("worker identity has been revoked")
	ErrEnrollmentUnauthorized    = errors.New("invalid worker enrollment or credential")
)

// WorkerAuthority defines the operator-approved capability, label, capacity,
// workspace, environment, run, secret, and isolation maxima for one worker.
type WorkerAuthority struct {
	MaxCapacity          int               `json:"maxCapacity,omitempty"`
	AllowedCapabilities  []string          `json:"allowedCapabilities,omitempty"`
	ApprovedLabels       map[string]string `json:"approvedLabels,omitempty"`
	AllowedWorkspaces    []string          `json:"allowedWorkspaces,omitempty"`
	AllowedSecretHandles []string          `json:"allowedSecretHandles,omitempty"`
	EnvironmentID        string            `json:"environmentId,omitempty"`
	RunID                string            `json:"runId,omitempty"`
	SupervisorIsolation  string            `json:"supervisorIsolation,omitempty"`
}

func (a WorkerAuthority) Normalized() WorkerAuthority {
	out := a
	if out.SupervisorIsolation != SupervisorIsolationEnforced {
		out.SupervisorIsolation = SupervisorIsolationTrustedSandboxOnly
	}
	return out
}

// ConstrainWorkerByAuthority clamps reported worker registration/heartbeat data
// to operator-approved maxima while preserving observed readiness reports for
// permitted capabilities. If auth is nil (legacy trusted worker), w is unchanged.
func ConstrainWorkerByAuthority(w *Worker, auth *WorkerAuthority) {
	if w == nil || auth == nil {
		return
	}
	norm := auth.Normalized()
	cp := norm
	w.Authority = &cp

	if norm.MaxCapacity > 0 && w.Capacity > norm.MaxCapacity {
		w.Capacity = norm.MaxCapacity
	}

	allowedCaps := make(map[string]bool, len(norm.AllowedCapabilities))
	for _, name := range norm.AllowedCapabilities {
		name = strings.TrimSpace(name)
		if name != "" {
			allowedCaps[name] = true
		}
	}
	filteredCaps := make([]WorkerCapability, 0, len(w.Capabilities))
	for _, cap := range w.Capabilities {
		if allowedCaps[cap.Name] {
			filteredCaps = append(filteredCaps, cap)
		}
	}
	w.Capabilities = filteredCaps

	allowedWS := make(map[string]bool, len(norm.AllowedWorkspaces))
	for _, ws := range norm.AllowedWorkspaces {
		ws = strings.TrimSpace(ws)
		if ws != "" {
			allowedWS[ws] = true
		}
	}

	effectiveLabels := make(map[string]string)
	// 1. Copy operator-approved labels verbatim (cannot be spoofed or overridden by worker).
	for k, v := range norm.ApprovedLabels {
		if k != "" {
			effectiveLabels[k] = v
		}
	}
	// 2. Retain non-privilege session-environment Continuity ID (pinned if EnvironmentID is set).
	if norm.EnvironmentID != "" {
		effectiveLabels[sessionEnvironmentLabelConst] = norm.EnvironmentID
	} else if reportedEnv := w.Labels[sessionEnvironmentLabelConst]; reportedEnv != "" {
		effectiveLabels[sessionEnvironmentLabelConst] = reportedEnv
	}
	// 3. Permit workspace identity & digest labels ONLY for operator-approved workspaces!
	for k, v := range w.Labels {
		if strings.HasPrefix(k, workspaceIdentityPrefixConst) {
			wsID := strings.TrimPrefix(k, workspaceIdentityPrefixConst)
			if allowedWS[wsID] && v == "true" {
				effectiveLabels[k] = "true"
			}
			continue
		}
		if strings.HasPrefix(k, workspaceDigestPrefixConst) {
			wsID := strings.TrimPrefix(k, workspaceDigestPrefixConst)
			if allowedWS[wsID] && v != "" {
				effectiveLabels[k] = v
			}
			continue
		}
	}
	// 4. Stamp authoritative supervisor isolation boundary mode.
	effectiveLabels[SupervisorIsolationLabel] = norm.SupervisorIsolation
	w.Labels = effectiveLabels
}

// WorkerEnrollment represents the durable non-secret record of an enrolled worker.
type WorkerEnrollment struct {
	EnrollmentID        string          `json:"enrollmentId"`
	WorkerID            string          `json:"workerId"`
	BootstrapExpiresAt  time.Time       `json:"bootstrapExpiresAt"`
	RedeemedAt          *time.Time      `json:"redeemedAt,omitempty"`
	CredentialExpiresAt *time.Time      `json:"credentialExpiresAt,omitempty"`
	Authority           WorkerAuthority `json:"authority"`
	Revoked             bool            `json:"revoked"`
	RevokedAt           *time.Time      `json:"revokedAt,omitempty"`
	RevokeReason        string          `json:"revokeReason,omitempty"`
	CreatedAt           time.Time       `json:"createdAt"`
	UpdatedAt           time.Time       `json:"updatedAt"`
}

// WorkerAuditEvent records enrollment issuance, redemption, renewal, and revocation
// without ever persisting or logging secret token material.
type WorkerAuditEvent struct {
	ID           int64          `json:"id"`
	Timestamp    time.Time      `json:"timestamp"`
	EventType    string         `json:"eventType"`
	WorkerID     string         `json:"workerId"`
	EnrollmentID string         `json:"enrollmentId,omitempty"`
	ActorID      string         `json:"actorId,omitempty"`
	Details      map[string]any `json:"details,omitempty"`
}

// WorkerEnrollmentStore manages single-use bootstrap tokens, renewable scoped
// credentials, durable revocations, and non-secret audit events.
type WorkerEnrollmentStore interface {
	IssueWorkerEnrollment(enrollmentID, workerID, bootstrapHash, actorID string, authority WorkerAuthority, bootstrapExpiresAt, now time.Time, replaceExisting bool) (*WorkerEnrollment, error)
	RedeemWorkerEnrollment(workerID, bootstrapHash, recoveryNonceHash, newCredHash string, credentialTTL time.Duration, now time.Time) (*WorkerEnrollment, bool, error)
	AuthenticateEnrolledWorker(credHash string, now time.Time) (*WorkerEnrollment, error)
	RenewWorkerCredential(workerID, currentCredHash, newCredHash string, credentialTTL, overlapGrace time.Duration, now time.Time) (*WorkerEnrollment, error)
	RevokeWorkerIdentity(workerID, actorID, reason string, now time.Time) error
	IsWorkerRevoked(workerID string) (bool, error)
	ListWorkerEnrollments() ([]WorkerEnrollment, error)
	ListWorkerAuditEvents(workerID string, limit int) ([]WorkerAuditEvent, error)
}
