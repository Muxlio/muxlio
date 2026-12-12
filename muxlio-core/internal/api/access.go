package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
)

// AccessGrant is an operator-issued credential with independent authorization
// for a run, worker identity and content-addressed artifacts. Empty scope denies
// access. The administrator and cluster worker credentials remain trusted roles.
type AccessGrant struct {
	GrantID             string                    `json:"grantId,omitempty"`
	Revoked             bool                      `json:"revoked,omitempty"`
	ExpiresAt           string                    `json:"expiresAt,omitempty"`
	Token               string                    `json:"-"`
	TokenFile           string                    `json:"tokenFile"`
	RunID               string                    `json:"runId,omitempty"`
	WorkerID            string                    `json:"workerId,omitempty"`
	Authority           *state.WorkerAuthority    `json:"authority,omitempty"`
	SubmissionAuthority *state.ExecutionAuthority `json:"submissionAuthority,omitempty"`
	Permissions         []string                  `json:"permissions"`
	ArtifactDigests     []string                  `json:"artifactDigests,omitempty"`
}

func (g AccessGrant) permits(permission string) bool {
	for _, p := range g.Permissions {
		if p == permission {
			return true
		}
	}
	return false
}

func (g AccessGrant) active() bool {
	if g.Revoked {
		return false
	}
	if g.ExpiresAt != "" {
		expires, err := time.Parse(time.RFC3339, g.ExpiresAt)
		if err != nil || !time.Now().Before(expires) {
			return false
		}
	}
	return true
}

func (g AccessGrant) authorize(r *http.Request) bool {
	if !g.active() {
		return false
	}
	if r.URL.Path == workspaceCatalogPath {
		if r.Method == http.MethodGet {
			return g.RunID == "" && g.WorkerID == "" && (g.permits(workspaceCatalogPermission) || g.permits(workspaceAdminPermission))
		}
		if r.Method == http.MethodPost {
			return g.RunID == "" && g.WorkerID == "" && g.permits(workspaceAdminPermission)
		}
		return false
	}
	if strings.HasPrefix(r.URL.Path, workspaceCatalogPrefix) {
		return r.Method == http.MethodDelete && g.RunID == "" && g.WorkerID == "" && g.permits(workspaceAdminPermission)
	}
	if r.Method == http.MethodPost && (r.URL.Path == "/v1/runs" || r.URL.Path == "/v1/runs/preflight") {
		return g.permits("submit")
	}
	if r.Method == http.MethodGet && r.URL.Path == "/v1/runs" {
		return g.RunID == "" && g.WorkerID == "" && g.permits("read")
	}
	if r.URL.Path == "/v1/workflow-versions" {
		if r.Method == http.MethodGet {
			return g.RunID == "" && g.WorkerID == "" && (g.permits("workflows:read") || g.permits("workflows:register"))
		}
		if r.Method == http.MethodPost {
			return g.RunID == "" && g.WorkerID == "" && g.permits("workflows:register")
		}
		return false
	}
	if r.URL.Path == "/v1/workflows" {
		if r.Method == http.MethodGet {
			return g.RunID == "" && g.WorkerID == "" && (g.permits("workflows:read") || g.permits("workflows:register"))
		}
		if r.Method == http.MethodPost {
			return g.RunID == "" && g.WorkerID == "" && g.permits("workflows:register")
		}
		return false
	}
	if r.URL.Path == "/v1/triggers" || r.URL.Path == "/v1/schedules" || r.URL.Path == "/v1/subscriptions" || r.URL.Path == "/v1/correlations" || r.URL.Path == "/v1/deployments" {
		if r.Method == http.MethodGet {
			return g.RunID == "" && g.WorkerID == "" && (g.permits("automations:read") || g.permits("automations:admin"))
		}
		return g.RunID == "" && g.WorkerID == "" && g.permits("automations:admin")
	}
	if r.URL.Path == "/v1/environments" || r.URL.Path == "/v1/environment-profiles" || r.URL.Path == "/v1/protected-profiles" {
		return r.Method == http.MethodGet && g.RunID == "" && g.WorkerID == "" && (g.permits("read") || g.permits("environments:read") || g.permits("environments:admin"))
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	if len(parts) < 2 {
		return false
	}
	switch parts[0] {
	case "environments", "environment-profiles":
		if g.RunID != "" || g.WorkerID != "" {
			return false
		}
		if r.Method == http.MethodGet {
			return g.permits("read") || g.permits("environments:read") || g.permits("environments:admin")
		}
		return g.permits("environments:admin")
	case "auth":
		if r.URL.Path == "/v1/auth/revocations" {
			return g.RunID == "" && g.WorkerID == "" && g.permits("auth:admin")
		}
		return false
	case "workflow-versions", "workflows":
		if g.RunID != "" || g.WorkerID != "" {
			return false
		}
		if r.Method == http.MethodGet {
			return g.permits("workflows:read") || g.permits("workflows:register")
		}
		return g.permits("workflows:register")
	case "triggers", "schedules", "subscriptions", "correlations", "deployments":
		if g.RunID != "" || g.WorkerID != "" {
			return false
		}
		if r.Method == http.MethodGet {
			return g.permits("automations:read") || g.permits("automations:admin")
		}
		return g.permits("automations:admin")
	case "executors":
		if g.RunID != "" || g.WorkerID != "" {
			return false
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/executors/availability":
			return g.permits("read") || g.permits("workers:admin")
		case r.Method == http.MethodPost && r.URL.Path == "/v1/executors/availability/recheck":
			return g.permits("workers:admin")
		}
		return false
	case "workers":
		if r.Method == http.MethodPost && r.URL.Path == "/v1/workers/enroll" {
			return g.WorkerID == "" && g.RunID == "" && g.permits("workers:admin")
		}
		if r.Method == http.MethodGet && (r.URL.Path == "/v1/workers/enrollments" || r.URL.Path == "/v1/workers/audit") {
			return g.WorkerID == "" && g.RunID == "" && (g.permits("workers:admin") || g.permits("read"))
		}
		if r.Method == http.MethodPost && len(parts) == 3 && parts[2] == "revoke" {
			return g.WorkerID == "" && g.RunID == "" && g.permits("workers:admin")
		}
		if g.WorkerID == "" || !g.permits("worker") || !isWorkerProtocolPath(r.URL.Path, r.Method) {
			return false
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/workers/register" {
			return parts[1] == g.WorkerID
		}
		// Registration must bind the body identity too, before calling a backend.
		raw, err := io.ReadAll(io.LimitReader(r.Body, (4<<20)+1))
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var registration WorkerRegistration
		return err == nil && len(raw) <= 4<<20 && json.Unmarshal(raw, &registration) == nil && registration.WorkerID == g.WorkerID
	case "artifacts":
		if g.authorizeStaticArtifact(r) {
			return true
		}
		if g.WorkerID != "" && g.permits("worker") && hasAssignmentArtifactScope(r) {
			if len(parts) == 2 {
				return r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodPut
			}
			if len(parts) == 3 && parts[2] == "transfer" {
				return r.Method == http.MethodGet
			}
			if len(parts) == 3 && parts[2] == "finalize" {
				return r.Method == http.MethodPost
			}
		}
		return false
	case "runs":
		if g.WorkerID != "" {
			return false
		}
		if g.RunID != "" && parts[1] != g.RunID {
			return false
		}
		if r.Method == http.MethodGet {
			// A run-scoped credential cannot read another history through comparison.
			if g.RunID != "" && len(parts) == 3 && parts[2] == "compare" && r.URL.Query().Get("other") != g.RunID {
				return false
			}
			if (len(parts) == 3 && parts[2] == "input-requests") ||
				((len(parts) == 3 || len(parts) == 4) && parts[2] == "collections") {
				return g.permits("read") || g.permits("inputs")
			}
			// Steering clients reconnect to their submissions' delivery receipts.
			if len(parts) == 5 && parts[2] == "sessions" && parts[4] == "inputs" {
				return g.permits("read") || g.permits("steer")
			}
			return g.permits("read")
		}
		if r.Method != http.MethodPost || len(parts) < 3 {
			return false
		}
		switch parts[2] {
		case "fork":
			return len(parts) == 3 && g.permits("submit")
		case "pause", "resume", "cancel", "retry", "start":
			return len(parts) == 3 && g.permits("control")
		case "signals":
			return len(parts) == 4 && g.permits("signals")
		case "input-requests":
			// GET lists outstanding requests; POST submits a response. The
			// request-specific permission check happens in the handler against
			// the request's declared permissions.
			return len(parts) == 4 && g.permits("inputs")
		case "collections":
			return len(parts) == 5 && (parts[4] == "items" || parts[4] == "close") && g.permits("inputs")
		case "sessions":
			if len(parts) == 4 && parts[3] == "reset" {
				return g.permits("control")
			}
			return g.permits("steer")
		case "steer":
			return g.permits("steer")
		case "attempts":
			return len(parts) == 5 && parts[4] == "resolve" && g.permits("control")
		}
	}
	return false
}

func (g AccessGrant) authorizeStaticArtifact(r *http.Request) bool {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")
	if len(parts) < 2 || parts[0] != "artifacts" || len(parts) > 3 || (len(parts) == 3 && parts[2] != "transfer") {
		return false
	}
	found := false
	for _, digest := range g.ArtifactDigests {
		if digest == parts[1] {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	method := r.Method
	if len(parts) == 3 {
		if method != http.MethodGet {
			return false
		}
		method = r.URL.Query().Get("method")
		if method == "" {
			method = http.MethodGet
		}
	}
	return ((method == http.MethodGet || method == http.MethodHead) && g.permits("artifacts:read")) || (method == http.MethodPut && g.permits("artifacts:write"))
}

// AuthorizedArtifactInputs returns operator-granted readable artifact references.
func (g AccessGrant) AuthorizedArtifactInputs() []string {
	if !g.permits("artifacts:read") {
		return nil
	}
	return append([]string(nil), g.ArtifactDigests...)
}
