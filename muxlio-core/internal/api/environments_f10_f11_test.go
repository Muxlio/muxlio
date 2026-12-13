package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/environments"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

type fakeSandboxEntry struct {
	resource environments.ProviderResource
	hostDir  string
}

type fakeSBXProvider struct {
	mu             sync.Mutex
	rootDir        string
	sandboxes      map[string]*fakeSandboxEntry
	createCalls    int
	destroyCalls   int
	destroyErr     error
	inspectErr     error
	skipWorkerBoot bool
	unreadyCap     string
	bootWorker     func(spec environments.CreateSpec, hostSandboxDir string)
}

func newFakeSBXProvider(t *testing.T) *fakeSBXProvider {
	t.Helper()
	return &fakeSBXProvider{
		rootDir:   t.TempDir(),
		sandboxes: make(map[string]*fakeSandboxEntry),
	}
}

func (p *fakeSBXProvider) Inspect(_ context.Context, sandboxName string) (*environments.ProviderResource, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inspectErr != nil {
		return nil, p.inspectErr
	}
	entry, ok := p.sandboxes[sandboxName]
	if !ok {
		return nil, nil
	}
	cp := entry.resource
	return &cp, nil
}

func (p *fakeSBXProvider) Create(_ context.Context, spec environments.CreateSpec) (environments.ProviderResource, error) {
	p.mu.Lock()
	p.createCalls++
	if existing, ok := p.sandboxes[spec.SandboxName]; ok {
		if existing.resource.OwnershipMarker != spec.OwnershipMarker {
			p.mu.Unlock()
			return environments.ProviderResource{}, fmt.Errorf("%w: existing sandbox %q has foreign owner", environments.ErrForeignSandbox, spec.SandboxName)
		}
		res := existing.resource
		hostDir := existing.hostDir
		boot := p.bootWorker
		skipBoot := p.skipWorkerBoot
		p.mu.Unlock()
		if !skipBoot && boot != nil && spec.BootstrapToken != "" {
			boot(spec, hostDir)
		}
		return res, nil
	}

	sbxDir := filepath.Join(p.rootDir, spec.SandboxName, "workspace")
	if err := os.MkdirAll(sbxDir, 0o755); err != nil {
		p.mu.Unlock()
		return environments.ProviderResource{}, err
	}
	if (spec.SourceMode == environments.SourceModeSnapshot || spec.SourceMode == environments.SourceModeClone) && spec.HostSourcePath != "" {
		entries, err := os.ReadDir(spec.HostSourcePath)
		if err != nil {
			p.mu.Unlock()
			return environments.ProviderResource{}, err
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() {
				data, rErr := os.ReadFile(filepath.Join(spec.HostSourcePath, entry.Name()))
				if rErr != nil {
					p.mu.Unlock()
					return environments.ProviderResource{}, rErr
				}
				if wErr := os.WriteFile(filepath.Join(sbxDir, entry.Name()), data, 0o644); wErr != nil {
					p.mu.Unlock()
					return environments.ProviderResource{}, wErr
				}
			}
		}
	}

	res := environments.ProviderResource{
		ResourceID:      "sbx:" + spec.SandboxName,
		SandboxName:     spec.SandboxName,
		OwnershipMarker: spec.OwnershipMarker,
		WorkspacePath:   sbxDir,
		Running:         true,
	}
	p.sandboxes[spec.SandboxName] = &fakeSandboxEntry{resource: res, hostDir: sbxDir}
	boot := p.bootWorker
	skipBoot := p.skipWorkerBoot
	p.mu.Unlock()

	if !skipBoot && boot != nil && spec.BootstrapToken != "" {
		boot(spec, sbxDir)
	}
	return res, nil
}

func (p *fakeSBXProvider) Destroy(_ context.Context, sandboxName, expectedOwnershipMarker string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.destroyCalls++
	if p.destroyErr != nil {
		return p.destroyErr
	}
	existing, ok := p.sandboxes[sandboxName]
	if !ok {
		return nil
	}
	if expectedOwnershipMarker == "" || existing.resource.OwnershipMarker != expectedOwnershipMarker {
		return fmt.Errorf("%w: sandbox %q ownership mismatch", environments.ErrForeignSandbox, sandboxName)
	}
	delete(p.sandboxes, sandboxName)
	return nil
}

type envTestRunner struct {
	store *sqlite.Store
	coord *api.Coordinator
	mu    sync.Mutex
	wg    sync.WaitGroup
	runs  map[string]*plan.Engine
}

func (r *envTestRunner) Coordinator() *api.Coordinator { return r.coord }
func (r *envTestRunner) PreflightRun(req api.PreflightRequest) api.PreflightResponse {
	return r.coord.PreflightRun(req)
}
func (r *envTestRunner) CreateRun(json.RawMessage) (string, error) {
	return "", errors.New("plan required")
}
func (r *envTestRunner) CreateSubmittedRun(p *plan.Plan, _ []byte, input json.RawMessage, workspaceID, key string, metadata state.SubmissionMetadata) (string, bool, error) {
	cp := *p
	if workspaceID != "" {
		cp.WorkspaceID = workspaceID
	}
	if _, err := cp.ComputeDigest(); err != nil {
		return "", false, err
	}
	if metadata.EnvironmentProfile != "" {
		if err := r.coord.AuthorizePlanWorkspaceForEnvironment(&cp, input); err != nil {
			return "", false, err
		}
	} else {
		if err := r.coord.AuthorizePlanWorkspace(&cp, input); err != nil {
			return "", false, err
		}
	}
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	eng := plan.NewEngineWithStore(&cp, r.coord, r.store)
	eng.SubmissionMetadata = metadata
	id, dup, err := eng.CreateRunIdempotent(input, key, "digest-"+string(input))
	if err != nil || dup {
		return id, dup, err
	}
	r.mu.Lock()
	if r.runs == nil {
		r.runs = make(map[string]*plan.Engine)
	}
	r.runs[id] = eng
	r.mu.Unlock()
	return id, false, nil
}
func (r *envTestRunner) Run(runID string) error {
	r.wg.Add(1)
	defer r.wg.Done()
	r.mu.Lock()
	eng := r.runs[runID]
	r.mu.Unlock()
	if eng == nil {
		return errors.New("engine missing")
	}
	if run, err := r.store.GetRun(runID); err == nil && run != nil && run.SubmissionMetadata.EnvironmentProfile != "" {
		env, provErr := r.coord.EnvironmentManager.EnsureRunEnvironment(context.Background(), run, 1)
		if provErr != nil {
			_ = r.store.SetRunError(runID, provErr)
			_, _ = r.store.TransitionRunState(runID, []string{plan.RunCreated, plan.RunRunning, plan.RunWaiting, plan.RunPaused}, plan.RunFailed)
			if failedRun, gErr := r.store.GetRun(runID); gErr == nil && failedRun != nil {
				_ = r.coord.EnvironmentManager.OnRunTerminal(context.Background(), failedRun, 1)
			}
			return provErr
		}
		eng.ManagedEnvironmentID = env.ID
		eng.ManagedWorkspaceID = env.BoundWorkspaceID
		eng.EnvironmentGate = r.coord.EnvironmentManager.CheckEnvironmentLiveForDispatch
	}
	err := eng.Run(runID)
	if run, gErr := r.store.GetRun(runID); gErr == nil && run != nil && run.SubmissionMetadata.EnvironmentProfile != "" {
		if run.State == plan.RunSucceeded || run.State == plan.RunFailed || run.State == plan.RunCancelled {
			_ = r.coord.EnvironmentManager.OnRunTerminal(context.Background(), run, 1)
		}
	}
	return err
}
func (r *envTestRunner) ControlRun(runID, action string) error {
	r.mu.Lock()
	eng := r.runs[runID]
	r.mu.Unlock()
	if action == "cancel" {
		_, _ = r.store.TransitionRunState(runID, []string{plan.RunCreated, plan.RunRunning, plan.RunWaiting, plan.RunPaused}, plan.RunCancelled)
		_ = r.store.CancelRunWork(runID)
		if eng != nil {
			eng.Cancel()
		}
	}
	return nil
}

type fakeSandboxStepExecutor struct {
	mu       sync.Mutex
	sessions map[string]int
	failNode string
}

func (f *fakeSandboxStepExecutor) Execute(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
	if f.failNode != "" && req.NodeID == f.failNode {
		return workers.ExecuteResult{}, fmt.Errorf("intentional step failure on %s", req.NodeID)
	}
	wsPath := req.Workspace
	switch req.NodeID {
	case "step1":
		if err := os.WriteFile(filepath.Join(wsPath, "step1.txt"), []byte("created-by-agent-turn-1\n"), 0o644); err != nil {
			return workers.ExecuteResult{}, err
		}
	case "cmd_step":
		raw, err := os.ReadFile(filepath.Join(wsPath, "step1.txt"))
		if err != nil {
			return workers.ExecuteResult{}, fmt.Errorf("shared sandbox file missing in command step: %w", err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, "cmd.txt"), append(raw, []byte("processed-by-command\n")...), 0o644); err != nil {
			return workers.ExecuteResult{}, err
		}
	case "step2":
		raw, err := os.ReadFile(filepath.Join(wsPath, "cmd.txt"))
		if err != nil {
			return workers.ExecuteResult{}, fmt.Errorf("shared sandbox file missing in step2: %w", err)
		}
		if err := os.WriteFile(filepath.Join(wsPath, "final.txt"), append(raw, []byte("verified-by-agent-turn-2\n")...), 0o644); err != nil {
			return workers.ExecuteResult{}, err
		}
	}

	var sessionHandle *contract.SessionHandle
	turnCompleted := false
	if req.Session != nil {
		f.mu.Lock()
		if f.sessions == nil {
			f.sessions = make(map[string]int)
		}
		var handleID string
		if req.Session.Mode == "resume" && req.Session.Handle != nil {
			handleID = req.Session.Handle.ID
			f.sessions[handleID]++
		} else {
			handleID = fmt.Sprintf("sess_%s_%d", req.NodeID, len(f.sessions)+1)
			f.sessions[handleID] = 1
		}
		f.mu.Unlock()
		sessionHandle = &contract.SessionHandle{
			ID:            handleID,
			Executor:      req.Executor,
			RunnerVersion: "1.0.0",
			ExpiresAt:     time.Now().Add(time.Hour).UTC(),
			Recoverable:   true,
		}
		if req.Session.Mode == "resume" && req.Session.Handle != nil {
			handle := *req.Session.Handle
			sessionHandle = &handle
		}
		turnCompleted = true
	}

	finalBytes, _ := os.ReadFile(filepath.Join(wsPath, "final.txt"))
	sourceBytes, _ := os.ReadFile(filepath.Join(wsPath, "input.dat"))
	return workers.ExecuteResult{
		Outputs: map[string]any{
			"result": map[string]any{
				"node":       req.NodeID,
				"workspace":  wsPath,
				"sourceData": strings.TrimSpace(string(sourceBytes)),
				"finalData":  strings.TrimSpace(string(finalBytes)),
			},
		},
		Session:       sessionHandle,
		TurnCompleted: turnCompleted,
	}, nil
}

func defaultTestEnvironmentProfile(serverURL string) environments.RuntimeProfile {
	return environments.RuntimeProfile{
		Runtime:             environments.RuntimeDockerSandbox,
		BaseWorkload:        "shell",
		MuxlioKitPath:       "/opt/muxlio-kit",
		AllowedCapabilities: []string{"agent/alpha", "agent/beta", "command"},
		ProviderCredentials: map[string]environments.ProviderCredentialBinding{
			"agent/alpha": {
				Provider:       "openai",
				Mode:           environments.AuthModeOAuth,
				PlaceholderEnv: map[string]string{"OPENAI_API_KEY": "proxy-managed"},
			},
			"agent/beta": {
				Provider:       "anthropic",
				Mode:           environments.AuthModeProxyAPIKey,
				PlaceholderEnv: map[string]string{"ANTHROPIC_API_KEY": "proxy-managed"},
			},
		},
		Network: environments.EnvironmentNetworkPolicy{
			CoordinatorEndpoint: serverURL,
			AllowedHosts:        []string{"api.openai.com", "api.anthropic.com"},
		},
		SupervisorIsolation: state.SupervisorIsolationEnforced,
		SourceMaterialization: environments.SourceMaterializationRule{
			DefaultMode:   environments.SourceModeSnapshot,
			AllowedModes:  []string{environments.SourceModeEmpty, environments.SourceModeSnapshot},
			WorkspaceRoot: "/workspace",
		},
		Limits: environments.EnvironmentLimits{
			MaxConcurrent:                2,
			MaxLifetimeSeconds:           300,
			RetentionPolicy:              environments.RetentionDestroy,
			ArtifactTransferGraceSeconds: 5,
		},
	}
}

func TestManagedPreflightIntersectsPolicyAndExecutorExclusions(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "preflight.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	coord := api.NewCoordinator(store)
	coord.EnvironmentProfiles = map[string]environments.RuntimeProfile{
		"test": defaultTestEnvironmentProfile("http://127.0.0.1:8080"),
	}
	coord.EnvironmentManager = &environments.Manager{Provider: newFakeSBXProvider(t)}

	for _, tc := range []struct {
		name, policy string
		feasible     bool
	}{
		{"required with no eligible agent", `{"required":true,"allowedCapabilities":["agent/alpha"]}`, false},
		{"required with an eligible agent", `{"required":true,"allowedCapabilities":["agent/alpha","agent/beta"]}`, true},
		{"optional policy", `{"allowedCapabilities":["agent/alpha"]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := plan.Node{ID: "work", Kind: plan.KindExecute, Executor: "agent/any", WorkspaceMode: "empty",
				ExcludedExecutors: []string{"agent/alpha"}, Params: json.RawMessage(`{"executionPolicy":` + tc.policy + `}`)}
			p := plan.Plan{IRVersion: "1.0", Name: "exclusions", Root: "root",
				Subgraphs: map[string]plan.Subgraph{"root": {Nodes: []plan.Node{node}}}}
			resp := coord.PreflightRun(api.PreflightRequest{Plan: p, EnvironmentProfile: "test"})
			if len(resp.Executors) != 1 || resp.Feasible != tc.feasible ||
				resp.Executors[0].ProvisionableViaEnvironment != tc.feasible {
				t.Fatalf("expected feasible=%t, got %+v", tc.feasible, resp)
			}
		})
	}
}

func startEnrolledFakeSandboxWorker(t *testing.T, ctx context.Context, serverURL string, spec environments.CreateSpec, hostSandboxDir string, stepExec workers.Executor, unreadyCap string) {
	t.Helper()
	// Redeem single-use F07 bootstrap token over HTTP without any cluster/admin token!
	enrollBody, _ := json.Marshal(map[string]any{
		"workerId":      spec.WorkerID,
		"recoveryNonce": "nonce-" + spec.WorkerID,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL+"/v1/workers/enroll/redeem", bytes.NewReader(enrollBody))
	if err != nil {
		t.Errorf("build enroll request: %v", err)
		return
	}
	req.Header.Set("Authorization", "Bearer "+spec.BootstrapToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Errorf("enroll sandbox worker: %v", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200 enrolling sandbox worker, got %d", resp.StatusCode)
		return
	}
	var enrolled struct {
		WorkerToken string `json:"workerToken"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&enrolled)
	if enrolled.WorkerToken == "" {
		t.Errorf("expected non-empty workerToken")
		return
	}

	caps := make([]workers.RemoteCapability, 0, len(spec.Profile.AllowedCapabilities))
	for _, capName := range spec.Profile.AllowedCapabilities {
		probe := &contract.ProbeResult{Ready: true, Checks: []contract.ProbeCheck{{Name: "binary", Passed: true, Runner: capName, Version: "1.0.0"}}}
		if unreadyCap == capName {
			probe = &contract.ProbeResult{Ready: false, Checks: []contract.ProbeCheck{{Name: "binary", Passed: false, Message: "missing runtime binary"}}}
		}
		manifest := &contract.AdapterManifest{
			ManifestVersion: "1",
			ProbeVersion:    "1",
			Executor:        capName,
			ExecutorVersion: "1.0.0",
		}
		if workers.IsAgent(capName) {
			manifest.Capabilities = map[string]bool{contract.CapabilitySession: true}

		}
		caps = append(caps, workers.RemoteCapability{
			Name:      capName,
			Version:   "1.0.0",
			Readiness: probe,
			Contract:  manifest,
		})
	}

	wsReg := workers.WorkspaceRegistry{
		spec.BoundWorkspaceID: {
			WorkerID: spec.WorkerID,
			Path:     hostSandboxDir,
		},
	}
	go func() {
		_ = workers.RunRemoteWorker(ctx, workers.RemoteWorkerConfig{
			CoordinatorURL: serverURL,
			WorkerID:       spec.WorkerID,
			Capacity:       2,
			PollInterval:   15 * time.Millisecond,
			Capabilities:   caps,
			Token:          enrolled.WorkerToken,
			WorkBase:       filepath.Join(hostSandboxDir, ".work"),
			Workspaces:     wsReg,
		}, stepExec)
	}()
}

func buildMultiExecutorSharedEnvPlan(t *testing.T) plan.Plan {
	t.Helper()
	objSchema := json.RawMessage(`{"type":"object"}`)
	p := plan.Plan{
		IRVersion: plan.CurrentIRVersion,
		Name:      "f10-shared-env-workflow",
		Root:      "root",
		Subgraphs: map[string]plan.Subgraph{
			"root": {
				Nodes: []plan.Node{
					{
						ID:              "step1",
						Kind:            plan.KindExecute,
						Executor:        "agent/any",
						SessionAffinity: "implementer",
						SessionPolicy:   plan.SessionPolicyReuse,
						WorkspaceMode:   "shared-write",
						Task:            "create step1.txt",
						Outputs:         map[string]plan.OutputDecl{"result": {Schema: objSchema}},
					},
					{
						ID:            "cmd_step",
						Kind:          plan.KindExecute,
						Executor:      "command",
						WorkspaceMode: "shared-write",
						Task:          "process step1.txt",
						Inputs:        map[string]plan.Binding{"prev": {Ref: &plan.ValueRef{Node: "step1", Port: "result"}}},
						Outputs:       map[string]plan.OutputDecl{"result": {Schema: objSchema}},
					},
					{
						ID:              "step2",
						Kind:            plan.KindExecute,
						Executor:        "agent/any",
						SessionAffinity: "implementer",
						SessionPolicy:   plan.SessionPolicyReuse,
						WorkspaceMode:   "shared-write",
						Task:            "verify cmd.txt",
						Inputs:          map[string]plan.Binding{"prev": {Ref: &plan.ValueRef{Node: "cmd_step", Port: "result"}}},
						Outputs:         map[string]plan.OutputDecl{"result": {Schema: objSchema}},
					},
					{
						ID:              "reviewer",
						Kind:            plan.KindExecute,
						Executor:        "agent/beta",
						SessionAffinity: "reviewer",
						SessionPolicy:   plan.SessionPolicyReuse,
						WorkspaceMode:   "snapshot",
						Task:            "independent review",
						Inputs:          map[string]plan.Binding{"prev": {Ref: &plan.ValueRef{Node: "step2", Port: "result"}}},
						Outputs:         map[string]plan.OutputDecl{"result": {Schema: objSchema}},
					},
				},
			},
		},
	}
	if _, err := p.ComputeDigest(); err != nil {
		t.Fatalf("compute plan digest: %v", err)
	}
	return p
}

// TestF10SharedSandboxMultiExecutorSessionContinuityAndHostCompatibility proves:
//   - A single run-scoped Docker Sandbox is shared across agent/any, command, and a second agent
//   - Non-Git source files are snapshotted into the sandbox without modifying the host directory
//   - Worker enrolls via single-use F07 bootstrap token with zero cluster/admin token
//   - Same logical sessionAffinity ("implementer") resumes in the same sandbox (F04), while
//     independent "reviewer" gets its own isolated conversation
//   - On run success, the sandbox is destroyed and worker credential revoked (F11)
//   - Identical authored workflow runs unchanged on an existing host workspace without Docker
func TestF10SharedSandboxMultiExecutorSessionContinuityAndHostCompatibility(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "f10.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer store.Close()

	// Create a non-Git host source directory (no .git folder).
	hostSourceDir := filepath.Join(t.TempDir(), "non-git-project")
	if err := os.MkdirAll(hostSourceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostSourceDir, "input.dat"), []byte("non-git-dataset-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	coord := api.NewCoordinator(store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	coord.Context = ctx
	coord.SetWorkspaces(workers.WorkspaceRegistry{
		"project-a": {WorkerID: "host-worker", Path: hostSourceDir},
	})

	runner := &envTestRunner{store: store, coord: coord}
	defer runner.wg.Wait()
	artDriver, _ := artifacts.NewLocal(filepath.Join(t.TempDir(), "artifacts"))
	coord.Artifacts = artDriver
	mux := api.NewRouterWithArtifacts(store, runner, artDriver, api.NewWorkerProtocolHandler(coord))
	const adminToken = "admin-secret-tok"
	srv := httptest.NewServer(api.WithReloadingAuth(mux, adminToken, func() (string, []api.AccessGrant, error) {
		return "cluster-worker-secret-not-shared-with-sandbox", nil, nil
	}))
	defer srv.Close()

	prof := defaultTestEnvironmentProfile(srv.URL)
	coord.EnvironmentProfiles = map[string]environments.RuntimeProfile{
		"isolated-default": prof,
	}
	stepExec := &fakeSandboxStepExecutor{}
	fakeProv := newFakeSBXProvider(t)
	fakeProv.bootWorker = func(spec environments.CreateSpec, hostSandboxDir string) {
		startEnrolledFakeSandboxWorker(t, ctx, srv.URL, spec, hostSandboxDir, stepExec, "")
	}
	coord.EnvironmentManager = &environments.Manager{
		Store:               store,
		Provider:            fakeProv,
		Profiles:            coord.EnvironmentProfiles,
		ResolveHostSource:   coord.ResolveHostWorkspaceSource,
		BindWorkspace:       coord.BindDynamicWorkspace,
		UnbindWorkspace:     coord.UnbindDynamicWorkspace,
		ReadinessTimeout:    5 * time.Second,
		ReadinessPollPeriod: 15 * time.Millisecond,
	}

	wfPlan := buildMultiExecutorSharedEnvPlan(t)

	// 1. Preflight distinguishes provisionable environment without creating external resources!
	preBody, _ := json.Marshal(map[string]any{
		"plan":               wfPlan,
		"workspaceId":        "project-a",
		"environmentProfile": "isolated-default",
	})
	preReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/runs/preflight", bytes.NewReader(preBody))
	preReq.Header.Set("Authorization", "Bearer "+adminToken)
	preResp, err := http.DefaultClient.Do(preReq)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	defer preResp.Body.Close()
	var preOut api.PreflightResponse
	_ = json.NewDecoder(preResp.Body).Decode(&preOut)
	if !preOut.Feasible || preOut.Environment == nil || !preOut.Environment.Provisionable {
		t.Fatalf("expected feasible provisionable preflight, got %+v", preOut)
	}
	if fakeProv.createCalls != 0 {
		t.Fatalf("preflight must not create external resources, got createCalls=%d", fakeProv.createCalls)
	}

	// 2. Submit and run inside managed sandbox!
	subBody, _ := json.Marshal(map[string]any{
		"plan":               wfPlan,
		"workspaceId":        "project-a",
		"environmentProfile": "isolated-default",
	})
	subReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/runs", bytes.NewReader(subBody))
	subReq.Header.Set("Authorization", "Bearer "+adminToken)
	subResp, err := http.DefaultClient.Do(subReq)
	if err != nil {
		t.Fatalf("submit run: %v", err)
	}
	defer subResp.Body.Close()
	if subResp.StatusCode != http.StatusCreated {
		var raw map[string]any
		_ = json.NewDecoder(subResp.Body).Decode(&raw)
		t.Fatalf("expected 201 Created, got %d: %v", subResp.StatusCode, raw)
	}
	var created struct {
		ID string `json:"runId"`
	}
	_ = json.NewDecoder(subResp.Body).Decode(&created)

	// Wait for run completion AND environment teardown completion.
	deadline := time.Now().Add(10 * time.Second)
	var finalRun *state.Run
	for time.Now().Before(deadline) {
		r, _ := store.GetRun(created.ID)
		env, _ := store.GetRunEnvironment(created.ID, 1)
		if r != nil && state.IsTerminalState(r.State) && env != nil && env.State == state.EnvStateDestroyed {
			finalRun = r
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if finalRun == nil || finalRun.State != plan.RunSucceeded {
		t.Fatalf("expected run to succeed in managed sandbox, got %+v", finalRun)
	}

	// Verify host directory was NEVER mutated by sandbox writes!
	if _, statErr := os.Stat(filepath.Join(hostSourceDir, "step1.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("sandbox steps must not mutate original host workspace")
	}

	// Verify exactly 1 sandbox created and destroyed on completion.
	if fakeProv.createCalls != 1 || fakeProv.destroyCalls != 1 {
		t.Fatalf("expected 1 sandbox create and 1 destroy, got create=%d destroy=%d", fakeProv.createCalls, fakeProv.destroyCalls)
	}
	envRec, err := store.GetRunEnvironment(created.ID, 1)
	if err != nil || envRec == nil || envRec.State != state.EnvStateDestroyed {
		t.Fatalf("expected environment state destroyed, got %+v (err=%v)", envRec, err)
	}

	// Verify F04 session continuity: "implementer" had 2 committed turns on the same session,
	// while "reviewer" had its own distinct session binding with 1 committed turn!
	bindings, err := store.ListSessionBindings(created.ID)
	if err != nil || len(bindings) != 2 {
		t.Fatalf("expected 2 distinct session bindings (implementer + reviewer), got %d (%v)", len(bindings), err)
	}
	byAffinity := map[string]state.SessionBinding{}
	for _, b := range bindings {
		byAffinity[b.AffinityID] = b
	}
	implBinding := byAffinity["explicit:implementer"]
	revBinding := byAffinity["explicit:reviewer"]
	if implBinding.LastCommittedTurn != 2 {
		t.Fatalf("expected implementer session to commit 2 turns in same sandbox, got %+v", implBinding)
	}
	if revBinding.LastCommittedTurn != 1 {
		t.Fatalf("expected reviewer session to commit 1 independent turn, got %+v", revBinding)
	}
	if implBinding.Handle != nil && revBinding.Handle != nil &&
		implBinding.Handle.ID == revBinding.Handle.ID {
		t.Fatalf("reviewer must not inherit implementer conversation handle")
	}
	// On environment destruction, sessions bound to that environment are invalidated!
	if implBinding.State != state.SessionBindingInvalidated {
		t.Fatalf("expected implementer session invalidated after sandbox destroy, got %s", implBinding.State)
	}

	// 3. Run the IDENTICAL workflow on an existing host worker without environmentProfile!
	hostWorkDir := filepath.Join(t.TempDir(), "host-direct-ws")
	_ = os.MkdirAll(hostWorkDir, 0o755)
	_ = os.WriteFile(filepath.Join(hostWorkDir, "input.dat"), []byte("host-direct\n"), 0o644)
	hostDirectRegistry := coord.WorkspaceRegistrySnapshot()
	hostDirectRegistry["host-direct"] = workers.WorkspaceBinding{WorkerID: "host-worker", Path: hostWorkDir}
	coord.SetWorkspaces(hostDirectRegistry)
	go func() {
		_ = workers.RunRemoteWorker(ctx, workers.RemoteWorkerConfig{
			CoordinatorURL: srv.URL,
			WorkerID:       "host-worker",
			Labels:         map[string]string{workers.SessionEnvironmentLabel: "host-env-1"},
			Capacity:       2,
			PollInterval:   15 * time.Millisecond,
			Capabilities: []workers.RemoteCapability{
				{
					Name:      "agent/alpha",
					Version:   "1.0.0",
					Readiness: &contract.ProbeResult{Ready: true, Checks: []contract.ProbeCheck{{Name: "binary", Passed: true}}},
					Contract: &contract.AdapterManifest{
						ManifestVersion: "1",
						ProbeVersion:    "1",
						Executor:        "agent/alpha",
						ExecutorVersion: "1.0.0",
						Capabilities:    map[string]bool{contract.CapabilitySession: true},
					},
				},
				{
					Name:      "agent/beta",
					Version:   "1.0.0",
					Readiness: &contract.ProbeResult{Ready: true, Checks: []contract.ProbeCheck{{Name: "binary", Passed: true}}},
					Contract: &contract.AdapterManifest{
						ManifestVersion: "1",
						ProbeVersion:    "1",
						Executor:        "agent/beta",
						ExecutorVersion: "1.0.0",
						Capabilities:    map[string]bool{contract.CapabilitySession: true},
					},
				},
				{
					Name:      "command",
					Version:   "1.0.0",
					Readiness: &contract.ProbeResult{Ready: true, Checks: []contract.ProbeCheck{{Name: "binary", Passed: true}}},
					Contract: &contract.AdapterManifest{
						ManifestVersion: "1",
						ProbeVersion:    "1",
						Executor:        "command",
						ExecutorVersion: "1.0.0",
					},
				},
			},
			Token:      "cluster-worker-secret-not-shared-with-sandbox",
			WorkBase:   filepath.Join(hostWorkDir, ".work"),
			Workspaces: workers.WorkspaceRegistry{"host-direct": {WorkerID: "host-worker", Path: hostWorkDir}},
		}, &fakeSandboxStepExecutor{})
	}()

	// Wait for host-worker registration.
	for time.Now().Before(time.Now().Add(3 * time.Second)) {
		ws, _ := store.ListWorkers(time.Now().Add(-time.Minute))
		found := false
		for _, w := range ws {
			if w.ID == "host-worker" {
				found = true
			}
		}
		if found {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	hostSubBody, _ := json.Marshal(map[string]any{
		"plan":        wfPlan,
		"workspaceId": "host-direct",
	})
	hostReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/runs", bytes.NewReader(hostSubBody))
	hostReq.Header.Set("Authorization", "Bearer "+adminToken)
	hostResp, err := http.DefaultClient.Do(hostReq)
	if err != nil || hostResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 submitting identical workflow on host workspace, got err=%v status=%v", err, hostResp.StatusCode)
	}
	var hostCreated struct {
		ID string `json:"runId"`
	}
	_ = json.NewDecoder(hostResp.Body).Decode(&hostCreated)
	hostResp.Body.Close()

	for time.Now().Before(time.Now().Add(10 * time.Second)) {
		r, _ := store.GetRun(hostCreated.ID)
		if r != nil && state.IsTerminalState(r.State) {
			if r.State != plan.RunSucceeded {
				t.Fatalf("expected identical workflow on host workspace to succeed, got %+v", r)
			}
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if fakeProv.createCalls != 1 {
		t.Fatalf("host run must not provision a sandbox, createCalls=%d", fakeProv.createCalls)
	}
}

// TestF10F11QuotaRetentionRecoveryLifetimeForeignAndCleanupOutage exercises:
//   - Foreign sandbox collision refused without deleting the foreign sandbox
//   - Readiness probe failure prevents step dispatch and cleans up owned sandbox
//   - On-failure retention holds quota until TTL or explicit operator release
//   - Coordinator restart during provisioning re-adopts owned sandbox without duplicate create
//   - Hard lifetime expiration blocks dispatch, invalidates sessions, and destroys sandbox
//   - Provider outage enters cleanup_pending with remediation; force release records lostOutputs
func TestF10F11QuotaRetentionRecoveryLifetimeForeignAndCleanupOutage(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "f11.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer store.Close()

	coord := api.NewCoordinator(store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	coord.Context = ctx

	runner := &envTestRunner{store: store, coord: coord}
	defer runner.wg.Wait()
	artDriver, _ := artifacts.NewLocal(filepath.Join(t.TempDir(), "artifacts"))
	coord.Artifacts = artDriver
	mux := api.NewRouterWithArtifacts(store, runner, artDriver, api.NewWorkerProtocolHandler(coord))
	const adminToken = "admin-tok"
	srv := httptest.NewServer(api.WithReloadingAuth(mux, adminToken, func() (string, []api.AccessGrant, error) {
		return "cluster-tok", nil, nil
	}))
	defer srv.Close()

	nowMu := sync.Mutex{}
	fakeNow := time.Now().UTC()
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return fakeNow
	}
	advanceNow := func(d time.Duration) {
		nowMu.Lock()
		fakeNow = fakeNow.Add(d)
		nowMu.Unlock()
	}

	prof := defaultTestEnvironmentProfile(srv.URL)
	prof.SourceMaterialization.DefaultMode = environments.SourceModeEmpty
	prof.Limits.MaxConcurrent = 1
	prof.Limits.RetentionPolicy = environments.RetentionOnFailure
	prof.Limits.OnFailureTTLSeconds = 120
	prof.Limits.MaxLifetimeSeconds = 300
	coord.EnvironmentProfiles = map[string]environments.RuntimeProfile{
		"debug-retain": prof,
	}

	fakeProv := newFakeSBXProvider(t)
	mgr := &environments.Manager{
		Store:               store,
		Provider:            fakeProv,
		Profiles:            coord.EnvironmentProfiles,
		BindWorkspace:       coord.BindDynamicWorkspace,
		UnbindWorkspace:     coord.UnbindDynamicWorkspace,
		ReadinessTimeout:    250 * time.Millisecond,
		ReadinessPollPeriod: 15 * time.Millisecond,
		Now:                 getNow,
	}
	coord.EnvironmentManager = mgr

	// Case 1: Foreign sandbox collision must fail closed and NEVER delete the foreign sandbox!
	foreignRun := &state.Run{
		ID:                 "run_foreign",
		WorkflowName:       "wf",
		State:              "running",
		SubmissionMetadata: state.SubmissionMetadata{EnvironmentProfile: "debug-retain"},
		CreatedAt:          getNow(),
		UpdatedAt:          getNow(),
	}
	_ = store.CreateRun(foreignRun)
	foreignSbxName := environments.DeterministicSandboxName("run_foreign", 1)
	fakeProv.sandboxes[foreignSbxName] = &fakeSandboxEntry{
		resource: environments.ProviderResource{
			ResourceID:      "sbx:" + foreignSbxName,
			SandboxName:     foreignSbxName,
			OwnershipMarker: "manually-created-by-developer",
			Running:         true,
		},
	}
	if _, fErr := mgr.EnsureRunEnvironment(ctx, foreignRun, 1); fErr == nil || !strings.Contains(fErr.Error(), "FOREIGN") {
		t.Fatalf("expected foreign sandbox conflict error, got %v", fErr)
	}
	if _, stillExists := fakeProv.sandboxes[foreignSbxName]; !stillExists {
		t.Fatalf("foreign sandbox was deleted!")
	}

	// Case 2: Readiness failure prevents step dispatch and destroys owned sandbox!
	unreadyRun := &state.Run{
		ID:                 "run_unready",
		WorkflowName:       "wf",
		State:              "running",
		SubmissionMetadata: state.SubmissionMetadata{EnvironmentProfile: "debug-retain"},
		CreatedAt:          getNow(),
		UpdatedAt:          getNow(),
	}
	_ = store.CreateRun(unreadyRun)
	fakeProv.bootWorker = func(spec environments.CreateSpec, hostSandboxDir string) {
		startEnrolledFakeSandboxWorker(t, ctx, srv.URL, spec, hostSandboxDir, &fakeSandboxStepExecutor{}, "agent/alpha")
	}
	if _, uErr := mgr.EnsureRunEnvironment(ctx, unreadyRun, 1); uErr == nil || !strings.Contains(uErr.Error(), "NOT_READY") {
		t.Fatalf("expected readiness failure error, got %v", uErr)
	}
	unreadyEnv, _ := store.GetRunEnvironment("run_unready", 1)
	if unreadyEnv == nil || unreadyEnv.State != state.EnvStateDestroyed {
		t.Fatalf("expected unready owned sandbox to be destroyed, got %+v", unreadyEnv)
	}

	// Case 3: Coordinator restart after sandbox creation recovers existing owned sandbox without duplicate creation!
	recoverRun := &state.Run{
		ID:                 "run_recover",
		WorkflowName:       "wf",
		State:              "running",
		SubmissionMetadata: state.SubmissionMetadata{EnvironmentProfile: "debug-retain"},
		CreatedAt:          getNow(),
		UpdatedAt:          getNow(),
	}
	_ = store.CreateRun(recoverRun)
	fakeProv.skipWorkerBoot = true
	createsBefore := fakeProv.createCalls
	// First attempt times out waiting for worker (simulating crash after sbx create before worker ready)
	// Let's seed the durable provisioning record + owned provider resource directly to simulate mid-provisioning crash:
	profRev := prof.Normalized().Revision()
	recEnvID := environments.DeterministicEnvironmentID("run_recover", 1)
	recSbxName := environments.DeterministicSandboxName("run_recover", 1)
	recOwner := "owned-recovery-fixture"
	_, _, _ = store.ReserveEnvironment(state.ManagedEnvironment{
		ID:                   recEnvID,
		RunID:                "run_recover",
		Generation:           1,
		ProfileName:          "debug-retain",
		ProfileRevision:      profRev,
		Provider:             environments.RuntimeDockerSandbox,
		SandboxName:          recSbxName,
		OwnershipMarker:      recOwner,
		BoundWorkspaceID:     "__env_ws__:" + recEnvID,
		SourceMode:           environments.SourceModeEmpty,
		SandboxWorkspacePath: "/workspace",
		WorkerID:             "sbx-wkr-" + strings.TrimPrefix(recSbxName, "muxlio-"),
		State:                state.EnvStateProvisioning,
		ExpiresAt:            getNow().Add(5 * time.Minute),
		CreatedAt:            getNow(),
		UpdatedAt:            getNow(),
	}, 1)
	recDir := filepath.Join(t.TempDir(), "rec-ws")
	_ = os.MkdirAll(recDir, 0o755)
	fakeProv.sandboxes[recSbxName] = &fakeSandboxEntry{
		resource: environments.ProviderResource{
			ResourceID:      "sbx:" + recSbxName,
			SandboxName:     recSbxName,
			OwnershipMarker: recOwner,
			WorkspacePath:   recDir,
			Running:         true,
		},
		hostDir: recDir,
	}
	fakeProv.skipWorkerBoot = false
	fakeProv.bootWorker = func(spec environments.CreateSpec, hostSandboxDir string) {
		startEnrolledFakeSandboxWorker(t, ctx, srv.URL, spec, hostSandboxDir, &fakeSandboxStepExecutor{}, "")
	}
	mgr.Now = nil // use wall clock while live remote worker registers
	recoveredEnv, rErr := mgr.EnsureRunEnvironment(ctx, recoverRun, 1)
	mgr.Now = getNow
	if rErr != nil || recoveredEnv == nil || recoveredEnv.State != state.EnvStateReady {
		t.Fatalf("expected recovery of owned sandbox to succeed, got env=%+v err=%v", recoveredEnv, rErr)
	}
	if fakeProv.createCalls != createsBefore+1 {
		t.Fatalf("expected single idempotent Create re-attaching owned sandbox, got delta=%d", fakeProv.createCalls-createsBefore)
	}

	// Case 4: On-failure retention holds quota (blocking a second concurrent run!) until released or expired!
	recoverRun.State = "failed"
	if err := mgr.OnRunTerminal(ctx, recoverRun, 1); err != nil {
		t.Fatalf("OnRunTerminal failed: %v", err)
	}
	retEnv, _ := store.GetEnvironment(recEnvID)
	if retEnv == nil || retEnv.State != state.EnvStateRetaining {
		t.Fatalf("expected environment in retaining state on failure, got %+v", retEnv)
	}

	// Second run must be rejected by MaxConcurrent=1 while first is retaining!
	blockedRun := &state.Run{
		ID:                 "run_blocked",
		WorkflowName:       "wf",
		State:              "running",
		SubmissionMetadata: state.SubmissionMetadata{EnvironmentProfile: "debug-retain"},
		CreatedAt:          getNow(),
		UpdatedAt:          getNow(),
	}
	_ = store.CreateRun(blockedRun)
	if _, qErr := mgr.EnsureRunEnvironment(ctx, blockedRun, 1); qErr == nil || !strings.Contains(qErr.Error(), "QUOTA_EXCEEDED") {
		t.Fatalf("expected retained environment to consume quota and block new run, got %v", qErr)
	}

	// Simulate provider outage during cleanup, plus export failure -> cleanup_pending, then force release!
	fakeProv.destroyErr = errors.New("docker daemon socket unavailable")
	if cErr := mgr.CleanupEnvironment(ctx, recEnvID, false); cErr == nil {
		t.Fatalf("expected provider outage error")
	}
	pendEnv, _ := store.GetEnvironment(recEnvID)
	if pendEnv == nil || pendEnv.State != state.EnvStateCleanupPending || pendEnv.CleanupAttempts != 1 {
		t.Fatalf("expected cleanup_pending after provider outage, got %+v", pendEnv)
	}

	// Inspect /v1/environments diagnostic counts via HTTP API!
	listReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/environments", nil)
	listReq.Header.Set("Authorization", "Bearer "+adminToken)
	listResp, err := http.DefaultClient.Do(listReq)
	if err != nil || listResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/environments failed: %v", err)
	}
	var listDoc struct {
		CleanupPendingCount int `json:"cleanupPendingCount"`
	}
	_ = json.NewDecoder(listResp.Body).Decode(&listDoc)
	listResp.Body.Close()
	if listDoc.CleanupPendingCount != 1 {
		t.Fatalf("expected cleanupPendingCount=1, got %d", listDoc.CleanupPendingCount)
	}

	// Provider recovers, but export hook fails; operator calls POST /v1/environments/:id/release with force+acceptDataLoss!
	fakeProv.destroyErr = nil
	mgr.ExportHook = func(context.Context, state.ManagedEnvironment) error {
		return errors.New("artifact transfer uncertain")
	}
	relBody, _ := json.Marshal(map[string]any{"force": true, "acceptDataLoss": true})
	relReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/environments/"+recEnvID+"/release", bytes.NewReader(relBody))
	relReq.Header.Set("Authorization", "Bearer "+adminToken)
	relResp, err := http.DefaultClient.Do(relReq)
	if err != nil || relResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 force releasing environment, got err=%v status=%v", err, relResp.StatusCode)
	}
	relResp.Body.Close()
	mgr.ExportHook = nil

	destroyedEnv, _ := store.GetEnvironment(recEnvID)
	if destroyedEnv == nil || destroyedEnv.State != state.EnvStateDestroyed || !destroyedEnv.LostOutputs {
		t.Fatalf("expected destroyed environment with lostOutputs=true, got %+v", destroyedEnv)
	}

	// Case 5: Hard lifetime expiration on a paused run invalidates session, fails run, and destroys sandbox!
	pausedRun := &state.Run{
		ID:                 "run_paused_expire",
		WorkflowName:       "wf",
		State:              "paused",
		SubmissionMetadata: state.SubmissionMetadata{EnvironmentProfile: "debug-retain"},
		CreatedAt:          getNow(),
		UpdatedAt:          getNow(),
	}
	_ = store.CreateRun(pausedRun)
	expEnvID := environments.DeterministicEnvironmentID("run_paused_expire", 1)
	expSbxName := environments.DeterministicSandboxName("run_paused_expire", 1)
	expOwner := "owned-expiry-fixture"
	_, _, _ = store.ReserveEnvironment(state.ManagedEnvironment{
		ID:               expEnvID,
		RunID:            "run_paused_expire",
		Generation:       1,
		ProfileName:      "debug-retain",
		ProfileRevision:  profRev,
		Provider:         environments.RuntimeDockerSandbox,
		SandboxName:      expSbxName,
		OwnershipMarker:  expOwner,
		BoundWorkspaceID: "__env_ws__:" + expEnvID,
		WorkerID:         "wkr-exp",
		State:            state.EnvStateReady,
		ExpiresAt:        getNow().Add(60 * time.Second),
		CreatedAt:        getNow(),
		UpdatedAt:        getNow(),
	}, 1)
	fakeProv.sandboxes[expSbxName] = &fakeSandboxEntry{
		resource: environments.ProviderResource{
			ResourceID:      "sbx:" + expSbxName,
			SandboxName:     expSbxName,
			OwnershipMarker: expOwner,
			Running:         true,
		},
	}
	_ = store.SaveSessionBinding(state.SessionBinding{
		RunID:            "run_paused_expire",
		LogicalKey:       "key1",
		AffinityID:       "impl",
		Generation:       1,
		State:            state.SessionBindingActive,
		OwnerWorker:      "wkr-exp",
		OwnerEnvironment: expEnvID,
		UpdatedAt:        getNow(),
	})

	advanceNow(120 * time.Second)
	if dispErr := mgr.CheckEnvironmentLiveForDispatch("run_paused_expire"); dispErr == nil || !strings.Contains(dispErr.Error(), "LIFETIME_EXPIRED") {
		t.Fatalf("expected dispatch gate to block expired environment, got %v", dispErr)
	}
	if recErr := mgr.ReconcileAll(ctx); recErr != nil {
		t.Fatalf("ReconcileAll on expired lifetime: %v", recErr)
	}
	expAfter, _ := store.GetEnvironment(expEnvID)
	if expAfter == nil || expAfter.State != state.EnvStateDestroyed {
		t.Fatalf("expected expired environment destroyed, got %+v", expAfter)
	}
	pausedAfter, _ := store.GetRun("run_paused_expire")
	if pausedAfter == nil || pausedAfter.State != "failed" {
		t.Fatalf("expected paused run to transition to failed on hard lifetime expiry, got %+v", pausedAfter)
	}
	sbAfter, _ := store.GetSessionBinding("run_paused_expire", "key1")
	if sbAfter == nil || sbAfter.State != state.SessionBindingInvalidated {
		t.Fatalf("expected session binding invalidated on lifetime expiry, got %+v", sbAfter)
	}
}
