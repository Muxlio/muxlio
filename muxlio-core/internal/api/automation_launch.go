package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/trigger"
)

// resolvedAutomationLaunch holds the validated authored + effective plan
// identities, canonical workspace, environment profile, and pinned authority
// shared across triggers, schedules, and F17 declarative deployments.
type resolvedAutomationLaunch struct {
	WorkflowID         string
	AuthoredDigest     string
	AuthoredPlan       plan.Plan
	AuthoredPlanJSON   []byte
	EffectiveDigest    string
	EffectivePlan      plan.Plan
	EffectivePlanJSON  []byte
	CanonicalWorkspace string
	EnvironmentProfile string
	Authority          *state.ExecutionAuthority
}

func resolveAutomationLaunchContext(
	w http.ResponseWriter,
	store state.Store,
	runner Runner,
	caller Caller,
	workflowID, workflowDigest, workspaceID, environmentProfile string,
	staticInput json.RawMessage,
	explicitAuthority *state.ExecutionAuthority,
) (*resolvedAutomationLaunch, bool) {
	return resolveAutomationLaunchContextOpts(w, store, runner, caller, workflowID, workflowDigest, workspaceID, environmentProfile, staticInput, explicitAuthority, false)
}

// resolveAutomationLaunchContextOpts resolves a launch target. When
// allowPinned is set, a workflowId+workflowDigest pair that still names a
// non-retired published version is retained even if a newer version is now
// current (used when editing an automation without changing its pin).
func resolveAutomationLaunchContextOpts(
	w http.ResponseWriter,
	store state.Store,
	runner Runner,
	caller Caller,
	workflowID, workflowDigest, workspaceID, environmentProfile string,
	staticInput json.RawMessage,
	explicitAuthority *state.ExecutionAuthority,
	allowPinned bool,
) (*resolvedAutomationLaunch, bool) {
	workflowID = strings.TrimSpace(workflowID)
	workflowDigest = strings.TrimSpace(workflowDigest)
	workspaceID = strings.TrimSpace(workspaceID)
	environmentProfile = strings.TrimSpace(environmentProfile)

	if workflowID == "" && workflowDigest == "" {
		writeError(w, http.StatusBadRequest, CodeBadRequest, "workflowDigest or workflowId is required")
		return nil, false
	}
	if workflowID != "" {
		nw, err := store.GetNamedWorkflow(workflowID)
		if err != nil {
			if errors.Is(err, state.ErrNamedWorkflowNotFound) {
				writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
			} else {
				writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
			}
			return nil, false
		}
		pinned := false
		if workflowDigest != "" && workflowDigest != nw.CurrentDigest {
			if allowPinned {
				for _, v := range nw.Versions {
					if v.Digest == workflowDigest && !v.Retired {
						pinned = true
						break
					}
				}
			}
			if !pinned {
				writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("workflowId %q current digest %q does not match workflowDigest %q", workflowID, nw.CurrentDigest, workflowDigest))
				return nil, false
			}
		}
		if !pinned {
			workflowDigest = nw.CurrentDigest
		}
	}

	authoredRaw, err := store.GetWorkflowVersion(workflowDigest)
	if err != nil {
		if errors.Is(err, state.ErrWorkflowVersionRetired) {
			writeError(w, http.StatusGone, CodeWorkflowVersionRetired, err.Error())
		} else {
			writeError(w, http.StatusBadRequest, CodeBadRequest, "registered immutable workflow version required")
		}
		return nil, false
	}
	var authored plan.Plan
	if err := json.Unmarshal(authoredRaw, &authored); err != nil || authored.VerifyDigest() != nil || authored.Digest != workflowDigest {
		writeError(w, http.StatusBadRequest, CodeBadRequest, "registered immutable workflow version required")
		return nil, false
	}
	if errs := plan.Validate(&authored); plan.HasErrors(errs) {
		writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("invalid workflow plan: %v", errs))
		return nil, false
	}

	selected := authored
	coord := coordinatorFromRunner(runner)
	checkInput := staticInput
	if len(checkInput) == 0 {
		checkInput = json.RawMessage(`{}`)
	}

	if workspaceID != "" {
		selected.WorkspaceID = workspaceID
		if _, err := selected.ComputeDigest(); err != nil {
			writeError(w, http.StatusBadRequest, CodeBadRequest, err.Error())
			return nil, false
		}
	}

	if coord != nil && (selected.WorkspaceID != "" || environmentProfile != "") {
		authFn := coord.AuthorizePlanWorkspace
		if environmentProfile != "" {
			prof, exists := coord.EnvironmentProfiles[environmentProfile]
			if !exists {
				writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("environment profile %q is not configured", environmentProfile))
				return nil, false
			}
			if vErr := prof.Validate(environmentProfile); vErr != nil {
				writeError(w, http.StatusBadRequest, CodeBadRequest, vErr.Error())
				return nil, false
			}
			effWS := selected.WorkspaceID
			if effWS == "" && !prof.PermitsSourceMode("empty") {
				writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("environment profile %q requires an authorized workspaceId", environmentProfile))
				return nil, false
			}
			if effWS != "" && !prof.PermitsSourceMode("snapshot") && !prof.PermitsSourceMode("clone") {
				writeError(w, http.StatusBadRequest, CodeBadRequest, fmt.Sprintf("environment profile %q only permits empty sandbox workspaces", environmentProfile))
				return nil, false
			}
			authFn = coord.AuthorizePlanWorkspaceForEnvironment
		}
		if err := authFn(&selected, checkInput); err != nil {
			if pe, ok := err.(interface{ ProtocolError() (int, string, string) }); ok {
				st, code, msg := pe.ProtocolError()
				writeError(w, st, code, msg)
			} else {
				writeError(w, http.StatusBadRequest, "MUXLIO_WORKSPACE_UNAUTHORIZED", err.Error())
			}
			return nil, false
		}
		if authored.WorkspaceID != "" && workspaceID != "" {
			orig := authored
			if err := authFn(&orig, checkInput); err != nil {
				writeError(w, http.StatusBadRequest, "MUXLIO_WORKSPACE_UNAUTHORIZED", err.Error())
				return nil, false
			}
			if orig.WorkspaceID != selected.WorkspaceID {
				writeError(w, http.StatusBadRequest, "MUXLIO_WORKSPACE_UNAUTHORIZED", "submission and plan workspace IDs disagree")
				return nil, false
			}
		}
	} else if coord == nil && (workspaceID != "" || environmentProfile != "") {
		if resolver, ok := runner.(interface{ ResolveRunWorkspaceID(string) (string, error) }); ok && workspaceID != "" && environmentProfile == "" {
			canon, rErr := resolver.ResolveRunWorkspaceID(workspaceID)
			if rErr != nil {
				writeError(w, http.StatusBadRequest, "MUXLIO_WORKSPACE_UNAUTHORIZED", rErr.Error())
				return nil, false
			}
			if authored.WorkspaceID != "" && authored.WorkspaceID != canon && authored.WorkspaceID != workspaceID {
				writeError(w, http.StatusBadRequest, "MUXLIO_WORKSPACE_UNAUTHORIZED", "submission and plan workspace IDs disagree")
				return nil, false
			}
			selected.WorkspaceID = canon
			_, _ = selected.ComputeDigest()
		} else {
			writeError(w, http.StatusBadRequest, "MUXLIO_WORKSPACE_UNAUTHORIZED", "workspace or environmentProfile validation requires a coordinator")
			return nil, false
		}
	}

	authorityWS := selected.WorkspaceID
	if coord != nil {
		authorityWS = coord.validationWorkspace(authorityWS, &selected, environmentProfile)
	}
	// Pin an omitted workspaceId that resolved to the reserved default (no
	// environment profile) into the effective plan, so the stored
	// definition, run records, and background launch validation all carry
	// the identity that will actually execute — dispatch-time resolution
	// alone would leave authority checks comparing against "".
	if environmentProfile == "" && selected.WorkspaceID == "" && authorityWS != "" {
		selected.WorkspaceID = authorityWS
		if _, err := selected.ComputeDigest(); err != nil {
			writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
			return nil, false
		}
	}

	effRaw := authoredRaw
	if selected.Digest != authored.Digest {
		var mErr error
		effRaw, mErr = json.Marshal(selected)
		if mErr != nil {
			writeError(w, http.StatusInternalServerError, CodeStoreError, mErr.Error())
			return nil, false
		}
	}

	var effectiveAuth *state.ExecutionAuthority
	if explicitAuthority != nil {
		norm := explicitAuthority.Normalized()
		effectiveAuth = &norm
	}
	if caller.ScopedGrant && !caller.IsAdmin {
		callerAuth := caller.SubmissionAuthority
		if callerAuth == nil {
			callerAuth = &state.ExecutionAuthority{GrantID: caller.GrantID}
		}
		normCaller := callerAuth.Normalized()
		normCaller.GrantID = caller.GrantID
		if normCaller.GrantID == "" {
			normCaller.GrantID = caller.ID
		}
		if workflowID != "" {
			if !normCaller.PermitsWorkflowID(workflowID) && !normCaller.PermitsWorkflowDigest(workflowDigest) {
				writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, fmt.Sprintf("workflow %q (digest %q) is not permitted by operator submission authority", workflowID, workflowDigest))
				return nil, false
			}
		} else if !normCaller.PermitsWorkflowDigest(workflowDigest) {
			writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, fmt.Sprintf("workflow digest %q is not permitted by operator submission authority", workflowDigest))
			return nil, false
		}
		if authorityWS != "" && !normCaller.PermitsWorkspace(authorityWS) && !normCaller.PermitsWorkspace(workspaceID) {
			writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, fmt.Sprintf("workspace %q is not permitted by operator submission authority", authorityWS))
			return nil, false
		}
		if err := plan.ValidatePlanAgainstAuthority(&selected, authorityWS, environmentProfile, &normCaller); err != nil {
			writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, err.Error())
			return nil, false
		}
		if effectiveAuth == nil {
			effectiveAuth = &normCaller
		} else {
			narrowed, err := effectiveAuth.Narrow(normCaller)
			if err != nil {
				writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, err.Error())
				return nil, false
			}
			effectiveAuth = &narrowed
		}
	}
	if effectiveAuth != nil {
		if err := plan.ValidatePlanAgainstAuthority(&selected, authorityWS, environmentProfile, effectiveAuth); err != nil {
			writeError(w, http.StatusForbidden, CodeSubmissionUnauthorized, err.Error())
			return nil, false
		}
	}

	return &resolvedAutomationLaunch{
		WorkflowID:         workflowID,
		AuthoredDigest:     workflowDigest,
		AuthoredPlan:       authored,
		AuthoredPlanJSON:   authoredRaw,
		EffectiveDigest:    selected.Digest,
		EffectivePlan:      selected,
		EffectivePlanJSON:  effRaw,
		CanonicalWorkspace: selected.WorkspaceID,
		EnvironmentProfile: environmentProfile,
		Authority:          effectiveAuth,
	}, true
}

// revalidateAutomationLaunchAtFire re-checks active workspace, environmentProfile,
// and authority ceiling immediately before creating or launching an automated run.
func revalidateAutomationLaunchAtFire(
	store state.Store,
	runner Runner,
	workflowID, workflowDigest, workspaceID, environmentProfile string,
	effPlanJSON []byte,
	input json.RawMessage,
	authority *state.ExecutionAuthority,
) (*plan.Plan, []byte, string, error) {
	if authority != nil && authority.GrantID != "" &&
		!authority.PermitsWorkflowID(workflowID) && !authority.PermitsWorkflowDigest(workflowDigest) {
		return nil, nil, "", state.ErrAuthorityDenied
	}

	authoredRaw, err := store.GetWorkflowVersion(workflowDigest)
	if err != nil {
		return nil, nil, "", fmt.Errorf("pinned workflow unavailable: %w", err)
	}
	var authored plan.Plan
	if err := json.Unmarshal(authoredRaw, &authored); err != nil || authored.VerifyDigest() != nil || authored.Digest != workflowDigest {
		return nil, nil, "", errors.New("pinned workflow digest mismatch")
	}

	chosenRaw := authoredRaw
	chosenPlan := authored
	if len(effPlanJSON) > 0 {
		var eff plan.Plan
		if err := json.Unmarshal(effPlanJSON, &eff); err != nil || eff.VerifyDigest() != nil {
			return nil, nil, "", errors.New("effective plan digest mismatch")
		}
		chosenRaw = effPlanJSON
		chosenPlan = eff
	} else if workspaceID != "" {
		chosenPlan.WorkspaceID = workspaceID
		if _, err := chosenPlan.ComputeDigest(); err != nil {
			return nil, nil, "", err
		}
		chosenRaw, _ = json.Marshal(chosenPlan)
	}

	if coord := coordinatorFromRunner(runner); coord != nil && (chosenPlan.WorkspaceID != "" || environmentProfile != "") {
		checkIn := input
		if len(checkIn) == 0 {
			checkIn = json.RawMessage(`{}`)
		}
		if environmentProfile != "" {
			prof, ok := coord.EnvironmentProfiles[environmentProfile]
			if !ok {
				return nil, nil, "", fmt.Errorf("environment profile %q is no longer configured", environmentProfile)
			}
			if err := prof.Validate(environmentProfile); err != nil {
				return nil, nil, "", err
			}
			if err := coord.AuthorizePlanWorkspaceForEnvironment(&chosenPlan, checkIn); err != nil {
				return nil, nil, "", err
			}
		} else if err := coord.AuthorizePlanWorkspace(&chosenPlan, checkIn); err != nil {
			return nil, nil, "", err
		}
		chosenRaw, _ = json.Marshal(chosenPlan)
	}

	authorityWS := chosenPlan.WorkspaceID
	if coord := coordinatorFromRunner(runner); coord != nil {
		authorityWS = coord.validationWorkspace(authorityWS, &chosenPlan, environmentProfile)
	}
	// Pin a resolved reserved default into the plan being launched so the
	// run record and engine-side authority checks use the identity that
	// dispatch will execute (legacy stored definitions may still omit it).
	if environmentProfile == "" && chosenPlan.WorkspaceID == "" && authorityWS != "" {
		chosenPlan.WorkspaceID = authorityWS
		if _, err := chosenPlan.ComputeDigest(); err != nil {
			return nil, nil, "", err
		}
		chosenRaw, _ = json.Marshal(chosenPlan)
	}
	if err := plan.ValidatePlanAgainstAuthority(&chosenPlan, authorityWS, environmentProfile, authority); err != nil {
		return nil, nil, "", err
	}

	return &chosenPlan, chosenRaw, chosenPlan.Digest, nil
}

func activeAutomationAuthority(store state.Store, runner Runner, principal string, pinned *state.ExecutionAuthority) (*state.ExecutionAuthority, error) {
	if revocations, ok := store.(state.PrincipalAuthorityStore); ok {
		identities := []string{principal}
		if pinned != nil && pinned.GrantID != "" {
			identities = append(identities, pinned.GrantID, "grant:"+pinned.GrantID)
		}
		for _, identity := range identities {
			revoked, err := revocations.IsPrincipalRevoked(identity)
			if err != nil {
				return nil, err
			}
			if revoked {
				return nil, fmt.Errorf("%w: %s", state.ErrPrincipalRevoked, identity)
			}
		}
	}
	if checker, ok := runner.(interface {
		LiveAutomationAuthority(string, *state.ExecutionAuthority) (*state.ExecutionAuthority, error)
	}); ok {
		return checker.LiveAutomationAuthority(principal, pinned)
	}
	return pinned, nil
}

func registerCorrelations(mux *http.ServeMux, store state.Store) {
	mux.HandleFunc("/v1/correlations", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			writeError(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "use GET")
			return
		}
		as, ok := store.(trigger.AdminStore)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, CodeStoreError, "correlation storage unavailable")
			return
		}
		ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
		key := strings.TrimSpace(r.URL.Query().Get("key"))
		if ns != "" && key != "" {
			rec, err := as.GetCorrelation(ns, key)
			if err != nil {
				writeError(w, http.StatusNotFound, CodeNotFound, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, rec)
			return
		}
		items, err := as.ListCorrelations(ns)
		if err != nil {
			writeError(w, http.StatusInternalServerError, CodeStoreError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"correlations": items})
	})
}
