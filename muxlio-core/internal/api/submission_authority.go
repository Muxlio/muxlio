package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
)

func principalAuthorityStoreFromHandler(handler http.Handler) state.PrincipalAuthorityStore {
	type provider interface {
		principalAuthorityStore() state.PrincipalAuthorityStore
	}
	if p, ok := handler.(provider); ok {
		return p.principalAuthorityStore()
	}
	if ps, ok := handler.(state.PrincipalAuthorityStore); ok {
		return ps
	}
	return nil
}

func registerPrincipalAuthorityRoutes(mux *http.ServeMux, store state.Store) {
	mux.HandleFunc("/v1/auth/revocations", func(w http.ResponseWriter, r *http.Request) {
		caller := CallerFromRequest(r)
		if caller.ScopedGrant && !caller.HasPermission("auth:admin") {
			writeError(w, http.StatusForbidden, CodeUnauthorized, "revocation management requires administrator authorization")
			return
		}
		ps, ok := store.(state.PrincipalAuthorityStore)
		if !ok || ps == nil {
			writeError(w, http.StatusServiceUnavailable, CodeStoreError, "principal authority store unavailable")
			return
		}
		switch r.Method {
		case http.MethodGet:
			items, err := ps.ListPrincipalRevocations()
			if err != nil {
				writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
				return
			}
			if items == nil {
				items = []state.PrincipalRevocation{}
			}
			writeJSON(w, http.StatusOK, map[string]any{"revocations": items})
		case http.MethodPost:
			var req struct {
				PrincipalID string `json:"principalId"`
				GrantID     string `json:"grantId"`
				Reason      string `json:"reason"`
			}
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				writeError(w, http.StatusBadRequest, CodeInvalidJSON, err.Error())
				return
			}
			var extra any
			if err := dec.Decode(&extra); err != io.EOF {
				writeError(w, http.StatusBadRequest, CodeInvalidJSON, "request body must contain one JSON object")
				return
			}
			target := strings.TrimSpace(req.PrincipalID)
			if target == "" && strings.TrimSpace(req.GrantID) != "" {
				target = "grant:" + strings.TrimSpace(req.GrantID)
			}
			if target == "" {
				writeError(w, http.StatusBadRequest, CodeBadRequest, "principalId or grantId is required")
				return
			}
			now := time.Now().UTC()
			if err := ps.RevokePrincipal(target, caller.ID, req.Reason, now); err != nil {
				writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
				return
			}
			writeJSON(w, http.StatusCreated, state.PrincipalRevocation{
				PrincipalID: target,
				ActorID:     caller.ID,
				Reason:      strings.TrimSpace(req.Reason),
				RevokedAt:   now,
			})
		default:
			w.Header().Set("Allow", "GET, POST")
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET or POST")
		}
	})
}

// resolveSubmittedPlanSelector resolves exactly one of inline Plan, PlanDigest,
// or WorkflowID from store, returning the parsed Plan, registered JSON bytes
// (nil for inline Plan), resolved digest, and true on success.
func resolveSubmittedPlanSelector(w http.ResponseWriter, store state.Store, inlinePlan *plan.Plan, planDigest, workflowID string) (*plan.Plan, []byte, string, bool) {
	planDigest = strings.TrimSpace(planDigest)
	workflowID = strings.TrimSpace(workflowID)
	selectors := 0
	if inlinePlan != nil {
		selectors++
	}
	if planDigest != "" {
		selectors++
	}
	if workflowID != "" {
		selectors++
	}
	if selectors != 1 {
		writeError(w, http.StatusBadRequest, CodeInvalidJSON, "select exactly one of plan, planDigest, or workflowId")
		return nil, nil, "", false
	}
	if inlinePlan != nil {
		return inlinePlan, nil, inlinePlan.Digest, true
	}
	if workflowID != "" {
		nw, err := store.GetNamedWorkflow(workflowID)
		if err != nil {
			if errors.Is(err, state.ErrNamedWorkflowNotFound) {
				writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
			} else {
				writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
			}
			return nil, nil, "", false
		}
		planDigest = nw.CurrentDigest
	}
	registered, err := store.GetWorkflowVersion(planDigest)
	if err != nil {
		if errors.Is(err, state.ErrWorkflowVersionRetired) {
			writeError(w, http.StatusGone, CodeWorkflowVersionRetired, err.Error())
		} else {
			writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
		}
		return nil, nil, "", false
	}
	parsed := &plan.Plan{}
	if err := json.Unmarshal(registered, parsed); err != nil {
		writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
		return nil, nil, "", false
	}
	if err := parsed.VerifyDigest(); err != nil || parsed.Digest != planDigest {
		writeError(w, http.StatusInternalServerError, CodeStoreError, "registered workflow digest mismatch")
		return nil, nil, "", false
	}
	return parsed, registered, planDigest, true
}

// authorizeSubmissionRequest enforces F08 operator submission & execution ceilings
// for scoped non-admin callers before creating, preflighting, or forking a run.
func authorizeSubmissionRequest(
	w http.ResponseWriter,
	caller Caller,
	runner Runner,
	p *plan.Plan,
	hasInlinePlan bool,
	planDigest, workflowID, workspaceID, envProfile, originLabel string,
) (state.SubmissionMetadata, bool) {
	meta := state.SubmissionMetadata{
		OriginLabel:        originLabel,
		CallerID:           caller.ID,
		EnvironmentProfile: strings.TrimSpace(envProfile),
	}
	if !caller.ScopedGrant || caller.IsAdmin {
		if caller.ID != "" {
			meta.AuthRevision = state.ComputeAuthRevision(caller.ID, true, nil)
		}
		return meta, true
	}

	auth := caller.SubmissionAuthority
	if auth == nil {
		auth = &state.ExecutionAuthority{GrantID: caller.GrantID}
	}
	norm := auth.Normalized()
	auth = &norm

	if hasInlinePlan {
		if !caller.HasPermission("workflows:register") {
			writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, "inline plan submission requires administrator or workflows:register permission; submit an allowlisted workflowId or planDigest")
			return meta, false
		}
	} else if workflowID != "" {
		if !auth.PermitsWorkflowID(workflowID) && !auth.PermitsWorkflowDigest(planDigest) {
			writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, fmt.Sprintf("workflow %q (digest %q) is not permitted by operator submission authority", workflowID, planDigest))
			return meta, false
		}
	} else if planDigest != "" {
		if !auth.PermitsWorkflowDigest(planDigest) {
			writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, fmt.Sprintf("workflow digest %q is not permitted by operator submission authority", planDigest))
			return meta, false
		}
	}

	effectiveWS := strings.TrimSpace(workspaceID)
	if effectiveWS == "" && p != nil {
		effectiveWS = strings.TrimSpace(p.WorkspaceID)
	}
	canonicalWS := effectiveWS
	if effectiveWS != "" && runner != nil {
		if resolver, ok := runner.(interface{ ResolveRunWorkspaceID(string) (string, error) }); ok {
			if resolved, rErr := resolver.ResolveRunWorkspaceID(effectiveWS); rErr == nil {
				canonicalWS = resolved
			}
		}
	}
	if coord := coordinatorFromRunner(runner); coord != nil {
		if resolved := coord.validationWorkspace(effectiveWS, p, envProfile); resolved != effectiveWS {
			effectiveWS, canonicalWS = resolved, resolved
		}
	}
	if effectiveWS != "" && !auth.PermitsWorkspace(effectiveWS) && !auth.PermitsWorkspace(canonicalWS) {
		writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, fmt.Sprintf("workspace %q is not permitted by operator submission authority", effectiveWS))
		return meta, false
	}

	wsForPlan := canonicalWS
	if !auth.PermitsWorkspace(wsForPlan) && auth.PermitsWorkspace(effectiveWS) {
		wsForPlan = effectiveWS
	}
	if err := plan.ValidatePlanAgainstAuthority(p, wsForPlan, envProfile, auth); err != nil {
		writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, err.Error())
		return meta, false
	}

	meta.Authority = auth
	meta.AuthRevision = state.ComputeAuthRevision(caller.ID, false, auth)
	return meta, true
}
