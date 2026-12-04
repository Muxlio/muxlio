package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/environments"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

// PreflightRequest is the input to a preflight check. Plan is required; Input
// defaults to {} when omitted, matching submission.
type PreflightRequest struct {
	WorkspaceID        string          `json:"workspaceId,omitempty"`
	EnvironmentProfile string          `json:"environmentProfile,omitempty"`
	Plan               plan.Plan       `json:"plan"`
	PlanDigest         string          `json:"planDigest,omitempty"`
	WorkflowID         string          `json:"workflowId,omitempty"`
	Input              json.RawMessage `json:"input,omitempty"`
}

// PreflightResponse is the output of a preflight check. It is always returned
// as 200 OK; the client inspects Feasible and the per-executor Executors list
// to decide whether to proceed. No run is created and no work is dispatched.
//
// Feasible is true only when all of the following hold:
//   - The plan has no structural errors.
//   - Input conforms to the plan's input schema.
//   - Every executor referenced by plan nodes has at least one live, ready
//     worker that satisfies all matching constraints.
type EnvironmentPreflight struct {
	Profile         string   `json:"profile"`
	ProfileRevision string   `json:"profileRevision,omitempty"`
	Provisionable   bool     `json:"provisionable"`
	SourceMode      string   `json:"sourceMode,omitempty"`
	ActiveCount     int      `json:"activeCount"`
	MaxConcurrent   int      `json:"maxConcurrent,omitempty"`
	BlockingReasons []string `json:"blockingReasons,omitempty"`
	Diagnostics     []string `json:"diagnostics,omitempty"`
}

type PreflightResponse struct {
	// Feasible is true when the plan is valid, the effective input is valid,
	// and every execute node is satisfiable by at least one live worker or
	// provisionable managed environment.
	Feasible           bool                  `json:"feasible"`
	WorkspaceID        string                `json:"workspaceId,omitempty"`
	WorkspaceWorkerID  string                `json:"workspaceWorkerId,omitempty"`
	WorkspaceError     string                `json:"workspaceError,omitempty"`
	EnvironmentProfile string                `json:"environmentProfile,omitempty"`
	Environment        *EnvironmentPreflight `json:"environment,omitempty"`
	WorkerError        string                `json:"workerError,omitempty"`
	InputSchema        json.RawMessage       `json:"inputSchema,omitempty"`
	Deferred           []string              `json:"deferred"`

	// PlanIssues contains structural plan-validation diagnostics. Fatal errors
	// prevent execution; warnings are informational.
	PlanIssues []planIssueSummary `json:"planIssues,omitempty"`

	// InputError is set when the effective input fails schema validation.
	InputError string `json:"inputError,omitempty"`

	// Executors reports the per-executor feasibility analysis. Each entry
	// corresponds to one execute node; requirements are never merged across nodes.
	Executors []ExecutorPreflight `json:"executors,omitempty"`

	// WorkersChecked is the count of live workers consulted. Zero means the
	// coordinator has no worker information (store does not support it) or
	// no workers have registered.
	WorkersChecked int `json:"workersChecked"`

	// Verified lists validations performed, including ones reporting failures.
	// Worker evidence is cached; feasibility never guarantees execution success.
	Verified []string `json:"verified"`

	// Unverified lists aspects that could only be confirmed at execution time
	// (e.g. current provider authentication state, fine-grained permission
	// grants, remote quota, or concurrent capacity pressure).
	Unverified []string `json:"unverified"`
}

// planIssueSummary is a compact summary of a plan.ValidationError suitable
// for the preflight response. The original diagnostic fields are preserved.
type planIssueSummary struct {
	Severity string `json:"severity"`
	Code     string `json:"code"`
	Phase    string `json:"phase,omitempty"`
	Subgraph string `json:"subgraph,omitempty"`
	NodeID   string `json:"nodeId,omitempty"`
	Message  string `json:"message"`
	Fix      string `json:"fix,omitempty"`
}

// ExecutorPreflight reports one execute node's requirements and eligible workers.
type ExecutorPreflight struct {
	// Executor is the capability name (e.g. "agent/test").
	Executor       string                    `json:"executor"`
	Subgraph       string                    `json:"subgraph"`
	Policy         *workers.ExecutionPolicy  `json:"executionPolicy,omitempty"`
	WorkerEvidence []PreflightWorkerEvidence `json:"workerEvidence,omitempty"`
	Diagnostics    []string                  `json:"diagnostics,omitempty"`

	// NodeIDs lists the plan node IDs that use this executor.
	NodeIDs []string `json:"nodeIds"`

	// Satisfiable is true when at least one live, ready worker can accept
	// dispatches for this executor under all stated constraints.
	Satisfiable bool `json:"satisfiable"`

	// BlockingReasons is non-empty when Satisfiable is false. Each entry
	// names one class of constraint that no live worker satisfies.
	BlockingReasons []string `json:"blockingReasons,omitempty"`

	// MatchingWorkers lists compatible live workers. Capacity is not reserved.
	MatchingWorkers []string `json:"matchingWorkers,omitempty"`

	// ProvisionableViaEnvironment is true when no existing worker is required
	// because an operator-configured managed environmentProfile can provision a
	// compatible worker at run start.
	ProvisionableViaEnvironment bool `json:"provisionableViaEnvironment,omitempty"`

	// Constraints summarises the requirements extracted from the plan nodes.
	Constraints ExecutorConstraints `json:"constraints"`
}

// PreflightWorkerEvidence preserves the worker-reported contract and last probe.
// It is a snapshot, not proof of current authentication or tool authorization.
type PreflightWorkerEvidence struct {
	WorkerID            string                        `json:"workerId"`
	LastSeen            time.Time                     `json:"lastSeen"`
	Capability          state.WorkerCapability        `json:"capability"`
	Availability        *state.ExecutorUnavailability `json:"availability,omitempty"`
	AvailabilityBlocked bool                          `json:"availabilityBlocked,omitempty"`
}

// ExecutorConstraints captures the matching requirements derived from plan
// nodes for a single executor.
type ExecutorConstraints struct {
	WorkspaceMode     string   `json:"workspaceMode,omitempty"`
	ExcludedExecutors []string `json:"excludedExecutors,omitempty"`
	// RequiredCapabilities are the optional adapter capabilities all matching
	// nodes require (e.g. {"session":"","artifacts":"1"}).
	RequiredCapabilities map[string]string `json:"requiredCapabilities,omitempty"`

	// ExecutorVersion is the exact version pin required, if any.
	ExecutorVersion string `json:"executorVersion,omitempty"`

	// PlacementLabels are the worker-label constraints, if any.
	PlacementLabels map[string]string `json:"placementLabels,omitempty"`

	// IsolationRequired is true when at least one node requires enforced
	// sandbox isolation.
	IsolationRequired bool `json:"isolationRequired,omitempty"`

	// IsolationRuntime is the sandbox runtime name when IsolationRequired is
	// true (e.g. "bwrap", "oci").
	IsolationRuntime string `json:"isolationRuntime,omitempty"`

	// WorkspaceRequired is true when at least one node requires a workspace
	// mount (WorkspaceMode is not "empty").
	WorkspaceRequired bool `json:"workspaceRequired,omitempty"`
}

// executorRequirements holds the dispatch constraints for one execute node.
type executorRequirements struct {
	nodeIDs              []string
	subgraph             string
	request              workers.ExecuteRequest
	requiredCapabilities map[string]string
	executorVersion      string
	placementLabels      map[string]string
	isolationRequired    bool
	isolationRuntime     string
	workspaceRequired    bool
	sessionAffinity      string
	sessionPolicy        string
	sessionRequired      bool
}

// Keep nodes independent: different version pins, labels, policies, and
// isolation settings on the same executor may require different workers.
func collectExecutorRequirements(p *plan.Plan) []*executorRequirements {
	var out []*executorRequirements
	loopSGs := plan.LoopSubgraphs(p)
	for sg, graph := range p.Subgraphs {
		for _, node := range graph.Nodes {
			if node.Kind != "execute" || node.Executor == "" {
				continue
			}
			spec := plan.EffectiveSessionSpec(p, sg, &node, loopSGs)
			reqCaps := node.RequiredCapabilities
			sessReq := node.Session
			sessionRequired := false
			if sessReq == nil && spec.Enabled && spec.Policy == plan.SessionPolicyRequired {
				sessionRequired = true
				sessReq = &contract.SessionRequest{Mode: "create", Generation: 1, TurnNumber: 1}
				merged := make(map[string]string, len(reqCaps)+1)
				for k, v := range reqCaps {
					merged[k] = v
				}
				merged[contract.CapabilitySession] = ""
				reqCaps = merged
			} else if sessReq != nil {
				sessionRequired = true
			}
			req := &executorRequirements{
				nodeIDs: []string{node.ID}, subgraph: sg,
				requiredCapabilities: reqCaps, executorVersion: node.ExecutorVersion,
				placementLabels: node.PlacementLabels, workspaceRequired: node.WorkspaceMode != "empty",
				sessionAffinity: spec.AffinityID, sessionPolicy: spec.Policy, sessionRequired: sessionRequired,
				request: workers.ExecuteRequest{Executor: node.Executor, ExecutorVersion: node.ExecutorVersion,
					ExcludedExecutors: node.ExcludedExecutors,
					ContractVersion:   node.ContractVersion, RequiredCapabilities: reqCaps,
					Environment: node.Environment, Session: sessReq, RemoteTask: node.RemoteTask,
					PlacementLabels: node.PlacementLabels, WorkspaceMode: node.WorkspaceMode,
					ConcurrencyKeys: node.ConcurrencyKeys, Params: node.Params},
			}
			req.request.Outputs = make(map[string]workers.OutputDecl, len(node.Outputs))
			for port, output := range node.Outputs {
				req.request.Outputs[port] = workers.OutputDecl{Mime: output.Mime, Path: output.Path, Schema: output.Schema}
			}
			if node.Retry != nil {
				req.request.Effect = node.Retry.Effect
				if node.Retry.Effect == "idempotency-key" || node.Retry.Effect == "idempotent-with-key" {
					// Only presence matters to contract validation; no key is reserved.
					req.request.IdempotencyKey = "preflight"
				}
			}
			var params struct {
				Isolation *struct {
					Mode    string
					Runtime string
				}
			}
			if json.Unmarshal(node.Params, &params) == nil && params.Isolation != nil {
				req.isolationRequired = params.Isolation.Mode == "required"
				req.isolationRuntime = params.Isolation.Runtime
			}
			out = append(out, req)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].subgraph != out[j].subgraph {
			return out[i].subgraph < out[j].subgraph
		}
		return out[i].nodeIDs[0] < out[j].nodeIDs[0]
	})
	return out
}

// PreflightRun validates that a plan and its input can be executed given the
// currently registered workers. It performs no destructive operations and
// creates no run. It is safe to call before submitting a run.
//
// Without a worker registry, execute nodes cannot be considered feasible.
// Use Coordinator.PreflightRun to include workspace authorization.
func PreflightRun(p *plan.Plan, input json.RawMessage, store state.Store) PreflightResponse {
	return preflightRun(p, input, store, nil, "")
}

func preflightRun(p *plan.Plan, input json.RawMessage, store any, coordinator *Coordinator, workspaceError string) PreflightResponse {
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	resp := PreflightResponse{
		WorkspaceError: workspaceError,
		Verified:       []string{"plan_structural_validity"},
		InputSchema:    p.InputSchema,
		Deferred:       []string{"dynamic_input_bindings", "worker_secret_resolution", "current_tool_authorization", "execution_environment_and_dependencies"},
		Unverified:     unverifiedItems,
	}

	// Work on a copy; workspace authorization must not mutate the caller plan.
	copy := *p
	p = &copy
	if resp.WorkspaceError == "" {
		if err := p.VerifyDigest(); err != nil {
			resp.WorkspaceError = err.Error()
		}
	}
	if coordinator != nil && resp.WorkspaceError == "" {
		if err := coordinator.AuthorizePlanWorkspace(p, input); err != nil {
			resp.WorkspaceError = err.Error()
		}
		resp.Verified = append(resp.Verified, "workspace_authorization")
		if p.WorkspaceID != "" {
			id, binding, err := coordinator.workspaceRegistry().Resolve(p.WorkspaceID)
			if err == nil {
				resp.WorkspaceID, resp.WorkspaceWorkerID = id, binding.WorkerID
			}
		}
	} else {
		resp.Unverified = append(append([]string{}, resp.Unverified...), "workspace_authorization")
	}
	// 1. Structural plan validation.
	issues := plan.Validate(p)
	// Submission must be able to pin the plan even when no digest was supplied.
	if _, err := p.ComputeDigest(); err != nil {
		issues = append(issues, plan.ValidationError{
			Severity: "error", Code: "MUXLIO_PLAN_DIGEST", Phase: "plan",
			Message: "computing plan digest: " + err.Error(),
			Fix:     "Use plan values supported by the coordinator's canonical JSON encoding.",
		})
	}
	for _, issue := range issues {
		resp.PlanIssues = append(resp.PlanIssues, planIssueSummary{
			Severity: issue.Severity,
			Code:     issue.Code,
			Phase:    issue.Phase,
			Subgraph: issue.Subgraph,
			NodeID:   issue.NodeID,
			Message:  issue.Message,
			Fix:      issue.Fix,
		})
	}
	planHasErrors := plan.HasErrors(issues)

	// 2. Validate the input that would be submitted.
	if len(input) > 0 {
		resp.Verified = append(resp.Verified, "input_schema_conformance")
		if err := plan.ValidateInput(p, input); err != nil {
			resp.InputError = err.Error()
		}
	}

	// 3. Worker availability per executor.
	var liveWorkers []state.Worker
	registry, hasRegistry := store.(workerRegistry)
	if hasRegistry {
		window := WorkerHeartbeatWindow
		if coordinator != nil && coordinator.heartbeat > 0 {
			window = coordinator.heartbeat
		}
		since := time.Now().Add(-window)
		workers, err := registry.ListWorkers(since)
		if err == nil {
			liveWorkers = workers
			resp.Verified = append(resp.Verified, "worker_registry_snapshot", "executor_readiness_last_probe")
		} else {
			resp.WorkerError = err.Error()
		}
	}
	resp.WorkersChecked = len(liveWorkers)

	availability := make(map[state.ExecutorBinding]state.ExecutorUnavailability)
	if store, ok := store.(state.AvailabilityStore); ok {
		blocks, err := store.ListExecutorUnavailability()
		if err != nil {
			if resp.WorkerError == "" {
				resp.WorkerError = err.Error()
			}
		} else {
			for _, block := range blocks {
				availability[state.ExecutorBinding{WorkerID: block.WorkerID, Executor: block.Executor}] = block
			}
		}
	}
	now := time.Now()

	// Gather per-executor requirements from all execute nodes.
	execReqs := collectExecutorRequirements(p)

	allExecutorsSatisfiable := true
	for _, req := range execReqs {
		req.request.WorkspaceID, req.request.WorkspaceWorkerID = resp.WorkspaceID, resp.WorkspaceWorkerID
		req.request.WorkspaceDigest = p.WorkspaceDigest
		workspaceBlocked := req.workspaceRequired && resp.WorkspaceError != ""
		ep := buildExecutorPreflight(req.request.Executor, req, liveWorkers, workspaceBlocked, hasRegistry && resp.WorkerError == "", availability, now)
		if !ep.Satisfiable {
			allExecutorsSatisfiable = false
		}
		resp.Executors = append(resp.Executors, ep)
	}

	resp.Feasible = !planHasErrors && resp.InputError == "" && allExecutorsSatisfiable && resp.WorkspaceError == "" && resp.WorkerError == ""
	return resp
}

// buildExecutorPreflight checks whether any live worker can satisfy the
// given executor requirements and returns a populated ExecutorPreflight.
func buildExecutorPreflight(execName string, req *executorRequirements, liveWorkers []state.Worker, workspaceBlocked, hasWorkerSnapshot bool, availability map[state.ExecutorBinding]state.ExecutorUnavailability, now time.Time) ExecutorPreflight {
	ep := ExecutorPreflight{
		Executor: execName,
		NodeIDs:  req.nodeIDs,
		Subgraph: req.subgraph,
		Constraints: ExecutorConstraints{
			WorkspaceMode:     req.request.WorkspaceMode,
			ExcludedExecutors: req.request.ExcludedExecutors,
			ExecutorVersion:   req.executorVersion,
			IsolationRequired: req.isolationRequired,
			IsolationRuntime:  req.isolationRuntime,
			WorkspaceRequired: req.workspaceRequired,
		},
	}
	if len(req.requiredCapabilities) > 0 {
		ep.Constraints.RequiredCapabilities = req.requiredCapabilities
	}
	if len(req.placementLabels) > 0 {
		ep.Constraints.PlacementLabels = req.placementLabels
	}

	if req.sessionRequired && req.isolationRequired {
		ep.BlockingReasons = []string{"incompatible_session"}
		ep.Diagnostics = []string{preflightReasonMessage("incompatible_session")}
		return ep
	}
	guarded, guardErr := workers.GuardSelectionRequest(req.request)
	if guardErr == nil {
		guardErr = workers.ValidatePermissions(guarded)
	}
	ep.Policy = guarded.Policy
	if guardErr != nil {
		if req.sessionRequired && guarded.Session != nil {
			ep.BlockingReasons = []string{"incompatible_session"}
			ep.Diagnostics = []string{guardErr.Error()}
			return ep
		}
		ep.BlockingReasons = []string{"incompatible_execution_policy"}
		ep.Diagnostics = []string{guardErr.Error()}
		return ep
	}
	raw, err := json.Marshal(guarded)
	if err != nil {
		ep.BlockingReasons = []string{"invalid_execution_request"}
		return ep
	}
	reasons := make(map[string]struct{})
	owner := guarded.WorkspaceWorkerID
	ownerLive := false
	sessionOwner := ""
	sessionOwnerLive := false
	if guarded.Session != nil && guarded.Session.Mode == "resume" && guarded.Session.Handle != nil {
		sessionOwner = guarded.Session.Handle.OwnerWorker
	}
	for _, w := range liveWorkers {
		if sessionOwner != "" && w.ID == sessionOwner {
			sessionOwnerLive = true
		}
		for _, capability := range w.Capabilities {
			if capability.Name == execName || (workers.IsAnyAgent(execName) && workers.IsAgent(capability.Name)) {
				evidence := PreflightWorkerEvidence{WorkerID: w.ID, LastSeen: w.LastSeen, Capability: capability}
				if block, ok := availability[state.ExecutorBinding{WorkerID: w.ID, Executor: capability.Name}]; ok {
					evidence.Availability = &block
					evidence.AvailabilityBlocked = state.AvailabilityBlocksAdmission(&block, now)
				}
				ep.WorkerEvidence = append(ep.WorkerEvidence, evidence)
			}
		}
		if req.workspaceRequired && owner != "" {
			if w.ID != owner {
				continue
			}
			ownerLive = true
		}
		if workspaceBlocked {
			continue
		}
		if !w.Draining && w.Capacity > 0 && workers.MatchWorkerDispatch(w.ID, execName, raw, w.Capabilities, w.Labels) {
			candidates := []string{execName}
			if workers.IsAnyAgent(execName) {
				candidates = workers.CompatibleAgents(guarded, w)
			}
			for _, candidate := range candidates {
				block := availability[state.ExecutorBinding{WorkerID: w.ID, Executor: candidate}]
				if state.AvailabilityBlocksAdmission(&block, now) {
					reasons["executor_unavailable"] = struct{}{}
					continue
				}
				ep.MatchingWorkers = append(ep.MatchingWorkers, w.ID)
				break
			}
		} else {
			collectBlockingReasons(execName, req, w, &reasons)
			if w.Draining {
				reasons["worker_draining"] = struct{}{}
			}
			if w.Capacity <= 0 {
				reasons["worker_capacity_disabled"] = struct{}{}
			}
			if guarded.WorkspaceID != "" && guarded.WorkspaceMode != "empty" && (guarded.WorkspaceWorkerID != w.ID || w.Labels[workers.WorkspaceIdentityLabelPrefix+guarded.WorkspaceID] != "true") {
				reasons["workspace_owner_mismatch"] = struct{}{}
			}
			if guarded.WorkspaceDigest != "" && guarded.WorkspaceMode != "empty" && w.Labels[workers.WorkspaceDigestLabelPrefix+guarded.WorkspaceID] != guarded.WorkspaceDigest {
				reasons["workspace_revision_mismatch"] = struct{}{}
			}
			reasons["dispatch_constraints_unsatisfied"] = struct{}{}
		}
	}

	sort.Strings(ep.MatchingWorkers)
	sort.Slice(ep.WorkerEvidence, func(i, j int) bool { return ep.WorkerEvidence[i].WorkerID < ep.WorkerEvidence[j].WorkerID })
	ep.Satisfiable = len(ep.MatchingWorkers) > 0
	if !ep.Satisfiable {
		switch {
		case workspaceBlocked:
			reasons["workspace_authorization_failed"] = struct{}{}
		case !hasWorkerSnapshot:
			reasons["worker_registry_unavailable"] = struct{}{}
		case req.workspaceRequired && owner != "" && !ownerLive:
			reasons["workspace_owner_offline"] = struct{}{}
		case sessionOwner != "" && !sessionOwnerLive:
			reasons["session_owner_offline"] = struct{}{}
			if len(liveWorkers) == 0 {
				reasons["no_live_workers"] = struct{}{}
			}
		case len(liveWorkers) == 0:
			reasons["no_live_workers"] = struct{}{}
		}
		for r := range reasons {
			ep.BlockingReasons = append(ep.BlockingReasons, r)
		}
		sort.Strings(ep.BlockingReasons)
		for _, reason := range ep.BlockingReasons {
			ep.Diagnostics = append(ep.Diagnostics, preflightReasonMessage(reason))
		}
	}
	return ep
}

func preflightReasonMessage(reason string) string {
	switch reason {
	case "no_compatible_agent":
		return "Register a ready agent satisfying the execution requirements and policy."
	case "executor_not_registered":
		return "Install and register the requested executor on an eligible worker."
	case "executor_not_ready":
		return "Resolve the failed or missing readiness checks in workerEvidence; run muxlio doctor on the worker host."
	case "executor_unavailable":
		return "Wait for the reported recovery time or run an explicit executor recheck after resolving quota or authentication failure."
	case "executor_version_mismatch":
		return "Deploy the pinned executor version or update the plan's version requirement."
	case "missing_required_capability":
		return "Use an executor contract that supports the node's required capabilities and versions."
	case "isolation_runtime_unavailable":
		return "Enable the required isolation runtime on an eligible worker."
	case "placement_label_mismatch":
		return "Register a worker with the required placement labels or adjust the node's placement."
	case "no_live_workers":
		return "Register a worker and confirm its heartbeat before submitting this plan."
	case "worker_registry_unavailable":
		return "Restore access to the worker registry and retry preflight."
	case "workspace_authorization_failed":
		return "Resolve the reported workspace error before evaluating worker eligibility."
	case "workspace_owner_offline":
		return "The owning worker has no recent heartbeat. Confirm it is registered and online."
	case "workspace_revision_mismatch":
		return "Provision and advertise the prepared workspace content revision pinned by the plan."
	case "workspace_owner_mismatch":
		return "The eligible worker must own and advertise the selected workspace identity."
	case "worker_draining":
		return "A draining worker cannot accept new work; select an active worker."
	case "worker_capacity_disabled":
		return "Enable positive worker capacity before submitting work."
	case "unsupported_session_adapter":
		return "Select or deploy an adapter advertising persistent session capability, or relax sessionPolicy to reuse/fresh."
	case "session_owner_offline":
		return "The worker owning this persistent session has no recent heartbeat; bring the owner worker online or reset the session explicitly."
	case "incompatible_session":
		return "The persistent session configuration, environment, or per-attempt isolation boundary is incompatible with resuming or persisting this session."
	default:
		return "No worker satisfies the complete dispatch contract; check workspace mode, isolation configuration, environment pins, and session ownership."
	}
}

// collectBlockingReasons inspects why a specific worker does not match the
// executor and records the reason classes in the provided set.
func collectBlockingReasons(execName string, req *executorRequirements, w state.Worker, reasons *map[string]struct{}) {
	if req.request.Session != nil && req.request.Session.Mode == "resume" && req.request.Session.Handle != nil {
		h := req.request.Session.Handle
		if w.ID == h.OwnerWorker && w.Labels[workers.SessionEnvironmentLabel] != h.OwnerEnvironment {
			(*reasons)["incompatible_session"] = struct{}{}
		}
	}
	if workers.IsAnyAgent(execName) {
		if req.sessionRequired {
			anyAgentRegistered := false
			anySessionSupported := false
			for _, c := range w.Capabilities {
				if workers.IsAgent(c.Name) && !req.request.ExcludesExecutor(c.Name) {
					anyAgentRegistered = true
					if c.Contract.Supports(contract.CapabilitySession) {
						anySessionSupported = true
					}
				}
			}
			if anyAgentRegistered && !anySessionSupported {
				(*reasons)["unsupported_session_adapter"] = struct{}{}
			}
		}
		raw, _ := json.Marshal(req.request)
		if reason := workers.ExplainWorkerDispatch(w.ID, execName, raw, w.Capabilities, w.Labels); reason != nil {
			(*reasons)[reason.Code] = struct{}{}
		}
		return
	}
	// Find the capability entry for this executor.
	var cap *state.WorkerCapability
	for i := range w.Capabilities {
		if w.Capabilities[i].Name == execName {
			cap = &w.Capabilities[i]
			break
		}
	}
	if cap == nil {
		(*reasons)["executor_not_registered"] = struct{}{}
		return
	}

	// Readiness check.
	if cap.Readiness != nil {
		if !cap.Readiness.Ready || len(cap.Readiness.Checks) == 0 || len(cap.Readiness.Failed()) > 0 {
			(*reasons)["executor_not_ready"] = struct{}{}
		}
	} else if cap.Contract != nil && cap.Contract.ProbeVersion != "" {
		(*reasons)["executor_not_ready"] = struct{}{}
	}

	// Executor version pin.
	if req.executorVersion != "" && cap.Version != req.executorVersion {
		(*reasons)["executor_version_mismatch"] = struct{}{}
	}

	// Required capabilities vs adapter manifest.
	if len(req.requiredCapabilities) > 0 {
		descriptor := cap.Contract
		if descriptor == nil {
			(*reasons)["missing_required_capability"] = struct{}{}
			if req.sessionRequired {
				(*reasons)["unsupported_session_adapter"] = struct{}{}
			}
		} else {
			for capName, capVer := range req.requiredCapabilities {
				if !descriptor.Supports(capName) {
					(*reasons)["missing_required_capability"] = struct{}{}
					if capName == contract.CapabilitySession {
						(*reasons)["unsupported_session_adapter"] = struct{}{}
					}
					break
				}
				if capVer != "" {
					actual := descriptor.CapabilityVersions[capName]
					if actual == "" {
						actual = "1"
					}
					if actual != capVer {
						(*reasons)["missing_required_capability"] = struct{}{}
						if capName == contract.CapabilitySession {
							(*reasons)["unsupported_session_adapter"] = struct{}{}
						}
						break
					}
				}
			}
		}
	}

	// Isolation runtime label.
	if req.isolationRequired && req.isolationRuntime != "" {
		label := workers.IsolationLabelPrefix + req.isolationRuntime
		if w.Labels[label] != "true" {
			(*reasons)["isolation_runtime_unavailable"] = struct{}{}
		}
	}

	// Placement labels.
	for k, v := range req.placementLabels {
		if w.Labels[k] != v {
			(*reasons)["placement_label_mismatch"] = struct{}{}
			break
		}
	}
}

// unverifiedItems lists aspects that cannot be confirmed without executing.
var unverifiedItems = []string{
	"current_provider_authentication",
	"remote_quota_and_rate_limits",
	"fine_grained_tool_permissions",
	"worker_operator_tool_permission_policy",
	"readiness_checks_not_reported_by_worker",
	"concurrent_admission_capacity",
	"workspace_path_accessibility",
	"network_connectivity_to_provider",
	"output_schema_conformance",
}

// handlePreflightRun serves POST /v1/runs/preflight.
//
// It validates the plan, validates the effective input against the plan's
// input schema, checks whether live workers can satisfy every executor, and
// returns a structured PreflightResponse. No run is created.
func handlePreflightRun(w http.ResponseWriter, r *http.Request, store state.Store, runner Runner) {
	if r.Method != "POST" {
		w.Header().Set("Allow", "POST")
		writeError(w, 405, CodeMethodNotAllowed, "use POST")
		return
	}

	var wire struct {
		WorkspaceID        string          `json:"workspaceId,omitempty"`
		EnvironmentProfile string          `json:"environmentProfile,omitempty"`
		Plan               *plan.Plan      `json:"plan"`
		PlanDigest         string          `json:"planDigest,omitempty"`
		WorkflowID         string          `json:"workflowId,omitempty"`
		Input              json.RawMessage `json:"input,omitempty"`
	}
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&wire); err != nil {
		writeError(w, 400, CodeInvalidJSON, err.Error())
		return
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		writeError(w, 400, CodeInvalidJSON, "request body must contain one JSON object")
		return
	}

	hasInlinePlan := wire.Plan != nil
	var resolvedPlan *plan.Plan
	var resolvedDigest string
	if wire.Plan == nil && wire.PlanDigest == "" && wire.WorkflowID == "" {
		// Preserve historical empty-plan structural diagnostic behavior for unwrapped/admin preflight.
		resolvedPlan = &plan.Plan{}
		hasInlinePlan = true
	} else {
		var ok bool
		resolvedPlan, _, resolvedDigest, ok = resolveSubmittedPlanSelector(w, store, wire.Plan, wire.PlanDigest, wire.WorkflowID)
		if !ok {
			return
		}
	}
	if _, ok := authorizeSubmissionRequest(
		w, CallerFromRequest(r), runner, resolvedPlan, hasInlinePlan,
		resolvedDigest, wire.WorkflowID, wire.WorkspaceID, wire.EnvironmentProfile, "",
	); !ok {
		return
	}
	req := PreflightRequest{
		WorkspaceID:        wire.WorkspaceID,
		EnvironmentProfile: wire.EnvironmentProfile,
		Plan:               *resolvedPlan,
		PlanDigest:         resolvedDigest,
		WorkflowID:         wire.WorkflowID,
		Input:              wire.Input,
	}

	var resp PreflightResponse
	if validator, ok := runner.(interface {
		PreflightRun(PreflightRequest) PreflightResponse
	}); ok {
		resp = validator.PreflightRun(req)
	} else {
		resp = PreflightRun(&req.Plan, req.Input, store)
		if req.WorkspaceID != "" || req.Plan.WorkspaceID != "" {
			resp.Feasible = false
			resp.WorkspaceError = "workspace validation is unavailable on this runner"
		}
	}
	writeJSON(w, 200, resp)
}

// PreflightRun validates workspace authority without creating runs or invoking tools.
func (c *Coordinator) PreflightRun(req PreflightRequest) PreflightResponse {
	p := req.Plan
	if err := p.VerifyDigest(); err != nil {
		return preflightRun(&p, req.Input, c.store, c, err.Error())
	}
	if req.WorkspaceID != "" {
		if p.WorkspaceID != "" {
			registry := c.workspaceRegistry()
			original, _, planErr := registry.Resolve(p.WorkspaceID)
			selected, _, selectedErr := registry.Resolve(req.WorkspaceID)
			if planErr != nil || selectedErr != nil || original != selected {
				var message string
				switch {
				case selectedErr != nil:
					message = "selected workspace: " + selectedErr.Error()
				case planErr != nil:
					message = "plan workspace: " + planErr.Error()
				default:
					message = fmt.Sprintf("submission and plan workspace IDs disagree: selected %q, plan requires %q", selected, original)
				}
				return preflightRun(&p, req.Input, c.store, c, message)
			}
		}
		p.WorkspaceID = req.WorkspaceID
		if _, err := p.ComputeDigest(); err != nil {
			return preflightRun(&p, req.Input, c.store, c, err.Error())
		}
	}
	if req.EnvironmentProfile != "" {
		var wsErr string
		if err := c.AuthorizePlanWorkspaceForEnvironment(&p, req.Input); err != nil {
			wsErr = err.Error()
		}
		resp := preflightRun(&p, req.Input, c.store, nil, wsErr)
		if wsErr == "" {
			resp.Verified = append(resp.Verified, "workspace_authorization")
			resp.WorkspaceID = p.WorkspaceID
		}
		resp = c.applyProtectedProfilePreflight(resp)
		return c.applyEnvironmentProfilePreflight(req.EnvironmentProfile, &p, resp)
	}
	return c.applyProtectedProfilePreflight(preflightRun(&p, req.Input, c.store, c, ""))
}

func (c *Coordinator) applyProtectedProfilePreflight(resp PreflightResponse) PreflightResponse {
	if len(c.ProtectedProfiles) == 0 {
		for i := range resp.Executors {
			if _, isProt := workers.IsProtectedExecutorName(resp.Executors[i].Executor); isProt {
				resp.Executors[i].Satisfiable = false
				resp.Executors[i].BlockingReasons = []string{"unknown_protected_profile"}
				resp.Executors[i].Diagnostics = []string{fmt.Sprintf("protected executor %q is not configured", resp.Executors[i].Executor)}
				resp.Feasible = false
			}
		}
		return resp
	}
	var liveWorkers []state.Worker
	if c.store != nil {
		liveWorkers, _ = c.store.ListWorkers(time.Now().Add(-c.heartbeat))
	}
	allSatisfiable := true
	for i := range resp.Executors {
		ep := &resp.Executors[i]
		if profName, isProt := workers.IsProtectedExecutorName(ep.Executor); isProt {
			prof, exists := c.ProtectedProfiles[profName]
			if !exists {
				ep.Satisfiable = false
				ep.BlockingReasons = []string{"unknown_protected_profile"}
				ep.Diagnostics = []string{fmt.Sprintf("protected profile %q is not configured", profName)}
				allSatisfiable = false
				continue
			}
			norm := prof.Normalized()
			if slices.Contains(ep.Constraints.ExcludedExecutors, norm.Executor) {
				ep.Satisfiable = false
				ep.BlockingReasons = []string{"executor_excluded"}
				ep.Diagnostics = []string{fmt.Sprintf("This task excludes the executor %q configured by the protected profile.", norm.Executor)}
				allSatisfiable = false
				continue
			}
			probeReq := workers.ExecuteRequest{
				Executor:        norm.Executor,
				WorkspaceMode:   "empty",
				PlacementLabels: norm.PlacementLabels,
			}
			raw, _ := json.Marshal(probeReq)
			var matched []string
			for _, w := range liveWorkers {
				if !w.Draining && w.Capacity > 0 && workers.MatchWorkerDispatch(w.ID, norm.Executor, raw, w.Capabilities, w.Labels) {
					matched = append(matched, w.ID)
				}
			}
			ep.MatchingWorkers = matched
			ep.Satisfiable = len(matched) > 0
			if ep.Satisfiable {
				ep.BlockingReasons = nil
				ep.Diagnostics = nil
			} else {
				ep.BlockingReasons = []string{"no_matching_trusted_worker"}
				ep.Diagnostics = []string{fmt.Sprintf("no live trusted worker advertises underlying protected executor %q", norm.Executor)}
				allSatisfiable = false
			}
			continue
		}
		for pName, prof := range c.ProtectedProfiles {
			if prof.DeniesDirectBypass() && prof.Normalized().Executor == ep.Executor {
				ep.Satisfiable = false
				ep.MatchingWorkers = nil
				ep.BlockingReasons = []string{"protected_bypass_denied"}
				ep.Diagnostics = []string{fmt.Sprintf("executor %q is owned by protected profile %q and cannot be invoked directly", ep.Executor, pName)}
				allSatisfiable = false
				break
			}
		}
		if !ep.Satisfiable {
			allSatisfiable = false
		}
	}
	if !allSatisfiable {
		resp.Feasible = false
	}
	return resp
}

func (c *Coordinator) applyEnvironmentProfilePreflight(profileName string, p *plan.Plan, resp PreflightResponse) PreflightResponse {
	resp.EnvironmentProfile = profileName
	envPF := &EnvironmentPreflight{Profile: profileName}
	resp.Environment = envPF
	resp.Verified = append(resp.Verified, "environment_profile_configuration")

	prof, exists := c.EnvironmentProfiles[profileName]
	if !exists {
		envPF.BlockingReasons = []string{"unknown_environment_profile"}
		envPF.Diagnostics = []string{fmt.Sprintf("environment profile %q is not configured on this coordinator", profileName)}
		resp.Feasible = false
		return resp
	}
	if err := prof.Validate(profileName); err != nil {
		envPF.BlockingReasons = []string{"invalid_environment_profile"}
		envPF.Diagnostics = []string{err.Error()}
		resp.Feasible = false
		return resp
	}
	norm := prof.Normalized()
	envPF.ProfileRevision = norm.Revision()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.EnvironmentManager.ValidateProvisioner(ctx, norm); err != nil {
		envPF.BlockingReasons = append(envPF.BlockingReasons, "environment_provisioner_unavailable")
		envPF.Diagnostics = append(envPF.Diagnostics, err.Error())
	}
	envPF.MaxConcurrent = norm.Limits.MaxConcurrent
	sourceMode := norm.SourceMaterialization.DefaultMode
	if p.WorkspaceID == "" {
		sourceMode = environments.SourceModeEmpty
		if !norm.PermitsSourceMode(sourceMode) {
			sourceMode = norm.SourceMaterialization.DefaultMode
		}
	}
	envPF.SourceMode = sourceMode
	if !norm.PermitsSourceMode(sourceMode) {
		envPF.BlockingReasons = append(envPF.BlockingReasons, "unsupported_source_mode")
		envPF.Diagnostics = append(envPF.Diagnostics, fmt.Sprintf("profile %q does not permit source materialization mode %q", profileName, sourceMode))
	}

	if envStore, ok := c.store.(state.EnvironmentStore); ok {
		active, err := envStore.CountActiveEnvironments(profileName)
		if err == nil {
			envPF.ActiveCount = active
			if active >= norm.Limits.MaxConcurrent {
				envPF.BlockingReasons = append(envPF.BlockingReasons, "environment_quota_exceeded")
				envPF.Diagnostics = append(envPF.Diagnostics, fmt.Sprintf("profile %q active+retained environments (%d) reached maxConcurrent (%d)", profileName, active, norm.Limits.MaxConcurrent))
			}
		}
	}

	allExecOK := true
	for i := range resp.Executors {
		ep := &resp.Executors[i]
		if len(ep.Executor) > 10 && ep.Executor[:10] == "protected/" {
			// Protected steps execute on separately authorized host/trusted workers, not inside the sandbox!
			if !ep.Satisfiable {
				allExecOK = false
			}
			continue
		}
		var reasons []string
		var diags []string
		if !norm.SupportsExecutor(workers.ExecuteRequest{
			Executor: ep.Executor, ExcludedExecutors: ep.Constraints.ExcludedExecutors, Policy: ep.Policy,
		}) {
			reasons = append(reasons, "executor_not_in_environment_profile")
			diags = append(diags, fmt.Sprintf("profile %q provides no eligible executor for %q under the task's policy and exclusions", profileName, ep.Executor))
		}
		if ep.Constraints.ExecutorVersion != "" && !workers.IsAnyAgent(ep.Executor) {
			if gotVer, ok := norm.RunnerVersions[ep.Executor]; !ok || gotVer != ep.Constraints.ExecutorVersion {
				reasons = append(reasons, "runner_version_mismatch")
				diags = append(diags, fmt.Sprintf("profile %q runner version for %q is %q, step requires %q", profileName, ep.Executor, gotVer, ep.Constraints.ExecutorVersion))
			}
		}
		if ep.Constraints.IsolationRequired && !norm.SupportsInnerIsolation(ep.Constraints.IsolationRuntime) {
			reasons = append(reasons, "inner_isolation_unavailable")
			diags = append(diags, fmt.Sprintf("outer Docker Sandbox containment does not satisfy inner isolation.mode=required (runtime %q) without profile.isolationBackends", ep.Constraints.IsolationRuntime))
		}
		if len(reasons) == 0 && len(envPF.BlockingReasons) == 0 {
			ep.Satisfiable = true
			if len(ep.MatchingWorkers) == 0 {
				ep.ProvisionableViaEnvironment = true
				ep.BlockingReasons = nil
				ep.Diagnostics = nil
			}
		} else {
			ep.Satisfiable = false
			ep.BlockingReasons = append(ep.BlockingReasons, reasons...)
			ep.Diagnostics = append(ep.Diagnostics, diags...)
			allExecOK = false
		}
	}

	envPF.Provisionable = len(envPF.BlockingReasons) == 0 && allExecOK
	planHasErrors := false
	for _, iss := range resp.PlanIssues {
		if iss.Severity == "error" {
			planHasErrors = true
			break
		}
	}
	resp.Feasible = !planHasErrors && resp.InputError == "" && envPF.Provisionable && allExecOK && resp.WorkspaceError == "" && resp.WorkerError == ""
	return resp
}
