package plan

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/coordinatorlog"
	"github.com/muxlio/muxlio-core/internal/diagnostic"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/telemetry"
	"github.com/muxlio/muxlio-core/internal/workers"
)

type attemptAccountingSink struct {
	record func(contract.Accounting) error
}

func (s attemptAccountingSink) Append(a contract.Accounting) error { return s.record(a) }
func (s attemptAccountingSink) Close() error                       { return nil }

func generateRunID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("run_%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("run_%x", b)
}

// errRunPaused stops subgraph execution after a loop marks the run paused.
var errRunPaused = errors.New("muxlio: run paused")

// Escape both the delimiter and its escape character so component boundaries
// cannot be forged by accepted node IDs or scope values. Keep ScopePath readable
// and separate from its durable ID encoding (including recursive depth markers).
func identityComponent(value string) string {
	return strings.NewReplacer("%", "%25", ":", "%3A").Replace(value)
}

func activationID(runID string, scope []string, nodeID string) string {
	parts := make([]string, 0, len(scope)+2)
	parts = append(parts, identityComponent(runID))
	for _, part := range scope {
		parts = append(parts, identityComponent(part))
	}
	parts = append(parts, identityComponent(nodeID))
	return strings.Join(parts, ":")
}

func logicalAttemptID(actID string, retryNumber int) string {
	return fmt.Sprintf("%s-attempt-%d", actID, retryNumber)
}

// inputRequestID returns a stable, URL-safe request ID for an input wait. The
// identity is derived from the activation and request name so a run retry
// (which preserves the activation) reuses the same request and any
// already-accepted response.
func inputRequestID(actID, name string) string {
	h := sha256.Sum256([]byte(actID + "\x00" + name))
	return "req_" + hex.EncodeToString(h[:8])
}

// Engine interprets a Plan IR against a Store. The default store is
// in-memory; pass a SQLite store for durable runs.
type Engine struct {
	SubmissionMetadata   state.SubmissionMetadata
	AuthorityChecker     func(callerID string, pinned *state.ExecutionAuthority) (*state.ExecutionAuthority, string, error)
	ProtectedProfiles    map[string]workers.ProtectedProfile
	ManagedEnvironmentID string
	ManagedWorkspaceID   string
	EnvironmentGate      func(runID string) error
	workspaceID          string // Authorized run target; kept separate from the immutable plan.
	traceContext         context.Context
	budgetMu             sync.Mutex
	selectionMu          sync.Mutex
	Context              context.Context
	plan                 *Plan
	store                state.Store
	executor             workers.Executor
	ctxOnce              sync.Once
	ctx                  context.Context
	cancel               context.CancelFunc
	controlMu            sync.Mutex
	cancelRequested      bool
	paused               bool
	resumeCh             chan struct{}
	// nowFn/waitFn substitute a deterministic clock in tests of durable
	// retry scheduling; nil means real wall clock and real timers.
	nowFn  func() time.Time
	waitFn func(time.Duration) error
}

// NewEngine creates an interpreter with an in-memory store.
func NewEngine(p *Plan, exec workers.Executor) *Engine {
	return NewEngineWithStore(p, exec, state.New())
}

// NewEngineWithStore creates an interpreter that persists through store.
func NewEngineWithStore(p *Plan, exec workers.Executor, store state.Store) *Engine {
	return &Engine{
		plan:     p,
		store:    store,
		executor: exec,
	}
}

// Store returns the engine's state store.
func (e *Engine) Store() state.Store { return e.store }

// Plan returns the plan being executed.
func (e *Engine) Plan() *Plan { return e.plan }

// CreateRun validates input, creates a run record, and returns its ID.
func (e *Engine) CreateRun(input json.RawMessage) (string, error) {
	return e.createRun(input, nil)
}

// CreateRunIdempotent validates and creates a run with an idempotency key.
// When a matching run already exists for the same key and binding (planDigest,
// inputDigest, workspaceID), the existing run ID is returned with duplicate=true.
// When the key was used with different bindings, state.ErrIdempotencyKeyConflict
// is returned.  An empty key falls back to plain creation.
func (e *Engine) CreateRunIdempotent(input json.RawMessage, idempotencyKey, inputDigest string) (runID string, duplicate bool, err error) {
	if errs := Validate(e.plan); HasErrors(errs) {
		errOnly := ErrorsOnly(errs)
		return "", false, fmt.Errorf("muxlio: invalid plan: %s", errOnly[0].Message)
	}
	if err := e.plan.VerifyDigest(); err != nil {
		return "", false, err
	}
	if err := ValidateInput(e.plan, input); err != nil {
		return "", false, err
	}
	if _, err := e.plan.ComputeDigest(); err != nil {
		return "", false, err
	}
	pinned, err := json.Marshal(e.plan)
	if err != nil {
		return "", false, err
	}
	return e.persistIdempotentRun(input, idempotencyKey, inputDigest, pinned, e.plan.WorkspaceID)
}

// CreateRegisteredRun pins the exact registered bytes while keeping the
// authorized target workspace as run metadata, independent of the definition.
func (e *Engine) CreateRegisteredRun(pinned []byte, input json.RawMessage, workspaceID, idempotencyKey, inputDigest string) (string, bool, error) {
	var p Plan
	if err := json.Unmarshal(pinned, &p); err != nil {
		return "", false, err
	}
	if errs := Validate(&p); HasErrors(errs) {
		return "", false, fmt.Errorf("muxlio: invalid plan: %s", ErrorsOnly(errs)[0].Message)
	}
	if err := p.VerifyDigest(); err != nil {
		return "", false, err
	}
	if p.Digest == "" {
		return "", false, fmt.Errorf("muxlio: registered plan requires a digest")
	}
	if err := ValidateInput(&p, input); err != nil {
		return "", false, err
	}
	return e.persistIdempotentRun(input, idempotencyKey, inputDigest, pinned, workspaceID)
}

func (e *Engine) persistIdempotentRun(input json.RawMessage, idempotencyKey, inputDigest string, pinned []byte, workspaceID string) (string, bool, error) {
	var snapshot Plan
	if err := json.Unmarshal(pinned, &snapshot); err != nil {
		return "", false, err
	}
	e.plan = &snapshot
	var inputVal any
	if err := contract.DecodeJSON(input, &inputVal); err != nil {
		return "", false, fmt.Errorf("muxlio: invalid input JSON: %w", err)
	}
	runIDNew := generateRunID()
	run := &state.Run{
		SubmissionMetadata: e.SubmissionMetadata,
		WorkspaceID:        workspaceID,
		PlanJSON:           pinned,
		PlanDigest:         snapshot.Digest,
		ID:                 runIDNew,
		WorkflowName:       e.plan.Name,
		Input:              inputVal,
	}
	existingID, isDuplicate, storeErr := e.store.CreateRunIdempotent(run, idempotencyKey, inputDigest)
	if storeErr != nil {
		return "", false, storeErr
	}
	return existingID, isDuplicate, nil
}

func (e *Engine) createRun(input json.RawMessage, fork *state.ForkProvenance) (string, error) {
	if e.plan == nil {
		return "", fmt.Errorf("muxlio: create run: nil plan")
	}
	return e.createRunInWorkspace(input, fork, e.plan.WorkspaceID)
}

func (e *Engine) createRunInWorkspace(input json.RawMessage, fork *state.ForkProvenance, workspaceID string) (string, error) {
	if errs := Validate(e.plan); HasErrors(errs) {
		errOnly := ErrorsOnly(errs)
		return "", fmt.Errorf("muxlio: invalid plan: %s", errOnly[0].Message)
	}
	if err := e.plan.VerifyDigest(); err != nil {
		return "", err
	}
	if err := ValidateInput(e.plan, input); err != nil {
		return "", err
	}
	// Pin immutable bytes and digest before any run or executor side effects.
	if _, err := e.plan.ComputeDigest(); err != nil {
		return "", err
	}
	pinned, err := json.Marshal(e.plan)
	if err != nil {
		return "", err
	}
	var snapshot Plan
	if err := json.Unmarshal(pinned, &snapshot); err != nil {
		return "", err
	}
	e.plan = &snapshot
	var inputVal any
	if err := contract.DecodeJSON(input, &inputVal); err != nil {
		return "", fmt.Errorf("muxlio: invalid input JSON: %w", err)
	}
	runID := generateRunID()
	run := &state.Run{
		SubmissionMetadata: e.SubmissionMetadata,
		WorkspaceID:        workspaceID,
		Fork:               fork,
		PlanJSON:           pinned,
		PlanDigest:         snapshot.Digest,
		ID:                 runID,
		WorkflowName:       e.plan.Name,
		Input:              inputVal,
	}
	if err := e.store.CreateRun(run); err != nil {
		return "", err
	}
	return runID, nil
}

// RepinRunPlan accepts only the existing pin. A different plan requires a new run.
func (e *Engine) RepinRunPlan(runID string, plan *Plan) error {
	if plan == nil {
		return fmt.Errorf("muxlio: repin plan: nil plan")
	}
	if err := plan.VerifyDigest(); err != nil {
		return err
	}
	if _, err := plan.ComputeDigest(); err != nil {
		return err
	}
	if err := plan.VerifyDigest(); err != nil {
		return err
	}
	pinned, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	run, err := e.store.GetRun(runID)
	if err != nil {
		return err
	}
	if run.State != RunPaused && run.State != RunCreated && run.State != RunRunning {
		return fmt.Errorf("muxlio: cannot repin plan for run in state %q", run.State)
	}
	if err := e.store.UpdateRunPlan(runID, pinned, plan.Digest); err != nil {
		return err
	}
	e.plan = plan
	return nil
}

// Retry resets failed or cancelled activations back to queued so Run can
// resume from the last succeeded checkpoint. Already-succeeded activations
// are left intact — their stored outputs are reused, so successfully
// completed work is never repeated.
//
// Retry also resets the run state from failed/cancelled to running so that
// Run() no longer treats the run as terminal.
func (e *Engine) Retry(runID string) error {
	run, err := e.store.GetRun(runID)
	if err != nil {
		return err
	}
	if run.State != RunFailed && run.State != RunCancelled {
		return fmt.Errorf("muxlio: can only retry a failed or cancelled run, run %q is %q", runID, run.State)
	}
	// Restore the pinned plan so subsequent Run() uses the exact same bytes.
	if len(run.PlanJSON) == 0 {
		return fmt.Errorf("muxlio: retry: run %q has no pinned plan", runID)
	}
	var pinned Plan
	if err := json.Unmarshal(run.PlanJSON, &pinned); err != nil {
		return fmt.Errorf("muxlio: retry: pinned plan is corrupt: %w", err)
	}
	if err := pinned.VerifyDigest(); err != nil {
		return fmt.Errorf("muxlio: retry: pinned plan integrity check failed: %w", err)
	}
	if pinned.Digest == "" || pinned.Digest != run.PlanDigest {
		return fmt.Errorf("muxlio: retry: pinned plan digest mismatch")
	}
	acts, err := e.store.ListActivations(runID)
	if err != nil {
		return fmt.Errorf("muxlio: retry: listing activations: %w", err)
	}
	if err := checkActivationHistoryCompatibility(acts); err != nil {
		return fmt.Errorf("muxlio: retry: %w", err)
	}
	e.plan = &pinned
	if err := rejectExhaustedLoopContinuation(&pinned, acts, run.Input); err != nil {
		return err
	}
	// Reset incomplete activations and transition the run atomically. This
	// also clears stale activation errors while preserving successful outputs.
	if err := e.store.RetryRun(runID); err != nil {
		return fmt.Errorf("muxlio: retry: resetting run: %w", err)
	}
	// Reset the internal context and local pause so Cancel() or Pause() from
	// the previous attempt does not abort or block this new attempt.
	e.controlMu.Lock()
	defer e.controlMu.Unlock()
	e.ctxOnce = sync.Once{}
	e.ctx = nil
	e.cancel = nil
	e.cancelRequested = false
	if e.paused {
		e.paused = false
		close(e.resumeCh)
		e.resumeCh = nil
	}
	return nil
}

// Run executes the run to completion synchronously.
func (e *Engine) Run(runID string) (runErr error) {
	run, err := e.store.GetRun(runID)
	if err != nil {
		return err
	}
	if run.State == RunSucceeded || run.State == RunFailed || run.State == RunCancelled {
		return fmt.Errorf("muxlio: run %q is terminal", runID)
	}
	if len(run.PlanJSON) == 0 {
		return fmt.Errorf("muxlio: run %q has no pinned plan", runID)
	}
	if len(run.PlanJSON) > 0 {
		var pinned Plan
		if err := json.Unmarshal(run.PlanJSON, &pinned); err != nil {
			return err
		}
		if err := pinned.VerifyDigest(); err != nil {
			return err
		}
		if pinned.Digest == "" || pinned.Digest != run.PlanDigest {
			return fmt.Errorf("muxlio: pinned plan digest mismatch")
		}
		e.plan = &pinned
	}
	e.workspaceID = run.WorkspaceID
	acts, err := e.store.ListActivations(runID)
	if err != nil {
		return fmt.Errorf("muxlio: run: listing activations: %w", err)
	}
	if err := checkActivationHistoryCompatibility(acts); err != nil {
		return fmt.Errorf("muxlio: run: %w", err)
	}
	if e.plan.DeadlineSeconds != nil && *e.plan.DeadlineSeconds > 0 {
		e.applyRunDeadline(run.CreatedAt.Add(time.Duration(*e.plan.DeadlineSeconds * float64(time.Second))))
	}
	traceCtx, end := telemetry.Start(e.context(), "invoke_workflow", telemetry.RunAttributes(runID, e.plan.Name)...)
	e.traceContext = traceCtx
	defer func() { end(runErr != nil) }()
	defer func() {
		if err := e.context().Err(); err != nil && e.scopeInterrupted() {
			cancelled, persistErr := e.store.CancelRunWithWork(runID, []string{RunCreated, RunRunning, RunWaiting, RunPaused})
			if persistErr != nil {
				runErr = errors.Join(runErr, fmt.Errorf("persist run cancellation: %w", persistErr))
				return
			}
			if !cancelled {
				return
			}
			reason := "run cancellation requested"
			if errors.Is(err, context.DeadlineExceeded) {
				reason = "run deadline exceeded"
			}
			_ = e.store.AppendEvent(runID, "run.interrupted", runID, map[string]any{"reason": reason, "externalEffects": "completion unknown; cancellation does not undo external effects"})
		}
	}()
	if err := e.checkpoint(); err != nil {
		return err
	}
	if run.State != RunPaused && run.State != RunRunning {
		changed, err := e.store.TransitionRunState(runID, []string{RunCreated, RunWaiting}, RunRunning)
		if err != nil {
			return err
		}
		if !changed {
			run, err = e.store.GetRun(runID)
			if err != nil {
				return err
			}
			if run.State == RunCancelled {
				return context.Canceled
			}
			if run.State != RunPaused && run.State != RunRunning {
				return fmt.Errorf("muxlio: run %q cannot start from state %q", runID, run.State)
			}
		}
	}

	rootName := e.plan.Root
	if rootName == "" {
		rootName = "root"
	}
	rootSG, ok := e.plan.Subgraphs[rootName]
	if !ok {
		err := fmt.Errorf("muxlio: root subgraph %q not found", rootName)
		if setErr := e.store.SetRunError(runID, err); setErr != nil {
			return setErr
		}
		return err
	}

	run, err = e.store.GetRun(runID)
	if err != nil {
		return err
	}

	ctx := &EvalContext{
		traceContext: e.traceContext,
		Input:        run.Input,
		Outputs:      make(map[string]map[string]any),
	}

	output, err := e.executeSubgraph(runID, rootName, rootSG, nil, ctx)
	if err != nil {
		if errors.Is(err, errRunPaused) {
			return nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if setErr := e.store.SetRunError(runID, err); setErr != nil {
			return setErr
		}
		return err
	}
	if err := e.checkpoint(); err != nil {
		return err
	}

	run, err = e.store.GetRun(runID)
	if err != nil {
		return err
	}
	if run.State == RunPaused {
		return nil
	}

	// Recheck even if every activation was restored from a successful checkpoint.
	if e.plan.Limits != nil {
		attempts, err := e.store.ListExecutionAttempts(runID, "")
		if err != nil {
			return err
		}
		if err := e.checkAccounting(attempts, false); err != nil {
			if setErr := e.store.SetRunError(runID, err); setErr != nil {
				return setErr
			}
			return err
		}
	}
	// Convention: if the root subgraph output has a single port, the run
	// output is that value. If multiple, the run output is the full map.
	var runOutput any
	if len(output) == 1 {
		for _, v := range output {
			runOutput = v
		}
	} else {
		runOutput = output
	}
	if len(e.plan.OutputSchema) > 0 {
		if err := validateJSONValue(runOutput, e.plan.OutputSchema, "output", OutputValidationFailed); err != nil {
			if setErr := e.store.SetRunError(runID, err); setErr != nil {
				return setErr
			}
			return err
		}
	}

	if err := e.store.SetRunOutput(runID, runOutput); err != nil {
		return err
	}
	if err := e.checkpoint(); err != nil {
		return err
	}
	changed, err := e.store.TransitionRunState(runID, []string{RunRunning, RunWaiting}, RunSucceeded)
	if err != nil {
		return err
	}
	if !changed {
		run, err := e.store.GetRun(runID)
		if err != nil {
			return err
		}
		if run.State == RunCancelled {
			return context.Canceled
		}
		return fmt.Errorf("muxlio: run %q cannot succeed from state %q", runID, run.State)
	}
	return nil
}

// executeSubgraph processes all nodes in dependency order, then evaluates
// the subgraph's output bindings.
func (e *Engine) executeSubgraph(runID, sgName string, sg Subgraph, scope []string, ctx *EvalContext) (map[string]any, error) {
	local := *ctx
	local.subgraph = sgName
	ctx = &local
	order, err := topoSort(sg.Nodes)
	if err != nil {
		return nil, fmt.Errorf("muxlio: subgraph %q: %w", sgName, err)
	}

	for i := range order {
		if err := e.checkpoint(); err != nil {
			return nil, err
		}
		if run, getErr := e.store.GetRun(runID); getErr == nil && run.State == RunPaused {
			return nil, errRunPaused
		}
		if run, getErr := e.store.GetRun(runID); getErr == nil && run.State == RunCancelled {
			return nil, context.Canceled
		}
		node := &order[i]
		actID := activationID(runID, scope, node.ID)
		if existing, err := e.store.GetActivation(actID); err == nil {
			// Older coordinators saved exhausted-loop progress using the
			// completion API. Such a checkpoint must still re-enter the loop
			// and enforce its exhaustion policy after recovery.
			_, _, loopCheckpoint := loopProgressFromOutputs(existing.Outputs)
			if existing.State == ActSucceeded && !(node.Kind == KindLoop && loopCheckpoint) {
				ctx.Outputs[node.ID] = existing.Outputs
				continue
			}
			if existing.State == ActFailed || existing.State == ActCancelled {
				return nil, fmt.Errorf("muxlio: activation %q is terminal", actID)
			}
			// ActWaiting (e.g. exhausted loop): re-execute below.
		} else {
			resolved, err := EvalBindings(node.Inputs, ctx)
			if err != nil {
				return nil, err
			}
			inputs, err := json.Marshal(resolved)
			if err != nil {
				return nil, err
			}
			act := &state.Activation{
				Inputs:    inputs,
				ID:        actID,
				RunID:     runID,
				ScopePath: append([]string{}, scope...),
				NodeID:    node.ID,
				State:     ActQueued,
			}
			if err := e.admitActivation(act); err != nil {
				return nil, err
			}
		}
		if err := e.store.SetActivationState(actID, ActRunning); err != nil {
			return nil, err
		}

		var nodeOutputs map[string]any
		var reused bool
		var err error
		if node.Kind == "execute" {
			var act *state.Activation
			act, err = e.store.GetActivation(actID)
			if err == nil {
				var inputs map[string]any
				if len(act.Inputs) > 0 {
					err = decodeExecutionInputs(act.Inputs, &inputs)
				} else {
					inputs, err = EvalBindings(node.Inputs, ctx)
				}
				if err == nil {
					nodeOutputs, reused, err = e.forkOutput(runID, node, scope, ctx, inputs)
				}
			}
		}
		if err == nil && !reused {
			nodeOutputs, err = e.executeNode(runID, node, scope, ctx)
		}
		if err != nil {
			if errors.Is(err, errRunPaused) {
				return nil, errRunPaused
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				if run, getErr := e.store.GetRun(runID); getErr == nil && run.State == RunCancelled {
					if setErr := e.store.SetActivationState(actID, ActCancelled); setErr != nil {
						return nil, setErr
					}
				}
				return nil, err
			}
			if setErr := e.store.SetActivationError(actID, err); setErr != nil {
				return nil, setErr
			}
			return nil, err
		}
		if err := e.checkpoint(); err != nil {
			return nil, err
		}
		if err := e.store.SetActivationOutputs(actID, nodeOutputs); err != nil {
			return nil, err
		}
		ctx.Outputs[node.ID] = nodeOutputs
		if err := e.checkpoint(); err != nil {
			return nil, err
		}
	}

	// Evaluate subgraph output bindings.
	output := make(map[string]any, len(sg.Output))
	for port, binding := range sg.Output {
		val, err := binding.Resolve(ctx)
		if err != nil {
			return nil, fmt.Errorf("muxlio: subgraph %q output port %q: %w", sgName, port, err)
		}
		output[port] = val
	}

	// If no explicit output, default to the last node's outputs.
	if len(sg.Output) == 0 && len(order) > 0 {
		last := order[len(order)-1]
		output = ctx.Outputs[last.ID]
	}

	return output, nil
}

// executeNode dispatches to the appropriate handler based on node kind.
func (e *Engine) executeNode(runID string, node *Node, scope []string, ctx *EvalContext) (output map[string]any, executeErr error) {
	parent := ctx.traceContext
	if parent == nil {
		parent = e.telemetryContext()
	}
	traceCtx, end := telemetry.Start(parent, "muxlio.activation", telemetry.ActivationAttributes(runID, activationID(runID, scope, node.ID), node.ID)...)
	defer func() { end(executeErr != nil) }()
	local := *ctx
	local.traceContext = traceCtx
	ctx = &local

	switch node.Kind {
	case KindExecute:
		return e.executeExecute(runID, node, scope, ctx)
	case KindMap:
		return e.executeMap(runID, node, scope, ctx)
	case KindBranch:
		return e.executeBranch(runID, node, scope, ctx)
	case KindLoop:
		return e.executeLoop(runID, node, scope, ctx)
	case KindProject:
		return e.executeProject(runID, node, scope, ctx)
	case KindJoin:
		return e.executeJoin(runID, node, scope, ctx)
	case KindWait:
		return e.executeWait(runID, node, scope, ctx)
	case KindChild:
		return e.executeChild(runID, node, scope, ctx)
	default:
		return nil, fmt.Errorf("muxlio: unknown node kind %q", node.Kind)
	}
}

// executeChild invokes a subgraph in a nested activation scope. Child
// recursion is bounded by MaxDepth (validated on every child node).
func (e *Engine) executeChild(runID string, node *Node, scope []string, ctx *EvalContext) (map[string]any, error) {
	sg, ok := e.plan.Subgraphs[node.ChildRef]
	if !ok {
		return nil, fmt.Errorf("muxlio: child subgraph %q not found", node.ChildRef)
	}
	depth := 0
	for _, part := range scope {
		if strings.HasPrefix(part, "child:") && strings.TrimPrefix(part, "child:") == node.ChildRef {
			depth++
		}
	}
	// The finite bound is a safety invariant. Enforce it at the runtime
	// entry point too, not only in Validate, so a plan that reaches
	// execution without a bound cannot recurse without limit.
	if node.MaxDepth == nil {
		return nil, fmt.Errorf("muxlio: child node %q has no maxDepth bound", node.ID)
	}
	if depth >= *node.MaxDepth {
		return nil, fmt.Errorf("muxlio: child node %q exceeds maxDepth %d", node.ID, *node.MaxDepth)
	}
	// Keep the subgraph marker for recursive depth accounting and include
	// the caller so sibling invocations have independent durable histories.
	childScope := append(append([]string{}, scope...), "child:"+node.ChildRef, "invoke:"+node.ID)
	output, err := e.executeSubgraph(runID, node.ChildRef, sg, childScope, &EvalContext{
		traceContext: ctx.traceContext,
		Input:        ctx.Input, Item: ctx.Item, State: ctx.State,
		Outputs: make(map[string]map[string]any),
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"result": unwrapSubgraphOutput(output)}, nil
}

func unwrapSubgraphOutput(output map[string]any) any {
	if len(output) == 1 {
		for _, value := range output {
			return value
		}
	}
	return output
}

// decodeExecutionInputs preserves JSON numbers across activation persistence and
// per-attempt copies. Inputs may contain numbers outside the float64 range.
func decodeExecutionInputs(raw []byte, inputs *map[string]any) error {
	if !json.Valid(raw) {
		return fmt.Errorf("muxlio: invalid execution input JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(inputs)
}

// executeExecute resolves inputs, calls the executor, and returns outputs.
// It honours the node's RetryPolicy for retryable failures.
func (e *Engine) executeExecute(runID string, node *Node, scope []string, ctx *EvalContext) (map[string]any, error) {
	var inputs map[string]any
	if act, getErr := e.store.GetActivation(activationID(runID, scope, node.ID)); getErr == nil && len(act.Inputs) > 0 {
		if err := decodeExecutionInputs(act.Inputs, &inputs); err != nil {
			return nil, err
		}
	} else {
		var err error
		inputs, err = EvalBindings(node.Inputs, ctx)
		if err != nil {
			return nil, err
		}
	}
	for key := range inputs {
		if strings.HasPrefix(key, "__after_") {
			delete(inputs, key)
		}
	}

	outDecls := make(map[string]workers.OutputDecl, len(node.Outputs))
	for port, decl := range node.Outputs {
		outDecls[port] = workers.OutputDecl{Mime: decl.Mime, Path: decl.Path, Schema: decl.Schema}
	}

	parent := ctx.traceContext
	if parent == nil {
		parent = e.telemetryContext()
	}
	workspaceID := e.workspaceID
	if workspaceID == "" {
		workspaceID = e.plan.WorkspaceID
	}
	workspaceDigest := e.plan.WorkspaceDigest
	placementLabels := node.PlacementLabels
	if e.ManagedEnvironmentID != "" && !strings.HasPrefix(node.Executor, "protected/") {
		if e.ManagedWorkspaceID != "" {
			workspaceID = e.ManagedWorkspaceID
			workspaceDigest = ""
		}
		cloned := make(map[string]string, len(node.PlacementLabels)+1)
		for k, v := range node.PlacementLabels {
			cloned[k] = v
		}
		cloned["muxlio.dev/environment"] = e.ManagedEnvironmentID
		placementLabels = cloned
	}
	req := workers.ExecuteRequest{
		WorkspaceID:          workspaceID,
		WorkspaceDigest:      workspaceDigest,
		Context:              parent,
		LifetimeContext:      e.Context,
		Executor:             node.Executor,
		ExcludedExecutors:    node.ExcludedExecutors,
		ExecutorVersion:      node.ExecutorVersion,
		Environment:          node.Environment,
		ContractVersion:      node.ContractVersion,
		RequiredCapabilities: node.RequiredCapabilities,
		Session:              node.Session,
		RemoteTask:           node.RemoteTask,
		PlacementLabels:      placementLabels,
		WorkspaceMode:        node.WorkspaceMode,
		ConcurrencyKeys:      node.ConcurrencyKeys,
		Task:                 node.Task,
		Params:               node.Params,
		Inputs:               inputs,
		Outputs:              outDecls,
		ScopePath:            scope,
		NodeID:               node.ID,
	}
	if node.Retry != nil {
		req.Effect = node.Retry.Effect
	}
	if ws := workspaceFromInputs(inputs); ws != "" && node.WorkspaceMode != "empty" && req.WorkspaceID == "" {
		req.Workspace = ws
		if req.PlacementLabels == nil {
			req.PlacementLabels = make(map[string]string)
		}
		req.PlacementLabels[workers.WorkspacePlacementLabel] = ws
	}
	var executionConfig struct {
		Policy     *workers.ExecutionPolicy `json:"executionPolicy"`
		SecretRefs map[string]string        `json:"secretRefs"`
	}
	if len(node.Params) > 0 {
		if err := json.Unmarshal(node.Params, &executionConfig); err != nil {
			return nil, fmt.Errorf("muxlio: invalid execute params: %w", err)
		}
	}
	req.Policy = executionConfig.Policy
	req.SecretRefs = executionConfig.SecretRefs

	protectedInv, protErr := e.prepareProtectedInvocation(runID, ctx.subgraph, activationID(runID, scope, node.ID), node, &req, inputs)
	if protErr != nil {
		return nil, protErr
	}
	if protectedInv != nil && protectedInv.alreadyCompleted {
		return protectedInv.cachedOutputs, nil
	}

	maxAttempts := 1
	// Legacy retryable failures retain their retry budget. Reconciliation only
	// permits another dispatch after affirmative evidence of no external effect.
	if node.Retry != nil && node.Retry.MaxAttempts > 1 && (node.Retry.Effect == "" || node.Retry.Effect == "retryable" || node.Retry.Effect == "pure" || node.Retry.Effect == "idempotency-key" || node.Retry.Effect == "idempotent-with-key" || node.Retry.Effect == "reconcile" || node.Retry.Effect == "reconcilable") {
		maxAttempts = node.Retry.MaxAttempts
	}

	// Keys identify a logical activation across every worker and run retry.
	idempotencyKey := ""
	if req.Effect == "idempotency-key" || req.Effect == "idempotent-with-key" {
		if protectedInv != nil && protectedInv.enabled {
			idempotencyKey = protectedInv.reservation.EffectKey
		} else if node.Retry != nil {
			idempotencyKey = node.Retry.IdempotencyKey
		}
		if idempotencyKey == "" {
			idempotencyKey = activationID(runID, scope, node.ID)
		}
	}
	req.IdempotencyKey = idempotencyKey
	actID := activationID(runID, scope, node.ID)
	if req.RequiredCapabilities[contract.CapabilityRemoteTask] != "" {
		// Reconcile uncertain submissions by the durable attempt/reference.
		// Provider deduplication remains an independent optional capability.
		req.Effect = "reconcilable"
	}
	managedSession, sessionPrepErr := e.prepareManagedSession(runID, ctx.subgraph, node, scope, &req, inputs)
	if sessionPrepErr != nil {
		return nil, sessionPrepErr
	}
	retryManagedSession := managedSession != nil && managedSession.enabled && managedSession.policy == SessionPolicyReuse
	pinnedSessionExecutor := ""
	if managedSession != nil && managedSession.enabled && managedSession.mode == "resume" && req.Executor != "" {
		pinnedSessionExecutor = req.Executor
	}

	recoveredBase := 0
	protectedReplayOf := ""
	explicitRetryBase := 0
	var failedAttempt *state.ExecutionAttempt
	if act, err := e.store.GetActivation(actID); err == nil {
		// Manual retry starts a new retry sequence and overrides the previous
		// sequence's pacing. Durable admission budgets and effect evidence
		// still apply.
		explicitRetryBase = act.AttemptBase
	}
	resumeAfter := 0
	var resumedAttempt *state.ExecutionAttempt
	var resumeFailure error
	keyedExecutor := ""
	prior, priorErr := e.store.ListExecutionAttempts(runID, actID)
	if priorErr != nil {
		return nil, priorErr
	}
	_, queuedExecutor := e.executor.(workers.QueuedExecutor)
	// Durable queues may hold exclusive keys of an unconfirmed dispatch until
	// an operator resolves it, so a replay could never be admitted.
	holdsExclusive := len(workers.ExclusiveDispatchKeys(req)) > 0
	logical := make(map[int]bool, len(prior))
	for _, a := range prior {
		if a.ID == logicalAttemptID(actID, a.RetryNumber) {
			logical[a.RetryNumber] = true
		}
	}
	for i := len(prior) - 1; i >= 0; i-- {
		a := prior[i]
		// Physical executions archived under a logical attempt share its retry
		// number. The logical record is authoritative for that dispatch.
		if logical[a.RetryNumber] && a.ID != logicalAttemptID(actID, a.RetryNumber) {
			continue
		}
		// The durable operation identity takes precedence on recovery, including
		// after an explicit run retry or while reattaching a queued dispatch.
		if a.IdempotencyKey != "" {
			idempotencyKey = a.IdempotencyKey
			req.IdempotencyKey = idempotencyKey
			if a.Executor != "" && !workers.IsAnyAgent(a.Executor) {
				keyedExecutor = a.Executor
			}
		}
		if a.State == "succeeded" && a.Result != nil && a.Result.ExecutionSucceeded {
			result := workers.ExecuteResult{Outputs: a.Result.Outputs}
			if err := ValidateExecuteResult(node.Outputs, result); err != nil {
				return nil, err
			}
			return result.Outputs, nil
		}
		if a.State == "resolved" && a.RetryNotBefore == nil {
			// Resolution may have committed immediately before coordinator loss.
			// Never reuse its fenced dispatch identity for the next operation.
			recoveredBase = a.RetryNumber
			break
		}
		if a.State == "detached" {
			req.RunID, req.ActivationID, req.AttemptID, req.Executor = runID, actID, a.ID, a.Executor
			result, err := e.pollRemote(req, a, node)
			return result.Outputs, err
		}
		if a.AwaitReconciliationReason != "" || a.State == "running" || a.State == "queued" || a.State == "awaiting_reconciliation" {
			// An explicit retry supersedes the attempt numbering, so a dispatch
			// left live by the failed run cannot be reattached; it must be
			// replayed safely or reconciled below.
			if queuedExecutor && (a.State == "running" || a.State == "queued") && a.AwaitReconciliationReason == "" && a.RetryNumber > explicitRetryBase {
				resumedAttempt = &a
				break
			}
			// A direct replay is a fresh invocation even when its effect is safe.
			// Preserve the logical idempotency key but charge a new attempt slot.
			if req.Session == nil && !(queuedExecutor && holdsExclusive) && (a.Effect == "none" || a.Effect == "pure" || ((a.Effect == "idempotency-key" || a.Effect == "idempotent-with-key") && a.IdempotencyKey != "")) {
				if a.IdempotencyKey != "" {
					idempotencyKey = a.IdempotencyKey
					req.IdempotencyKey = idempotencyKey
				}
				protectedReplayOf = a.ID
				recoveredBase = a.RetryNumber
				break
			}
			req.RunID, req.ActivationID, req.AttemptID, req.Executor = runID, actID, a.ID, a.Executor
			result, safe, err := e.reconcileEffect(req, a, node)
			if err != nil {
				_ = e.finalizeManagedSessionAttempt(managedSession, runID, actID, a.ID, a.Executor, workers.ExecuteResult{}, err, false, false, err.Error())
				return nil, err
			}
			if !safe {
				if remoteTerminalFailure(result) {
					return nil, fmt.Errorf("remote operation failed: %s", diagnostic.Redact(workers.RedactSecrets(result.Error, req.Secrets)))
				}
				if remotePending(result) {
					a.OperationRef = result.RemoteTask
					result, err = e.pollRemote(req, a, node)
				}
				if err != nil {
					return nil, err
				}
				return result.Outputs, nil
			}
			recoveredBase = a.RetryNumber
			break
		}
		// A recorded failure or cancellation already consumed this attempt id.
		// Cancellation is only retried after an explicit run retry. A retryable
		// failure continues at the next id and stops once MaxAttempts is
		// exhausted, instead of overwriting the stored attempt.
		if a.State == "cancelled" {
			if a.RetryNumber <= explicitRetryBase {
				break
			}
			msg := a.Failure
			if msg == "" {
				msg = fmt.Sprintf("attempt %s cancelled", a.ID)
			}
			return nil, fmt.Errorf("muxlio: %s", msg)
		}
		if a.State == "failed" || a.State == "resolved" {
			resumeAfter = a.RetryNumber
			if a.Failure != "" {
				resumeFailure = fmt.Errorf("muxlio: %s", a.Failure)
			} else {
				resumeFailure = fmt.Errorf("muxlio: attempt %s failed", a.ID)
			}
			failedAttempt = &a
			break
		}
	}

	// Each attempt receives a fresh value; executor mutation cannot alter retries.
	snapshotInputs := inputs
	if protectedInv != nil && protectedInv.enabled {
		snapshotInputs = req.Inputs
	}
	inputSnapshot, err := json.Marshal(snapshotInputs)
	if err != nil {
		return nil, err
	}
	var lastErr error
	// retryNotBefore is the absolute earliest dispatch time for the next
	// automatic retry; maintained from failure to failure so every wait is
	// anchored to a durable instant.
	var retryNotBefore time.Time
	attemptBase := recoveredBase
	if explicitRetryBase > attemptBase {
		attemptBase = explicitRetryBase
	}
	firstAttempt := 1
	if resumedAttempt != nil {
		firstAttempt = resumedAttempt.RetryNumber - attemptBase
		// Read an already admitted attempt even if its ordinal is beyond the
		// budget. Its result cannot authorize any additional attempts.
		maxAttempts = max(maxAttempts, firstAttempt)
	} else if resumeAfter > attemptBase {
		firstAttempt = resumeAfter - attemptBase + 1
		if firstAttempt > maxAttempts || (failedAttempt.Result != nil && failedAttempt.Result.AutomaticRetryStopped) {
			if resumeFailure == nil {
				resumeFailure = fmt.Errorf("muxlio: execution attempt budget is exhausted")
			}
			return nil, resumeFailure
		}
		// Persisted eligibility gates the recovered retry. The deadline is
		// absolute, so a restart waits only the remaining time and never
		// restarts the backoff window or dispatches before the original
		// eligibility. Attempts recorded before this field existed derive
		// the anchor deterministically from the durable completion
		// timestamp and the pinned retry policy.
		if failedAttempt.RetryNotBefore != nil {
			retryNotBefore = *failedAttempt.RetryNotBefore
		} else {
			var availability *contract.Availability
			if failedAttempt.Result != nil {
				availability = failedAttempt.Result.Availability
			}
			retryNotBefore = failedAttempt.FinishedAt.Add(retryDelay(node.Retry, resumeAfter-attemptBase, resumeFailure, availability))
		}
		lastErr = resumeFailure
	}
	placementWait := e.placementWaitEnabled()
	placementChoice := ""
	suppressPacing := false
	for attempt := firstAttempt; attempt <= maxAttempts; attempt++ {
		reattaching := resumedAttempt != nil && attempt == firstAttempt
		req.Inputs = nil
		if err := decodeExecutionInputs(inputSnapshot, &req.Inputs); err != nil {
			return nil, err
		}
		if attempt > 1 && !reattaching && !suppressPacing {
			if err := e.checkRetryBudget(runID); err != nil {
				return nil, err
			}
			if err := e.waitUntil(retryNotBefore); err != nil {
				return nil, err
			}
		}
		suppressPacing = false
		executor := node.Executor
		if placementChoice != "" && placementWait && !reattaching {
			// A pre-dispatch placement switch survives into this iteration;
			// nothing was invoked on the previous choice.
			executor = placementChoice
		}
		if reattaching && resumedAttempt.Executor != "" {
			executor = resumedAttempt.Executor
		} else if protectedInv != nil && protectedInv.enabled {
			executor = protectedInv.resolvedExecutor
		} else if keyedExecutor != "" {
			executor = keyedExecutor
		} else if placementWait && pinnedSessionExecutor != "" {
			executor = pinnedSessionExecutor
		} else if !placementWait {
			executor = retryExecutor(node, req, retryManagedSession, attempt)
		}
		placementCands := []string{executor}
		if placementWait && !reattaching && !workers.IsAnyAgent(executor) {
			// Opt-in durable placement: check authorized eligible candidates
			// before invoking an executor. When none is available, wait
			// without consuming an invocation or retry slot.
			ceiling, _, authErr := e.resolveEffectiveAuthority(runID)
			if authErr != nil {
				return nil, fmt.Errorf("muxlio: execution authority: %w", authErr)
			}
			restricted := keyedExecutor != "" || pinnedSessionExecutor != "" || (protectedInv != nil && protectedInv.enabled)
			allowFallback := (req.Session == nil || retryManagedSession) && len(node.FallbackExecutors) > 0
			placementCands = e.placementCandidates(req, node, executor, restricted, allowFallback, ceiling)
			chosen, waitErr := e.awaitPlacementExecutor(runID, actID, node, placementCands, attemptBase+attempt)
			if waitErr != nil {
				return nil, waitErr
			}
			placementChoice = chosen
			executor = chosen
		}
		if !reattaching && managedSession != nil && managedSession.enabled &&
			(attempt > firstAttempt || (attempt > 1 && executor != node.Executor && pinnedSessionExecutor == "")) {
			req.Executor, req.Session, req.SessionLogicalKey = executor, nil, ""
			var refreshErr error
			managedSession, refreshErr = e.prepareManagedSession(runID, ctx.subgraph, node, scope, &req, req.Inputs)
			if refreshErr != nil {
				return nil, refreshErr
			}
			pinnedSessionExecutor = ""
			if managedSession != nil && managedSession.enabled && managedSession.mode == "resume" && req.Executor != "" {
				pinnedSessionExecutor = req.Executor
			}
		}
		if pinnedSessionExecutor != "" && (protectedInv == nil || !protectedInv.enabled) {
			executor = pinnedSessionExecutor
		}
		if attempt > 1 && !reattaching && !suppressPacing {
			coordinatorlog.AttemptRetry(runID, actID, executor, attempt)
		}
		req.Executor = executor
		req.RunID = runID
		req.ActivationID = actID
		req.AttemptID = logicalAttemptID(actID, attemptBase+attempt)
		guarded, started, prepareErr := e.prepareExecutionAttempt(req, node, scope, prior, keyedExecutor, attemptBase+attempt, reattaching)
		if prepareErr != nil {
			if placementWait && errors.Is(prepareErr, state.ErrExecutorUnavailable) {
				// Known pre-dispatch unavailability under the durable
				// placement policy: nothing was invoked, so this must not
				// consume an invocation or retry slot. Wait for an eligible
				// candidate and retry the same attempt ordinal.
				if !workers.IsAnyAgent(executor) {
					chosen, waitErr := e.awaitPlacementExecutor(runID, actID, node, placementCands, attemptBase+attempt)
					if waitErr != nil {
						return nil, waitErr
					}
					placementChoice = chosen
				} else {
					// Deferred any-agent selection found no eligible agent. A
					// named authorized fallback that is currently eligible may
					// take the slot because nothing was invoked yet.
					ceiling, _, authErr := e.resolveEffectiveAuthority(runID)
					if authErr != nil {
						return nil, fmt.Errorf("muxlio: execution authority: %w", authErr)
					}
					chosen := ""
					for _, cand := range e.placementAuthorizedFallbacks(req, node, executor, ceiling) {
						if workers.IsAnyAgent(cand) {
							continue
						}
						row, lookupErr := e.executorAdmissionBlock(cand, node)
						if lookupErr != nil {
							return nil, lookupErr
						}
						if row == nil {
							chosen = cand
							break
						}
					}
					if chosen != "" {
						placementChoice = chosen
					} else if paceErr := e.placementPacing(runID, actID, attemptBase+attempt, node); paceErr != nil {
						return nil, paceErr
					}
				}
				attempt--
				suppressPacing = true
				continue
			}
			// Pre-existing unavailability is a failed attempt so retry rules can
			// select FallbackExecutors on the next iteration instead of aborting.
			if errors.Is(prepareErr, state.ErrExecutorUnavailable) {
				finished := e.clock()
				if started.IsZero() {
					started = finished
				}
				sameNext := reusesRetryExecutor(node, req, executor, attempt+1, placementWait, retryManagedSession, keyedExecutor != "" || (pinnedSessionExecutor != "" && !retryManagedSession) || (protectedInv != nil && protectedInv.enabled))
				var availability *contract.Availability
				if row, err := e.executorAdmissionBlock(executor, node); err == nil && row != nil {
					availability = &contract.Availability{Reason: row.Reason, RetryAt: row.RetryAt}
				}
				var notBefore time.Time
				if attempt < maxAttempts {
					notBefore = nextRetryNotBefore(node.Retry, finished, attempt, prepareErr, availability, sameNext)
				}
				if recordErr := e.admitAttempt(state.ExecutionAttempt{
					ID: req.AttemptID, RunID: runID, ActivationID: actID, RetryNumber: attemptBase + attempt,
					Executor: executor, State: "failed", StartedAt: started, FinishedAt: finished,
					Failure: prepareErr.Error(), Effect: req.Effect, IdempotencyKey: idempotencyKey,
					RetryNotBefore: retryNotBeforePtr(notBefore),
					Result:         &state.AttemptResult{Availability: availability},
				}); recordErr != nil {
					return nil, recordErr
				}
				retryNotBefore = notBefore
				lastErr = prepareErr
				continue
			}
			return nil, prepareErr
		}
		req.Executor, req.AgentSelection = guarded.Executor, guarded.AgentSelection
		executor = req.Executor
		// The attempt is durably bound to its executor; later attempts
		// re-run placement from the node's own requirements.
		placementChoice = ""
		if req.IdempotencyKey != "" && !workers.IsAnyAgent(executor) {
			keyedExecutor = executor
		}
		if err := e.markManagedSessionInFlight(managedSession, req.AttemptID); err != nil {
			return nil, err
		}
		if protectedInv != nil && protectedInv.enabled {
			reserved, err := e.reserveProtectedAttempt(protectedInv, guarded, ctx.subgraph, protectedReplayOf)
			if err != nil || reserved.State == state.ProtectedEffectSucceeded {
				failure := "protected effect already completed"
				if err != nil {
					failure = err.Error()
				}
				if req.AttemptID != reserved.AttemptID {
					if recordErr := e.store.RecordExecutionAttempt(state.ExecutionAttempt{
						ID: req.AttemptID, RunID: runID, ActivationID: actID, RetryNumber: attemptBase + attempt,
						Executor: executor, State: "failed", StartedAt: started, FinishedAt: time.Now(), Failure: failure,
					}); recordErr != nil {
						return nil, recordErr
					}
				}
				if err != nil {
					return nil, err
				}
				return protectedReceipt(node, reserved)
			}
			protectedReplayOf = ""
		}
		attemptID := req.AttemptID
		logSink := workers.NewStoreLogSink(e.store, runID, actID, guarded.Secrets, attemptID)
		guarded.LogSink = logSink
		guarded.AccountingSink = attemptAccountingSink{record: func(snapshot contract.Accounting) error {
			return e.store.RecordAccountingSnapshot(attemptID, snapshot)
		}}
		guarded.TimeoutSeconds = node.TimeoutSeconds
		guarded.QueueTimeoutSeconds = node.QueueTimeoutSeconds
		otherResources := guarded
		otherResources.Session = nil
		retryInterruptedSession := retryManagedSession && guarded.Session != nil && canReplayUnconfirmedEffect(guarded) &&
			len(workers.ExclusiveDispatchKeys(otherResources)) == 0
		guarded.FenceOnWorkerLoss = retryInterruptedSession
		guarded.OnExecutionReturned = func() {
			_ = e.store.AppendEvent(runID, "execution.returned", attemptID, map[string]any{"externalEffects": "completion not established by executor return"})
		}
		result, err := workers.ExecuteAttempt(e.executor, guarded)
		if workers.IsAnyAgent(executor) {
			// Durable admission records the concrete choice before the worker can
			// execute. Use that identity for terminal records, reconciliation and
			// keyed retries, even when the worker returned an error.
			attempts, lookupErr := e.store.ListExecutionAttempts(runID, actID)
			if lookupErr != nil {
				return nil, lookupErr
			}
			for _, persisted := range attempts {
				if persisted.ID == req.AttemptID && !workers.IsAnyAgent(persisted.Executor) {
					executor, req.Executor, guarded.Executor = persisted.Executor, persisted.Executor, persisted.Executor
					if req.IdempotencyKey != "" {
						keyedExecutor = executor
					}
					break
				}
			}
		}
		var queueTimeout workers.QueueTimeoutError
		admissionExpired := errors.As(err, &queueTimeout)
		if !admissionExpired && req.RequiredCapabilities[contract.CapabilityRemoteTask] != "" && (err != nil || (result.Error != "" && !remoteTerminalFailure(result))) && e.context().Err() == nil {
			err = workers.UncertainExecutionError{}
		}
		sessionNotStarted := false
		if retryManagedSession && req.Session != nil && (result.Error != "" || admissionExpired) {
			var proofErr error
			sessionNotStarted, proofErr = e.sessionTurnNotStarted(managedSession, req.AttemptID, result, err, admissionExpired)
			if proofErr != nil {
				_ = logSink.Close()
				return nil, proofErr
			}
		}
		safeRedispatch := admissionExpired || sessionNotStarted
		var uncertain workers.UncertainExecutionError
		if errors.As(err, &uncertain) {
			if req.Session == nil && !holdsExclusive && canReplayUnconfirmedEffect(req) {
				safeRedispatch = true
			} else {
				a := state.ExecutionAttempt{ID: req.AttemptID, RunID: runID, ActivationID: actID, RetryNumber: attemptBase + attempt, Executor: executor, StartedAt: started, Effect: req.Effect, IdempotencyKey: idempotencyKey, OperationRef: result.RemoteTask, Accounting: result.Accounting}
				var reconciled workers.ExecuteResult
				reconciled, safeRedispatch, err = e.reconcileEffect(guarded, a, node)
				if err == nil && !safeRedispatch {
					// Lookup usage belongs to its own invocation, not the original operation.
					originalAccounting := result.Accounting
					result = reconciled
					result.Accounting = originalAccounting
				}
				if safeRedispatch {
					err = fmt.Errorf("previous operation confirmed not applied")
				}
			}
		}
		if err == nil && remotePending(result) {
			_ = logSink.Close()
			a := state.ExecutionAttempt{ID: req.AttemptID, RunID: runID, ActivationID: actID, RetryNumber: attemptBase + attempt, Executor: executor, StartedAt: started, Effect: req.Effect, IdempotencyKey: idempotencyKey, OperationRef: result.RemoteTask, Accounting: result.Accounting, ExecutionDurationMS: result.ExecutionDurationMS}
			result, err = e.pollRemote(guarded, a, node)
			return result.Outputs, err
		}

		if err != nil && !admissionExpired && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			_ = e.store.AppendEvent(runID, "execution.cancellation_requested", req.AttemptID, map[string]any{"reason": err.Error(), "termination": "unconfirmed", "externalEffects": "completion unknown"})
		}
		_ = logSink.Close()
		// Hosting coordinator shutdown suspends the durable dispatch. Its result
		// may already be checkpointed, so let the queued executor recover it
		// before deciding whether the external operation needs reconciliation.
		if _, queued := e.executor.(workers.QueuedExecutor); queued && e.Context != nil && e.Context.Err() != nil {
			return nil, e.Context.Err()
		}
		// Check engine-level cancellation first: run cancel or run deadline.
		// These must terminate the retry loop immediately.
		if ctxErr := e.context().Err(); ctxErr != nil {
			failureMsg := ctxErr.Error()
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				failureMsg = fmt.Sprintf("run deadline exceeded (node %q, attempt %d)", node.ID, attemptBase+attempt)
			}
			_ = e.finalizeManagedSessionAttempt(managedSession, runID, actID, req.AttemptID, executor, result, ctxErr, admissionExpired, false, failureMsg)
			held := awaitReconciliationReason(req.Effect, node.ID, req.AttemptID)
			if held != "" && !admissionExpired {
				e.finalizeProtectedInvocation(protectedInv, runID, req.AttemptID, "awaiting_reconciliation", result, false, failureMsg)
			} else {
				e.finalizeProtectedInvocation(protectedInv, runID, req.AttemptID, "resolved", result, true, failureMsg)
			}
			if recordErr := e.store.RecordExecutionAttempt(state.ExecutionAttempt{ID: req.AttemptID, RunID: runID, ActivationID: actID, RetryNumber: attemptBase + attempt, Executor: executor, State: "cancelled", StartedAt: started, FinishedAt: time.Now(), Failure: failureMsg, Accounting: result.Accounting, ExecutionDurationMS: result.ExecutionDurationMS, WorkerStartedAt: result.WorkerStartedAt, Effect: req.Effect, IdempotencyKey: idempotencyKey, OperationRef: result.RemoteTask, AwaitReconciliationReason: held}); recordErr != nil {
				return nil, recordErr
			}
			return nil, ctxErr
		}
		// A replayable effect can retry a managed turn in a fresh conversation.
		// Other exclusive resources may remain in use by the timed-out executor.
		if errors.Is(err, context.DeadlineExceeded) && !admissionExpired {
			failureMsg := fmt.Sprintf("execution interrupted (node %q, attempt %d): %v; external effect completion unknown", node.ID, attemptBase+attempt, err)
			if sessionErr := e.finalizeManagedSessionAttempt(managedSession, runID, actID, req.AttemptID, executor, result, err, false, false, failureMsg); sessionErr != nil {
				return nil, sessionErr
			}
			held := awaitReconciliationReason(req.Effect, node.ID, req.AttemptID)
			if held != "" {
				e.finalizeProtectedInvocation(protectedInv, runID, req.AttemptID, "awaiting_reconciliation", result, false, failureMsg)
			}
			attemptState := "cancelled"
			if retryInterruptedSession {
				attemptState = "failed"
			}
			finished := e.clock()
			var interruptNotBefore time.Time
			if retryInterruptedSession && attempt < maxAttempts {
				sameNext := reusesRetryExecutor(node, req, executor, attempt+1, placementWait, retryManagedSession, keyedExecutor != "" || (protectedInv != nil && protectedInv.enabled))
				interruptNotBefore = nextRetryNotBefore(node.Retry, finished, attempt, errors.New(failureMsg), result.Availability, sameNext)
			}
			if recordErr := e.store.RecordExecutionAttempt(state.ExecutionAttempt{ID: req.AttemptID, RunID: runID, ActivationID: actID, RetryNumber: attemptBase + attempt, Executor: executor, State: attemptState, StartedAt: started, FinishedAt: finished, Failure: failureMsg, Accounting: result.Accounting, ExecutionDurationMS: result.ExecutionDurationMS, WorkerStartedAt: result.WorkerStartedAt, Effect: req.Effect, IdempotencyKey: idempotencyKey, OperationRef: result.RemoteTask, AwaitReconciliationReason: held, RetryNotBefore: retryNotBeforePtr(interruptNotBefore)}); recordErr != nil {
				return nil, recordErr
			}
			lastErr = fmt.Errorf("muxlio: %s", failureMsg)
			retryNotBefore = interruptNotBefore
			if retryInterruptedSession && attempt < maxAttempts {
				continue
			}
			return nil, lastErr
		}
		if errors.Is(err, context.Canceled) {
			_ = e.finalizeManagedSessionAttempt(managedSession, runID, actID, req.AttemptID, executor, result, err, admissionExpired, false, err.Error())
			held := awaitReconciliationReason(req.Effect, node.ID, req.AttemptID)
			if held != "" && !admissionExpired {
				e.finalizeProtectedInvocation(protectedInv, runID, req.AttemptID, "awaiting_reconciliation", result, false, err.Error())
			}
			if recordErr := e.store.RecordExecutionAttempt(state.ExecutionAttempt{ID: req.AttemptID, RunID: runID, ActivationID: actID, RetryNumber: attemptBase + attempt, Executor: executor, State: "cancelled", StartedAt: started, FinishedAt: time.Now(), Failure: err.Error(), Accounting: result.Accounting, ExecutionDurationMS: result.ExecutionDurationMS, WorkerStartedAt: result.WorkerStartedAt, Effect: req.Effect, IdempotencyKey: idempotencyKey, OperationRef: result.RemoteTask, AwaitReconciliationReason: held}); recordErr != nil {
				return nil, recordErr
			}
			return nil, err
		}
		if result.Logs != "" {
			if logErr := workers.AppendBoundedExecutorLog(e.store, runID, actID, attempt, result.Logs, guarded.Secrets, req.AttemptID); logErr != nil {
				return nil, logErr
			}
		}
		failure := ""
		if err != nil {
			failure = diagnostic.Redact(workers.RedactSecrets(err.Error(), guarded.Secrets))
		} else if result.Error != "" {
			failure = diagnostic.Redact(workers.RedactSecrets(result.Error, guarded.Secrets))
		}
		attemptResult := &state.AttemptResult{Session: result.Session, Availability: result.Availability, ExecutionSucceeded: failure == "", Outputs: result.Outputs}
		if _, queued := e.executor.(workers.QueuedExecutor); !queued && result.Availability != nil {
			if store, ok := e.store.(workers.AvailabilityStore); ok {
				_ = workers.RecordAvailability(store, e.availabilityWorkerID(), executor, result.Availability, e.clock())
			}
		}
		var validationErr error
		if failure == "" {
			validationErr = ValidateExecuteResult(node.Outputs, result)
			if validationErr != nil {
				failure = diagnostic.Redact(workers.RedactSecrets(validationErr.Error(), guarded.Secrets))
				var diagnostic *ValueValidationFailure
				if errors.As(validationErr, &diagnostic) {
					attemptResult.ValidationFailure = diagnostic
				}
			}
		}
		if sessionFinErr := e.finalizeManagedSessionAttempt(managedSession, runID, actID, req.AttemptID, executor, result, err, admissionExpired, failure == "" && validationErr == nil, failure); sessionFinErr != nil {
			return nil, sessionFinErr
		}
		finished := e.clock()
		attemptState := "succeeded"
		if safeRedispatch && !sessionNotStarted && (req.Effect == "reconcile" || req.Effect == "reconcilable") {
			// Keep the durable not-applied checkpoint if shutdown interrupts the
			// gap before the next dispatch. Recovery must advance the attempt ID.
			attemptState = "resolved"
		}
		if failure != "" {
			if attemptState != "resolved" {
				attemptState = "failed"
			}
			d := diagnostic.New("MUXLIO_EXECUTION_FAILED", "runtime", failure, "Repair the executor failure and retry the run.")
			var typed *diagnostic.Diagnostic
			if errors.As(err, &typed) {
				d = *typed
			}
			d.RunID = runID
			d.ScopeID = actID
			d.AttemptID = req.AttemptID
			d.NodeID = node.ID
			d.Subgraph = ctx.subgraph
			if d.Requirements == nil {
				d.Requirements = node.RequiredCapabilities
			}
			if v := attemptResult.ValidationFailure; v != nil {
				d.Code = v.Code
				d.Expected = v.Expected
				d.Actual = v.Actual
				d.ValuePath = v.Path
				if v.Missing {
					d.Actual = "<missing>"
				}
				d.Fix = "Return the declared output ports with values matching their JSON Schemas."
			}
			cause := err
			for depth := 0; cause != nil && depth < 8; depth++ {
				d.Causes = append(d.Causes, diagnostic.New("MUXLIO_CAUSE", "runtime", cause.Error(), ""))
				cause = errors.Unwrap(cause)
			}
			if sg, ok := e.plan.Subgraphs[ctx.subgraph]; ok {
				for i, sourceNode := range sg.Nodes {
					if sourceNode.ID == node.ID {
						pointer := fmt.Sprintf("/subgraphs/%s/nodes/%d", pointerPart(ctx.subgraph), i)
						d.Source = sourcePosition(e.plan.sourceJSON, pointer, sourceOffsets(e.plan.sourceJSON))
						break
					}
				}
			}
			d.Identify()
			var safeDiagnostic diagnostic.Diagnostic
			if decodeErr := contract.DecodeJSON(diagnostic.WithSecrets(&d, guarded.Secrets), &safeDiagnostic); decodeErr != nil {
				return nil, fmt.Errorf("decode sanitized diagnostic: %w", decodeErr)
			}
			attemptResult.Diagnostic = &safeDiagnostic
			sanitized := diagnostic.WithSecrets(attemptResult, guarded.Secrets)
			var safeResult state.AttemptResult
			if decodeErr := contract.DecodeJSON(sanitized, &safeResult); decodeErr != nil {
				return nil, fmt.Errorf("decode sanitized attempt diagnostic: %w", decodeErr)
			}
			// Keep the returned typed validation error safe even if the combined
			// payload budget omitted validationFailure after the diagnostic.
			if attemptResult.ValidationFailure != nil {
				var safeValidation ValueValidationFailure
				if decodeErr := json.Unmarshal(diagnostic.WithSecrets(attemptResult.ValidationFailure, guarded.Secrets), &safeValidation); decodeErr != nil {
					return nil, fmt.Errorf("decode sanitized validation failure: %w", decodeErr)
				}
				validationErr = &safeValidation
			}
			attemptResult = &safeResult

		}
		var unresolved workers.UncertainExecutionError
		if errors.As(err, &unresolved) && !safeRedispatch {
			e.finalizeProtectedInvocation(protectedInv, runID, req.AttemptID, "uncertain", result, false, err.Error())
			return nil, err
		}
		heldReason := ""
		if failure != "" && !safeRedispatch && !remoteTerminalFailure(result) && (req.Effect == "manual" || req.Effect == "nonretryable" || req.Effect == "reconcile" || req.Effect == "reconcilable") {
			heldReason = awaitReconciliationReason(req.Effect, node.ID, req.AttemptID)
			attemptState = "awaiting_reconciliation"
		}
		e.finalizeProtectedInvocation(protectedInv, runID, logicalAttemptID(actID, attemptBase+attempt), attemptState, result, admissionExpired || sessionNotStarted, failure)
		// A retry follows when neither the session policy, the attempt budget
		// nor a reconciliation hold terminates the loop. Persist the absolute
		// eligibility deadline now: a crash during the backoff window must
		// resume from this instant, not restart the window.
		classifiable := err
		if classifiable == nil && result.Error != "" {
			classifiable = errors.New(result.Error)
		}
		if classifiable == nil && validationErr != nil {
			classifiable = validationErr
		}
		retryFollows := failure != "" && attempt < maxAttempts && attemptState != "awaiting_reconciliation" &&
			(req.Session == nil || retryManagedSession || admissionExpired) &&
			(safeRedispatch || (req.Effect != "reconcile" && req.Effect != "reconcilable"))
		attemptResult.AutomaticRetryStopped = attemptState == "failed" && !retryFollows
		var failedNotBefore time.Time
		if retryFollows {
			sameNext := reusesRetryExecutor(node, req, executor, attempt+1, placementWait, retryManagedSession, keyedExecutor != "" || (pinnedSessionExecutor != "" && !retryManagedSession) || (protectedInv != nil && protectedInv.enabled))
			failedNotBefore = nextRetryNotBefore(node.Retry, finished, attempt, classifiable, result.Availability, sameNext)
		}
		if recordErr := e.store.RecordExecutionAttempt(state.ExecutionAttempt{ID: logicalAttemptID(actID, attemptBase+attempt), RunID: runID, ActivationID: actID, RetryNumber: attemptBase + attempt, Executor: executor, State: attemptState, StartedAt: started, FinishedAt: finished, Failure: failure, Result: attemptResult, Accounting: result.Accounting, ExecutionDurationMS: result.ExecutionDurationMS, WorkerStartedAt: result.WorkerStartedAt, Effect: req.Effect, IdempotencyKey: idempotencyKey, OperationRef: result.RemoteTask, AwaitReconciliationReason: heldReason, RetryNotBefore: retryNotBeforePtr(failedNotBefore)}); recordErr != nil {
			return nil, recordErr
		}
		retryNotBefore = failedNotBefore
		if e.plan.Limits != nil {
			attempts, err := e.store.ListExecutionAttempts(runID, "")
			if err != nil {
				return nil, err
			}
			if err := e.checkAccounting(attempts, false); err != nil {
				return nil, err
			}
		}

		if err != nil {
			lastErr = fmt.Errorf("muxlio: executor %q attempt %d failed: %s", executor, attempt, diagnostic.Redact(workers.RedactSecrets(err.Error(), guarded.Secrets)))
			if !retryFollows {
				return nil, lastErr
			}
			continue
		}
		if result.Error != "" {
			lastErr = fmt.Errorf("muxlio: executor %q attempt %d returned error: %s", executor, attempt, diagnostic.Redact(workers.RedactSecrets(result.Error, guarded.Secrets)))
			if !retryFollows {
				return nil, lastErr
			}
			continue
		}
		if validationErr != nil {
			lastErr = fmt.Errorf("muxlio: executor %q output validation: %w", executor, validationErr)
			if !retryFollows {
				return nil, lastErr
			}
			continue
		}
		return result.Outputs, nil
	}
	return nil, lastErr
}

// retryExecutor selects the configured fallback from the retry ordinal.
func retryExecutor(node *Node, req workers.ExecuteRequest, retryManagedSession bool, attempt int) string {
	if attempt > 1 && len(node.FallbackExecutors) > 0 && (req.Session == nil || retryManagedSession) {
		switch req.Effect {
		case "", "retryable", "pure", "none":
			return node.FallbackExecutors[min(attempt-2, len(node.FallbackExecutors)-1)]
		}
	}
	return node.Executor
}

func reusesRetryExecutor(node *Node, req workers.ExecuteRequest, executor string, nextAttempt int, placementWait, retryManagedSession, pinned bool) bool {
	if pinned {
		return true
	}
	if placementWait {
		// Placement applies availability when choosing among the candidates.
		return len(node.FallbackExecutors) == 0 || (req.Session != nil && !retryManagedSession)
	}
	return retryExecutor(node, req, retryManagedSession, nextAttempt) == executor
}

func nextRetryNotBefore(policy *RetryPolicy, finished time.Time, failedAttempts int, failure error, availability *contract.Availability, sameExecutorNext bool) time.Time {
	notBefore := finished.Add(retryDelay(policy, failedAttempts, failure, availability))
	if sameExecutorNext && availability != nil && availability.RetryAt != nil && availability.RetryAt.After(notBefore) {
		notBefore = *availability.RetryAt
	}
	return notBefore
}

func retryNotBeforePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// Explicit retry policy supplies bounded exponential pacing. Throttled
// providers also receive a short default delay before a configured fallback.
func retryDelay(policy *RetryPolicy, failedAttempts int, failure error, availability *contract.Availability) time.Duration {
	if policy == nil || failedAttempts < 1 {
		return 0
	}
	base := policy.BackoffSeconds
	if base <= 0 && availability != nil {
		if availability.Reason == contract.AvailabilityQuotaExhausted {
			base = 1
		}
	} else if base <= 0 && failure != nil {
		message := strings.ToLower(failure.Error())
		if strings.Contains(message, "429") || strings.Contains(message, "rate limit") || strings.Contains(message, "throttl") || strings.Contains(message, "overloaded") {
			base = 1
		}
	}
	if base <= 0 {
		return 0
	}
	limit := policy.MaxBackoffSeconds
	if limit <= 0 || limit > 60 {
		limit = 60
	}
	for i := 1; i < failedAttempts && base < limit; i++ {
		base *= 2
	}
	if base > limit {
		base = limit
	}
	return time.Duration(base * float64(time.Second))
}

// awaitReconciliationReason returns a non-empty human-readable explanation
// when the given effect policy requires explicit operator resolution after an
// uncertain execution outcome. An empty return means no hold is needed (the
// coordinator will retry or surface the failure directly).
//
// The reason is stored on the ExecutionAttempt record so operators querying
// ListExecutionAttempts can understand why the attempt is pending without
// inspecting coordinator internals.
func awaitReconciliationReason(effect, nodeID, attemptID string) string {
	switch effect {
	case "pure", "none", "idempotency-key", "idempotent-with-key":
		return ""
	default:
		return fmt.Sprintf("node %q attempt %q (effect %q): external completion is unknown; adapter reconciliation or explicit operator resolution is required before retry", nodeID, attemptID, effect)
	}
}

func inheritOutputs(parent *EvalContext) map[string]map[string]any {
	if parent == nil || len(parent.Outputs) == 0 {
		return make(map[string]map[string]any)
	}
	out := make(map[string]map[string]any, len(parent.Outputs))
	for k, v := range parent.Outputs {
		cp := make(map[string]any, len(v))
		for pk, pv := range v {
			cp[pk] = pv
		}
		out[k] = cp
	}
	return out
}

// executeMap evaluates the collection, fans out the body subgraph per item,
// and collects results into an array.
func (e *Engine) executeMap(runID string, node *Node, scope []string, ctx *EvalContext) (map[string]any, error) {
	if node.Appendable != nil {
		return e.executeAppendableMap(runID, node, scope, ctx)
	}
	itemsVal, err := node.Items.Eval(ctx)
	if err != nil {
		return nil, fmt.Errorf("muxlio: evaluating map items: %w", err)
	}
	items, ok := itemsVal.([]any)
	if !ok {
		return nil, fmt.Errorf("muxlio: map items must be an array, got %T", itemsVal)
	}

	if node.MaxItems != nil && len(items) > *node.MaxItems {
		return nil, fmt.Errorf("muxlio: map collection has %d items, exceeds maxItems %d", len(items), *node.MaxItems)
	}

	_, ok = e.plan.Subgraphs[node.BodyRef]
	if !ok {
		return nil, fmt.Errorf("muxlio: map body subgraph %q not found", node.BodyRef)
	}

	seenKeys := make(map[string]bool)
	keys := make([]string, len(items))
	for i, item := range items {
		// Compute key.
		var keyStr string
		if node.Key != nil {
			keyVal, err := node.Key.Eval(&EvalContext{
				traceContext: ctx.traceContext,
				Input:        ctx.Input,
				Item:         item,
				Outputs:      ctx.Outputs,
			})
			if err != nil {
				return nil, fmt.Errorf("muxlio: evaluating map key: %w", err)
			}
			keyStr = fmt.Sprintf("%v", keyVal)
		} else {
			keyStr = fmt.Sprintf("%d", i)
		}

		if seenKeys[keyStr] {
			return nil, fmt.Errorf("muxlio: map collection produced duplicate key %q", keyStr)
		}
		seenKeys[keyStr] = true
		keys[i] = keyStr
	}

	concurrency := 1
	if node.Concurrency != nil {
		concurrency = *node.Concurrency
	}
	results := make([]any, len(items))
	if concurrency <= 1 {
		for i, item := range items {
			result, err := e.executeMapItem(runID, node, scope, ctx, keys[i], item)
			if err != nil {
				return nil, err
			}
			results[i] = result
		}
	} else {
		type mapResult struct {
			index  int
			output any
			err    error
		}
		resultCh := make(chan mapResult, len(items))
		sem := make(chan struct{}, concurrency)
		var wg sync.WaitGroup

		for i, item := range items {
			sem <- struct{}{}
			wg.Add(1)
			go func(index int, item any) {
				defer wg.Done()
				defer func() { <-sem }()
				result, err := e.executeMapItem(runID, node, scope, ctx, keys[index], item)
				resultCh <- mapResult{index: index, output: result, err: err}
			}(i, item)
		}
		wg.Wait()
		close(resultCh)
		var firstErr error
		for result := range resultCh {
			if result.err != nil && firstErr == nil {
				firstErr = result.err
			}
			results[result.index] = result.output
		}
		if firstErr != nil {
			return nil, firstErr
		}
	}

	return e.finishMap(runID, node, scope, results, concurrency)
}

func (e *Engine) executeMapItem(runID string, node *Node, scope []string, ctx *EvalContext, key string, item any) (any, error) {
	body, ok := e.plan.Subgraphs[node.BodyRef]
	if !ok {
		return nil, fmt.Errorf("muxlio: map body subgraph %q not found", node.BodyRef)
	}
	itemScope := append(append([]string{}, scope...), fmt.Sprintf("map:%s:%s", identityComponent(node.ID), identityComponent(key)))
	itemCtx := &EvalContext{
		traceContext: ctx.traceContext,
		Input:        ctx.Input,
		Item:         item,
		Outputs:      inheritOutputs(ctx),
	}
	output, err := e.executeSubgraph(runID, node.BodyRef, body, itemScope, itemCtx)
	if err != nil {
		return nil, err
	}
	return unwrapSubgraphOutput(output), nil
}

func (e *Engine) finishMap(runID string, node *Node, scope []string, results []any, concurrency int) (map[string]any, error) {
	if err := e.store.AppendEvent(runID, state.EventMapExpanded, activationID(runID, scope, node.ID), map[string]any{
		"nodeId":      node.ID,
		"count":       len(results),
		"concurrency": concurrency,
	}); err != nil {
		return nil, err
	}

	return map[string]any{"items": results}, nil
}

// executeBranch evaluates the condition and runs the selected subgraph.
func (e *Engine) executeBranch(runID string, node *Node, scope []string, ctx *EvalContext) (map[string]any, error) {
	condVal, err := node.Condition.Eval(ctx)
	if err != nil {
		return nil, fmt.Errorf("muxlio: evaluating branch condition: %w", err)
	}
	cond, ok := condVal.(bool)
	if !ok {
		return nil, fmt.Errorf("muxlio: branch condition must be boolean, got %T", condVal)
	}

	var sgName string
	if cond {
		sgName = node.ThenRef
	} else {
		sgName = node.ElseRef
	}

	if sgName == "" {
		// A missing else behaves like an empty subgraph.
		return map[string]any{"result": unwrapSubgraphOutput(map[string]any{})}, nil
	}

	sg, ok := e.plan.Subgraphs[sgName]
	if !ok {
		return nil, fmt.Errorf("muxlio: branch subgraph %q not found", sgName)
	}

	branchScope := append(append([]string{}, scope...), fmt.Sprintf("branch:%s:%t", node.ID, cond))

	output, err := e.executeSubgraph(runID, sgName, sg, branchScope, &EvalContext{
		traceContext: ctx.traceContext,
		Input:        ctx.Input,
		Item:         ctx.Item,
		State:        ctx.State,
		Outputs:      inheritOutputs(ctx),
	})
	if err != nil {
		return nil, err
	}

	if err := e.store.AppendEvent(runID, state.EventBranchSelected, activationID(runID, scope, node.ID), map[string]any{
		"nodeId": node.ID,
		"branch": cond,
	}); err != nil {
		return nil, err
	}

	// Unwrap single-port output for convenience.
	var result any
	if len(output) == 1 {
		for _, v := range output {
			result = v
		}
	} else {
		result = output
	}
	return map[string]any{"result": result}, nil
}

// loopProgressKey is the durable loop checkpoint entry. Prefer the shared
// state constant so views and the interpreter stay aligned.
const loopProgressKey = state.LoopProgressOutputKey

// ErrLoopExhaustedUnchanged is returned when retry/resume cannot advance an
// exhausted loop under unchanged bounds and state.
var ErrLoopExhaustedUnchanged = errors.New("muxlio: loop is exhausted under unchanged bounds; fork with new bounds or a new plan to continue")

// loopCheckpointIteration checks durable counters before converting to the
// platform's int. A malformed checkpoint must never restart the loop at zero.
func loopCheckpointIteration(value any) (int, error) {
	var n int64
	switch v := value.(type) {
	case json.Number:
		var err error
		n, err = v.Int64()
		if err != nil {
			return 0, fmt.Errorf("muxlio: invalid loop checkpoint iteration: %w", err)
		}
	case int:
		n = int64(v)
	case int64:
		n = v
	case float64:
		if math.IsNaN(v) || v < 0 || v >= math.Ldexp(1, strconv.IntSize-1) || math.Trunc(v) != v {
			return 0, fmt.Errorf("muxlio: invalid loop checkpoint iteration %v", v)
		}
		n = int64(v)
	default:
		return 0, fmt.Errorf("muxlio: invalid loop checkpoint iteration %v", value)
	}
	if n < 0 || int64(int(n)) != n {
		return 0, fmt.Errorf("muxlio: loop checkpoint iteration out of range: %v", value)
	}
	return int(n), nil
}

// executeLoop runs the body subgraph repeatedly with loop-carried state.
func (e *Engine) executeLoop(runID string, node *Node, scope []string, ctx *EvalContext) (map[string]any, error) {
	maxIter := 0
	if node.MaxIterations != nil {
		maxIter = *node.MaxIterations
	}

	actID := activationID(runID, scope, node.ID)

	iteration := 0
	var currentState any
	restoredCheckpoint := false
	var restoredProgress map[string]any
	if existing, err := e.store.GetActivation(actID); err == nil && existing.Outputs != nil {
		if prog, saved, ok := loopProgressFromOutputs(existing.Outputs); ok {
			restoredCheckpoint = true
			restoredProgress = prog
			var err error
			iteration, err = loopCheckpointIteration(prog["iteration"])
			if err != nil {
				return nil, err
			}
			currentState = saved
		}
	}
	// A restored JSON null is durable state, not a missing checkpoint.
	if !restoredCheckpoint && node.InitState != nil {
		val, err := node.InitState.Eval(ctx)
		if err != nil {
			return nil, fmt.Errorf("muxlio: evaluating loop initState: %w", err)
		}
		currentState = val
	}

	bodySG, ok := e.plan.Subgraphs[node.BodyRef]
	if !ok {
		return nil, fmt.Errorf("muxlio: loop body subgraph %q not found", node.BodyRef)
	}

	if restoredCheckpoint {
		if exhaustedFlag, _ := restoredProgress["exhausted"].(bool); exhaustedFlag {
			still, err := e.loopWhileTrue(node, ctx, currentState)
			if err != nil {
				return nil, err
			}
			if still && (maxIter == 0 || iteration >= maxIter) {
				return nil, fmt.Errorf("%w: loop %q at iteration %d", ErrLoopExhaustedUnchanged, node.ID, iteration)
			}
		}
	}

	exhausted := false
	for {
		if iteration >= maxIter {
			if maxIter > 0 {
				cond, err := e.loopWhileTrue(node, ctx, currentState)
				if err != nil {
					return nil, err
				}
				if cond {
					exhausted = true
				}
			}
			break
		}

		cond, err := e.loopWhileTrue(node, ctx, currentState)
		if err != nil {
			return nil, err
		}
		if !cond {
			break
		}

		// Execute body subgraph.
		iterScope := append(append([]string{}, scope...), fmt.Sprintf("loop:%s:%d", node.ID, iteration))
		iterCtx := &EvalContext{
			traceContext: ctx.traceContext,
			Input:        ctx.Input,
			Item:         ctx.Item,
			State:        currentState,
			Outputs:      inheritOutputs(ctx),
		}

		bodyOutput, err := e.executeSubgraph(runID, node.BodyRef, bodySG, iterScope, iterCtx)
		if err != nil {
			return nil, err
		}

		// Extract next state.
		if node.StateRef != "" {
			next, ok := bodyOutput[node.StateRef]
			if !ok {
				return nil, fmt.Errorf("muxlio: loop body missing state port %q", node.StateRef)
			}
			currentState = next
		} else if len(bodyOutput) == 1 {
			for _, v := range bodyOutput {
				currentState = v
			}
		} else {
			currentState = bodyOutput
		}

		iteration++
		// Persist progress after every completed body iteration before another
		// iteration may begin. JSON null state is preserved.
		progress := map[string]any{
			"result": currentState,
			loopProgressKey: map[string]any{
				"iteration": iteration,
				"exhausted": false,
			},
		}
		if err := e.store.PersistActivationOutputs(actID, progress); err != nil {
			return nil, err
		}
	}

	if err := e.store.AppendEvent(runID, state.EventLoopIterated, activationID(runID, scope, node.ID), map[string]any{
		"nodeId":    node.ID,
		"iteration": iteration,
		"exhausted": exhausted,
	}); err != nil {
		return nil, err
	}

	if exhausted {
		checkpoint := map[string]any{
			"result": currentState,
			loopProgressKey: map[string]any{
				"iteration": iteration,
				"exhausted": true,
			},
		}
		switch node.OnExhausted {
		case "fail":
			if err := e.store.CheckpointActivation(actID, checkpoint); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("muxlio: loop %q exhausted after %d iterations", node.ID, iteration)
		case "pause", "":
			if err := e.store.CheckpointActivation(actID, checkpoint); err != nil {
				return nil, err
			}
			if _, err := e.store.TransitionRunState(runID, []string{RunRunning, RunWaiting}, RunPaused); err != nil {
				return nil, err
			}
			return nil, errRunPaused
		default:
			return nil, fmt.Errorf("muxlio: loop %q has invalid onExhausted %q", node.ID, node.OnExhausted)
		}
	}

	return map[string]any{"result": currentState}, nil
}

func (e *Engine) loopWhileTrue(node *Node, ctx *EvalContext, currentState any) (bool, error) {
	whileCtx := &EvalContext{
		traceContext: ctx.traceContext,
		Input:        ctx.Input,
		Item:         ctx.Item,
		State:        currentState,
		Outputs:      ctx.Outputs,
	}
	condVal, err := node.While.Eval(whileCtx)
	if err != nil {
		return false, fmt.Errorf("muxlio: evaluating loop while: %w", err)
	}
	cond, ok := condVal.(bool)
	if !ok {
		return false, fmt.Errorf("muxlio: loop while must be boolean, got %T", condVal)
	}
	return cond, nil
}

func loopProgressFromOutputs(outputs map[string]any) (progress map[string]any, state any, ok bool) {
	if outputs == nil {
		return nil, nil, false
	}
	prog, _ := outputs[loopProgressKey].(map[string]any)
	if prog == nil {
		return nil, nil, false
	}
	exhausted, _ := prog["exhausted"].(bool)
	if !exhausted {
		return nil, nil, false
	}
	state = outputs["result"]
	return prog, state, true
}

func workspaceFromInputs(inputs map[string]any) string {
	v, ok := inputs["workspace"]
	if !ok {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	case map[string]any:
		if d, ok := val["data"].(string); ok {
			return d
		}
	}
	return ""
}

// executeProject resolves input bindings and passes them through as outputs.
func (e *Engine) executeProject(runID string, node *Node, scope []string, ctx *EvalContext) (map[string]any, error) {
	return EvalBindings(node.Inputs, ctx)
}

// executeJoin collects resolved inputs from all dependencies.
func (e *Engine) executeJoin(runID string, node *Node, scope []string, ctx *EvalContext) (map[string]any, error) {
	return EvalBindings(node.Inputs, ctx)
}

// executeWait handles timer and signal wait nodes. For a timer it schedules
// a durable deadline then blocks until it fires. For a signal it blocks until
// a signal with the matching name is delivered to the run.
//
// In the synchronous interpreter, "blocking" means polling the store
// directly (timers: sleep until due; signals: check store after delivery).
// An asynchronous scheduler could replace this with an event-driven loop.
func (e *Engine) executeWait(runID string, node *Node, scope []string, ctx *EvalContext) (map[string]any, error) {
	actID := activationID(runID, scope, node.ID)

	switch node.WaitFor {
	case "timer":
		if node.TimerSeconds == nil {
			return nil, fmt.Errorf("muxlio: wait node %q: timerSeconds required for timer wait", node.ID)
		}
		dur := time.Duration(*node.TimerSeconds * float64(time.Second))
		due := time.Now().Add(dur)
		timerID := actID + ":timer"
		if err := e.store.ScheduleTimer(timerID, runID, actID, due, nil); err != nil {
			return nil, fmt.Errorf("muxlio: scheduling timer: %w", err)
		}
		// A process may stop here: recovery uses the original durable deadline.
		timer, err := e.store.GetTimer(timerID)
		if err != nil {
			return nil, err
		}
		if timer.State == "cancelled" {
			return nil, fmt.Errorf("muxlio: timer %q cancelled", timerID)
		}
		if err := e.store.SetActivationState(actID, ActWaiting); err != nil {
			return nil, err
		}
		if _, err := e.store.TransitionRunState(runID, []string{RunRunning}, RunWaiting); err != nil {
			return nil, err
		}
		if remaining := time.Until(timer.DueAt); remaining > 0 && timer.State != "fired" {
			if err := e.wait(remaining); err != nil {
				return nil, err
			}
		}
		if _, err := e.store.TransitionRunState(runID, []string{RunWaiting}, RunRunning); err != nil {
			return nil, err
		}
		// Drain the timer from the store.
		if _, err := e.store.DueTimers(time.Now()); err != nil {
			return nil, fmt.Errorf("muxlio: firing timer: %w", err)
		}
		return map[string]any{"fired": true}, nil

	case "signal":
		if node.SignalName == "" {
			return nil, fmt.Errorf("muxlio: wait node %q: signalName required for signal wait", node.ID)
		}
		// Check if the signal is already waiting — avoid unnecessary state
		// transitions for the common "pre-delivered" case used in tests.
		payload, ok, err := e.consumeSignal(runID, node.SignalName)
		if err != nil {
			return nil, err
		}
		if ok {
			return map[string]any{"payload": payload}, nil
		}
		// Signal not yet present: transition run and activation to waiting so
		// observers (UI, status API) can see that the run is blocked. Then poll
		// until the signal arrives or context is cancelled.
		if _, err := e.store.TransitionRunState(runID, []string{RunRunning, RunWaiting}, RunWaiting); err != nil {
			return nil, fmt.Errorf("muxlio: transitioning to waiting for signal %q: %w", node.SignalName, err)
		}
		if err := e.store.SetActivationState(actID, ActWaiting); err != nil {
			return nil, fmt.Errorf("muxlio: setting activation waiting for signal %q: %w", node.SignalName, err)
		}
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-e.context().Done():
				return nil, e.context().Err()
			case <-ticker.C:
				if err := e.checkpoint(); err != nil {
					return nil, err
				}
				payload, ok, err := e.consumeSignal(runID, node.SignalName)
				if err != nil {
					return nil, err
				}
				if ok {
					// Restore run to running so the rest of the subgraph continues.
					if _, err := e.store.TransitionRunState(runID, []string{RunWaiting}, RunRunning); err != nil {
						return nil, fmt.Errorf("muxlio: resuming from signal wait: %w", err)
					}
					return map[string]any{"payload": payload}, nil
				}
			}
		}

	case "input":
		if node.SignalName == "" {
			return nil, fmt.Errorf("muxlio: wait node %q: signalName required for input wait", node.ID)
		}
		reqID := inputRequestID(actID, node.SignalName)
		// Explicit retry creates a successor for a cancelled or expired wait.
		// Follow only persisted successors; ordinary recovery must not reopen
		// closed waits.
		requests, err := e.store.ListInputRequests(runID)
		if err != nil {
			return nil, fmt.Errorf("muxlio: loading input requests: %w", err)
		}
		byID := make(map[string]state.InputRequest, len(requests))
		for _, request := range requests {
			byID[request.RequestID] = request
		}
		for byID[reqID].State == state.InputRequestCancelled || byID[reqID].State == state.InputRequestExpired {
			nextID := state.RetriedInputRequestID(reqID)
			if _, exists := byID[nextID]; !exists {
				break
			}
			reqID = nextID
		}
		// Idempotent creation preserves any already-accepted response.
		req := &state.InputRequest{
			RunID:        runID,
			ActivationID: actID,
			RequestID:    reqID,
			Name:         node.SignalName,
			Schema:       node.RequestSchema,
			Permissions:  node.RequestPermissions,
		}
		if node.RequestExpiresSeconds != nil && *node.RequestExpiresSeconds > 0 {
			due := time.Now().Add(time.Duration(*node.RequestExpiresSeconds * float64(time.Second)))
			req.ExpiresAt = &due
		}
		if err := e.store.CreateInputRequest(req); err != nil {
			return nil, fmt.Errorf("muxlio: creating input request %q: %w", reqID, err)
		}
		// Re-read to pick up any pre-submitted response or prior acceptance.
		current, err := e.store.GetInputRequest(runID, reqID)
		if err != nil {
			return nil, fmt.Errorf("muxlio: loading input request %q: %w", reqID, err)
		}
		if current.State == state.InputRequestFulfilled {
			return map[string]any{"response": current.Response}, nil
		}
		if current.State == state.InputRequestExpired || current.State == state.InputRequestCancelled {
			return nil, fmt.Errorf("muxlio: input request %q is %s", reqID, current.State)
		}
		// Wait for a response without dispatching a worker: the run and
		// activation enter the waiting state so observers see a blocked run that
		// consumes no worker slot.
		if _, err := e.store.TransitionRunState(runID, []string{RunRunning, RunWaiting}, RunWaiting); err != nil {
			return nil, fmt.Errorf("muxlio: transitioning to waiting for input %q: %w", node.SignalName, err)
		}
		if err := e.store.SetActivationState(actID, ActWaiting); err != nil {
			return nil, fmt.Errorf("muxlio: setting activation waiting for input %q: %w", node.SignalName, err)
		}
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-e.context().Done():
				return nil, e.context().Err()
			case <-ticker.C:
				if err := e.checkpoint(); err != nil {
					return nil, err
				}
				// Expire pending requests whose deadline elapsed without a response.
				if _, err := e.store.ExpireInputRequests(time.Now()); err != nil {
					return nil, fmt.Errorf("muxlio: expiring input requests: %w", err)
				}
				current, err := e.store.GetInputRequest(runID, reqID)
				if err != nil {
					return nil, fmt.Errorf("muxlio: polling input request %q: %w", reqID, err)
				}
				if current.State == state.InputRequestFulfilled {
					if _, err := e.store.TransitionRunState(runID, []string{RunWaiting}, RunRunning); err != nil {
						return nil, fmt.Errorf("muxlio: resuming from input wait: %w", err)
					}
					return map[string]any{"response": current.Response}, nil
				}
				if current.State == state.InputRequestExpired || current.State == state.InputRequestCancelled {
					return nil, fmt.Errorf("muxlio: input request %q is %s", reqID, current.State)
				}
			}
		}

	default:
		// Passthrough: no wait condition configured; treat as a no-op projection.
		return EvalBindings(node.Inputs, ctx)
	}
}

// --- dependency resolution and topological sort ---

// nodeDeps returns the node IDs that a node references in its inputs,
// items, key, condition, while, and initState expressions.
func nodeDeps(node Node) []string {
	var deps []string
	add := func(ids ...string) {
		for _, id := range ids {
			if id != "" {
				deps = append(deps, id)
			}
		}
	}
	for _, b := range node.Inputs {
		if b.Ref != nil {
			add(b.Ref.Node)
		}
		if b.Expr != nil {
			add(exprDeps(b.Expr)...)
		}
	}
	if node.Items != nil {
		add(exprDeps(node.Items)...)
	}
	if node.Key != nil {
		add(exprDeps(node.Key)...)
	}
	if node.Condition != nil {
		add(exprDeps(node.Condition)...)
	}
	if node.While != nil {
		add(exprDeps(node.While)...)
	}
	if node.InitState != nil {
		add(exprDeps(node.InitState)...)
	}
	return deps
}

// exprDeps recursively collects node IDs referenced by "ref" ops.
func exprDeps(e *Expr) []string {
	if e == nil {
		return nil
	}
	var deps []string
	if e.Op == "ref" {
		deps = append(deps, e.Node)
	}
	deps = append(deps, exprDeps(e.Expr)...)
	deps = append(deps, exprDeps(e.Left)...)
	deps = append(deps, exprDeps(e.Right)...)
	for _, sub := range e.Fields {
		deps = append(deps, exprDeps(sub)...)
	}
	for _, sub := range e.Elements {
		deps = append(deps, exprDeps(sub)...)
	}
	return deps
}

// topoSort returns nodes in dependency order. Returns an error if there
// is a cycle.
func topoSort(nodes []Node) ([]Node, error) {
	byID := make(map[string]int, len(nodes))
	for i, n := range nodes {
		byID[n.ID] = i
	}

	// Build adjacency: dep -> dependents
	dependents := make(map[string][]string, len(nodes))
	inDegree := make(map[string]int, len(nodes))
	for _, n := range nodes {
		inDegree[n.ID] = 0
	}
	for _, n := range nodes {
		seen := make(map[string]bool)
		for _, dep := range nodeDeps(n) {
			if dep == n.ID {
				return nil, fmt.Errorf("muxlio: node %q depends on itself", n.ID)
			}
			if _, ok := byID[dep]; !ok {
				continue // external ref (e.g. parent scope); skip
			}
			if seen[dep] {
				continue
			}
			seen[dep] = true
			dependents[dep] = append(dependents[dep], n.ID)
			inDegree[n.ID]++
		}
	}

	// Kahn's algorithm.
	var queue []string
	for _, n := range nodes {
		if inDegree[n.ID] == 0 {
			queue = append(queue, n.ID)
		}
	}

	var order []Node
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		order = append(order, nodes[byID[id]])
		for _, dep := range dependents[id] {
			inDegree[dep]--
			if inDegree[dep] == 0 {
				queue = append(queue, dep)
			}
		}
	}

	if len(order) != len(nodes) {
		// Find cycle participants for error message.
		var cyclic []string
		for _, n := range nodes {
			if inDegree[n.ID] > 0 {
				cyclic = append(cyclic, n.ID)
			}
		}
		return nil, fmt.Errorf("muxlio: dependency cycle among nodes: %s", strings.Join(cyclic, ", "))
	}

	return order, nil
}
