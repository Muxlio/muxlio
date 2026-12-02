package workers

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/muxlio/muxlio-core/internal/state"
)

// AuthorityPermitsDispatch verifies that an enrolled/scoped worker's operator
// authority ceiling allows it to claim and execute req for runID.
// When auth is nil (legacy trusted worker), all dispatches are permitted.
func AuthorityPermitsDispatch(auth *state.WorkerAuthority, runID string, req ExecuteRequest) bool {
	if auth == nil {
		return true
	}
	norm := auth.Normalized()
	if req.ProtectedProfileName != "" && (norm.EnvironmentID != "" || norm.SupervisorIsolation != state.SupervisorIsolationEnforced) {
		return false
	}
	if norm.RunID != "" && runID != "" && norm.RunID != runID {
		return false
	}
	if req.WorkspaceID != "" && req.WorkspaceMode != "empty" {
		wsAllowed := false
		for _, ws := range norm.AllowedWorkspaces {
			if ws == req.WorkspaceID {
				wsAllowed = true
				break
			}
		}
		if !wsAllowed {
			return false
		}
	}
	// Secret handle ceiling: a worker cannot claim dispatches requiring secret
	// handles outside its operator-approved AllowedSecretHandles!
	if resolved, err := executionSecurityConfig(req); err == nil {
		req = resolved
	} else {
		return false
	}
	if len(req.SecretRefs) > 0 {
		allowedSecrets := make(map[string]bool, len(norm.AllowedSecretHandles))
		for _, h := range norm.AllowedSecretHandles {
			if h != "" {
				allowedSecrets[h] = true
			}
		}
		for _, handle := range req.SecretRefs {
			if !allowedSecrets[handle] {
				return false
			}
		}
	}
	// Supervisor isolation boundary: if the request requires adversarial
	// isolation or protected supervisor separation, a trusted-sandbox-only
	// worker MUST fail closed!
	if RequestRequiresSupervisorIsolation(req) && norm.SupervisorIsolation != state.SupervisorIsolationEnforced {
		return false
	}
	return true
}

// RequestRequiresSupervisorIsolation reports whether req demands an OS/user/mount
// or container boundary separating the agent process from supervisor credentials.
func RequestRequiresSupervisorIsolation(req ExecuteRequest) bool {
	if resolved, err := executionSecurityConfig(req); err == nil {
		req = resolved
	}
	if req.Policy != nil && (req.Policy.Trust == "restricted" || req.Policy.Network == "none" || req.Policy.Filesystem != "") {
		return true
	}
	if len(req.Params) > 0 {
		var p struct {
			Isolation                  *isolationPolicy `json:"isolation"`
			RequireSupervisorIsolation bool             `json:"requireSupervisorIsolation"`
		}
		if json.Unmarshal(req.Params, &p) == nil {
			if p.RequireSupervisorIsolation {
				return true
			}
			if p.Isolation != nil && p.Isolation.Mode == "required" {
				return true
			}
		}
	}
	return false
}

// ValidateSupervisorCredentialBoundary ensures supervisor credential/state paths
// are strictly disjoint from every directory exposed to adapter/agent processes
// (adapterDir, workBase, attempt scratch, and workspaces).
func ValidateSupervisorCredentialBoundary(protectedPaths []string, exposedDirs ...string) error {
	if len(protectedPaths) == 0 {
		return nil
	}
	cleanProtected := make([]string, 0, len(protectedPaths))
	for _, p := range protectedPaths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return fmt.Errorf("resolve protected credential path %q: %w", p, err)
		}
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			abs = resolved
		} else if parent, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
			abs = filepath.Join(parent, filepath.Base(abs))
		}
		cleanProtected = append(cleanProtected, filepath.Clean(abs))
	}

	for _, dir := range exposedDirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("resolve exposed directory %q: %w", dir, err)
		}
		if resolved, err := filepath.EvalSymlinks(absDir); err == nil {
			absDir = resolved
		}
		absDir = filepath.Clean(absDir)
		for _, prot := range cleanProtected {
			if pathsOverlap(prot, absDir) {
				return fmt.Errorf("supervisor credential boundary violation: protected path %q overlaps exposed agent directory %q", prot, absDir)
			}
		}
	}
	return nil
}

func pathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	sep := string(filepath.Separator)
	return strings.HasPrefix(a, b+sep) || strings.HasPrefix(b, a+sep)
}
