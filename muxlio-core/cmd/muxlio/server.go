package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/coordinatorlog"
	"github.com/muxlio/muxlio-core/internal/diagnostic"
	"github.com/muxlio/muxlio-core/internal/environments"
	"github.com/muxlio/muxlio-core/internal/mcp"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/schedule"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/subscription"
	"github.com/muxlio/muxlio-core/internal/subsystemhealth"
	"github.com/muxlio/muxlio-core/internal/workers"
)

type serverRunner struct {
	store            *sqlite.Store
	exec             workers.Executor
	artifacts        artifacts.Driver
	authorityChecker func(callerID string, pinned *state.ExecutionAuthority) (*state.ExecutionAuthority, string, error)
	health           *subsystemhealth.Tracker
	runtimeConfig    *runtimeConfigInspector
	configPath       string
	// restartBaseline is the startup config clone the restart comparator
	// uses; live workspace add/remove rewrites the config file, so its
	// Workspaces map is re-synced after every successful change.
	restartBaseline *serviceConfig
	localWorkspaces *workers.SharedWorkspaceRegistry
	mu              sync.Mutex
	draining        bool
	engines         map[string]*plan.Engine
	workers         map[string]chan struct{}
	admissionCtx    context.Context
	ctx             context.Context
	wg              sync.WaitGroup
}

type drainingError struct{}

func (drainingError) Error() string { return "service is shutting down and not accepting new runs" }
func (drainingError) ProtocolError() (int, string, string) {
	return http.StatusServiceUnavailable, "MUXLIO_SERVICE_DRAINING", "service is shutting down and not accepting new runs"
}

func (r *serverRunner) startDrain() {
	r.mu.Lock()
	r.draining = true
	if r.health != nil {
		r.health.StartDrain()
	}
	r.mu.Unlock()
}

func (r *serverRunner) isDraining() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.draining
}

func liveAuthorityCheckerFromGrants(loadGrants func() ([]api.AccessGrant, error)) func(callerID string, pinned *state.ExecutionAuthority) (*state.ExecutionAuthority, string, error) {
	return func(callerID string, pinned *state.ExecutionAuthority) (*state.ExecutionAuthority, string, error) {
		if pinned == nil {
			return nil, "", nil
		}
		if pinned.GrantID == "" && (strings.HasPrefix(callerID, "trigger:") || strings.HasPrefix(callerID, "schedule:")) {
			return pinned, state.ComputeAuthRevision(callerID, false, pinned), nil
		}
		if loadGrants == nil {
			return pinned, state.ComputeAuthRevision(callerID, false, pinned), nil
		}
		grants, err := loadGrants()
		if err != nil {
			return nil, "", fmt.Errorf("%w: credential configuration unavailable: %v", state.ErrPrincipalRevoked, err)
		}
		if len(grants) == 0 && pinned.GrantID == "" && !strings.HasPrefix(callerID, "credential:") {
			return pinned, state.ComputeAuthRevision(callerID, false, pinned), nil
		}
		for _, g := range grants {
			credID := fmt.Sprintf("credential:%x", sha256.Sum256([]byte(strings.TrimSpace(g.Token))))
			matchesGrantID := pinned.GrantID != "" && g.GrantID == pinned.GrantID
			matchesToken := g.Token != "" && (credID == callerID || credID == pinned.GrantID)
			if !matchesGrantID && !matchesToken {
				continue
			}
			if g.Revoked {
				return nil, "", fmt.Errorf("%w: grant %q is revoked", state.ErrPrincipalRevoked, g.GrantID)
			}
			if g.ExpiresAt != "" {
				exp, pErr := time.Parse(time.RFC3339, g.ExpiresAt)
				if pErr != nil || !time.Now().Before(exp) {
					return nil, "", fmt.Errorf("%w: grant %q has expired", state.ErrPrincipalRevoked, g.GrantID)
				}
			}
			var liveAuth state.ExecutionAuthority
			if g.SubmissionAuthority != nil {
				liveAuth = g.SubmissionAuthority.Normalized()
			}
			liveAuth.GrantID = pinned.GrantID
			liveAuth.AllowedArtifactDigests = g.AuthorizedArtifactInputs()
			narrowed, err := pinned.Narrow(liveAuth)
			if err != nil {
				return nil, "", err
			}
			return &narrowed, state.ComputeAuthRevision(callerID, false, &narrowed), nil
		}
		if pinned.GrantID != "" || strings.HasPrefix(callerID, "credential:") {
			return nil, "", fmt.Errorf("%w: submitting grant is no longer active", state.ErrPrincipalRevoked)
		}
		return pinned, state.ComputeAuthRevision(callerID, false, pinned), nil
	}
}

func (r *serverRunner) Coordinator() *api.Coordinator {
	c, _ := r.exec.(*api.Coordinator)
	return c
}

func (r *serverRunner) LiveAutomationAuthority(principal string, pinned *state.ExecutionAuthority) (*state.ExecutionAuthority, error) {
	if r.authorityChecker == nil {
		return pinned, nil
	}
	live, _, err := r.authorityChecker(principal, pinned)
	return live, err
}

func (r *serverRunner) interruptEngine(runID string) {
	r.mu.Lock()
	engine := r.engines[runID]
	r.mu.Unlock()
	if engine != nil {
		engine.Cancel()
	}
}

func (r *serverRunner) attachEnginePolicies(engine *plan.Engine, metadata state.SubmissionMetadata) {
	engine.Context = r.ctx
	engine.SubmissionMetadata = metadata
	engine.AuthorityChecker = r.authorityChecker
	if c := r.Coordinator(); c != nil && len(c.ProtectedProfiles) > 0 {
		engine.ProtectedProfiles = c.ProtectedProfiles
	}
}

// PreflightRun validates against the coordinator used for actual submission.
func (r *serverRunner) PreflightRun(req api.PreflightRequest) api.PreflightResponse {
	if c, ok := r.exec.(*api.Coordinator); ok {
		return c.PreflightRun(req)
	}
	resp := api.PreflightRun(&req.Plan, req.Input, r.store)
	if req.WorkspaceID != "" || req.Plan.WorkspaceID != "" {
		resp.Feasible = false
		resp.WorkspaceError = "workspace validation requires a coordinator"
	}
	return resp
}

func (r *serverRunner) CreateRun(input json.RawMessage) (string, error) {
	return "", errors.New("a plan is required to create a run")
}

func (r *serverRunner) CreateWorkspacePlanRun(p *plan.Plan, input json.RawMessage, id string) (string, error) {
	if err := p.VerifyDigest(); err != nil {
		return "", err
	}
	copy := *p
	if copy.WorkspaceID != "" && copy.WorkspaceID != id {
		// Compare authorized identities, since either selector may be an alias.
		c, ok := r.exec.(*api.Coordinator)
		if !ok {
			return "", api.WorkspaceAuthorizationError{Message: "submission and plan workspace IDs disagree"}
		}
		if err := c.AuthorizePlanWorkspace(&copy, input); err != nil {
			return "", err
		}
		selected := copy
		selected.WorkspaceID = id
		if _, err := selected.ComputeDigest(); err != nil {
			return "", err
		}
		if err := c.AuthorizePlanWorkspace(&selected, input); err != nil {
			return "", err
		}
		if copy.WorkspaceID != selected.WorkspaceID {
			return "", api.WorkspaceAuthorizationError{Message: "submission and plan workspace IDs disagree"}
		}
	}
	copy.WorkspaceID = id
	if _, err := copy.ComputeDigest(); err != nil {
		return "", err
	}
	return r.CreatePlanRun(&copy, input)
}

func (r *serverRunner) CreatePlanRun(p *plan.Plan, input json.RawMessage) (string, error) {
	if r.isDraining() {
		return "", drainingError{}
	}
	if c, ok := r.exec.(*api.Coordinator); ok {
		if err := c.AuthorizePlanWorkspace(p, input); err != nil {
			return "", err
		}
	}
	engine := plan.NewEngineWithStore(p, r.exec, r.store)
	r.attachEnginePolicies(engine, state.SubmissionMetadata{})
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.admissionError(); err != nil {
		return "", err
	}
	runID, err := engine.CreateRun(input)
	if err != nil {
		return "", err
	}
	coordinatorlog.RunAccepted(runID, p.Name)
	r.engines[runID] = engine
	r.workers[runID] = make(chan struct{})
	r.wg.Add(1)
	return runID, nil
}

// CreateIdempotentRun implements api.idempotentRunner. It creates a run while
// atomically deduplicating concurrent or retried submissions with the same key.
func (r *serverRunner) CreateIdempotentRun(p *plan.Plan, input json.RawMessage, workspaceID, idempotencyKey string) (string, bool, error) {
	return r.createIdempotentRun(p, input, workspaceID, idempotencyKey, state.SubmissionMetadata{})
}

func (r *serverRunner) createIdempotentRun(p *plan.Plan, input json.RawMessage, workspaceID, idempotencyKey string, metadata state.SubmissionMetadata) (string, bool, error) {
	if r.isDraining() {
		return "", false, drainingError{}
	}
	// Normalize: apply workspace authorization and compute the plan digest the
	// same way CreateWorkspacePlanRun / CreatePlanRun would, so the binding is
	// consistent regardless of whether a workspaceID is provided.
	if err := p.VerifyDigest(); err != nil {
		return "", false, err
	}
	pcopy := *p
	if workspaceID != "" {
		if pcopy.WorkspaceID != "" && pcopy.WorkspaceID != workspaceID {
			c, ok := r.exec.(*api.Coordinator)
			if !ok {
				return "", false, api.WorkspaceAuthorizationError{Message: "submission and plan workspace IDs disagree"}
			}
			authFn := c.AuthorizePlanWorkspace
			if metadata.EnvironmentProfile != "" {
				authFn = c.AuthorizePlanWorkspaceForEnvironment
			}
			if err := authFn(&pcopy, input); err != nil {
				return "", false, err
			}
			selected := pcopy
			selected.WorkspaceID = workspaceID
			if _, err := selected.ComputeDigest(); err != nil {
				return "", false, err
			}
			if err := authFn(&selected, input); err != nil {
				return "", false, err
			}
			if pcopy.WorkspaceID != selected.WorkspaceID {
				return "", false, api.WorkspaceAuthorizationError{Message: "submission and plan workspace IDs disagree"}
			}
		}
		pcopy.WorkspaceID = workspaceID
	}
	// Recompute only after verifying the caller digest, then authorize every selector.
	if _, err := pcopy.ComputeDigest(); err != nil {
		return "", false, err
	}
	if c, ok := r.exec.(*api.Coordinator); ok {
		authFn := c.AuthorizePlanWorkspace
		if metadata.EnvironmentProfile != "" {
			authFn = c.AuthorizePlanWorkspaceForEnvironment
		}
		if err := authFn(&pcopy, input); err != nil {
			return "", false, err
		}
	}
	if _, err := pcopy.ComputeDigest(); err != nil {
		return "", false, err
	}
	// Bind the exact input bytes without converting JSON numbers through float64.
	rawInput := input
	if len(rawInput) == 0 {
		rawInput = json.RawMessage(`{}`)
	}
	h := sha256.Sum256(rawInput)
	inputDigest := hex.EncodeToString(h[:])

	// Delegate actual run creation to the Engine so plan validation, input
	// validation, and plan pinning happen exactly as in CreatePlanRun.
	engine := plan.NewEngineWithStore(&pcopy, r.exec, r.store)
	r.attachEnginePolicies(engine, metadata)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.admissionError(); err != nil {
		return "", false, err
	}
	runID, isDuplicate, err := engine.CreateRunIdempotent(rawInput, idempotencyKey, inputDigest)
	if err != nil {
		return "", false, err
	}
	if isDuplicate {
		// Existing run returned without creating or running a duplicate.
		return runID, true, nil
	}
	r.engines[runID] = engine
	r.workers[runID] = make(chan struct{})
	r.wg.Add(1)
	coordinatorlog.RunAccepted(runID, pcopy.Name)
	return runID, false, nil
}

// CreateRegisteredRun authorizes a separate workspace selector without rewriting
// the immutable definition. Execution and restart read the workspace from the run.
func (r *serverRunner) CreateRegisteredRun(raw []byte, input json.RawMessage, workspaceID, key string) (string, bool, error) {
	return r.createRegisteredRun(raw, input, workspaceID, key, state.SubmissionMetadata{})
}

func (r *serverRunner) createRegisteredRun(raw []byte, input json.RawMessage, workspaceID, key string, metadata state.SubmissionMetadata) (string, bool, error) {
	if r.isDraining() {
		return "", false, drainingError{}
	}
	var p plan.Plan
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", false, err
	}
	if err := p.VerifyDigest(); err != nil {
		return "", false, err
	}
	selected := p
	if workspaceID != "" {
		selected.WorkspaceID = workspaceID
		if _, err := selected.ComputeDigest(); err != nil {
			return "", false, err
		}
	}
	if c, ok := r.exec.(*api.Coordinator); ok {
		authFn := c.AuthorizePlanWorkspace
		if metadata.EnvironmentProfile != "" {
			authFn = c.AuthorizePlanWorkspaceForEnvironment
		}
		if err := authFn(&selected, input); err != nil {
			return "", false, err
		}
		if p.WorkspaceID != "" {
			original := p
			if err := authFn(&original, input); err != nil {
				return "", false, err
			}
			if original.WorkspaceID != selected.WorkspaceID {
				return "", false, api.WorkspaceAuthorizationError{Message: "submission and plan workspace IDs disagree"}
			}
		}
	} else if selected.WorkspaceID != "" {
		return "", false, api.WorkspaceAuthorizationError{Message: "workspace validation requires a coordinator"}
	}
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	h := sha256.Sum256(input)
	engine := plan.NewEngineWithStore(&p, r.exec, r.store)
	r.attachEnginePolicies(engine, metadata)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.admissionError(); err != nil {
		return "", false, err
	}
	id, duplicate, err := engine.CreateRegisteredRun(raw, input, selected.WorkspaceID, key, hex.EncodeToString(h[:]))
	if err != nil || duplicate {
		return id, duplicate, err
	}
	r.engines[id] = engine
	r.workers[id] = make(chan struct{})
	r.wg.Add(1)
	coordinatorlog.RunAccepted(id, p.Name)
	return id, false, nil
}

// StartPersistedRun attaches an engine to an already atomically persisted run.
func (r *serverRunner) StartPersistedRun(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.engines[id] != nil || r.ctx.Err() != nil {
		return nil
	}
	run, err := r.store.GetRun(id)
	if err != nil {
		return err
	}
	if run.State != plan.RunCreated && run.State != plan.RunRunning {
		return nil
	}
	var p plan.Plan
	if err := json.Unmarshal(run.PlanJSON, &p); err != nil {
		return err
	}
	if err := p.VerifyDigest(); err != nil {
		return err
	}
	// Persist a fork's explicit start request before attaching its engine.
	// Created forks otherwise remain dormant across coordinator restarts.
	if run.Fork != nil && run.State == plan.RunCreated {
		changed, err := r.store.TransitionRunState(id, []string{plan.RunCreated}, plan.RunRunning)
		if err != nil || !changed {
			return err
		}
	}
	if r.draining {
		return nil // The persisted run will attach on the next startup.
	}
	engine := plan.NewEngineWithStore(&p, r.exec, r.store)
	r.attachEnginePolicies(engine, run.SubmissionMetadata)
	r.engines[id] = engine
	r.workers[id] = make(chan struct{})
	r.wg.Add(1)
	coordinatorlog.RunAccepted(id, p.Name)
	go func() { _ = r.Run(id) }()
	return nil
}

func (r *serverRunner) runSchedules() {
	ctx := r.admissionCtx
	if ctx == nil {
		ctx = r.ctx
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		ids, tickErr := r.store.TickSchedulesWithAuthority(time.Now().UTC(), r.scheduleLaunchAuthority)

		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			if err := r.StartPersistedRun(id); err != nil {
				tickErr = err
			}
		}
		if r.health != nil {
			r.health.RecordCycle(ctx, "schedules", tickErr)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *serverRunner) scheduleLaunchAuthority(d schedule.Definition, rawPlan []byte) (*state.ExecutionAuthority, error) {
	live, err := r.LiveAutomationAuthority("schedule:"+d.ID, d.Authority)
	if err != nil {
		return nil, err
	}
	if live != nil && live.GrantID != "" &&
		!live.PermitsWorkflowID(d.WorkflowID) && !live.PermitsWorkflowDigest(d.WorkflowDigest) {
		return nil, state.ErrAuthorityDenied
	}
	envPermitsEmpty := false
	if d.EnvironmentProfile != "" {
		coord := r.Coordinator()
		if coord == nil {
			return nil, errors.New("managed environment provisioner is unavailable")
		}
		profile, exists := coord.EnvironmentProfiles[d.EnvironmentProfile]
		if !exists {
			return nil, fmt.Errorf("environment profile %q is no longer configured", d.EnvironmentProfile)
		}
		if err := profile.Validate(d.EnvironmentProfile); err != nil {
			return nil, err
		}
		envPermitsEmpty = profile.PermitsSourceMode("empty")
	}
	var selected plan.Plan
	if err := json.Unmarshal(rawPlan, &selected); err != nil {
		return nil, err
	}
	if err := selected.VerifyDigest(); err != nil {
		return nil, err
	}
	// Stored definitions created with an omitted workspaceId execute in the
	// reserved default (dispatch resolves "" the same way). Validate the
	// authority against that identity rather than "" — which always
	// permits — unless an empty-capable environment profile makes the
	// omission mean an empty sandbox instead.
	ws := d.WorkspaceID
	if ws == "" && !envPermitsEmpty && planNeedsHostWorkspace(&selected) {
		if canon, err := r.ResolveRunWorkspaceID(workers.DefaultWorkspaceID); err == nil {
			ws = canon
		}
	}
	return live, plan.ValidatePlanAgainstAuthority(&selected, ws, d.EnvironmentProfile, live)
}

// planNeedsHostWorkspace reports whether any execute node runs outside an
// empty sandbox, i.e. the plan consumes a host workspace identity.
func planNeedsHostWorkspace(p *plan.Plan) bool {
	if p == nil {
		return false
	}
	for _, graph := range p.Subgraphs {
		for _, node := range graph.Nodes {
			if node.Kind == "execute" && node.WorkspaceMode != "empty" {
				return true
			}
		}
	}
	return false
}

func (r *serverRunner) Run(runID string) error {
	r.mu.Lock()
	engine := r.engines[runID]
	done := r.workers[runID]
	draining := r.draining
	r.mu.Unlock()
	if engine == nil {
		return errors.New("run engine not found")
	}
	defer r.wg.Done()
	defer func() {
		r.mu.Lock()
		// A retry may have installed a replacement engine while this worker
		// was unwinding. Only the worker that still owns the slot may clear it.
		if r.engines[runID] == engine {
			delete(r.engines, runID)
		}
		if done != nil {
			if r.workers[runID] == done {
				delete(r.workers, runID)
			}
			close(done)
		}
		r.mu.Unlock()
	}()
	if draining {
		return drainingError{}
	}
	if run, err := r.store.GetRun(runID); err == nil && run.State == plan.RunPaused {
		engine.Pause()
	}
	if run, err := r.store.GetRun(runID); err == nil && run != nil && run.SubmissionMetadata.EnvironmentProfile != "" {
		if c := r.Coordinator(); c != nil && c.EnvironmentManager != nil {
			var env *state.ManagedEnvironment
			provErr := engine.AuthorizeRunStartup(run)
			if provErr == nil {
				env, provErr = c.EnvironmentManager.EnsureRunEnvironment(engine.RunContext(run.CreatedAt), run, 1)
			}
			if provErr != nil {
				if r.ctx.Err() != nil {
					return provErr
				}
				if err := r.store.SetRunErrorWithWork(runID, provErr); err != nil {
					return errors.Join(provErr, fmt.Errorf("persist environment startup failure: %w", err))
				}
				if failedRun, gErr := r.store.GetRun(runID); gErr == nil && failedRun != nil {
					_ = c.EnvironmentManager.OnRunTerminal(r.ctx, failedRun, 1)
				}
				return provErr
			}
			engine.ManagedEnvironmentID = env.ID
			engine.ManagedWorkspaceID = env.BoundWorkspaceID
			engine.EnvironmentGate = c.EnvironmentManager.CheckEnvironmentLiveForDispatch
		}
	}
	runErr := engine.Run(runID)
	if run, err := r.store.GetRun(runID); err == nil && run != nil && run.SubmissionMetadata.EnvironmentProfile != "" {
		if run.State == plan.RunSucceeded || run.State == plan.RunFailed || run.State == plan.RunCancelled {
			if c := r.Coordinator(); c != nil && c.EnvironmentManager != nil {
				_ = c.EnvironmentManager.OnRunTerminal(r.ctx, run, 1)
			}
		}
	}
	return runErr
}

func (r *serverRunner) ControlRun(runID, action string) error {
	r.mu.Lock()
	engine := r.engines[runID]
	run, err := r.store.GetRun(runID)
	if err != nil {
		r.mu.Unlock()
		return err
	}
	switch action {
	case "pause":
		if run.State != plan.RunCreated && run.State != plan.RunRunning && run.State != plan.RunWaiting {
			r.mu.Unlock()
			return fmt.Errorf("cannot pause run in state %q", run.State)
		}
		if engine != nil {
			engine.Pause()
		}
		changed, err := r.store.TransitionRunState(runID, []string{plan.RunCreated, plan.RunRunning, plan.RunWaiting}, plan.RunPaused)
		if err != nil {
			if engine != nil {
				engine.Resume()
			}
			r.mu.Unlock()
			return err
		}
		if !changed {
			if engine != nil {
				engine.Resume()
			}
			r.mu.Unlock()
			return errors.New("run state changed before pause could be applied")
		}
	case "resume":
		if r.draining {
			r.mu.Unlock()
			return drainingError{}
		}
		if run.State != plan.RunPaused {
			r.mu.Unlock()
			return fmt.Errorf("cannot resume run in state %q", run.State)
		}
		if err := plan.RejectExhaustedLoopResume(r.store, runID); err != nil {
			r.mu.Unlock()
			return err
		}
		changed, err := r.store.TransitionRunState(runID, []string{plan.RunPaused}, plan.RunRunning)
		if err != nil {
			r.mu.Unlock()
			return err
		}
		if !changed {
			r.mu.Unlock()
			return errors.New("run state changed before resume could be applied")
		}
		if engine != nil {
			engine.Resume()
		} else {
			r.mu.Unlock()
			return r.StartPersistedRun(runID)
		}
	case "cancel":
		if run.State == plan.RunSucceeded || run.State == plan.RunFailed {
			r.mu.Unlock()
			return fmt.Errorf("cannot cancel run in state %q", run.State)
		}
		changed, err := r.store.CancelRunWithWork(runID, []string{plan.RunCreated, plan.RunRunning, plan.RunWaiting, plan.RunPaused})
		if err != nil {
			r.mu.Unlock()
			return err
		}
		if !changed {
			r.mu.Unlock()
			return errors.New("run state changed before cancellation could be applied")
		}
		if engine != nil {
			engine.Cancel()
		} else if run.State != plan.RunCancelled && run.SubmissionMetadata.EnvironmentProfile != "" {
			if c := r.Coordinator(); c != nil && c.EnvironmentManager != nil {
				cancelledRun := *run
				cancelledRun.State = plan.RunCancelled
				go func(cp state.Run) {
					_ = c.EnvironmentManager.OnRunTerminal(context.Background(), &cp, 1)
				}(cancelledRun)
			}
		}
	case "retry":
		if r.draining {
			r.mu.Unlock()
			return drainingError{}
		}
		if run.State != plan.RunFailed && run.State != plan.RunCancelled {
			r.mu.Unlock()
			return fmt.Errorf("cannot retry run in state %q; only failed or cancelled runs can be retried", run.State)
		}
		if done := r.workers[runID]; done != nil {
			r.mu.Unlock()
			<-done
			return r.ControlRun(runID, action)
		}
		// Build a fresh engine from a nil plan — Retry() loads the pinned plan
		// from the store, so the new engine is never tainted by the old one's
		// cancelled context.
		newEngine := plan.NewEngineWithStore(nil, r.exec, r.store)
		r.attachEnginePolicies(newEngine, run.SubmissionMetadata)
		if err := newEngine.Retry(runID); err != nil {
			r.mu.Unlock()
			return err
		}
		r.engines[runID] = newEngine
		r.workers[runID] = make(chan struct{})
		r.wg.Add(1)
		r.mu.Unlock()
		go func() { _ = r.Run(runID) }()
		return nil
	default:
		r.mu.Unlock()
		return fmt.Errorf("unknown run action %q", action)
	}
	r.mu.Unlock()
	return nil
}

// cmdServerStart opens the SQLite store and serves the HTTP API until
// SIGTERM or SIGINT is received.
func cmdServerStart(dataDir, addr string, jsonOut bool) int {
	return serve(dataDir, addr, jsonOut, nil)
}

func serve(dataDir, addr string, jsonOut bool, config *serviceConfig) int {
	startedAt := time.Now().UTC()
	shutdownTelemetry, telemetryErr := setupTelemetry()
	if telemetryErr != nil {
		fmt.Fprintln(os.Stderr, telemetryErr)
		return 1
	}
	defer shutdownTelemetry()

	if dataDir == "" {
		dataDir = defaultRuntime()
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "error: creating data dir: %v\n", err)
		return 1
	}
	// Standalone server start and service start share the same coordinator lock.
	// service start already holds it before writing its PID metadata.
	if config == nil {
		lock, err := os.OpenFile(filepath.Join(dataDir, "service.lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer lock.Close()
		if err = tryLockFile(lock, fileLockExclusive); err != nil {
			fmt.Fprintln(os.Stderr, lockHeldMessage(err, "coordinator already running for runtime directory"))
			return 1
		}
	}
	if err := checkRuntimeActivation(dataDir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if config != nil {
		for _, resource := range []struct{ dir, path string }{
			{config.Adapters, releaseAdapterDir},
			{config.UI, "share/muxlio/ui"},
		} {
			release, err := holdReleaseResource(resource.dir, resource.path)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			defer release()
		}
	}
	if err := checkActiveServiceBinary(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	artifactDriver, err := artifacts.FromEnvironment(filepath.Join(dataDir, "artifacts"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: artifact storage configuration is invalid: %v\n", err)
		return 1
	}

	store, err := sqlite.Open(filepath.Join(dataDir, "data", "coordinator.db"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: opening store: %v\n", err)
		return 1
	}
	defer store.Close()
	if config != nil {
		if err := store.ConfigureAdmission(config.Admission); err != nil {
			fmt.Fprintf(os.Stderr, "error: admission configuration: %v\n", err)
			return 1
		}
	}

	drainDeadline := defaultShutdownGracePeriod
	if config != nil {
		drainDeadline = config.drainDeadline()
	}
	coordinator := api.NewCoordinator(store)
	if err := coordinator.InitializationError(); err != nil {
		fmt.Fprintln(os.Stderr, "error: initializing coordinator:", err)
		return 1
	}
	admissionCtx, stopAdmission := context.WithCancel(context.Background())
	defer stopAdmission()
	execCtx, stopExec := context.WithCancel(context.Background())
	defer stopExec()
	workerCtx, stopWorker := context.WithCancel(context.Background())
	defer stopWorker()
	coordinator.Context = execCtx
	var rawConfigCopy *serviceConfig
	var baseWorkspaces workers.WorkspaceRegistry
	if config != nil {
		cp := cloneServiceConfig(*config)
		rawConfigCopy = &cp
		baseWorkspaces = config.Workspaces
	} else if ws := os.Getenv("MUXLIO_WORKSPACE"); ws != "" {
		baseWorkspaces = workers.WorkspaceRegistry{workers.DefaultWorkspaceID: {WorkerID: "local", Path: ws}}
	}
	// Ensure the reserved "default" workspace exists. An operator-configured
	// default (explicit workspaces.default entry, the legacy "workspace" key
	// migrated at load, or MUXLIO_WORKSPACE) is honored as-is; only when no
	// default is configured do we inject the well-known temporary path.
	// The reserved workspace cannot be removed at runtime either way.
	if baseWorkspaces == nil {
		baseWorkspaces = workers.WorkspaceRegistry{}
	}
	if _, configured := baseWorkspaces[workers.DefaultWorkspaceID]; !configured {
		wsPath := defaultWorkspacePath()
		if err := os.MkdirAll(wsPath, 0o700); err != nil {
			fmt.Fprintf(os.Stderr, "error: could not create default workspace directory %s: %v\n", wsPath, err)
			return 2
		}
		baseWorkspaces[workers.DefaultWorkspaceID] = workers.WorkspaceBinding{WorkerID: "local", Path: wsPath}
	}
	// Pin local authority once at startup. A configured symlink must never
	// retarget an existing identity when the next client submits a run.
	localBindings, err := baseWorkspaces.LocalBindings("local")
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: workspace configuration: %v\n", err)
		return 2
	}
	pinnedBindings := workers.WorkspaceRegistry{}
	for id, binding := range baseWorkspaces {
		pinnedBindings[id] = binding
	}
	for id, binding := range localBindings {
		pinnedBindings[id] = binding
	}
	coordinator.SetWorkspaces(pinnedBindings)
	if config != nil {
		config.Workspaces = pinnedBindings
		coordinator.EnvironmentProfiles = config.EnvironmentProfiles
		coordinator.ProtectedProfiles = config.ProtectedProfiles
	}
	coordinator.Artifacts = artifactDriver
	runner := &serverRunner{store: store, exec: coordinator, artifacts: artifactDriver, health: subsystemhealth.NewTracker(), engines: make(map[string]*plan.Engine), workers: make(map[string]chan struct{}), admissionCtx: admissionCtx, ctx: execCtx, restartBaseline: rawConfigCopy, localWorkspaces: workers.NewSharedWorkspaceRegistry(localBindings)}
	if config != nil {
		runner.configPath = config.configPath
	}
	coordinator.EnvironmentManager = &environments.Manager{
		Store:             store,
		Provider:          &environments.SBXProvider{},
		Profiles:          coordinator.EnvironmentProfiles,
		ResolveHostSource: coordinator.ResolveHostWorkspaceSource,
		BindWorkspace:     coordinator.BindDynamicWorkspace,
		UnbindWorkspace:   coordinator.UnbindDynamicWorkspace,
		CancelEngine:      runner.interruptEngine,
	}
	runner.health.OnTransition = func(reading subsystemhealth.SubsystemReading) {
		coordinatorlog.SubsystemTransition(reading.Name, string(reading.Status), reading.LatestFailure, reading.ConsecutiveFailures)
	}
	coordinator.StorageAvailable = runner.health.StorageAvailable
	runner.health.RecordCycle(admissionCtx, "storage", probeStorage(admissionCtx, store))
	runner.health.RecordCycle(admissionCtx, "environment_reconcile", coordinator.EnvironmentManager.ReconcileAll(admissionCtx))
	recovered, err := plan.RecoverRuns(store, coordinator)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error: recover:", err)
		return 1
	}
	runner.engines = recovered
	if config != nil && config.configPath != "" {
		if receipt, ok := loadRestartReceipt(dataDir); ok && receipt.ConfigDigest != "" && restartInProgress(receipt.Status) {
			current, derr := configFileDigest(config.configPath)
			if derr != nil || current != receipt.ConfigDigest {
				updateRestartReceipt(dataDir, "failed", "configuration changed after restart was accepted; refusing to start")
				fmt.Fprintln(os.Stderr, "error: configuration changed after restart acceptance; refusing to start")
				return 1
			}
		}
	}
	if config != nil {
		advanceRestartReceipt(dataDir, []string{"accepted", "draining", "restarted"}, "recovering", "new service instance is restoring durable execution state")
	}
	workerProtocol := api.NewWorkerProtocolHandler(coordinator)
	mux := api.NewRouterWithArtifactsAndHealth(store, runner, artifactDriver, runner.health, workerProtocol)
	handler := http.Handler(withRequestBodyLimit(mux))

	credentialConfigPath := filepath.Join(dataDir, "config.json")
	if config != nil && config.configPath != "" {
		credentialConfigPath = config.configPath
	}

	// Apply bearer token authentication if configured.
	// Token precedence: MUXLIO_TOKEN env, then the protected runtime config.
	authToken := loadToken("", "")
	if authToken == "" && config != nil {
		authToken = config.Token
	}
	if authToken == "" {
		token, tokenErr := ensureAuthToken(credentialConfigPath)
		if tokenErr != nil {
			fmt.Fprintf(os.Stderr, "error: configuring coordinator token: %v\n", tokenErr)
			return 1
		}
		authToken = token
	}
	workerToken := strings.TrimSpace(os.Getenv("MUXLIO_WORKER_TOKEN"))
	if workerToken == "" {
		var workerTokenErr error
		workerToken, workerTokenErr = ensureWorkerToken(credentialConfigPath)
		if workerTokenErr != nil {
			fmt.Fprintf(os.Stderr, "error: configuring worker token: %v\n", workerTokenErr)
			return 1
		}
	}
	grants, grantErr := readAccessGrants(credentialConfigPath)
	if grantErr != nil {
		fmt.Fprintln(os.Stderr, "error: configuring scoped credentials:", grantErr)
		return 1
	}
	runner.authorityChecker = liveAuthorityCheckerFromGrants(func() ([]api.AccessGrant, error) {
		return readAccessGrants(credentialConfigPath)
	})
	coordinator.LiveAuthorityChecker = runner.authorityChecker
	handler = api.WithReloadingAuth(handler, authToken, func() (string, []api.AccessGrant, error) {
		grants, err := readAccessGrants(credentialConfigPath)
		currentWorkerToken := strings.TrimSpace(os.Getenv("MUXLIO_WORKER_TOKEN"))
		if currentWorkerToken == "" {
			currentWorkerToken = readConfiguredWorkerToken(credentialConfigPath)
		}
		return currentWorkerToken, grants, err
	})
	quit := make(chan os.Signal, 1)
	var restartRequested atomic.Bool
	requestShutdown := func() {}
	if config != nil {
		requestShutdown = func() {
			if !restartRequested.CompareAndSwap(false, true) {
				return
			}
			if owner, _ := probeRestartSupervisor(); owner == "daemon" {
				// A self-managed daemon cannot restart itself from inside its
				// own process, so hand the restart to a detached controller
				// that outlives this instance.
				go func() {
					time.Sleep(100 * time.Millisecond)
					exe, err := os.Executable()
					var cmd *exec.Cmd
					if err == nil {
						cmd = exec.Command(exe, "service", "restart", "--config", config.configPath)
						cmd.Env = append(os.Environ(), "MUXLIO_DAEMON=")
						cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
						detachProcess(cmd)
						err = cmd.Start()
					}
					if err != nil {
						updateRestartReceipt(dataDir, "failed", "could not start external restart controller: "+diagnostic.Redact(err.Error()))
						return
					}
					_ = cmd.Process.Release()
				}()
			} else {
				// A supervised foreground service only requests shutdown; the
				// supervisor restarts it, so no competing daemon is spawned.
				go func() { time.Sleep(100 * time.Millisecond); quit <- syscall.SIGTERM }()
			}
		}
	}
	restartBaseline := config
	if rawConfigCopy != nil {
		restartBaseline = rawConfigCopy
	}
	// The restart operation sits inside the UI middleware so same-origin UI
	// requests receive the operator credential the rest of the UI relies on.
	handler = serviceRestartUI(handler, config, restartBaseline, authToken, workerToken, func() int {
		runner.mu.Lock()
		defer runner.mu.Unlock()
		return len(runner.workers)
	}, requestShutdown)

	if config != nil {
		handler = serviceUI(handler, config.UI, authToken)
	}
	var maintenanceGate sync.RWMutex
	handler = withMaintenanceGate(handler, &maintenanceGate)

	tlsCert, tlsKey := "", ""
	if config != nil {
		tlsCert, tlsKey = config.TLSCert, config.TLSKey
	} else {
		tlsCert = strings.TrimSpace(os.Getenv("MUXLIO_TLS_CERT"))
		tlsKey = strings.TrimSpace(os.Getenv("MUXLIO_TLS_KEY"))
	}
	tokenSource := "none"
	if loadToken("", "") != "" {
		tokenSource = "env:MUXLIO_TOKEN"
	} else if config != nil && config.Token != "" {
		tokenSource = "config"
	} else if config != nil && config.TokenFile != "" {
		tokenSource = "token_file"
	} else if authToken != "" {
		tokenSource = "generated"
	}
	deploymentMode := "standalone"
	if config != nil {
		deploymentMode = "service"
	}
	runner.runtimeConfig = newRuntimeConfigInspector(runtimeConfigInit{
		StartedAt:       startedAt,
		ServiceVersion:  CurrentVersion,
		DeploymentMode:  deploymentMode,
		DataDir:         dataDir,
		Addr:            addr,
		RawConfig:       rawConfigCopy,
		EffectiveConfig: config,
		AuthToken:       authToken,
		TokenSource:     tokenSource,
		WorkerToken:     workerToken,
		GrantsCount:     len(grants),
		TLSCert:         tlsCert,
		TLSKey:          tlsKey,
		Workspaces:      coordinator.WorkspaceRegistrySnapshot(),
		Store:           store,
	})
	servers, err := startCoordinatorServers(handler, addr, tlsCert, tlsKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	defer servers.loopback.Close()
	defer servers.httpSrv.Close()
	if servers.tlsSrv != nil {
		defer servers.tlsListen.Close()
		defer servers.tlsSrv.Close()
	}

	var mcpServer *http.Server
	var mcpListener net.Listener
	if config != nil && config.MCP != nil {
		mcp.Version = CurrentVersion
		mcpHandler, err := mcp.NewHTTPHandler(servers.loopbackURL(), authToken, config.MCP.TokenFile, config.MCP.AllowOrigins)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: MCP: %v\n", err)
			failOwnedRestartReceipt(dataDir, "MCP listener setup failed after restart was accepted")
			return 1
		}
		mcpListener, err = mcp.ListenHTTP(config.MCP.Listen, config.MCP.TLSCert, config.MCP.TLSKey)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: MCP: %v\n", err)
			failOwnedRestartReceipt(dataDir, "MCP listener setup failed after restart was accepted")
			return 1
		}
		defer mcpListener.Close()
		mcpServer = mcp.NewHTTPServer(mcpHandler)
		defer mcpServer.Close()
	}

	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(quit)

	// Control requests must observe recovered engines as running before any
	// listener accepts them; otherwise retry could start a second engine.
	runner.mu.Lock()
	for id, engine := range recovered {
		var meta state.SubmissionMetadata
		if run, rErr := store.GetRun(id); rErr == nil && run != nil {
			meta = run.SubmissionMetadata
		}
		runner.attachEnginePolicies(engine, meta)
		runner.workers[id] = make(chan struct{})
		runner.wg.Add(1)
	}
	runner.mu.Unlock()
	engineErrs := make(chan error, len(recovered))
	for id := range recovered {
		go func(id string) { engineErrs <- runner.Run(id) }(id)
	}
	if config != nil {
		// A recovered engine that fails during startup must not leave a
		// false terminal "ready" behind; the receipt guard permits a
		// ready→failed correction within a short window. "ready" itself
		// is only recorded below, once listeners are actually serving.
		go func() {
			for {
				select {
				case err := <-engineErrs:
					if err != nil {
						updateRestartReceipt(dataDir, "failed", "recovered engine failed during startup: "+diagnostic.Redact(err.Error()))
						return
					}
				case <-admissionCtx.Done():
					return
				}
			}
		}()
	}
	servers.start()
	if config != nil {
		advanceRestartReceipt(dataDir, []string{"recovering", "restarted"}, "ready", "durable execution recovery completed in the same runtime")
	}
	// Include every listener in the same failure/shutdown path.
	errCh := make(chan error, 3)
	go func() { errCh <- <-servers.errCh }()
	if mcpServer != nil {
		go func() { errCh <- mcpServer.Serve(mcpListener) }()
		scheme := "http"
		if config.MCP.TLSCert != "" {
			scheme = "https"
		}
		fmt.Fprintf(os.Stderr, "muxlio MCP listening on %s://%s/mcp\n", scheme, mcpListener.Addr())
	}
	subscriptionsDone := make(chan struct{})
	go func() {
		defer close(subscriptionsDone)
		d := &subscription.Dispatcher{Store: store, Events: store}
		d.RunWithHealth(admissionCtx, runner.health)
	}()
	schedulesDone := make(chan struct{})
	go func() { defer close(schedulesDone); runner.runSchedules() }()
	retentionDone := make(chan struct{})
	go func() {
		defer close(retentionDone)
		runRetentionMaintenance(admissionCtx, store, artifactDriver, dataDir, &maintenanceGate, runner.health)
	}()
	backgroundDone := []<-chan struct{}{
		runSubsystem(admissionCtx, runner.health, "storage", 5*time.Second, func(ctx context.Context) error { return probeStorage(ctx, store) }),
		runSubsystem(admissionCtx, runner.health, "environment_reconcile", 5*time.Second, coordinator.EnvironmentManager.ReconcileAll),
		runSubsystem(admissionCtx, runner.health, "artifact_reconcile", 5*time.Second, func(ctx context.Context) error {
			return api.ReconcileArtifactTransfers(ctx, store, artifactDriver)
		}),
	}
	workerDone := make(chan struct{})
	workerUnsafe := false
	forceWorker := make(chan struct{})
	if config != nil {
		executor := workers.NewScriptExecutor(config.Adapters, filepath.Join(dataDir, "work"))
		executor.Context = context.Background()
		// Clone so the in-process executor owns its registry. Sharing
		// config.Workspaces would let any later in-place config mutation
		// (e.g. a catalog reload) silently retarget — and race with —
		// the executor's execution-time authorization reads. Live
		// catalog changes reach attempts via SharedWorkspaces instead.
		executor.Workspaces = config.Workspaces.Clone()
		executor.AgentHome = config.AgentHome
		executor.Executors = config.Executors
		executor.WorkerEnv = config.WorkerEnv
		isolationLabels, err := workers.IsolationLabels(config.IsolationBackends)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}

		if config.AttemptTimeoutSeconds > 0 {
			executor.Timeout = time.Duration(config.AttemptTimeoutSeconds) * time.Second
		}
		caps := make([]workers.RemoteCapability, 0, len(config.Capabilities))
		for _, name := range config.Capabilities {
			report := executor.Probe(admissionCtx, name)
			descriptor, _ := executor.Descriptor(name)
			capability := workers.RemoteCapability{Name: name, Contract: descriptor, Readiness: &report}
			if descriptor != nil {
				capability.Version = descriptor.ExecutorVersion
			}
			caps = append(caps, capability)
			for _, c := range report.Failed() {
				fmt.Fprintf(os.Stderr, "executor %s: %s: %s\n", name, c.Name, c.Message)
			}
		}
		workerURL := servers.loopbackURL()
		go func() {
			defer close(workerDone)
			backoff := time.Second
			const maxBackoff = 30 * time.Second
			for {
				if workerCtx.Err() != nil || admissionCtx.Err() != nil {
					return
				}
				err := workers.RunRemoteWorker(workerCtx, workers.RemoteWorkerConfig{CoordinatorURL: workerURL, WorkerID: "local", Labels: isolationLabels, Capacity: config.WorkerCapacity, CapacityLimit: func() int { return config.WorkerCapacity }, Capabilities: caps, Token: workerToken, RequireDurableReceipts: true, ReceiptHealth: runner.health, OnRegistered: func() { runner.health.RecordSuccess("local_worker", nil) }, WorkBase: filepath.Join(dataDir, "work"), Workspaces: config.Workspaces.Clone(), SharedWorkspaces: runner.localWorkspaces, ShutdownGracePeriod: drainDeadline, ForceStop: forceWorker}, executor)
				if err == nil || workerCtx.Err() != nil || admissionCtx.Err() != nil {
					workerUnsafe = workerUnsafe || errors.Is(err, workers.ErrUndurableCompletion)
					return
				}
				workerUnsafe = workerUnsafe || errors.Is(err, workers.ErrUndurableCompletion)
				runner.health.RecordFailure("local_worker", errors.New("local worker stopped; check its connection and registration"), nil)
				select {
				case <-workerCtx.Done():
					return
				case <-admissionCtx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < maxBackoff {
					backoff *= 2
					if backoff > maxBackoff {
						backoff = maxBackoff
					}
				}
			}
		}()
	} else {
		close(workerDone)
	}

	if jsonOut {
		payload := map[string]any{
			"status":  "running",
			"addr":    addr,
			"dataDir": dataDir,
		}
		if la := servers.loopbackAddr(); la != "" {
			payload["loopback"] = la
		}
		if ta := servers.tlsAddr(); ta != "" {
			payload["tls"] = ta
		}
		out, _ := json.Marshal(payload)
		fmt.Println(string(out))
	} else if ta := servers.tlsAddr(); ta != "" {
		fmt.Printf("muxlio coordinator listening on %s (tls) and %s (http)  data=%s\n", ta, servers.loopbackAddr(), dataDir)
	} else {
		fmt.Printf("muxlio coordinator listening on %s  data=%s\n", servers.loopbackAddr(), dataDir)
	}

	code := 0
	select {
	case sig := <-quit:
		// Only a restart the UI accepted records a draining receipt; ordinary
		// operator shutdowns must not leave a receipt that blocks later
		// restart requests.
		if config != nil && restartRequested.Load() {
			updateRestartReceipt(dataDir, "draining", "service accepted shutdown and is draining active work")
		}
		if !jsonOut {
			fmt.Printf("\nshutting down (%s)…\n", sig)
		}
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			fmt.Fprintf(os.Stderr, "error: server: %v\n", err)
			if config != nil {
				failOwnedRestartReceipt(dataDir, "service failed to start after restart; inspect the service log and reconcile uncertain attempts")
			}
			code = 1
		}
	}
	// Fence dispatch admission before starting the worker's grace period.
	deadline := time.Now().Add(drainDeadline)
	coordinator.StartDrain()
	runner.startDrain()
	stopAdmission()
	stopWorker()

	graceful := true
	workerStopped := workerDone
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
drain:
	for {
		select {
		case <-workerStopped:
			workerStopped = nil
			graceful = graceful && !workerUnsafe
		default:
		}
		active, err := store.HasActiveAssignments()
		if err != nil {
			fmt.Fprintln(os.Stderr, "checking active assignments:", err)
			graceful = false
			break
		}
		if !active && (workerStopped == nil || drainDeadline == 0) {
			break
		}
		select {
		case <-workerStopped:
			workerStopped = nil
			graceful = graceful && !workerUnsafe
		case <-ticker.C:
		case <-timer.C:
			graceful = false
			break drain
		case <-quit:
			graceful = false
			break drain
		}
	}

	// Stop engines at their durable checkpoints. All teardown shares one
	// bounded window and never waits for the rest of a workflow.
	stopExec()
	close(forceWorker)
	teardownCtx, cancelTeardown := context.WithTimeout(context.Background(), shutdownTeardownTimeout)
	defer cancelTeardown()
	drained := graceful
	listenersDone := make(chan struct{})
	go func() {
		defer close(listenersDone)
		if drained {
			servers.shutdown(teardownCtx)
		} else {
			_ = servers.httpSrv.Close()
			if servers.tlsSrv != nil {
				_ = servers.tlsSrv.Close()
			}
		}
		if mcpServer != nil {
			_ = mcpServer.Shutdown(teardownCtx)
		}
	}()
	enginesDone := make(chan struct{})
	go func() { runner.wg.Wait(); close(enginesDone) }()
	for _, done := range append(backgroundDone, listenersDone, workerDone, enginesDone, retentionDone, schedulesDone, subscriptionsDone) {
		select {
		case <-done:
		case <-teardownCtx.Done():
			graceful = false
		}
	}
	select {
	case <-workerDone:
		graceful = graceful && !workerUnsafe
	default:
	}
	if teardownCtx.Err() != nil {
		graceful = false
	}
	if config != nil {
		writeServiceShutdownStatus(dataDir, graceful)
		if restartRequested.Load() && !graceful {
			updateRestartReceipt(dataDir, "draining", "restart shutdown exceeded the configured drain deadline; uncertain attempts may require reconciliation")
		}
	}

	if !graceful {
		code = 1
	}
	if jsonOut {
		out, _ := json.Marshal(map[string]any{"status": "stopped", "graceful": graceful, "forced": !graceful})
		fmt.Println(string(out))
	} else if graceful {
		fmt.Println("shutdown complete (graceful)")
	} else {
		fmt.Fprintln(os.Stderr, "shutdown complete (forced)")
	}
	return code
}

func serviceUI(next http.Handler, directory, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			// The restart endpoint requires an explicit operator token and
			// is never satisfied with injected LAN credentials. The
			// coordinator-served UI on loopback, however, has no way to
			// present a token (same-origin fetch), so loopback requests
			// still receive the automatic credential here.
			if r.URL.Path == "/v1/system/restart" && !api.LocalCredentialRequest(r) {
				next.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, api.WithLocalNetworkOperatorCredential(r, token))
			return
		}
		name, ok := "", false
		cleanPath := path.Clean(r.URL.Path)
		if strings.HasPrefix(cleanPath, "/dist/") && cleanPath == r.URL.Path {
			switch path.Ext(cleanPath) {
			case ".js", ".css", ".map", ".png", ".ico":
				name, ok = strings.TrimPrefix(cleanPath, "/"), true
			}
		} else if r.URL.Path == "/logo.png" || r.URL.Path == "/favicon.ico" {
			name, ok = strings.TrimPrefix(r.URL.Path, "/"), true
		} else if isUIRoute(r.URL.EscapedPath()) {
			name, ok = "index.html", true
			if strings.HasPrefix(r.URL.Path, "/artifacts/view/") {
				name = "dist/canvas.html"
			}
		}
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		// UI URLs stay stable across upgrades, so browsers must fetch the
		// current HTML, scripts, and styles rather than reuse an older layout.
		w.Header().Set("Cache-Control", "no-store")
		http.ServeFile(w, r, filepath.Join(directory, name))
	})
}

// Artifact bodies use the transport limit; control requests retain the smaller
// limit so increasing artifact capacity does not expand control-plane inputs.
func withRequestBodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(8 << 20)
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1/artifacts/") {
			limit = artifacts.MaxTransferBytes
		}
		http.MaxBytesHandler(next, limit).ServeHTTP(w, r)
	})
}

// Only known browser routes receive the app shell. Unknown APIs/assets retain 404s.
func isUIRoute(path string) bool {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch parts[0] {
	case "runs":
		return len(parts) == 1 || (len(parts) == 2 && parts[1] != "")
	case "worker-capabilities":
		return (len(parts) == 3 || len(parts) == 4) && parts[1] != "" && parts[2] != ""
	case "transcripts":
		return len(parts) == 3 && parts[1] != "" && parts[2] != ""
	case "artifacts":
		return len(parts) == 1 || (len(parts) == 5 && parts[1] == "view" && parts[2] != "" && parts[3] != "" && parts[4] != "")
	case "operations", "automation", "retention", "workers", "live", "workflows", "analytics", "compare", "evidence", "system":
		return len(parts) == 1
	}
	return path == "/"
}

// CreateSubmittedRun persists discovery metadata atomically with the run.
func (r *serverRunner) CreateSubmittedRun(p *plan.Plan, pinned []byte, input json.RawMessage, workspaceID, key string, metadata state.SubmissionMetadata) (string, bool, error) {
	if pinned != nil {
		return r.createRegisteredRun(pinned, input, workspaceID, key, metadata)
	}
	return r.createIdempotentRun(p, input, workspaceID, key, metadata)
}

func (r *serverRunner) ResolveRunWorkspaceID(id string) (string, error) {
	if c, ok := r.exec.(*api.Coordinator); ok {
		return c.ResolveRunWorkspaceID(id)
	}
	return id, nil
}

func (r *serverRunner) ListWorkspaces(offset, limit int) (api.WorkspaceCatalogPage, error) {
	if c, ok := r.exec.(*api.Coordinator); ok {
		return c.ListWorkspaces(offset, limit)
	}
	return api.WorkspaceCatalogPage{}, errors.New("workspace catalog requires a coordinator")
}

// syncWorkspaceBaselines re-reads the just-rewritten config file and adopts
// its workspace registry as the restart and runtime-config comparison
// baseline, refreshing any in-flight restart receipt digest. Without this a
// change the server applied itself would forever look like an unapplied
// operator edit (and block restart).
func (r *serverRunner) syncWorkspaceBaselines() {
	if r.configPath == "" {
		return
	}
	loaded, err := loadServiceConfig(r.configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not re-sync workspace baselines after catalog change: %v\n", err)
		return
	}
	if r.restartBaseline != nil {
		// Clone: the same freshly loaded map is handed to the runtime
		// config inspector below, and neither baseline may alias (or be
		// mutated through) the other's registry.
		r.restartBaseline.Workspaces = loaded.Workspaces.Clone()
	}
	if r.runtimeConfig != nil {
		r.runtimeConfig.syncWorkspaces(loaded.Workspaces)
	}
	refreshRestartReceiptDigest(loaded.RuntimeDir, r.configPath)
}

func (r *serverRunner) AddWorkspace(req api.WorkspaceCreateRequest) (api.WorkspaceCatalogEntry, error) {
	c, ok := r.exec.(*api.Coordinator)
	if !ok {
		return api.WorkspaceCatalogEntry{}, api.WorkspaceHTTPError{Status: http.StatusServiceUnavailable, Code: api.CodeStoreError, Message: "workspace management requires a coordinator"}
	}
	if r.configPath == "" {
		return api.WorkspaceCatalogEntry{}, api.WorkspaceHTTPError{Status: http.StatusServiceUnavailable, Code: api.CodeStoreError, Message: "workspace management requires a config file"}
	}
	workerID := req.WorkerID
	if workerID == "" {
		workerID = "local"
	}
	binding := workers.WorkspaceBinding{
		WorkerID: workerID,
		Path:     req.Path,
		Aliases:  req.Aliases,
		Digest:   req.Digest,
	}
	// Validate against the effective registry, which includes the injected
	// reserved default that may be absent from (or differ in) the config file.
	effective := c.WorkspaceRegistrySnapshot()
	canonicalNew := ""
	if workerID == "local" {
		var err error
		canonicalNew, err = workers.CanonicalWorkspace(req.Path)
		if err != nil {
			return api.WorkspaceCatalogEntry{}, err
		}
	}
	if req.ID == workers.DefaultWorkspaceID {
		tempCanonical, terr := workers.CanonicalWorkspace(defaultWorkspacePath())
		if workerID != "local" || terr != nil || canonicalNew != tempCanonical {
			return api.WorkspaceCatalogEntry{}, api.WorkspaceHTTPError{Status: http.StatusConflict, Code: api.CodeWorkspaceConflict, Message: fmt.Sprintf("workspace %q is reserved for the local temp directory", workers.DefaultWorkspaceID)}
		}
	}
	if workerID == "local" {
		for existingID, existing := range effective {
			if existingID == req.ID || existing.WorkerID != workerID {
				continue
			}
			if existingCanonical, err := workers.CanonicalWorkspace(existing.Path); err == nil && existingCanonical == canonicalNew {
				return api.WorkspaceCatalogEntry{}, api.WorkspaceHTTPError{Status: http.StatusConflict, Code: api.CodeWorkspaceConflict, Message: fmt.Sprintf("workspace %q already uses the same directory", existingID)}
			}
		}
	}
	// The file-level check in addWorkspaceQuiet only sees file entries; the
	// effective registry may additionally contain the injected reserved
	// default. Reject ID/alias collisions against it (e.g. alias "default")
	// before writing, since a duplicate name wedges all resolution.
	effectiveNames := make(map[string]struct{}, len(effective)*2)
	for existingID, existing := range effective {
		effectiveNames[existingID] = struct{}{}
		for _, alias := range existing.Aliases {
			effectiveNames[alias] = struct{}{}
		}
	}
	for _, name := range append([]string{req.ID}, req.Aliases...) {
		if _, taken := effectiveNames[name]; taken {
			if existingID, _, rerr := effective.Resolve(name); rerr == nil && existingID != req.ID {
				return api.WorkspaceCatalogEntry{}, api.WorkspaceHTTPError{Status: http.StatusConflict, Code: api.CodeWorkspaceConflict, Message: fmt.Sprintf("workspace identity %q is already used by workspace %q", name, existingID)}
			}
			if name != req.ID {
				return api.WorkspaceCatalogEntry{}, api.WorkspaceHTTPError{Status: http.StatusConflict, Code: api.CodeWorkspaceConflict, Message: fmt.Sprintf("workspace identity %q is already in use", name)}
			}
			if req.ID != workers.DefaultWorkspaceID {
				// Already exists in the effective registry (possibly only
				// dynamically bound): a duplicate, not a silent overwrite.
				return api.WorkspaceCatalogEntry{}, api.WorkspaceHTTPError{Status: http.StatusConflict, Code: api.CodeWorkspaceConflict, Message: fmt.Sprintf("workspace %q already exists", req.ID)}
			}
			// The reserved default itself already exists effectively at the
			// temp path: let the file layer record it there.
		}
	}
	if workerID == "local" {
		// Pinning must succeed up front (canonical path + prepared-digest
		// check, exactly as at startup); otherwise the binding would stay
		// existence-only until restart, silently weakening the identity
		// guarantee. Reject before writing anything.
		probe := workers.WorkspaceRegistry{req.ID: binding}
		if _, perr := probe.LocalBindings(workerID); perr != nil {
			return api.WorkspaceCatalogEntry{}, api.WorkspaceHTTPError{Status: http.StatusConflict, Code: api.CodeWorkspaceConflict, Message: fmt.Sprintf("workspace %q cannot be pinned: %v", req.ID, perr)}
		}
	}
	saved, err := addWorkspaceQuiet(r.configPath, true, req.ID, binding)
	if err != nil {
		return api.WorkspaceCatalogEntry{}, err
	}
	// Pin the directory identity like startup bindings so a replaced
	// directory at the same path is rejected at execution time.
	single := workers.WorkspaceRegistry{req.ID: saved}
	if pinned, perr := single.LocalBindings(saved.WorkerID); perr == nil {
		if p, ok := pinned[req.ID]; ok {
			saved = p
		}
	}
	c.BindDynamicWorkspace(req.ID, saved)
	if saved.WorkerID == "local" && r.localWorkspaces != nil {
		r.localWorkspaces.Set(req.ID, saved)
	}
	r.syncWorkspaceBaselines()
	status := "owner_offline"
	if saved.WorkerID == "local" {
		status = "configured"
	}
	ownerConnected := false
	for offset := 0; ; {
		page, err := c.ListWorkspaces(offset, 200)
		if err != nil {
			break
		}
		found := false
		for _, entry := range page.Workspaces {
			if entry.WorkspaceID == req.ID {
				status = entry.Status
				ownerConnected = entry.OwnerConnected
				found = true
				break
			}
		}
		if found || !page.HasMore || page.NextOffset <= offset {
			break
		}
		offset = page.NextOffset
	}
	return api.WorkspaceCatalogEntry{
		WorkspaceID:      req.ID,
		Aliases:          saved.Aliases,
		WorkerID:         saved.WorkerID,
		DigestConfigured: saved.Digest != "",
		Digest:           saved.Digest,
		OwnerConnected:   ownerConnected,
		Status:           status,
	}, nil
}

func (r *serverRunner) RemoveWorkspace(id string) (string, error) {
	c, ok := r.exec.(*api.Coordinator)
	if !ok {
		return "", api.WorkspaceHTTPError{Status: http.StatusServiceUnavailable, Code: api.CodeStoreError, Message: "workspace management requires a coordinator"}
	}
	if r.configPath == "" {
		return "", api.WorkspaceHTTPError{Status: http.StatusServiceUnavailable, Code: api.CodeStoreError, Message: "workspace management requires a config file"}
	}
	removedID, err := removeWorkspaceQuiet(r.configPath, true, id, true)
	if err != nil {
		return "", err
	}
	c.RemoveWorkspaceBinding(removedID)
	// The shared registry only ever holds local bindings, so deleting by ID
	// is safe regardless of how resolution behaved before removal; gating
	// on a successful Resolve could leave a stale local binding behind
	// whenever the merged registry is invalid.
	if r.localWorkspaces != nil {
		r.localWorkspaces.Delete(removedID)
	}
	r.syncWorkspaceBaselines()
	return removedID, nil
}

// admissionError is called with the runner lock held.
func (r *serverRunner) admissionError() error {
	if r.draining {
		return drainingError{}
	}
	if r.health != nil && !r.health.StorageAvailable() {
		return api.StorageUnavailableError{}
	}
	return nil
}

func runSubsystem(ctx context.Context, health *subsystemhealth.Tracker, name string, interval time.Duration, run func(context.Context) error) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for ctx.Err() == nil {
			health.StartCycle(name, 5*time.Minute)
			health.RecordCycle(ctx, name, run(ctx))
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return done
}

func probeStorage(ctx context.Context, store *sqlite.Store) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return store.CheckWriteAccess(ctx)
}
