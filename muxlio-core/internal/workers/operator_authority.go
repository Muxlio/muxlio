package workers

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/muxlio/muxlio-core/internal/state"
)

func trustRank(trust string) (int, bool) {
	switch trust {
	case "restricted":
		return 1, true
	case "", "trusted-native":
		return 2, true
	default:
		return 0, false
	}
}

func networkRank(netMode string) (int, bool) {
	switch netMode {
	case "none":
		return 1, true
	case "", "host":
		return 2, true
	default:
		return 0, false
	}
}

func filesystemRank(fs string) (int, bool) {
	switch fs {
	case "scratch":
		return 1, true
	case "workspace-read-only":
		return 2, true
	case "workspace-write":
		return 3, true
	default:
		return 0, false
	}
}

func minFilesystemForWorkspaceMode(mode string) string {
	switch mode {
	case "shared-write":
		return "workspace-write"
	case "read-only":
		return "workspace-read-only"
	default:
		return "scratch"
	}
}

// ProtectedProfileFromParams extracts an optional protected executor profile
// identifier from node params (used by F08 ceiling enforcement and F12 profiles).
func ProtectedProfileFromParams(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var p struct {
		ProtectedProfile string `json:"protectedProfile"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	return strings.TrimSpace(p.ProtectedProfile)
}

// ConstrainExecuteRequestByAuthority applies the operator's ExecutionAuthority
// ceiling to req before provider selection and before privileged dispatch.
// Workflow-requested policies may reduce operator authority, never expand it.
// When ceiling is nil (trusted admin / local operator), req is returned unchanged.
func ConstrainExecuteRequestByAuthority(req ExecuteRequest, ceiling *state.ExecutionAuthority) (ExecuteRequest, error) {
	if ceiling == nil {
		return req, nil
	}
	configured, err := executionSecurityConfig(req)
	if err != nil {
		return ExecuteRequest{}, err
	}
	req = configured

	// 1. Workspace allowlist check (submission/plan workspaceId + dynamic inputs.workspace).
	if req.WorkspaceMode != "empty" {
		if req.WorkspaceID != "" && !ceiling.PermitsWorkspace(req.WorkspaceID) {
			return ExecuteRequest{}, fmt.Errorf("%w: workspace %q is not permitted by operator authority", state.ErrAuthorityDenied, req.WorkspaceID)
		}
		if req.Workspace != "" && req.Workspace != req.WorkspaceID && !ceiling.PermitsWorkspace(req.Workspace) {
			return ExecuteRequest{}, fmt.Errorf("%w: runtime workspace %q is not permitted by operator authority", state.ErrAuthorityDenied, req.Workspace)
		}
	}

	// 2. Protected profile allowlist check (params, dynamic inputs, and protected/<profile> capability).
	checkProfile := func(prof string) error {
		prof = strings.TrimSpace(prof)
		if prof == "" {
			return nil
		}
		for _, p := range ceiling.AllowedProfiles {
			if strings.TrimSpace(p) == prof {
				return nil
			}
		}
		return fmt.Errorf("%w: protected profile %q is not permitted by operator authority", state.ErrAuthorityDenied, prof)
	}
	if req.ProtectedProfileBound {
		if strings.TrimSpace(req.ProtectedProfileName) == "" {
			return ExecuteRequest{}, fmt.Errorf("%w: bound protected invocation missing profile name", state.ErrAuthorityDenied)
		}
		if err := checkProfile(req.ProtectedProfileName); err != nil {
			return ExecuteRequest{}, err
		}
		return req, nil
	}
	if err := checkProfile(ProtectedProfileFromParams(req.Params)); err != nil {
		return ExecuteRequest{}, err
	}
	if strings.HasPrefix(req.Executor, "protected/") {
		if err := checkProfile(strings.TrimPrefix(req.Executor, "protected/")); err != nil {
			return ExecuteRequest{}, err
		}
	}
	if rawProf, ok := req.Inputs["protectedProfile"].(string); ok {
		if err := checkProfile(rawProf); err != nil {
			return ExecuteRequest{}, err
		}
	}

	// 3. Secret handles allowlist check (static secretRefs + dynamic runtime inputs.secretRefs).
	allowedSecrets := make(map[string]bool, len(ceiling.AllowedSecretHandles))
	for _, h := range ceiling.AllowedSecretHandles {
		h = strings.TrimSpace(h)
		if h != "" {
			allowedSecrets[h] = true
		}
	}
	if len(req.SecretRefs) > 0 {
		for envKey, handle := range req.SecretRefs {
			if !allowedSecrets[strings.TrimSpace(handle)] {
				return ExecuteRequest{}, fmt.Errorf("%w: secret handle %q (bound to %q) is not permitted by operator authority", state.ErrAuthorityDenied, handle, envKey)
			}
		}
	}
	if dynSecrets, ok := req.Inputs["secretRefs"].(map[string]any); ok {
		for envKey, rawHandle := range dynSecrets {
			handle, _ := rawHandle.(string)
			if !allowedSecrets[strings.TrimSpace(handle)] {
				return ExecuteRequest{}, fmt.Errorf("%w: dynamic secret handle %q (bound to %q) is not permitted by operator authority", state.ErrAuthorityDenied, handle, envKey)
			}
		}
	}

	// 4. Capabilities allowlist check (concrete executor OR agent/any narrowing).
	allowedCaps := make(map[string]bool, len(ceiling.AllowedCapabilities))
	var orderedAllowedCaps []string
	for _, c := range ceiling.AllowedCapabilities {
		c = strings.TrimSpace(c)
		if c != "" && !allowedCaps[c] {
			allowedCaps[c] = true
			orderedAllowedCaps = append(orderedAllowedCaps, c)
		}
	}
	if IsAnyAgent(req.Executor) {
		var candidateAgents []string
		if req.Policy != nil && len(req.Policy.AllowedCapabilities) > 0 {
			for _, c := range req.Policy.AllowedCapabilities {
				if allowedCaps[c] && IsAgent(c) {
					candidateAgents = append(candidateAgents, c)
				}
			}
		} else {
			for _, c := range orderedAllowedCaps {
				if IsAgent(c) {
					candidateAgents = append(candidateAgents, c)
				}
			}
		}
		if len(candidateAgents) == 0 {
			return ExecuteRequest{}, fmt.Errorf("%w: operator authority permits no concrete agent capabilities for selector %q", state.ErrAuthorityDenied, req.Executor)
		}
		pol := ExecutionPolicy{}
		if req.Policy != nil {
			pol = *req.Policy
		}
		pol.Required = true
		pol.AllowedCapabilities = candidateAgents
		req.Policy = &pol
	} else if req.Executor != "" {
		if !strings.HasPrefix(req.Executor, "protected/") && !allowedCaps[req.Executor] {
			return ExecuteRequest{}, fmt.Errorf("%w: capability %q is not permitted by operator authority", state.ErrAuthorityDenied, req.Executor)
		}
		if req.Policy != nil && len(req.Policy.AllowedCapabilities) > 0 {
			var narrowed []string
			for _, c := range req.Policy.AllowedCapabilities {
				if allowedCaps[c] {
					narrowed = append(narrowed, c)
				}
			}
			pol := *req.Policy
			pol.AllowedCapabilities = narrowed
			req.Policy = &pol
		}
	}

	// 5. Enforceable policy predicate lattices (Trust, Network, Filesystem).
	hasLatticeCeiling := ceiling.MaxTrust != "" || ceiling.MaxNetwork != "" || ceiling.MaxFilesystem != ""
	if hasLatticeCeiling {
		pol := ExecutionPolicy{}
		if req.Policy != nil {
			pol = *req.Policy
		}

		if ceiling.MaxTrust != "" {
			maxR, okMax := trustRank(ceiling.MaxTrust)
			curR, okCur := trustRank(pol.Trust)
			if !okMax || !okCur {
				return ExecuteRequest{}, fmt.Errorf("%w: invalid trust policy", state.ErrAuthorityDenied)
			}
			if pol.Trust != "" && curR > maxR {
				return ExecuteRequest{}, fmt.Errorf("%w: requested trust %q exceeds operator ceiling %q", state.ErrAuthorityDenied, pol.Trust, ceiling.MaxTrust)
			}
			if curR > maxR {
				pol.Trust = ceiling.MaxTrust
			}
		}

		if ceiling.MaxNetwork != "" {
			maxR, okMax := networkRank(ceiling.MaxNetwork)
			curR, okCur := networkRank(pol.Network)
			if !okMax || !okCur {
				return ExecuteRequest{}, fmt.Errorf("%w: invalid network policy", state.ErrAuthorityDenied)
			}
			if pol.Network != "" && curR > maxR {
				return ExecuteRequest{}, fmt.Errorf("%w: requested network %q exceeds operator ceiling %q", state.ErrAuthorityDenied, pol.Network, ceiling.MaxNetwork)
			}
			if curR > maxR {
				pol.Network = ceiling.MaxNetwork
			}
		}

		if ceiling.MaxFilesystem != "" {
			maxR, okMax := filesystemRank(ceiling.MaxFilesystem)
			if !okMax {
				return ExecuteRequest{}, fmt.Errorf("%w: invalid operator filesystem ceiling %q", state.ErrAuthorityDenied, ceiling.MaxFilesystem)
			}
			reqMinFS := minFilesystemForWorkspaceMode(req.WorkspaceMode)
			minR, _ := filesystemRank(reqMinFS)
			if minR > maxR {
				return ExecuteRequest{}, fmt.Errorf("%w: workspaceMode %q requires filesystem %q which exceeds operator ceiling %q", state.ErrAuthorityDenied, req.WorkspaceMode, reqMinFS, ceiling.MaxFilesystem)
			}
			if pol.Filesystem != "" {
				curR, okCur := filesystemRank(pol.Filesystem)
				if !okCur || curR > maxR {
					return ExecuteRequest{}, fmt.Errorf("%w: requested filesystem %q exceeds operator ceiling %q", state.ErrAuthorityDenied, pol.Filesystem, ceiling.MaxFilesystem)
				}
			} else if pol.Trust == "restricted" || pol.Network == "none" {
				pol.Filesystem = reqMinFS
			}
		}

		req.Policy = &pol
	}

	// Keep params.executionPolicy synchronized with constrained req.Policy so
	// downstream GuardRequest / executionSecurityConfig never observes a mismatch!
	if req.Policy != nil && len(req.Params) > 0 {
		var rawMap map[string]json.RawMessage
		if json.Unmarshal(req.Params, &rawMap) == nil && rawMap != nil {
			if _, hasExecPol := rawMap["executionPolicy"]; hasExecPol {
				policy, err := json.Marshal(req.Policy)
				if err != nil {
					return ExecuteRequest{}, err
				}
				rawMap["executionPolicy"] = policy
				req.Params, err = json.Marshal(rawMap)
				if err != nil {
					return ExecuteRequest{}, err
				}
			}
		}
	}

	// Verify the effective constrained policy is enforceable (e.g. restricted
	// policy without isolation.mode == "required" fails closed immediately!).
	if err := ValidatePermissions(req); err != nil {
		return ExecuteRequest{}, fmt.Errorf("%w: constrained policy is unenforceable for step: %v", state.ErrAuthorityDenied, err)
	}
	return req, nil
}
