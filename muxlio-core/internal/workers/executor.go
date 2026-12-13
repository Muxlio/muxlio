// Package workers defines the executor interface and a fake executor for
// testing. In production, executor adapters dispatch to local subprocesses,
// remote workers, HTTP endpoints, or agent CLIs. The interpreter calls the
// Executor interface; it does not know the transport.
package workers

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
)

// ExecuteRequest is the envelope sent to an executor.
type ExecuteRequest struct {
	AgentSelection    *AgentSelectionPreferences `json:"agentSelection,omitempty"`
	ExcludedExecutors []string                   `json:"excludedExecutors,omitempty"`
	WorkspaceDigest   string                     `json:"workspaceDigest,omitempty"`
	WorkspaceID       string                     `json:"workspaceId,omitempty"`
	WorkspaceWorkerID string                     `json:"workspaceWorkerId,omitempty"`
	// TraceContext contains W3C trace identity only; no baggage or content.
	TraceContext             map[string]string             `json:"traceContext,omitempty"`
	QueuedAt                 *time.Time                    `json:"queuedAt,omitempty"`
	Environment              *contract.EnvironmentManifest `json:"environment,omitempty"`
	SessionInputs            []contract.SessionInput       `json:"sessionInputs,omitempty"`
	Action                   string                        `json:"action,omitempty"`
	OperationAttemptID       string                        `json:"operationAttemptId,omitempty"`
	IdempotencyKey           string                        `json:"idempotencyKey,omitempty"`
	ContractVersion          string                        `json:"contractVersion,omitempty"`
	RequiredCapabilities     map[string]string             `json:"requiredCapabilities,omitempty"`
	Session                  *contract.SessionRequest      `json:"session,omitempty"`
	SessionLogicalKey        string                        `json:"sessionLogicalKey,omitempty"`
	AuthorizedArtifactInputs []string                      `json:"authorizedArtifactInputs,omitempty"`
	RemoteTask               *contract.RemoteTaskReference `json:"remoteTask,omitempty"`
	// ArtifactInputCeiling narrows pinned artifact authority before dispatch.
	ArtifactInputCeiling *[]string `json:"-"`
	// LifetimeContext is the hosting coordinator lifetime. Its cancellation
	// suspends durable dispatch for recovery instead of revoking workflow intent.
	LifetimeContext context.Context `json:"-"`
	// FenceOnWorkerLoss lets the coordinator retire a lost assignment before a
	// new attempt creates its own conversation.
	FenceOnWorkerLoss bool `json:"-"`
	// AvailabilityTrial records which cooldown a claimed assignment can clear.
	AvailabilityTrial   *time.Time `json:"availabilityTrial,omitempty"`
	ExecutionDeadline   *time.Time `json:"executionDeadline,omitempty"`
	OnExecutionReturned func()     `json:"-"`
	// TimeoutSeconds starts when execution begins, excluding dispatch queue time.
	TimeoutSeconds      *float64 `json:"timeoutSeconds,omitempty"`
	QueueTimeoutSeconds *float64 `json:"queueTimeoutSeconds,omitempty"`
	// Deadline survives transport; Context cancellation still revokes assignments.
	Deadline      *time.Time `json:"deadline,omitempty"`
	QueueDeadline *time.Time `json:"queueDeadline,omitempty"`
	// Effect classifies replay safety; unknown policies fail closed after loss.
	Effect          string          `json:"effect,omitempty"`
	Context         context.Context `json:"-"`
	Workspace       string          `json:"workspace,omitempty"`
	WorkspaceMode   string          `json:"workspaceMode,omitempty"`
	ConcurrencyKeys []string        `json:"concurrencyKeys,omitempty"`
	// resourcesAdmitted is set only after receiving a coordinator assignment.
	// Direct script calls cannot enforce durable, cross-worker reservations.
	resourcesAdmitted bool
	sessionAssignment *remoteAssignment
	// attemptScratch is owned by one invocation and shared with artifact transfer.
	attemptScratch string
	// preparedWorkspace reuses the workspace directory an earlier turn of the
	// same conversation prepared, keeping resumed provider state anchored to a
	// stable working directory instead of a fresh per-attempt snapshot.
	preparedWorkspace string
	redactions        map[string]string
	RunID           string            `json:"runId,omitempty"`
	ActivationID    string            `json:"activationId,omitempty"`
	AttemptID       string            `json:"attemptId,omitempty"`
	Executor        string            `json:"executor"`
	ExecutorVersion string            `json:"executorVersion,omitempty"`
	PlacementLabels map[string]string `json:"placementLabels,omitempty"`
	Task            string            `json:"task,omitempty"`
	Params          json.RawMessage   `json:"params,omitempty"`
	Inputs          map[string]any    `json:"inputs,omitempty"`
	// Secrets contains transient values for local execution only. Durable and
	// remote requests carry SecretRefs resolved by operator policy on the worker.
	Secrets    map[string]string     `json:"-"`
	SecretRefs map[string]string     `json:"secretRefs,omitempty"`
	Policy     *ExecutionPolicy      `json:"executionPolicy,omitempty"`
	Outputs    map[string]OutputDecl `json:"outputs,omitempty"`
	ScopePath  []string              `json:"scopePath,omitempty"`
	NodeID     string                `json:"nodeId,omitempty"`
	// ProtectedProfileBound marks an ExecuteRequest whose executor/secretRefs
	// were already bound by an operator-authorized F12 ProtectedProfile.
	ProtectedProfileBound     bool       `json:"-"`
	ProtectedProfileName      string     `json:"protectedProfile,omitempty"`
	ProtectedProfileRevision  string     `json:"protectedProfileRevision,omitempty"`
	ProtectedExecutablePath   string     `json:"protectedExecutablePath,omitempty"`
	ProtectedExecutableSHA256 string     `json:"protectedExecutableSha256,omitempty"`
	AuthorizationRevision     string     `json:"authorizationRevision,omitempty"`
	ApprovalExpiresAt         *time.Time `json:"approvalExpiresAt,omitempty"`
	// LogSink receives incremental output while the attempt is running.
	LogSink        LogSink        `json:"-"`
	AccountingSink AccountingSink `json:"-"`
}

// AccountingSink durably replaces the current attempt snapshot.
type AccountingSink interface {
	Append(contract.Accounting) error
	Close() error
}

// ExecutionPolicy is the worker-side allowlist for data and capabilities.
// Required policies fail closed when the executor cannot enforce them.
type ExecutionPolicy struct {
	Trust               string   `json:"trust,omitempty"`
	Network             string   `json:"network,omitempty"`
	Filesystem          string   `json:"filesystem,omitempty"`
	Required            bool     `json:"required,omitempty"`
	AllowedSecrets      []string `json:"allowedSecrets,omitempty"`
	AllowedCapabilities []string `json:"allowedCapabilities,omitempty"`
}

// AllowsCapability reports whether the policy permits the concrete executor.
func (p *ExecutionPolicy) AllowsCapability(name string) bool {
	return p == nil || !p.Required || slices.Contains(p.AllowedCapabilities, name)
}

// GuardRequest enforces task exclusions and capability/secret allowlists.
// A required policy must name the selected executor and every propagated secret.
func GuardRequest(req ExecuteRequest) (ExecuteRequest, error) {
	if req.ExcludesExecutor(req.Executor) {
		return ExecuteRequest{}, fmt.Errorf("executor %q is excluded by this task", req.Executor)
	}
	if err := (&contract.Request{Executor: req.Executor, Session: req.Session, Params: req.Params}).CheckSession(); err != nil {
		return ExecuteRequest{}, err
	}
	var configErr error
	req, configErr = executionSecurityConfig(req)
	if configErr != nil {
		return ExecuteRequest{}, configErr
	}
	if req.Policy == nil {
		if len(req.Secrets) != 0 || len(req.SecretRefs) != 0 {
			return ExecuteRequest{}, fmt.Errorf("execution policy required to propagate secrets")
		}
		return req, nil
	}
	policy := req.Policy
	if err := ValidatePermissions(req); err != nil {
		return ExecuteRequest{}, err
	}
	if !policy.AllowsCapability(req.Executor) {
		return ExecuteRequest{}, fmt.Errorf("execution policy does not allow capability %q", req.Executor)
	}
	allowed := make(map[string]bool, len(policy.AllowedSecrets))
	for _, name := range policy.AllowedSecrets {
		allowed[name] = true
	}
	filtered := make(map[string]string)
	for name, value := range req.Secrets {
		if !allowed[name] {
			if policy.Required {
				return ExecuteRequest{}, fmt.Errorf("execution policy does not allow secret %q", name)
			}
			continue
		}
		filtered[name] = value
	}
	refs := make(map[string]string)
	for name, handle := range req.SecretRefs {
		if !allowed[name] || handle == "" {
			return ExecuteRequest{}, fmt.Errorf("execution policy does not allow secret handle")
		}
		refs[name] = handle
	}
	req.SecretRefs = refs
	req.Secrets = filtered
	return req, nil
}

func (req ExecuteRequest) ExcludesExecutor(name string) bool {
	return slices.Contains(req.ExcludedExecutors, name)
}

// OutputDecl declares a named output port and its file contract.
type OutputDecl = contract.OutputDecl

// ExecuteResult is what an executor returns.
type ExecuteResult = contract.Result

// UncertainExecutionError requires reconciliation before another attempt can
// safely run: the previous worker may already have performed its effects.
type UncertainExecutionError struct{}

func (UncertainExecutionError) Error() string {
	return "execution outcome uncertain; manual reconciliation required"
}

// Executor is the interface for executing workflow steps.
type Executor interface {
	Execute(req ExecuteRequest) (ExecuteResult, error)
}

// FakeExecutor is a test executor that returns canned responses keyed by
// node ID or executor name. It supports per-node fixtures and can simulate
// failures for testing retry logic.
type FakeExecutor struct {
	mu               sync.Mutex
	byNode           map[string]ExecuteResult
	byExec           map[string]ExecuteResult
	calls            []ExecuteRequest
	failOn           map[string]error
	callCnt          map[string]int
	sessionsEnabled  bool
	sessionSeq       int
	sessionExecutors map[string]bool
	customHandler    func(ExecuteRequest) (ExecuteResult, error)
}

// NewFake creates a fake executor.
func NewFake() *FakeExecutor {
	return &FakeExecutor{
		byNode:           make(map[string]ExecuteResult),
		byExec:           make(map[string]ExecuteResult),
		failOn:           make(map[string]error),
		callCnt:          make(map[string]int),
		sessionExecutors: make(map[string]bool),
	}
}

// WithSessionSupport enables persistent session simulation on FakeExecutor for the
// specified executors (or all executors when none are named).
func (f *FakeExecutor) WithSessionSupport(executors ...string) *FakeExecutor {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(executors) == 0 {
		f.sessionsEnabled = true
	} else {
		for _, name := range executors {
			f.sessionExecutors[name] = true
		}
	}
	return f
}

// WithHandler sets an optional per-call handler for fine-grained test scenarios.
func (f *FakeExecutor) WithHandler(fn func(ExecuteRequest) (ExecuteResult, error)) *FakeExecutor {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.customHandler = fn
	return f
}

// SupportsSession reports whether FakeExecutor simulates persistent sessions for executor.
func (f *FakeExecutor) SupportsSession(executor string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessionsEnabled || f.sessionExecutors[executor] || f.sessionExecutors["*"] {
		return true
	}
	if IsAnyAgent(executor) {
		for name := range f.sessionExecutors {
			if IsAgent(name) {
				return true
			}
		}
	}
	return false
}

// ByNode registers a canned result for a specific node ID.
func (f *FakeExecutor) ByNode(nodeID string, result ExecuteResult) *FakeExecutor {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byNode[nodeID] = result
	return f
}

// ByExecutor registers a canned result for a specific executor capability.
func (f *FakeExecutor) ByExecutor(executor string, result ExecuteResult) *FakeExecutor {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byExec[executor] = result
	return f
}

// FailOnNode makes the executor return an error on the Nth call to a node.
// If maxCalls is 0, it always fails.
func (f *FakeExecutor) FailOnNode(nodeID string, err error, maxCalls int) *FakeExecutor {
	f.mu.Lock()
	defer f.mu.Unlock()
	if maxCalls <= 0 {
		f.failOn[nodeID] = err
	} else {
		f.failOn[fmt.Sprintf("%s:%d", nodeID, maxCalls)] = err
	}
	return f
}

// Calls returns all execute requests received.
func (f *FakeExecutor) Calls() []ExecuteRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ExecuteRequest, len(f.calls))
	copy(out, f.calls)
	return out
}

// Execute implements Executor.
func (f *FakeExecutor) Execute(req ExecuteRequest) (ExecuteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	started := time.Now()
	f.calls = append(f.calls, req)
	f.callCnt[req.NodeID]++

	// Check for forced failures.
	if err, ok := f.failOn[req.NodeID]; ok {
		return f.measured(started, ExecuteResult{}), err
	}
	key := fmt.Sprintf("%s:%d", req.NodeID, f.callCnt[req.NodeID])
	if err, ok := f.failOn[key]; ok {
		return f.measured(started, ExecuteResult{}), err
	}

	if f.customHandler != nil {
		res, err := f.customHandler(req)
		if err == nil && res.Error != "" && res.WorkerStartedAt == nil {
			return res, nil
		}
		return f.measured(started, res), err
	}

	// Look up by node ID first, then by executor.
	var result ExecuteResult
	found := false
	if r, ok := f.byNode[req.NodeID]; ok {
		result, found = r, true
	} else if r, ok := f.byExec[req.Executor]; ok {
		result, found = r, true
	}
	if !found {
		outputs := make(map[string]any)
		for port, decl := range req.Outputs {
			outputs[port] = map[string]any{
				"digest": "sha256:fake",
				"mime":   decl.Mime,
				"path":   decl.Path,
			}
		}
		result = ExecuteResult{Outputs: outputs}
	}
	if req.Session != nil && (f.sessionsEnabled || f.sessionExecutors[req.Executor]) && result.Session == nil && (result.Error == "" || result.TurnCompleted) {
		if req.Session.Mode == "resume" && req.Session.Handle != nil {
			cloned := *req.Session.Handle
			result.Session = &cloned
			result.TurnCompleted = true
		} else if req.Session.Mode == "create" {
			f.sessionSeq++
			result.Session = &contract.SessionHandle{
				ID:               fmt.Sprintf("fake-session-%d", f.sessionSeq),
				Executor:         req.Executor,
				RunnerVersion:    "fake-1.0",
				OwnerWorker:      "fake-worker",
				OwnerEnvironment: "fake-env",
				ExpiresAt:        time.Now().UTC().Add(24 * time.Hour),
				Recoverable:      true,
			}
			result.TurnCompleted = true
		}
	}
	return f.measured(started, result), nil
}

func (f *FakeExecutor) measured(started time.Time, result ExecuteResult) ExecuteResult {
	ms := time.Since(started).Milliseconds()
	result.ExecutionDurationMS = &ms
	// Non-process executors treat successful Invoke entry as launch.
	if result.WorkerStartedAt == nil {
		t := started
		result.WorkerStartedAt = &t
	}
	return result
}

// CompileExecutor is a simple executor that evaluates all inputs and passes
// them through as outputs. Useful for "project"-style steps that just need
// to produce JSON values without external effects.
type CompileExecutor struct{}

func (CompileExecutor) Execute(req ExecuteRequest) (ExecuteResult, error) {
	started := time.Now()
	return ExecuteResult{Outputs: req.Inputs, WorkerStartedAt: &started}, nil
}
