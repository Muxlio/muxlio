package plan

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/muxlio/muxlio-core/internal/diagnostic"
	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

type protectedInvocationContext struct {
	enabled          bool
	resolvedExecutor string
	reservation      state.ProtectedEffectRecord
	quota            state.ProtectedQuotaSpec
	alreadyCompleted bool
	cachedOutputs    map[string]any
}

func protectedEffectKey(runID, actID, profileName string) string {
	if identity.IsCompact(runID) {
		return identity.Derive("protected-effect", runID, actID, profileName)
	}
	sum := sha256.Sum256([]byte("muxlio-protected-effect-v1:" + runID + "\x00" + actID + "\x00" + profileName))
	return "peff_" + hex.EncodeToString(sum[:12])
}

func protectedApprovalRequestID(actID, profileName, profRev, authRev, payloadDigest, effectKey string) string {
	if identity.IsCompact(actID) {
		return identity.Derive("protected-approval", actID, profileName, profRev, authRev, payloadDigest, effectKey)
	}
	sum := sha256.Sum256([]byte("muxlio-protected-approval-v1:" + actID + "\x00" + profileName + "\x00" + profRev + "\x00" + authRev + "\x00" + payloadDigest + "\x00" + effectKey))
	return "req_prot_" + hex.EncodeToString(sum[:10])
}

func canonicalProtectedPayloadDigest(inputs map[string]any) (string, error) {
	clean := make(map[string]any, len(inputs))
	for k, v := range inputs {
		if k == "workspace" {
			continue
		}
		clean[k] = v
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func buildProtectedApprovalSchema(profileName, profRev, payloadDigest, effectKey string) json.RawMessage {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"approved", "profileRevision", "payloadDigest", "effectKey"},
		"properties": map[string]any{
			"approved":        map[string]any{"type": "boolean"},
			"profileName":     map[string]any{"type": "string", "const": profileName},
			"profileRevision": map[string]any{"type": "string", "const": profRev},
			"payloadDigest":   map[string]any{"type": "string", "const": payloadDigest},
			"effectKey":       map[string]any{"type": "string", "const": effectKey},
			"reason":          map[string]any{"type": "string"},
		},
	}
	raw, _ := json.Marshal(schema)
	return raw
}

func protectedDiag(code, msg, fix, runID, subgraph, nodeID string) error {
	d := diagnostic.New(code, "runtime", msg, fix)
	d.RunID = runID
	d.Subgraph = subgraph
	d.NodeID = nodeID
	return &d
}

// prepareProtectedInvocation enforces F12 direct-bypass protection, caller/workflow
// authorization, JSON Schema + target allowlist validation, optional exact-input
// approval via input_requests, transactional quota reservation, and immutable
// operator credential/parameter binding BEFORE any dispatch occurs.
func (e *Engine) prepareProtectedInvocation(
	runID, subgraph, actID string,
	node *Node,
	req *workers.ExecuteRequest,
	inputs map[string]any,
) (*protectedInvocationContext, error) {
	execProfName, isProtExec := workers.IsProtectedExecutorName(node.Executor)
	paramProfName := workers.ProtectedProfileFromParams(node.Params)
	if isProtExec && paramProfName != "" && execProfName != paramProfName {
		return nil, protectedDiag("MUXLIO_PROTECTED_PROFILE_CONFLICT",
			fmt.Sprintf("node %q specifies conflicting protected profiles %q and %q", node.ID, execProfName, paramProfName),
			"Use a single protected/<profile> executor name without conflicting params.", runID, subgraph, node.ID)
	}
	profileName := execProfName
	if profileName == "" {
		profileName = paramProfName
	}

	// Direct-bypass protection: check node.Executor and fallbackExecutors against protected underlying capabilities!
	if profileName == "" {
		for pName, prof := range e.ProtectedProfiles {
			norm := prof.Normalized()
			if !prof.DeniesDirectBypass() {
				continue
			}
			if node.Executor == norm.Executor {
				return nil, protectedDiag("MUXLIO_PROTECTED_BYPASS_DENIED",
					fmt.Sprintf("executor %q is owned by protected profile %q and cannot be invoked directly", node.Executor, pName),
					fmt.Sprintf("Invoke %q via executor \"protected/%s\" with an authorized workflow.", norm.Executor, pName),
					runID, subgraph, node.ID)
			}
			for _, fb := range node.FallbackExecutors {
				if fb == norm.Executor {
					return nil, protectedDiag("MUXLIO_PROTECTED_BYPASS_DENIED",
						fmt.Sprintf("fallback executor %q is owned by protected profile %q and cannot be invoked directly", fb, pName),
						"Remove the protected capability from fallbackExecutors.", runID, subgraph, node.ID)
				}
			}
		}
		return &protectedInvocationContext{}, nil
	}

	// Protected invocation requested!
	if len(node.FallbackExecutors) > 0 {
		return nil, protectedDiag("MUXLIO_PROTECTED_BYPASS_DENIED",
			fmt.Sprintf("protected invocation %q must not declare fallbackExecutors", profileName),
			"Remove fallbackExecutors from protected executor steps.", runID, subgraph, node.ID)
	}
	if len(node.Params) > 0 {
		var rawParams map[string]json.RawMessage
		if err := json.Unmarshal(node.Params, &rawParams); err != nil {
			return nil, protectedDiag("MUXLIO_PROTECTED_PARAM_OVERRIDE_DENIED",
				fmt.Sprintf("invalid params on protected node %q: %v", node.ID, err),
				"Remove untrusted params from protected executor steps.", runID, subgraph, node.ID)
		}
		for k := range rawParams {
			if k != "protectedProfile" && k != "isolation" {
				return nil, protectedDiag("MUXLIO_PROTECTED_PARAM_OVERRIDE_DENIED",
					fmt.Sprintf("workflow parameter %q cannot override operator-owned protected profile %q", k, profileName),
					"Configure parameters and secretRefs exclusively in the operator's protectedProfiles definition.",
					runID, subgraph, node.ID)
			}
		}
	}

	prof, exists := e.ProtectedProfiles[profileName]
	if !exists {
		return nil, protectedDiag("MUXLIO_PROTECTED_PROFILE_UNKNOWN",
			fmt.Sprintf("protected profile %q is not configured", profileName),
			"Configure the protected profile on the coordinator or choose an authorized profile.", runID, subgraph, node.ID)
	}
	if err := prof.Validate(profileName); err != nil {
		return nil, protectedDiag("MUXLIO_PROTECTED_PROFILE_INVALID", err.Error(),
			"Fix the operator protected profile configuration.", runID, subgraph, node.ID)
	}
	norm := prof.Normalized()
	if req.ExcludesExecutor(norm.Executor) {
		return nil, protectedDiag("MUXLIO_EXCLUDED_EXECUTOR",
			fmt.Sprintf("this task excludes the executor %q configured by the protected profile", norm.Executor),
			"Use a protected profile with an eligible executor or update excludedExecutors.", runID, subgraph, node.ID)
	}
	profRev := norm.Revision()

	// 1. Caller & workflow version authorization (F08 + F12) BEFORE credentials/quota/dispatch!
	verifyAuth := func() (*state.ExecutionAuthority, string, string, string, error) {
		ceiling, authRev, authErr := e.resolveEffectiveAuthority(runID)
		if authErr != nil {
			return nil, "", "", "", protectedDiag("MUXLIO_AUTHORITY_DENIED", authErr.Error(),
				"Grant protected profile authority to the caller or avoid revoked credentials.", runID, subgraph, node.ID)
		}
		run, _ := e.store.GetRun(runID)
		callerID := e.SubmissionMetadata.CallerID
		planDigest := e.plan.Digest
		if run != nil {
			if run.CallerID != "" {
				callerID = run.CallerID
			}
			if run.PlanDigest != "" {
				planDigest = run.PlanDigest
			}
		}
		if ceiling != nil && !ceiling.PermitsProtectedProfile(profileName) {
			return nil, "", "", "", protectedDiag("MUXLIO_AUTHORITY_DENIED",
				fmt.Sprintf("protected profile %q is not permitted by caller authority", profileName),
				"Add the profile to allowedProfiles on the caller's access grant.", runID, subgraph, node.ID)
		}
		if len(norm.AllowedCallers) > 0 {
			matched := false
			for _, ac := range norm.AllowedCallers {
				if ac == callerID || (ceiling != nil && ceiling.GrantID != "" && (ac == ceiling.GrantID || ac == "grant:"+ceiling.GrantID)) {
					matched = true
					break
				}
			}
			if !matched {
				return nil, "", "", "", protectedDiag("MUXLIO_PROTECTED_UNAUTHORIZED",
					fmt.Sprintf("caller %q is not authorized to invoke protected profile %q", callerID, profileName),
					"Authorize this caller in protectedProfile.allowedCallers.", runID, subgraph, node.ID)
			}
		}
		if len(norm.AllowedPlanDigests) > 0 {
			matched := false
			for _, ad := range norm.AllowedPlanDigests {
				if ad == planDigest {
					matched = true
					break
				}
			}
			if !matched {
				return nil, "", "", "", protectedDiag("MUXLIO_PROTECTED_WORKFLOW_DENIED",
					fmt.Sprintf("workflow digest %q is not authorized to invoke protected profile %q", planDigest, profileName),
					"Pin the reviewed workflow digest in protectedProfile.allowedPlanDigests.", runID, subgraph, node.ID)
			}
		}
		return ceiling, authRev, callerID, planDigest, nil
	}

	_, authRev, callerID, planDigest, authCheckErr := verifyAuth()
	if authCheckErr != nil {
		return nil, authCheckErr
	}

	// 2. Validate typed inputs against JSON Schema & external target allowlists BEFORE credentials!
	cleanInputs := make(map[string]any, len(inputs))
	for k, v := range inputs {
		if k == "workspace" {
			continue
		}
		cleanInputs[k] = v
	}
	if sErr := validateJSONValue(cleanInputs, norm.InputSchema, "inputs", "MUXLIO_PROTECTED_INPUT_INVALID"); sErr != nil {
		return nil, protectedDiag("MUXLIO_PROTECTED_INPUT_INVALID",
			fmt.Sprintf("protected profile %q rejected proposal inputs: %v", profileName, sErr),
			"Ensure the proposer step emits typed fields matching the protected profile's inputSchema.", runID, subgraph, node.ID)
	}
	if tErr := norm.ValidateTargetRules(cleanInputs); tErr != nil {
		return nil, protectedDiag("MUXLIO_PROTECTED_TARGET_DENIED", tErr.Error(),
			"Target an allowed external destination configured in protectedProfile.targetRules.", runID, subgraph, node.ID)
	}
	valueUnits, valErr := norm.ExtractQuotaValue(cleanInputs)
	if valErr != nil {
		return nil, protectedDiag("MUXLIO_PROTECTED_INPUT_INVALID", valErr.Error(),
			"Provide a valid non-negative integer quota value field.", runID, subgraph, node.ID)
	}
	payloadDigest, dErr := canonicalProtectedPayloadDigest(cleanInputs)
	if dErr != nil {
		return nil, dErr
	}

	effectKey := protectedEffectKey(runID, actID, profileName)
	ps, hasPS := e.store.(state.ProtectedInvocationStore)
	if !hasPS {
		return nil, protectedDiag("MUXLIO_PROTECTED_UNAVAILABLE", "store does not support protected effect reservations", "", runID, subgraph, node.ID)
	}

	// Fast path: if this exact logical effect already succeeded on a prior attempt, return its durable receipt!
	existing, err := ps.GetProtectedEffect(effectKey)
	if err != nil {
		return nil, err
	}
	if existing != nil && (existing.State == state.ProtectedEffectUncertain ||
		((existing.State == state.ProtectedEffectReserved || existing.State == state.ProtectedEffectSucceeded) &&
			(existing.PayloadDigest != payloadDigest || existing.ProfileRevision != profRev || existing.AuthRevision != authRev))) {
		return nil, protectedDiag("MUXLIO_PROTECTED_EFFECT_UNCERTAIN", "the previous effect has an unresolved outcome or different authorization or inputs",
			"Inspect and reconcile the existing effect before continuing.", runID, subgraph, node.ID)
	}
	if existing != nil && existing.State == state.ProtectedEffectSucceeded {
		outputs, err := protectedReceipt(node, *existing)
		return &protectedInvocationContext{alreadyCompleted: true, cachedOutputs: outputs}, err
	}

	// 3. Optional exact-input approval via InputRequest!
	var approvalReqID, approverID string
	var approvedAt, approvalExpiresAt *time.Time
	if norm.Approval != nil && norm.Approval.Required {
		approvalReqID = protectedApprovalRequestID(actID, profileName, profRev, authRev, payloadDigest, effectKey)
		if err := ps.SaveProtectedEffect(state.ProtectedEffectRecord{
			EffectKey:         effectKey,
			RunID:             runID,
			ActivationID:      actID,
			ProfileName:       profileName,
			ProfileRevision:   profRev,
			CallerID:          callerID,
			PlanDigest:        planDigest,
			AuthRevision:      authRev,
			PayloadDigest:     payloadDigest,
			ValueUnits:        valueUnits,
			ApprovalRequestID: approvalReqID,
			State:             state.ProtectedEffectPendingApproval,
		}); err != nil {
			return nil, err
		}
		inReq := &state.InputRequest{
			RunID:        runID,
			ActivationID: actID,
			RequestID:    approvalReqID,
			Name:         "protected_approval:" + profileName,
			Schema:       buildProtectedApprovalSchema(profileName, profRev, payloadDigest, effectKey),
			Permissions:  norm.Approval.Permissions,
		}
		if norm.Approval.ExpiresSeconds > 0 {
			due := time.Now().UTC().Add(time.Duration(norm.Approval.ExpiresSeconds * float64(time.Second)))
			inReq.ExpiresAt = &due
		}
		if err := e.store.CreateInputRequest(inReq); err != nil {
			return nil, fmt.Errorf("muxlio: creating protected approval request %q: %w", approvalReqID, err)
		}
		current, err := e.store.GetInputRequest(runID, approvalReqID)
		if err != nil {
			return nil, err
		}
		if current.State != state.InputRequestFulfilled {
			if current.State == state.InputRequestExpired || current.State == state.InputRequestCancelled {
				return nil, protectedDiag("MUXLIO_PROTECTED_APPROVAL_EXPIRED",
					fmt.Sprintf("protected approval request %q is %s", approvalReqID, current.State),
					"Retry the run and submit timely exact-input approval.", runID, subgraph, node.ID)
			}
			if _, err := e.store.TransitionRunState(runID, []string{RunRunning, RunWaiting}, RunWaiting); err != nil {
				return nil, err
			}
			if err := e.store.SetActivationState(actID, ActWaiting); err != nil {
				return nil, err
			}
			ticker := time.NewTicker(40 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-e.context().Done():
					return nil, e.context().Err()
				case <-ticker.C:
					if err := e.checkpoint(); err != nil {
						return nil, err
					}
					_, _ = e.store.ExpireInputRequests(time.Now())
					current, err = e.store.GetInputRequest(runID, approvalReqID)
					if err != nil {
						return nil, err
					}
					if current.State == state.InputRequestFulfilled {
						_, _ = e.store.TransitionRunState(runID, []string{RunWaiting}, RunRunning)
						_ = e.store.SetActivationState(actID, ActRunning)
						goto approvalResolved
					}
					if current.State == state.InputRequestExpired || current.State == state.InputRequestCancelled {
						return nil, protectedDiag("MUXLIO_PROTECTED_APPROVAL_EXPIRED",
							fmt.Sprintf("protected approval request %q is %s", approvalReqID, current.State),
							"Retry the run and submit timely exact-input approval.", runID, subgraph, node.ID)
					}
				}
			}
		}
	approvalResolved:
		// Verify exact approval bindings AND re-verify live F08/F12 authority & profile revision at dispatch!
		respMap, _ := current.Response.(map[string]any)
		approvedBool, _ := respMap["approved"].(bool)
		gotProfRev, _ := respMap["profileRevision"].(string)
		gotPayloadDig, _ := respMap["payloadDigest"].(string)
		gotEffKey, _ := respMap["effectKey"].(string)
		if gotProfRev != profRev || gotPayloadDig != payloadDigest || gotEffKey != effectKey {
			return nil, protectedDiag("MUXLIO_PROTECTED_APPROVAL_INVALIDATED",
				"approval response does not match exact profileRevision, payloadDigest, or effectKey",
				"Submit a fresh approval bound to the exact validated payload digest and profile revision.", runID, subgraph, node.ID)
		}
		if !approvedBool {
			_ = ps.FinalizeProtectedEffect(effectKey, "", state.ProtectedEffectFailed, nil, "rejected by approver", time.Now().UTC())
			return nil, protectedDiag("MUXLIO_PROTECTED_APPROVAL_REJECTED",
				fmt.Sprintf("protected invocation of %q was denied by approver %q", profileName, current.ResponderID),
				"Adjust the proposal or obtain operator approval.", runID, subgraph, node.ID)
		}
		// Re-check live authority and profile revision after waiting!
		latestProf, stillExists := e.ProtectedProfiles[profileName]
		if !stillExists || latestProf.Normalized().Revision() != profRev {
			return nil, protectedDiag("MUXLIO_PROTECTED_APPROVAL_INVALIDATED",
				fmt.Sprintf("protected profile %q changed while awaiting approval", profileName),
				"Re-run and approve against the updated profile revision.", runID, subgraph, node.ID)
		}
		_, latestAuthRev, _, _, reAuthErr := verifyAuth()
		if reAuthErr != nil {
			return nil, reAuthErr
		}
		if latestAuthRev != authRev {
			return nil, protectedDiag("MUXLIO_PROTECTED_APPROVAL_INVALIDATED",
				"caller execution authority changed after approval was requested",
				"Submit fresh approval under the updated caller authority.", runID, subgraph, node.ID)
		}
		approverID = current.ResponderID
		approvedAt = current.FulfilledAt
		approvalExpiresAt = current.ExpiresAt
		if approvalExpiresAt == nil {
			return nil, protectedDiag("MUXLIO_PROTECTED_APPROVAL_EXPIRED", "exact-input approval expired before dispatch",
				"Request a new approval for the operation.", runID, subgraph, node.ID)
		}
	}

	// Bind the operator executor, scratch isolation, fixed parameters, and secrets.
	req.Executor = norm.Executor
	req.WorkspaceMode = "empty"
	req.WorkspaceID = ""
	req.Workspace = ""
	req.WorkspaceDigest = ""
	req.Inputs = cleanInputs
	req.Params = norm.FixedParams
	req.Effect = norm.Effect
	req.SecretRefs = norm.SecretRefs
	req.ProtectedProfileBound = true
	req.ProtectedProfileName = profileName
	req.ProtectedProfileRevision = profRev
	req.AuthorizationRevision = authRev
	req.ApprovalExpiresAt = approvalExpiresAt
	req.ProtectedExecutablePath = norm.ExecutablePath
	req.ProtectedExecutableSHA256 = norm.ExecutableSHA256

	var secretEnvKeys []string
	for k := range norm.SecretRefs {
		secretEnvKeys = append(secretEnvKeys, k)
	}
	sort.Strings(secretEnvKeys)
	req.Policy = &workers.ExecutionPolicy{
		Required:            len(secretEnvKeys) > 0,
		AllowedCapabilities: []string{norm.Executor},
		AllowedSecrets:      secretEnvKeys,
	}
	if len(norm.FixedParams) > 0 {
		var fixedCfg struct {
			Policy *workers.ExecutionPolicy `json:"executionPolicy"`
		}
		if json.Unmarshal(norm.FixedParams, &fixedCfg) == nil && fixedCfg.Policy != nil {
			req.Policy = fixedCfg.Policy
		}
	}
	if len(norm.PlacementLabels) > 0 {
		clonedLabels := make(map[string]string, len(req.PlacementLabels)+len(norm.PlacementLabels))
		for k, v := range req.PlacementLabels {
			if k != "muxlio.dev/environment" {
				clonedLabels[k] = v
			}
		}
		for k, v := range norm.PlacementLabels {
			clonedLabels[k] = v
		}
		req.PlacementLabels = clonedLabels
	}

	_ = e.store.AppendEvent(runID, "protected_effect.authorized", effectKey, map[string]any{
		"effectKey":         effectKey,
		"activationId":      actID,
		"profileName":       profileName,
		"profileRevision":   profRev,
		"payloadDigest":     payloadDigest,
		"authRevision":      authRev,
		"approvalRequestId": approvalReqID,
		"approverId":        approverID,
	})

	return &protectedInvocationContext{
		enabled:          true,
		resolvedExecutor: norm.Executor,
		reservation: state.ProtectedEffectRecord{
			EffectKey: effectKey, RunID: runID, ActivationID: actID,
			ProfileName: profileName, ProfileRevision: profRev, CallerID: callerID, PlanDigest: planDigest,
			AuthRevision: authRev, PayloadDigest: payloadDigest, ValueUnits: valueUnits,
			ApprovalRequestID: approvalReqID, ApproverID: approverID, ApprovedAt: approvedAt,
		},
		quota: state.ProtectedQuotaSpec{
			MaxPerRun: norm.Quota.MaxPerRun, MaxPerPrincipal: norm.Quota.MaxPerPrincipal, MaxValuePerRun: norm.Quota.MaxValuePerRun,
		},
	}, nil
}

func protectedReceipt(node *Node, rec state.ProtectedEffectRecord) (map[string]any, error) {
	var outputs map[string]any
	if len(rec.Receipt) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(rec.Receipt))
		decoder.UseNumber()
		if err := decoder.Decode(&outputs); err != nil {
			return nil, fmt.Errorf("invalid receipt for completed protected effect %q: %w", rec.EffectKey, err)
		}
	}
	if err := ValidateExecuteOutputs(node.Outputs, outputs); err != nil {
		return nil, err
	}
	return outputs, nil
}

func (e *Engine) reserveProtectedAttempt(pi *protectedInvocationContext, req workers.ExecuteRequest, subgraph, replayOf string) (state.ProtectedEffectRecord, error) {
	rec := pi.reservation
	rec.AttemptID = req.AttemptID
	store := e.store.(state.ProtectedInvocationStore)
	if req.ApprovalExpiresAt != nil && !time.Now().Before(*req.ApprovalExpiresAt) {
		existing, err := store.GetProtectedEffect(rec.EffectKey)
		if err != nil {
			return state.ProtectedEffectRecord{}, err
		}
		if existing != nil {
			rec = *existing
		} else {
			rec = state.ProtectedEffectRecord{}
		}
		return rec, protectedDiag("MUXLIO_PROTECTED_APPROVAL_EXPIRED", "exact-input approval expired before dispatch",
			"Request a new approval for the operation.", req.RunID, subgraph, req.NodeID)
	}
	reserved, err := store.ReserveProtectedEffect(rec, pi.quota, replayOf)
	if errors.Is(err, state.ErrProtectedQuotaExceeded) {
		err = protectedDiag("MUXLIO_PROTECTED_QUOTA_EXCEEDED", err.Error(),
			"Reduce the number or value of protected operations or increase protectedProfile.quota.", req.RunID, subgraph, req.NodeID)
	} else if errors.Is(err, state.ErrProtectedEffectUncertain) || (err == nil && reserved.State == state.ProtectedEffectSucceeded && !reserved.MatchesAuthorization(rec)) {
		err = protectedDiag("MUXLIO_PROTECTED_EFFECT_UNCERTAIN", "the previous effect has an unresolved outcome or different authorization or inputs",
			"Inspect and reconcile the existing effect before continuing.", req.RunID, subgraph, req.NodeID)
	}
	return reserved, err
}

func (e *Engine) finalizeProtectedInvocation(
	pi *protectedInvocationContext,
	runID, attemptID, attemptState string,
	result workers.ExecuteResult,
	admissionExpired bool,
	failureMsg string,
) {
	if pi == nil || !pi.enabled || pi.alreadyCompleted {
		return
	}
	ps, ok := e.store.(state.ProtectedInvocationStore)
	if !ok {
		return
	}
	now := time.Now().UTC()
	switch {
	case attemptState == "succeeded":
		receiptRaw, _ := json.Marshal(result.Outputs)
		_ = ps.FinalizeProtectedEffect(pi.reservation.EffectKey, attemptID, state.ProtectedEffectSucceeded, receiptRaw, "", now)
		_ = e.store.AppendEvent(runID, "protected_effect.succeeded", pi.reservation.EffectKey, map[string]any{
			"effectKey":       pi.reservation.EffectKey,
			"attemptId":       attemptID,
			"profileName":     pi.reservation.ProfileName,
			"profileRevision": pi.reservation.ProfileRevision,
			"payloadDigest":   pi.reservation.PayloadDigest,
		})
	case attemptState == "awaiting_reconciliation" || attemptState == "uncertain":
		_ = ps.FinalizeProtectedEffect(pi.reservation.EffectKey, attemptID, state.ProtectedEffectUncertain, nil, failureMsg, now)
		_ = e.store.AppendEvent(runID, "protected_effect.uncertain", pi.reservation.EffectKey, map[string]any{
			"effectKey":   pi.reservation.EffectKey,
			"attemptId":   attemptID,
			"profileName": pi.reservation.ProfileName,
			"reason":      failureMsg,
		})
	case admissionExpired || attemptState == "resolved":
		_ = ps.FinalizeProtectedEffect(pi.reservation.EffectKey, attemptID, state.ProtectedEffectNotApplied, nil, failureMsg, now)
	default:
		// If remoteTerminalFailure confirmed the operation did not apply, release reservation as failed;
		// otherwise keep reserved for in-node retries or mark failed on terminal non-uncertain failure.
		_ = ps.FinalizeProtectedEffect(pi.reservation.EffectKey, attemptID, state.ProtectedEffectFailed, nil, failureMsg, now)
	}
}
