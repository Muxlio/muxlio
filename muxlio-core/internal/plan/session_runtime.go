package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/diagnostic"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

type managedSessionContext struct {
	enabled            bool
	logicalKey         string
	affinityID         string
	policy             string
	compatFP           string
	effectiveModel     string
	binding            *state.SessionBinding
	expected           *state.SessionBinding
	mode               string // create | resume | stateless
	turnNumber         int
	inputDigests       map[string]string
	committedAttemptID string
}

func computePlanInputDigests(inputs map[string]any) map[string]string {
	if len(inputs) == 0 {
		return nil
	}
	keys := make([]string, 0, len(inputs))
	for k := range inputs {
		if k == "workspace" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		val := inputs[k]
		if obj, ok := val.(map[string]any); ok {
			if _, isArtifact := obj["mime"]; isArtifact {
				if d, ok := obj["digest"].(string); ok && d != "" {
					out[k] = d
					continue
				}
			}
		}
		if raw, err := json.Marshal(val); err == nil {
			sum := sha256.Sum256(raw)
			out[k] = "sha256:" + hex.EncodeToString(sum[:])
		}
	}
	return out
}

func computePlanOutputDigests(outputs map[string]any) map[string]string {
	if len(outputs) == 0 {
		return nil
	}
	keys := make([]string, 0, len(outputs))
	for k := range outputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		val := outputs[k]
		if obj, ok := val.(map[string]any); ok {
			if d, ok := obj["digest"].(string); ok && d != "" {
				out[k] = d
				continue
			}
		}
		if raw, err := json.Marshal(val); err == nil {
			sum := sha256.Sum256(raw)
			out[k] = "sha256:" + hex.EncodeToString(sum[:])
		}
	}
	return out
}

func accountingDigest(acc *contract.Accounting) string {
	if acc == nil {
		return ""
	}
	raw, err := contract.CanonicalAccounting(*acc)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func nodeRequiresPerAttemptIsolation(params json.RawMessage) bool {
	if len(params) == 0 {
		return false
	}
	var p struct {
		Isolation *struct {
			Mode string `json:"mode"`
		} `json:"isolation"`
	}
	if json.Unmarshal(params, &p) != nil || p.Isolation == nil {
		return false
	}
	return p.Isolation.Mode == "required"
}

type descriptorHolder interface {
	Descriptor(executor string) (*contract.AdapterManifest, error)
}

type fakeSessionSupport interface {
	SupportsSessionV2(executor string) bool
}

// executorSupportsSessionV2 checks whether the configured executor (or any
// compatible agent when executor is agent/any) supports structured session v2.
func (e *Engine) executorSupportsSessionV2(req workers.ExecuteRequest) bool {
	if fake, ok := e.executor.(fakeSessionSupport); ok {
		return fake.SupportsSessionV2(req.Executor)
	}
	if holder, ok := e.executor.(descriptorHolder); ok {
		if !workers.IsAnyAgent(req.Executor) {
			m, err := holder.Descriptor(req.Executor)
			return err == nil && workers.ManifestSupportsSessionV2(m)
		}
		probeReq := req
		probeReq.Session = &contract.SessionRequest{Mode: "create", Generation: 1, TurnNumber: 1}
		if selector, ok := e.executor.(workers.ExecutorSelector); ok {
			_, err := selector.SelectExecutor(probeReq, nil)
			return err == nil
		}
		return false
	}
	if _, queued := e.executor.(workers.QueuedExecutor); queued {
		if registry, ok := e.store.(workerRegistry); ok {
			workersList, err := registry.ListWorkers(time.Now().Add(-90 * time.Second))
			if err != nil {
				return false
			}

			probeReq := req
			probeReq.Session = &contract.SessionRequest{Mode: "create", Generation: 1, TurnNumber: 1}
			for _, w := range workersList {
				if w.Draining || w.Capacity <= 0 {
					continue
				}
				workerProbe := probeReq
				if workerProbe.WorkspaceID != "" && workerProbe.WorkspaceWorkerID == "" && w.Labels[workers.WorkspaceIdentityLabelPrefix+workerProbe.WorkspaceID] == "true" {
					workerProbe.WorkspaceWorkerID = w.ID
				}
				if workers.IsAnyAgent(req.Executor) {
					if len(workers.CompatibleAgents(workerProbe, w)) > 0 {
						return true
					}
				} else {
					raw, marshalErr := json.Marshal(workerProbe)
					if marshalErr == nil && workers.MatchWorkerDispatch(w.ID, req.Executor, raw, w.Capabilities, w.Labels) {
						return true
					}
				}
			}
			return false
		}
	}
	return false
}

func (e *Engine) prepareManagedSession(runID, subgraph string, node *Node, scope []string, req *workers.ExecuteRequest, inputs map[string]any) (*managedSessionContext, error) {
	if node.Session != nil || node.SessionID != "" || node.RemoteTask != nil {
		return &managedSessionContext{}, nil
	}
	loopSGs := LoopSubgraphs(e.plan)
	spec := EffectiveSessionSpec(e.plan, subgraph, node, loopSGs)
	if !spec.Enabled {
		if spec.Policy == SessionPolicyFresh {
			req.Session = nil
			if node.SessionAffinity != "" || node.SessionPolicy != "" {
				return &managedSessionContext{
					enabled:      false,
					policy:       SessionPolicyFresh,
					mode:         "stateless",
					inputDigests: computePlanInputDigests(inputs),
				}, nil
			}
		}
		return &managedSessionContext{}, nil
	}

	if e.EnvironmentGate != nil && !strings.HasPrefix(req.Executor, "protected/") {
		if gErr := e.EnvironmentGate(runID); gErr != nil {
			return nil, gErr
		}
	}
	ceiling, authRev, authErr := e.resolveEffectiveAuthority(runID)
	if authErr != nil {
		return nil, fmt.Errorf("muxlio: execution authority: %w", authErr)
	}
	if ceiling != nil {
		constrained, cErr := workers.ConstrainExecuteRequestByAuthority(*req, ceiling)
		if cErr != nil {
			return nil, fmt.Errorf("muxlio: execution authority: %w", cErr)
		}
		*req = constrained
	}

	_, requiresSession := req.RequiredCapabilities[contract.CapabilitySession]
	allowStateless := spec.Policy == SessionPolicyReuse && !requiresSession
	logicalKey := ResolveSessionLogicalKey(runID, e.plan.Root, scope, spec.AffinityID).Key
	compatReq := *req
	compatReq.WorkspaceDigest = e.plan.WorkspaceDigest
	compat, err := BuildSessionCompatibilityConfig(compatReq, authRev)
	if err != nil {
		return nil, err
	}
	compatFP, err := compat.Fingerprint()
	if err != nil {
		return nil, err
	}
	inputDigests := computePlanInputDigests(inputs)

	binding, err := e.store.GetSessionBinding(runID, logicalKey)
	if err != nil {
		return nil, err
	}
	var expected *state.SessionBinding
	if binding != nil {
		cp := *binding
		expected = &cp
	}
	saveBinding := func() error {
		if err := e.store.CompareAndSaveSessionBinding(*binding, expected); err != nil {
			return err
		}
		cp := *binding
		expected = &cp
		return nil
	}
	now := time.Now().UTC()
	activation := activationID(runID, scope, node.ID)
	if _, queued := e.executor.(workers.QueuedExecutor); queued && binding != nil && binding.CompatibilityFingerprint == compatFP {
		attemptID := binding.InFlightAttemptID
		committedID := ""
		mode, turn := "create", binding.LastCommittedTurn+1
		if binding.Handle != nil {
			mode = "resume"
		}
		if attemptID == "" && binding.State == state.SessionBindingActive && binding.LastAttemptID != "" {
			receipt, err := e.store.GetSessionTurnReceipt(binding.LastAttemptID)
			if err != nil {
				return nil, err
			}
			if receipt != nil && receipt.ActivationID == activation && receipt.SessionGeneration == binding.Generation &&
				receipt.TurnNumber == binding.LastCommittedTurn && receipt.ProviderCompleted {
				attemptID, committedID, mode, turn = receipt.AttemptID, receipt.AttemptID, receipt.Mode, receipt.TurnNumber
			}
		}
		if attemptID != "" {
			attempts, err := e.store.ListExecutionAttempts(runID, activation)
			if err != nil {
				return nil, err
			}
			for _, attempt := range attempts {
				if attempt.ID != attemptID || (attempt.State != "queued" && attempt.State != "running") {
					continue
				}
				req.Session = &contract.SessionRequest{Mode: mode, Generation: binding.Generation, AllowStateless: mode == "create" && allowStateless,
					TurnNumber: turn, PriorInputDigests: binding.PriorInputDigests}
				if mode == "resume" {
					req.Session.Handle, req.Executor = binding.Handle, binding.SelectedExecutor
				}
				req.SessionLogicalKey = logicalKey
				return &managedSessionContext{enabled: true, logicalKey: logicalKey, affinityID: spec.AffinityID,
					policy: spec.Policy, compatFP: compatFP, effectiveModel: compat.Model, binding: binding, expected: expected,
					mode: mode, turnNumber: turn, inputDigests: inputDigests, committedAttemptID: committedID}, nil
			}
		}
	}

	// Reconcile uncertain bindings against durable turn receipts if one arrived
	// before coordinator restart.
	if binding != nil && binding.InFlightAttemptID != "" {
		receipt, rErr := e.store.GetSessionTurnReceipt(binding.InFlightAttemptID)
		if rErr != nil {
			return nil, rErr
		}
		if receipt != nil && receipt.RunID == runID && receipt.SessionGeneration == binding.Generation {
			if receipt.NotStarted {
				binding.InFlightAttemptID = ""
				binding.InFlightAssignmentID, binding.InFlightGeneration = "", 0
				if binding.Handle != nil {
					binding.State = state.SessionBindingActive
				} else {
					binding.State = state.SessionBindingPending
				}
				binding.Reason = ""
				binding.UpdatedAt = now
				if err := saveBinding(); err != nil {
					return nil, err
				}
			} else if receipt.ProviderCompleted && receipt.Handle != nil && receipt.TurnNumber == binding.LastCommittedTurn+1 {
				h := *receipt.Handle
				binding.Handle = &h
				binding.SelectedExecutor = receipt.Executor
				binding.OwnerWorker = h.OwnerWorker
				binding.OwnerEnvironment = h.OwnerEnvironment
				binding.RunnerVersion = h.RunnerVersion
				binding.LastCommittedTurn = receipt.TurnNumber
				binding.LastAttemptID = receipt.AttemptID
				binding.InFlightAttemptID = ""
				binding.InFlightAssignmentID, binding.InFlightGeneration = "", 0
				binding.State = state.SessionBindingActive
				binding.Reason = ""
				binding.UpdatedAt = now
				if err := saveBinding(); err != nil {
					return nil, err
				}
				if receipt.ActivationID == activation && !receipt.OutputValidated {
					d := diagnostic.New("MUXLIO_SESSION_OUTPUTS_UNAVAILABLE", "runtime",
						"The provider completed the previous turn, but its workflow outputs could not be recovered.",
						"Inspect the recorded session receipt before submitting a corrective turn.")
					d.RunID, d.NodeID, d.Subgraph = runID, node.ID, subgraph
					return nil, &d
				}
			}
		}
	}

	if binding != nil && (binding.InFlightAttemptID != "" || binding.State == state.SessionBindingUncertain) {
		msg := fmt.Sprintf("session %q (logicalKey=%s, generation=%d) has an unconfirmed turn %q; explicit operator session reset or attempt resolution is required before continuing", spec.AffinityID, logicalKey, binding.Generation, binding.InFlightAttemptID)
		d := diagnostic.New("MUXLIO_SESSION_UNCERTAIN", "runtime", msg, "Inspect the run's sessions and call POST /v1/runs/<runId>/sessions/reset or resolve the held attempt.")
		d.RunID = runID
		d.NodeID = node.ID
		d.Subgraph = subgraph
		return nil, &d
	}

	if binding == nil {
		binding = &state.SessionBinding{
			RunID:                    runID,
			LogicalKey:               logicalKey,
			AffinityID:               spec.AffinityID,
			Policy:                   spec.Policy,
			Generation:               1,
			State:                    state.SessionBindingPending,
			EffectiveModel:           compat.Model,
			CompatibilityFingerprint: compatFP,
			UpdatedAt:                now,
		}
	}

	// Validate active binding compatibility and expiration before resuming.
	if binding.State == state.SessionBindingActive && binding.Handle != nil {
		var mismatchReason string
		if binding.CompatibilityFingerprint != compatFP {
			mismatchReason = "compatibility_fingerprint_changed"
		} else if !workers.IsAnyAgent(node.Executor) && binding.SelectedExecutor != "" && binding.SelectedExecutor != node.Executor {
			mismatchReason = fmt.Sprintf("executor_changed:%s->%s", binding.SelectedExecutor, node.Executor)
		} else if !now.Before(binding.Handle.ExpiresAt) {
			mismatchReason = "session_expired"
		}

		if mismatchReason != "" {
			code := "MUXLIO_SESSION_INCOMPATIBLE"
			if mismatchReason == "session_expired" {
				code = "MUXLIO_SESSION_EXPIRED"
			}
			d := diagnostic.New(code, "runtime", fmt.Sprintf("session %q cannot be resumed (%s)", spec.AffinityID, mismatchReason), "Reset the session explicitly before starting a new conversation.")
			d.RunID, d.NodeID, d.Subgraph = runID, node.ID, subgraph
			return nil, &d
		}
	}
	if binding.State == state.SessionBindingInvalidated {
		d := diagnostic.New("MUXLIO_SESSION_INCOMPATIBLE", "runtime", fmt.Sprintf("session %q is invalidated (%s)", spec.AffinityID, binding.Reason), "Reset the session explicitly before starting a new conversation.")
		d.RunID, d.NodeID, d.Subgraph = runID, node.ID, subgraph
		return nil, &d
	}

	// Resume path: pin SelectedExecutor and OwnerWorker/OwnerEnvironment via Handle!
	if binding.State == state.SessionBindingActive && binding.Handle != nil {
		turnNumber := binding.LastCommittedTurn + 1
		h := *binding.Handle
		req.Executor = binding.SelectedExecutor
		req.SessionLogicalKey = logicalKey
		req.Session = &contract.SessionRequest{
			Mode:              "resume",
			Handle:            &h,
			Generation:        binding.Generation,
			TurnNumber:        turnNumber,
			PriorInputDigests: binding.PriorInputDigests,
		}
		binding.Policy = spec.Policy
		binding.UpdatedAt = now
		return &managedSessionContext{
			enabled:        true,
			logicalKey:     logicalKey,
			affinityID:     spec.AffinityID,
			policy:         spec.Policy,
			compatFP:       compatFP,
			effectiveModel: compat.Model,
			binding:        binding,
			expected:       expected,
			mode:           "resume",
			turnNumber:     turnNumber,
			inputDigests:   inputDigests,
		}, nil
	}

	// Create path: check per-attempt scratch-only isolation and session v2 support.
	binding.Policy = spec.Policy
	binding.CompatibilityFingerprint = compatFP
	binding.EffectiveModel = compat.Model

	if nodeRequiresPerAttemptIsolation(node.Params) {
		if spec.Policy == SessionPolicyRequired {
			d := diagnostic.New("MUXLIO_SESSION_ISOLATION_CONFLICT", "runtime", fmt.Sprintf("session %q requires persistence, which is incompatible with per-attempt scratch-only isolation", spec.AffinityID), "Use a managed run-scoped sandbox environment or change sessionPolicy to reuse/fresh.")
			d.RunID = runID
			d.NodeID = node.ID
			d.Subgraph = subgraph
			return nil, &d
		}
		binding.State = state.SessionBindingUnsupported
		binding.Reason = "per_attempt_isolation_required"
		binding.UpdatedAt = now
		if err := saveBinding(); err != nil {
			return nil, err
		}
		_ = e.store.AppendEvent(runID, state.EventSessionUnsupported, logicalKey, map[string]any{
			"logicalKey": logicalKey,
			"affinityId": spec.AffinityID,
			"reason":     binding.Reason,
		})
		req.Session = nil
		return &managedSessionContext{
			enabled:        true,
			logicalKey:     logicalKey,
			affinityID:     spec.AffinityID,
			policy:         spec.Policy,
			compatFP:       compatFP,
			effectiveModel: compat.Model,
			binding:        binding,
			expected:       expected,
			mode:           "stateless",
			turnNumber:     1,
			inputDigests:   inputDigests,
		}, nil
	}

	if spec.Policy == SessionPolicyReuse && !e.executorSupportsSessionV2(*req) {
		binding.State = state.SessionBindingUnsupported
		binding.Reason = "executor_lacks_session_v2"
		binding.UpdatedAt = now
		if err := saveBinding(); err != nil {
			return nil, err
		}
		_ = e.store.AppendEvent(runID, state.EventSessionUnsupported, logicalKey, map[string]any{
			"logicalKey": logicalKey,
			"affinityId": spec.AffinityID,
			"reason":     binding.Reason,
		})
		req.Session = nil
		return &managedSessionContext{
			enabled:        true,
			logicalKey:     logicalKey,
			affinityID:     spec.AffinityID,
			policy:         spec.Policy,
			compatFP:       compatFP,
			effectiveModel: compat.Model,
			binding:        binding,
			expected:       expected,
			mode:           "stateless",
			turnNumber:     1,
			inputDigests:   inputDigests,
		}, nil
	}

	// Session v2 create turn!
	binding.State = state.SessionBindingPending
	binding.Reason = ""
	binding.UpdatedAt = now
	req.SessionLogicalKey = logicalKey
	req.Session = &contract.SessionRequest{
		Mode:           "create",
		AllowStateless: allowStateless,
		Generation:     binding.Generation,
		TurnNumber:     1,
	}
	return &managedSessionContext{
		enabled:        true,
		logicalKey:     logicalKey,
		affinityID:     spec.AffinityID,
		policy:         spec.Policy,
		compatFP:       compatFP,
		effectiveModel: compat.Model,
		binding:        binding,
		expected:       expected,
		mode:           "create",
		turnNumber:     1,
		inputDigests:   inputDigests,
	}, nil
}

func (e *Engine) markManagedSessionInFlight(ms *managedSessionContext, attemptID string) error {
	if ms == nil || !ms.enabled || ms.binding == nil || ms.mode == "stateless" {
		return nil
	}
	if ms.committedAttemptID != "" {
		if ms.committedAttemptID != attemptID {
			return state.ErrSessionBindingChanged
		}
		return nil
	}
	if ms.binding.InFlightAttemptID != "" {
		if ms.binding.InFlightAttemptID != attemptID {
			return state.ErrSessionBindingChanged
		}
		return nil
	}
	ms.binding.InFlightAttemptID = attemptID
	ms.binding.UpdatedAt = time.Now().UTC()
	if err := e.store.CompareAndSaveSessionBinding(*ms.binding, ms.expected); err != nil {
		return err
	}
	cp := *ms.binding
	ms.expected = &cp
	return nil
}

func (e *Engine) finalizeManagedSessionAttempt(
	ms *managedSessionContext,
	runID, actID, attemptID, executor string,
	result workers.ExecuteResult,
	execErr error,
	admissionExpired bool,
	outputValidated bool,
	failureMsg string,
) error {
	if ms == nil || (!ms.enabled && ms.mode == "") || ms.committedAttemptID != "" {
		return nil
	}
	now := time.Now().UTC()
	outputDigests := computePlanOutputDigests(result.Outputs)
	accHash := accountingDigest(result.Accounting)

	fellBack := result.SessionUnavailable && ms.mode == "create" && ms.policy == SessionPolicyReuse
	if !ms.enabled || ms.mode == "stateless" || fellBack {
		gen := 0
		if ms.binding != nil {
			gen = ms.binding.Generation
		}
		if err := e.store.RecordSessionTurnReceipt(state.SessionTurnReceipt{
			AttemptID:         attemptID,
			RunID:             runID,
			ActivationID:      actID,
			LogicalKey:        ms.logicalKey,
			SessionGeneration: gen,
			TurnNumber:        ms.turnNumber,
			Mode:              "stateless",
			Executor:          executor,
			ProviderCompleted: execErr == nil && (result.Error == "" || result.TurnCompleted),
			NotStarted:        admissionExpired || (execErr == nil && result.WorkerStartedAt == nil && result.Error != ""),
			OutputValidated:   outputValidated,
			OutputPortDigests: outputDigests,
			InputDigests:      ms.inputDigests,
			AccountingHash:    accHash,
			FirstOutputAt:     result.FirstOutputAt,
			RecordedAt:        now,
		}); err != nil {
			return err
		}
		if fellBack {
			b := ms.binding
			b.InFlightAttemptID, b.InFlightAssignmentID, b.InFlightGeneration = "", "", 0
			b.State = state.SessionBindingUnsupported
			b.Reason = "executor does not support session continuation"
			b.UpdatedAt = now
			if err := e.store.CompareAndSaveSessionBinding(*b, ms.expected); err != nil {
				return err
			}
			_ = e.store.AppendEvent(runID, state.EventSessionUnsupported, ms.logicalKey, map[string]any{
				"logicalKey": ms.logicalKey, "affinityId": ms.affinityID, "reason": b.Reason,
			})
		}
		return nil
	}

	b := ms.binding
	providerCompleted := execErr == nil && result.Session != nil && (result.Error == "" || result.TurnCompleted)
	notStarted := !providerCompleted && (admissionExpired || (execErr == nil && result.WorkerStartedAt == nil && !result.TurnCompleted))

	workerID := ""
	if result.Session != nil {
		workerID = result.Session.OwnerWorker
		if result.Session.Executor != "" && (executor == "" || workers.IsAnyAgent(executor)) {
			executor = result.Session.Executor
		}
	}

	if err := e.store.RecordSessionTurnReceipt(state.SessionTurnReceipt{
		AttemptID:         attemptID,
		RunID:             runID,
		ActivationID:      actID,
		LogicalKey:        ms.logicalKey,
		SessionGeneration: b.Generation,
		TurnNumber:        ms.turnNumber,
		Mode:              ms.mode,
		WorkerID:          workerID,
		Executor:          executor,
		Handle:            result.Session,
		ProviderCompleted: providerCompleted,
		NotStarted:        notStarted,
		OutputValidated:   outputValidated,
		OutputPortDigests: outputDigests,
		InputDigests:      ms.inputDigests,
		AccountingHash:    accHash,
		FirstOutputAt:     result.FirstOutputAt,
		RecordedAt:        now,
	}); err != nil {
		return err
	}

	// Row 1 & Row 2: Provider confirmed completed (commit advanced handle even when output validation fails!).
	if providerCompleted {
		h := *result.Session
		b.Handle = &h
		b.SelectedExecutor = executor
		b.OwnerWorker = h.OwnerWorker
		b.OwnerEnvironment = h.OwnerEnvironment
		b.RunnerVersion = h.RunnerVersion
		b.LastCommittedTurn = ms.turnNumber
		b.LastAttemptID = attemptID
		b.InFlightAttemptID = ""
		b.InFlightAssignmentID, b.InFlightGeneration = "", 0
		b.State = state.SessionBindingActive
		b.Reason = ""
		if b.PriorInputDigests == nil && len(ms.inputDigests) > 0 {
			b.PriorInputDigests = make(map[string]string, len(ms.inputDigests))
		}
		for k, v := range ms.inputDigests {
			b.PriorInputDigests[k] = v
		}
		b.UpdatedAt = now
		if err := e.store.CompareAndSaveSessionBinding(*b, ms.expected); err != nil {
			return err
		}
		_ = e.store.AppendEvent(runID, state.EventSessionTurnCommitted, ms.logicalKey, map[string]any{
			"logicalKey":      ms.logicalKey,
			"affinityId":      ms.affinityID,
			"generation":      b.Generation,
			"turnNumber":      ms.turnNumber,
			"mode":            ms.mode,
			"attemptId":       attemptID,
			"executor":        executor,
			"ownerWorker":     h.OwnerWorker,
			"outputValidated": outputValidated,
		})
		return nil
	}

	// Row 3: Confirmed NOT started (queue timeout or pre-launch failure before adapter process start).
	if notStarted {
		b.InFlightAttemptID = ""
		b.InFlightAssignmentID, b.InFlightGeneration = "", 0
		b.UpdatedAt = now
		if !admissionExpired && ms.mode == "resume" {
			// Pre-launch resume check failed (e.g. missing native state or runner version upgrade).
			reason := failureMsg
			if reason == "" {
				reason = "session_state_unrecoverable_before_launch"
			}
			b.State = state.SessionBindingInvalidated
			b.Reason = reason
			_ = e.store.AppendEvent(runID, state.EventSessionInvalidated, ms.logicalKey, map[string]any{
				"logicalKey": ms.logicalKey, "affinityId": ms.affinityID,
				"generation": b.Generation, "reason": reason,
			})
		}
		return e.store.CompareAndSaveSessionBinding(*b, ms.expected)
	}

	// Row 4: Unknown / Interrupted without confirmed provider completion -> fence continuity!
	reason := failureMsg
	if reason == "" && execErr != nil {
		reason = execErr.Error()
	}
	if reason == "" {
		reason = "provider turn interrupted or unconfirmed"
	}
	b.State = state.SessionBindingUncertain
	b.Reason = reason
	b.InFlightAttemptID = attemptID
	b.UpdatedAt = now
	if err := e.store.CompareAndSaveSessionBinding(*b, ms.expected); err != nil {
		return err
	}
	_ = e.store.AppendEvent(runID, state.EventSessionUncertain, ms.logicalKey, map[string]any{
		"logicalKey": ms.logicalKey,
		"affinityId": ms.affinityID,
		"generation": b.Generation,
		"turnNumber": ms.turnNumber,
		"attemptId":  attemptID,
		"reason":     reason,
	})
	return nil
}
