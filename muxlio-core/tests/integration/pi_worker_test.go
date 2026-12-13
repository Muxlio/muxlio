package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/accounting"
	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

// Exercise agent/pi through the real worker ScriptExecutor and SQLite attempt
// persistence. A fake Pi speaks deterministic RPC; no provider credentials.
func TestPiWorkerEndToEnd(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	adaptersRoot := filepath.Join(root, "muxlio-adapters")
	adapterDir := t.TempDir()
	buildPiIntegrationAdapter(t, adaptersRoot, adapterDir, "agent-pi")
	buildPiIntegrationAdapter(t, adaptersRoot, adapterDir, "command")
	binDir := t.TempDir()
	piPkg := filepath.Join(root, "muxlio-adapters", "cmd", "agent-pi")
	piTestBin := filepath.Join(binDir, "pi-fixture.test")
	buildTest := exec.Command("go", "test", "-c", "-o", piTestBin, ".")
	buildTest.Dir = piPkg
	if out, err := buildTest.CombinedOutput(); err != nil {
		t.Fatalf("build pi fixture test binary: %v\n%s", err, out)
	}
	fixture, err := filepath.Abs(filepath.Join(piPkg, "testdata", "pi-1.0.0-recovery.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	piCLI := filepath.Join(binDir, "pi")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = --version ]; then echo 1.0.0; exit 0; fi
exec %q -test.run=^TestPiFixtureProcess$ -- worker %q
`, piTestBin, fixture)
	workspace := t.TempDir()
	workBase := filepath.Join(t.TempDir(), "work")
	executor := workers.NewScriptExecutor(adapterDir, workBase)
	executor.Workspace = workspace
	executor.AgentHome = workspace
	allow := true
	auth := &contract.AuthorizationPolicy{
		Mode: "trusted", AllowedTools: []string{"*"}, AllowedCommands: []string{"*"},
		WorkspaceWrite: true, Network: "allowed", Isolation: "native",
	}
	executor.Executors = map[string]workers.ExecutorConfig{
		"agent/pi": {Allow: &allow, Authorization: auth},
		"command":  {Allow: &allow},
	}
	t.Setenv("PATH", binDir)

	p := &plan.Plan{
		IRVersion: "1.0", Name: "pi-worker", Root: "root",
		Subgraphs: map[string]plan.Subgraph{
			"root": {Nodes: []plan.Node{
				{ID: "pi", Kind: plan.KindExecute, Executor: "agent/pi", Task: "Write the fixture result.",
					Outputs: map[string]plan.OutputDecl{"result": {Path: "result.txt", Mime: "text/plain"}}},
				{ID: "cmd", Kind: plan.KindExecute, Executor: "command",
					Params: json.RawMessage(`{"program":"/usr/bin/true","onNonZero":"return"}`)},
			}, Output: map[string]plan.Binding{
				"ok":     {Ref: &plan.ValueRef{Node: "cmd", Port: "passed"}},
				"result": {Ref: &plan.ValueRef{Node: "pi", Port: "result"}},
			}},
		},
	}
	dbPath := filepath.Join(t.TempDir(), "pi.db")
	store, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	manifest, err := executor.Descriptor("agent/pi")
	if err != nil {
		t.Fatal(err)
	}
	probe := func(wantReady bool, evidence string) {
		t.Helper()
		readiness := executor.Probe(t.Context(), "agent/pi")
		if err := store.RegisterWorker(state.Worker{ID: "fixture", Capacity: 2, LastSeen: time.Now(), Capabilities: []state.WorkerCapability{
			{Name: "agent/pi", Version: manifest.ExecutorVersion, Contract: manifest, Readiness: &readiness},
			{Name: "command"},
		}}); err != nil {
			t.Fatal(err)
		}
		preflight := api.PreflightRun(p, nil, store)
		raw, err := json.Marshal(preflight.Executors)
		if err != nil || preflight.Feasible != wantReady || !strings.Contains(string(raw), evidence) {
			t.Fatalf("preflight ready=%v want=%v evidence=%q: %+v", preflight.Feasible, wantReady, evidence, preflight)
		}
	}
	probe(false, "executable is missing")
	if err := os.WriteFile(piCLI, []byte("#!/bin/sh\necho 9.0.0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	probe(false, "Unsupported Pi runner version")
	if err := os.WriteFile(piCLI, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	probe(true, "authentication, and quota unverified")
	for _, capability := range []string{"cancel", "remoteTask", "typedResult"} {
		result, err := executor.Execute(workers.ExecuteRequest{Context: t.Context(), Executor: "agent/pi",
			RequiredCapabilities: map[string]string{capability: "1"}})
		if !strings.Contains(fmt.Sprint(err), capability) || result.WorkerStartedAt != nil {
			t.Fatalf("unsupported %s: result=%+v error=%v", capability, result, err)
		}
	}
	driver := artifacts.New()
	router := api.NewRouterWithArtifacts(store, nil, driver)
	withArtifacts := workers.ArtifactTransferExecutor{Inner: executor, WorkBase: workBase,
		Client: artifacts.Client{BaseURL: "http://coordinator", HTTP: &http.Client{Transport: telemetryTransport{router}}}}
	engine := plan.NewEngineWithStore(p, withArtifacts, store)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	engine.Context = ctx
	id, err := engine.CreateRun(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Run(id); err != nil {
		t.Fatal(err)
	}
	run, err := store.GetRun(id)
	if err != nil || run.State != "succeeded" {
		t.Fatalf("run = %+v, error=%v", run, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	router = api.NewRouterWithArtifacts(reopened, nil, driver)
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest("GET", path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, response.Code, response.Body)
		}
		return response
	}
	runPath := "/v1/runs/" + id
	response := get(runPath + "/attempts")
	var body struct {
		Attempts []state.ExecutionAttempt `json:"attempts"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != 200 || len(body.Attempts) != 2 {
		t.Fatalf("attempts: status=%d len=%d err=%v", response.Code, len(body.Attempts), err)
	}
	var piAttempt *state.ExecutionAttempt
	for i := range body.Attempts {
		if body.Attempts[i].Executor == "agent/pi" {
			piAttempt = &body.Attempts[i]
		}
	}
	if piAttempt == nil || piAttempt.State != "succeeded" || piAttempt.Accounting == nil || !piAttempt.Accounting.Final {
		t.Fatalf("pi attempt: %+v", piAttempt)
	}
	if piAttempt.Result == nil || piAttempt.Result.Outputs == nil {
		t.Fatalf("pi attempt result missing: %+v", piAttempt)
	}
	text, _ := piAttempt.Result.Outputs["_text"].(map[string]any)
	if value, _ := text["data"].(string); !strings.Contains(value, "Recovered") {
		t.Fatalf("pi terminal text missing: %+v", piAttempt.Result.Outputs)
	}
	var summary struct {
		Overview struct {
			Accounting accounting.AccountingSummary `json:"accounting"`
		} `json:"overview"`
	}
	if err := json.Unmarshal(get(runPath+"?summary=true").Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if subtotal := summary.Overview.Accounting.Tokens.CollectedSubtotal; subtotal == nil || *subtotal != "135" {
		t.Fatalf("Pi run accounting: %+v", summary.Overview.Accounting)
	}
	events, err := reopened.GetEvents(id, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var accountingUpdates int
	for _, event := range events {
		if event.Type == state.EventAccountingUpdated && event.SubjectID == piAttempt.ActivationID {
			accountingUpdates++
		}
	}
	if accountingUpdates < 2 {
		t.Fatalf("expected interim and terminal Pi accounting snapshots, got %d", accountingUpdates)
	}
	artifact, _ := piAttempt.Result.Outputs["result"].(map[string]any)
	digest, _ := artifact["digest"].(string)
	if digest == "" || get("/v1/artifacts/"+digest).Body.String() != "fixture-result" ||
		!strings.Contains(get(runPath+"/outputs").Body.String(), digest) {
		t.Fatalf("Pi artifact missing from run outputs or download: %+v", artifact)
	}
	var logs struct {
		Logs []state.LogChunk `json:"logs"`
	}
	if err := json.Unmarshal(get(runPath+"/logs?activationId="+piAttempt.ActivationID).Body.Bytes(), &logs); err != nil {
		t.Fatal(err)
	}
	var transcript strings.Builder
	for _, chunk := range logs.Logs {
		if strings.Contains(string(chunk.Data), "PRIVATE_") {
			t.Fatal("raw private Pi diagnostics leaked into worker logs")
		}
		if chunk.Stream == "agent" {
			transcript.Write(chunk.Data)
		}
	}
	if transcript.String() != "Recovered\u2028OK" {
		t.Fatalf("streamed Pi output missing from logs: %q", transcript.String())
	}
	t.Run("session after restart", func(t *testing.T) {
		sessionScript, err := os.ReadFile(filepath.Join(piPkg, "testdata", "pi-session.sh"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(piCLI, sessionScript, 0o700); err != nil {
			t.Fatal(err)
		}
		testPiSessionAfterRestart(t, executor, adapterDir, workBase)
	})
	t.Run("explicit executor fallback", func(t *testing.T) {
		rejection := strings.Replace(script, "-- worker ", "-- pi-no-credentials ", 1)
		if err := os.WriteFile(piCLI, []byte(rejection), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(adapterDir, "fallback"), []byte("#!/bin/sh\nprintf '%s\\n' '{\"outputs\":{}}'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(adapterDir, "fallback.json"), []byte(`{"manifestVersion":"1","executor":"fallback","capabilities":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		fallbackWorker := workers.NewScriptExecutor(adapterDir, workBase)
		fallbackWorker.AgentHome = executor.AgentHome
		fallbackWorker.Executors = map[string]workers.ExecutorConfig{
			"agent/pi": {Allow: &allow, Authorization: auth},
			"fallback": {Allow: &allow},
		}
		for _, tc := range []struct {
			name      string
			fallbacks []string
			executors []string
		}{
			{name: "Pi only", executors: []string{"agent/pi"}},
			{name: "fallback declared", fallbacks: []string{"fallback"}, executors: []string{"agent/pi", "fallback"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store, err := sqlite.Open(filepath.Join(t.TempDir(), "fallback.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				p := &plan.Plan{IRVersion: "1.0", Name: "pi-fallback", Root: "root", Subgraphs: map[string]plan.Subgraph{
					"root": {Nodes: []plan.Node{{
						ID: "step", Kind: plan.KindExecute, Executor: "agent/pi", Task: "Run the fixture.",
						FallbackExecutors: tc.fallbacks,
						Retry:             &plan.RetryPolicy{MaxAttempts: len(tc.executors), Effect: "retryable"},
					}}},
				}}
				engine := plan.NewEngineWithStore(p, fallbackWorker, store)
				engine.Context = t.Context()
				runID, err := engine.CreateRun(json.RawMessage("{}"))
				if err != nil {
					t.Fatal(err)
				}
				if err := engine.Run(runID); (err == nil) != (len(tc.fallbacks) > 0) {
					t.Fatalf("run with fallback %v: %v", tc.fallbacks, err)
				}
				attempts, err := store.ListExecutionAttempts(runID, "")
				if err != nil || len(attempts) != len(tc.executors) {
					t.Fatalf("expected executors %v: %+v, error=%v", tc.executors, attempts, err)
				}
				for i, attempt := range attempts {
					if attempt.Executor != tc.executors[i] {
						t.Fatalf("attempt %d executor = %q, want %q", i+1, attempt.Executor, tc.executors[i])
					}
				}
				first := attempts[0]
				if first.State != "failed" || first.Result == nil || first.Result.Availability == nil ||
					first.Result.Availability.Reason != contract.AvailabilityAuthenticationFailed {
					t.Fatalf("expected Pi authentication failure: %+v", first)
				}
			})
		}
	})
}

func testPiSessionAfterRestart(t *testing.T, executor *workers.ScriptExecutor, adapterDir, workBase string) {
	t.Helper()
	const workerID = "pi-session-worker"
	const workspaceID = "pi-session-workspace"
	registry := workers.WorkspaceRegistry{workspaceID: {WorkerID: workerID, Path: executor.Workspace}}
	p := &plan.Plan{IRVersion: "1.0", Name: "pi-session", Root: "root", WorkspaceID: workspaceID, Subgraphs: map[string]plan.Subgraph{
		"root": {Nodes: []plan.Node{
			{ID: "turn-one", Kind: plan.KindExecute, Executor: "agent/pi", Task: "Start a session",
				WorkspaceMode: "shared-write", SessionAffinity: "conversation", SessionPolicy: plan.SessionPolicyRequired},
			{ID: "gate", Kind: plan.KindWait, WaitFor: "signal", SignalName: "resume"},
			{ID: "turn-two", Kind: plan.KindExecute, Executor: "agent/pi", Task: "Resume the session",
				WorkspaceMode: "shared-write", SessionAffinity: "conversation", SessionPolicy: plan.SessionPolicyRequired,
				Inputs: map[string]plan.Binding{
					"gate":     {Ref: &plan.ValueRef{Node: "gate", Port: "payload"}},
					"previous": {Ref: &plan.ValueRef{Node: "turn-one", Port: "_text"}},
				}},
		}},
	}}
	dbPath := filepath.Join(t.TempDir(), "session.db")
	store, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx, deadline := context.WithTimeout(t.Context(), 30*time.Second)
	defer deadline()
	startWorker := func(store *sqlite.Store, script *workers.ScriptExecutor) (*api.Coordinator, func()) {
		t.Helper()
		manifest, err := script.Descriptor("agent/pi")
		if err != nil {
			t.Fatal(err)
		}
		readiness := script.Probe(ctx, "agent/pi")
		if !readiness.Ready {
			t.Fatalf("Pi session worker probe: %+v", readiness)
		}
		coordinator := api.NewCoordinator(store)
		coordinator.SetWorkspaces(registry)
		server := httptest.NewServer(api.NewWorkerProtocolHandler(coordinator))
		workerCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		started := time.Now()
		go func() {
			done <- workers.RunRemoteWorker(workerCtx, workers.RemoteWorkerConfig{
				CoordinatorURL: server.URL, WorkerID: workerID, Capacity: 1,
				WorkBase: workBase, Workspaces: registry, PollInterval: 10 * time.Millisecond,
				Capabilities: []workers.RemoteCapability{{
					Name: "agent/pi", Version: manifest.ExecutorVersion, Contract: manifest, Readiness: &readiness,
				}},
			}, script)
		}()
		stop := sync.OnceFunc(func() {
			cancel()
			if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("Pi session worker: %v", err)
			}
			server.Close()
		})
		t.Cleanup(stop)
		// Workspace authorization requires a registered owner. Wait for this
		// worker's registration even if the previous instance is still stored.
		for {
			registered, err := store.ListWorkers(started)
			if err != nil {
				t.Fatal(err)
			}
			for _, worker := range registered {
				if worker.ID == workerID {
					return coordinator, stop
				}
			}
			select {
			case <-ctx.Done():
				t.Fatalf("Pi session worker did not register: %v", ctx.Err())
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	coordinator, stopWorker := startWorker(store, executor)
	defer stopWorker()
	engine := plan.NewEngineWithStore(p, coordinator, store)
	runID, err := engine.CreateRun(json.RawMessage("{}"))
	if err != nil {
		t.Fatal(err)
	}
	service, stop := context.WithCancel(ctx)
	engine.Context = service
	done := make(chan struct{})
	var stopped error
	go func() {
		defer close(done)
		stopped = engine.Run(runID)
	}()
	defer func() { stop(); <-done }()
	for {
		run, err := store.GetRun(runID)
		if err != nil {
			t.Fatal(err)
		}
		if run.State == plan.RunWaiting {
			break
		}
		select {
		case <-done:
			t.Fatalf("Pi run ended before the restart boundary: %v", stopped)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	stop()
	<-done
	if !errors.Is(stopped, context.Canceled) {
		t.Fatalf("expected interpreter shutdown at wait: %v", stopped)
	}
	stopWorker()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.SendSignal(runID, "resume", true); err != nil {
		t.Fatal(err)
	}
	restarted := workers.NewScriptExecutor(adapterDir, workBase)
	restarted.Workspace, restarted.AgentHome, restarted.Executors = executor.Workspace, executor.AgentHome, executor.Executors
	coordinator, stopRestartedWorker := startWorker(reopened, restarted)
	defer stopRestartedWorker()
	engine = plan.NewEngineWithStore(p, coordinator, reopened)
	engine.Context = ctx
	if err := engine.Run(runID); err != nil {
		t.Fatal(err)
	}
	bindings, err := reopened.ListSessionBindings(runID)
	if err != nil || len(bindings) != 1 || bindings[0].LastCommittedTurn != 2 || bindings[0].Handle == nil ||
		bindings[0].Handle.Executor != "agent/pi" {
		t.Fatalf("expected two turns committed to one Pi binding: %+v, error=%v", bindings, err)
	}
	attempts, err := reopened.ListExecutionAttempts(runID, "")
	if err != nil || len(attempts) != 2 {
		t.Fatalf("expected two Pi attempts: %+v, error=%v", attempts, err)
	}
	for _, attempt := range attempts {
		if attempt.Executor != "agent/pi" || attempt.Result == nil || attempt.Result.Session == nil ||
			attempt.Result.Session.ID != bindings[0].Handle.ID {
			t.Fatalf("unexpected resumed Pi session: %+v", attempt)
		}
	}
	total, err := state.SummarizeAccounting(attempts)
	if err != nil || total.Tokens.CollectedSubtotal == nil || *total.Tokens.CollectedSubtotal != "170" {
		t.Fatalf("resumed Pi usage was lost or counted twice: %+v, error=%v", total, err)
	}
}

func buildPiIntegrationAdapter(t *testing.T, root, destination, name string) {
	t.Helper()
	pkg := "./cmd/" + name
	build := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(destination, name), pkg)
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", name, err, out)
	}
	descriptor, err := os.ReadFile(filepath.Join(root, pkg, "adapter.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, name+".json"), descriptor, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAdmissionPiCapDoesNotBlockUnrelatedExecutor(t *testing.T) {
	s, err := sqlite.Open(filepath.Join(t.TempDir(), "admission.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	claim := func() (*state.Dispatch, int64) {
		t.Helper()
		dispatch, generation, err := s.ClaimDispatch("worker", time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return dispatch, generation
	}
	complete := func(dispatch *state.Dispatch, generation int64) {
		t.Helper()
		ok, err := s.CompleteWorkerAssignment(state.Assignment{
			AssignmentID: dispatch.AssignmentID, AttemptID: dispatch.AttemptID, ActivationID: dispatch.ActivationID,
			RunID: dispatch.RunID, WorkerID: "worker", Generation: generation,
		}, "succeeded", time.Now(), []byte("{}"))
		if err != nil || !ok {
			t.Fatalf("completion: %v %v", ok, err)
		}
	}
	if err := s.RegisterWorker(state.Worker{
		ID: "worker", Capacity: 2,
		Capabilities: []state.WorkerCapability{{Name: "test"}, {Name: "agent/pi"}},
		LastSeen:     time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfigureAdmission(state.AdmissionConfig{
		ExecutorCaps: map[string]int{"pi": 1},
		Executors: map[string]state.AdmissionDemand{
			"agent/pi": {ExecutorKey: "pi"},
			"test":     {},
		},
	}); err != nil {
		t.Fatal(err)
	}
	const runID = "mixed-executors"
	if err := s.CreateRun(&state.Run{ID: runID}); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct{ id, executor string }{
		{"pi-step", "agent/pi"},
		{"pi-waiting", "agent/pi"},
		{"test-step", "test"},
	} {
		if err := s.EnqueueDispatch(state.Dispatch{
			AssignmentID: spec.id, ActivationID: spec.id, AttemptID: spec.id,
			RunID: runID, Executor: spec.executor, Request: []byte(`{}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	first, firstGen := claim()
	if first == nil || first.AssignmentID != "pi-step" {
		t.Fatalf("expected the first Pi dispatch: %+v", first)
	}
	second, secondGen := claim()
	if second == nil || second.AssignmentID != "test-step" {
		t.Fatalf("expected unrelated dispatch while Pi cap is saturated: %+v", second)
	}
	complete(second, secondGen)
	if blocked, _ := claim(); blocked != nil {
		t.Fatalf("extra Pi dispatch admitted with a free worker slot but saturated executor cap: %+v", blocked)
	}
	complete(first, firstGen)
	if next, _ := claim(); next == nil || next.AssignmentID != "pi-waiting" {
		t.Fatalf("Pi dispatch did not become eligible after release: %+v", next)
	}
}
