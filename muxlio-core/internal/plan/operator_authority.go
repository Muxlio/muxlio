package plan

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

// ValidatePlanAgainstAuthority statically verifies that a workflow plan (including
// all reachable child, branch, loop, and map subgraphs, primary executors, and
// fallback executors) fits within the operator's ExecutionAuthority ceiling.
// When ceiling is nil (trusted admin / local operator), validation succeeds.
func ValidatePlanAgainstAuthority(p *Plan, workspaceID, environmentProfile string, ceiling *state.ExecutionAuthority) error {
	if ceiling == nil || p == nil {
		return nil
	}
	effectiveWS := strings.TrimSpace(workspaceID)
	if effectiveWS == "" {
		effectiveWS = strings.TrimSpace(p.WorkspaceID)
	}
	if effectiveWS != "" && !ceiling.PermitsWorkspace(effectiveWS) {
		return fmt.Errorf("%w: workspace %q is not permitted by operator authority", state.ErrAuthorityDenied, effectiveWS)
	}
	if strings.TrimSpace(environmentProfile) != "" && !ceiling.PermitsEnvironmentProfile(strings.TrimSpace(environmentProfile)) {
		return fmt.Errorf("%w: environment profile %q is not permitted by operator authority", state.ErrAuthorityDenied, environmentProfile)
	}

	visited := make(map[string]bool, len(p.Subgraphs))
	var walkSubgraph func(sgName string) error
	walkSubgraph = func(sgName string) error {
		if sgName == "" || visited[sgName] {
			return nil
		}
		visited[sgName] = true
		sg, ok := p.Subgraphs[sgName]
		if !ok {
			return nil
		}
		for i := range sg.Nodes {
			node := &sg.Nodes[i]
			switch node.Kind {
			case KindExecute:
				var executionConfig struct {
					Policy     *workers.ExecutionPolicy `json:"executionPolicy"`
					SecretRefs map[string]string        `json:"secretRefs"`
				}
				if len(node.Params) > 0 {
					if err := json.Unmarshal(node.Params, &executionConfig); err != nil {
						return fmt.Errorf("%w: subgraph %q node %q has invalid params: %v", state.ErrAuthorityDenied, sgName, node.ID, err)
					}
				}
				executors := append([]string{node.Executor}, node.FallbackExecutors...)
				for idx, execCap := range executors {
					req := workers.ExecuteRequest{
						WorkspaceID:   effectiveWS,
						Executor:      execCap,
						WorkspaceMode: node.WorkspaceMode,
						Params:        node.Params,
						Policy:        executionConfig.Policy,
						SecretRefs:    executionConfig.SecretRefs,
						NodeID:        node.ID,
					}
					if _, err := workers.ConstrainExecuteRequestByAuthority(req, ceiling); err != nil {
						role := "executor"
						if idx > 0 {
							role = fmt.Sprintf("fallback executor[%d]", idx-1)
						}
						return fmt.Errorf("subgraph %q node %q (%s %q): %w", sgName, node.ID, role, execCap, err)
					}
				}
			case KindChild:
				if err := walkSubgraph(node.ChildRef); err != nil {
					return err
				}
			case KindLoop, KindMap:
				if err := walkSubgraph(node.BodyRef); err != nil {
					return err
				}
			case KindBranch:
				if err := walkSubgraph(node.ThenRef); err != nil {
					return err
				}
				if err := walkSubgraph(node.ElseRef); err != nil {
					return err
				}
			}
		}
		return nil
	}

	root := p.Root
	if root == "" {
		root = "root"
	}
	return walkSubgraph(root)
}

// resolveEffectiveAuthority returns the active ExecutionAuthority ceiling and
// authorization revision for runID before session reuse, provider selection, or
// step dispatch. It fails closed with state.ErrPrincipalRevoked if the
// submitting caller or grant has been revoked.
func (e *Engine) resolveEffectiveAuthority(runID string) (*state.ExecutionAuthority, string, error) {
	meta := e.SubmissionMetadata
	if e.store != nil && runID != "" {
		if run, err := e.store.GetRun(runID); err == nil && run != nil {
			if run.CallerID != "" {
				meta.CallerID = run.CallerID
			}
			if run.AuthRevision != "" {
				meta.AuthRevision = run.AuthRevision
			}
			if run.Authority != nil {
				meta.Authority = run.Authority
			}
		}
	}

	if revStore, ok := e.store.(state.PrincipalAuthorityStore); ok {
		if meta.CallerID != "" {
			revoked, err := revStore.IsPrincipalRevoked(meta.CallerID)
			if err != nil {
				return nil, "", err
			}
			if revoked {
				return nil, "", fmt.Errorf("%w: caller %q", state.ErrPrincipalRevoked, meta.CallerID)
			}
		}
		if meta.Authority != nil && meta.Authority.GrantID != "" {
			revoked, err := revStore.IsPrincipalRevoked("grant:" + meta.Authority.GrantID)
			if err != nil {
				return nil, "", err
			}
			if revoked {
				return nil, "", fmt.Errorf("%w: grant %q", state.ErrPrincipalRevoked, meta.Authority.GrantID)
			}
			revokedRaw, err := revStore.IsPrincipalRevoked(meta.Authority.GrantID)
			if err != nil {
				return nil, "", err
			}
			if revokedRaw {
				return nil, "", fmt.Errorf("%w: grant %q", state.ErrPrincipalRevoked, meta.Authority.GrantID)
			}
		}
	}

	ceiling := meta.Authority
	authRev := meta.AuthRevision
	if e.AuthorityChecker != nil {
		liveCeiling, liveRev, err := e.AuthorityChecker(meta.CallerID, ceiling)
		if err != nil {
			return nil, "", err
		}
		ceiling = liveCeiling
		if liveRev != "" {
			authRev = liveRev
		}
	}
	if authRev == "" && (ceiling != nil || meta.CallerID != "") {
		authRev = state.ComputeAuthRevision(meta.CallerID, ceiling == nil, ceiling)
	}
	if ceiling != nil && meta.EnvironmentProfile != "" {
		if !ceiling.PermitsEnvironmentProfile(meta.EnvironmentProfile) {
			return nil, "", fmt.Errorf("%w: environmentProfile %q is not permitted by operator authority", state.ErrAuthorityDenied, meta.EnvironmentProfile)
		}
		if e.workspaceID != "" && !ceiling.PermitsWorkspace(e.workspaceID) {
			return nil, "", fmt.Errorf("%w: workspace %q is not permitted by operator authority", state.ErrAuthorityDenied, e.workspaceID)
		}
		if e.ManagedWorkspaceID != "" && !ceiling.PermitsWorkspace(e.ManagedWorkspaceID) {
			cp := *ceiling
			cp.AllowedWorkspaces = append(append([]string(nil), ceiling.AllowedWorkspaces...), e.ManagedWorkspaceID)
			ceiling = &cp
		}
	}
	return ceiling, authRev, nil
}

// AuthorizeRunStartup checks the active authority before preparing a run environment.
func (e *Engine) AuthorizeRunStartup(run *state.Run) error {
	ceiling, _, err := e.resolveEffectiveAuthority(run.ID)
	if err != nil {
		return err
	}
	return ValidatePlanAgainstAuthority(e.plan, run.WorkspaceID, run.EnvironmentProfile, ceiling)
}
