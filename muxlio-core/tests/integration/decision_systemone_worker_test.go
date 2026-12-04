package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestDecisionSystemOneWorkerIntegration(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	adapterDir := t.TempDir()
	buildIntegrationAdapter(t, filepath.Join(root, "muxlio-adapters"), adapterDir, "decision-systemone")
	buildIntegrationAdapter(t, filepath.Join(root, "muxlio-adapters"), adapterDir, "command")

	var requestCount atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"questions"`) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/decisions":
			fmt.Fprint(w, `{"answers":{"gate":{"type":"noul","noul":0.9}},"usage":{"input_tokens":10,"output_tokens":5}}`)
		case "/refusal":
			fmt.Fprint(w, `{"answers":{"gate":{"type":"refusal","reason":"policy"}}}`)
		case "/invalid":
			fmt.Fprint(w, `{"answers":{"gate":{"type":"noul","noul":"not-a-number"}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fake.Close()

	baseEnv := map[string]string{
		"DECISION_PROVIDER": "typesafe",
		"DECISION_ENDPOINT": fake.URL + "/decisions",
		"DECISION_MODEL":    "fixture-model",
		"DECISION_AUTH_MODE": "none",
	}
	allow := true
	auth := &contract.AuthorizationPolicy{
		Mode: "restricted", Network: "allowed", Isolation: "native",
		AllowedModels: []string{"fixture-model"},
	}
	workBase := filepath.Join(t.TempDir(), "work")
	executor := workers.NewScriptExecutor(adapterDir, workBase)
	executor.Executors = map[string]workers.ExecutorConfig{
		"decision-systemone": {Allow: &allow, Authorization: auth, Env: baseEnv},
		"command":            {Allow: &allow},
	}

	t.Run("probe and preflight", func(t *testing.T) {
		before := requestCount.Load()
		unconfigured := workers.NewScriptExecutor(adapterDir, workBase)
		unconfigured.Executors = map[string]workers.ExecutorConfig{
			"decision-systemone": {Allow: &allow, Authorization: auth},
		}
		readiness := unconfigured.Probe(t.Context(), "decision-systemone")
		if readiness.Ready {
			t.Fatalf("probe ready without operator env on worker: %+v", readiness)
		}
		if requestCount.Load() != before {
			t.Fatal("probe contacted provider")
		}
		deny := false
		denied := workers.NewScriptExecutor(adapterDir, workBase)
		denied.Executors = map[string]workers.ExecutorConfig{
			"decision-systemone": {Allow: &deny, Authorization: auth, Env: baseEnv},
		}
		if allowed, err := denied.CanExecute("decision-systemone"); err != nil || allowed {
			t.Fatalf("explicit deny: allowed=%v err=%v", allowed, err)
		}
		result, err := denied.Execute(workers.ExecuteRequest{Context: t.Context(), Executor: "decision-systemone", WorkspaceMode: "empty", Task: "noop"})
		if err != nil || result.Error == "" || requestCount.Load() != before {
			t.Fatalf("denied execution should not call provider: %+v %v count=%d", result, err, requestCount.Load())
		}

		store, err := sqlite.Open(filepath.Join(t.TempDir(), "preflight.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		manifest, err := executor.Descriptor("decision-systemone")
		if err != nil {
			t.Fatal(err)
		}
		readiness = executor.Probe(t.Context(), "decision-systemone")
		if !readiness.Ready {
			t.Fatalf("probe not ready with config: %+v", readiness)
		}
		if err := store.RegisterWorker(state.Worker{ID: "fixture", Capacity: 2, LastSeen: time.Now(), Capabilities: []state.WorkerCapability{
			{Name: "decision-systemone", Version: manifest.ExecutorVersion, Contract: manifest, Readiness: &readiness},
			{Name: "command"},
		}}); err != nil {
			t.Fatal(err)
		}
		p := decisionWorkflowPlan(false)
		preflight := api.PreflightRun(p, nil, store)
		if !preflight.Feasible {
			t.Fatalf("preflight infeasible: %+v", preflight)
		}
	})

	t.Run("end_to_end_with_branch", func(t *testing.T) {
		before := requestCount.Load()
		p := decisionWorkflowPlan(true)
		dbPath := filepath.Join(t.TempDir(), "decision.db")
		store, err := sqlite.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		engine := plan.NewEngineWithStore(p, executor, store)
		engine.Context = t.Context()
		runID, err := engine.CreateRun(json.RawMessage(`{"value":1}`))
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Run(runID); err != nil {
			t.Fatal(err)
		}
		if requestCount.Load() != before+1 {
			t.Fatalf("expected one provider POST, got %d", requestCount.Load())
		}
		run, err := store.GetRun(runID)
		if err != nil || run.State != "succeeded" {
			t.Fatalf("run = %+v err=%v", run, err)
		}
		attempts, err := store.ListExecutionAttempts(runID, "")
		if err != nil {
			t.Fatal(err)
		}
		var decisionAttempt *state.ExecutionAttempt
		for i := range attempts {
			if attempts[i].Executor == "decision-systemone" {
				decisionAttempt = &attempts[i]
			}
		}
		if decisionAttempt == nil || decisionAttempt.State != "succeeded" ||
			decisionAttempt.Accounting == nil || !decisionAttempt.Accounting.Final {
			t.Fatalf("decision attempt: %+v", decisionAttempt)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := sqlite.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		persisted, err := reopened.ListExecutionAttempts(runID, "")
		if err != nil || len(persisted) == 0 {
			t.Fatalf("reopened attempts: %d err=%v", len(persisted), err)
		}
	})

	t.Run("workspace_empty", func(t *testing.T) {
		before := requestCount.Load()
		result, err := executor.Execute(decisionExecuteRequest(fake.URL+"/decisions", "empty workspace"))
		if err != nil || result.Error != "" {
			t.Fatalf("empty workspace execute: %+v %v", result, err)
		}
		if requestCount.Load() != before+1 {
			t.Fatal("unexpected provider traffic")
		}
	})

	t.Run("provider_mismatch", func(t *testing.T) {
		before := requestCount.Load()
		req := decisionExecuteRequest(fake.URL+"/decisions", "mismatch")
		req.Params = json.RawMessage(`{"provider":"ollama","questions":{"gate":{"type":"noul","instructions":"x"}}}`)
		result, err := executor.Execute(req)
		if err != nil || result.Error == "" {
			t.Fatalf("expected provider mismatch: %+v %v", result, err)
		}
		if requestCount.Load() != before {
			t.Fatal("provider mismatch reached network")
		}
	})

	t.Run("refusal_and_invalid_output", func(t *testing.T) {
		for _, tc := range []struct {
			name, path, want string
		}{
			{"refusal", "/refusal", "invalid decision provider response"},
			{"invalid", "/invalid", "invalid decision provider response"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				before := requestCount.Load()
				env := map[string]string{}
				for k, v := range baseEnv {
					env[k] = v
				}
				env["DECISION_ENDPOINT"] = fake.URL + tc.path
				local := workers.NewScriptExecutor(adapterDir, workBase)
				local.Executors = map[string]workers.ExecutorConfig{
					"decision-systemone": {Allow: &allow, Authorization: auth, Env: env},
				}
				result, err := local.Execute(decisionExecuteRequest(env["DECISION_ENDPOINT"], tc.name))
				if err != nil || !strings.Contains(result.Error, tc.want) {
					t.Fatalf("result=%+v err=%v", result, err)
				}
				if requestCount.Load() != before+1 {
					t.Fatal("unexpected request count")
				}
			})
		}
	})
}

func decisionWorkflowPlan(withBranch bool) *plan.Plan {
	nodes := []plan.Node{{
		ID: "decide", Kind: plan.KindExecute, Executor: "decision-systemone", WorkspaceMode: "empty",
		Task:   "Classify input",
		Params: json.RawMessage(`{"provider":"typesafe","questions":{"gate":{"type":"noul","instructions":"Accept?"}}}`),
		Inputs: map[string]plan.Binding{
			"state": {Expr: &plan.Expr{Op: "object", Fields: map[string]*plan.Expr{
				"value": {Op: "field", Expr: &plan.Expr{Op: "input"}, Name: "value"},
			}}},
		},
		Outputs: map[string]plan.OutputDecl{
			"decision": {Mime: "application/json"},
		},
	}}
	output := map[string]plan.Binding{
		"decision": {Ref: &plan.ValueRef{Node: "decide", Port: "decision"}},
	}
	if withBranch {
		decisionRef := &plan.Expr{Op: "ref", Node: "decide", Port: "decision"}
		answers := &plan.Expr{Op: "field", Expr: decisionRef, Name: "answers"}
		gate := &plan.Expr{Op: "field", Expr: answers, Name: "gate"}
		noul := &plan.Expr{Op: "field", Expr: gate, Name: "noul"}
		nodes = append(nodes, plan.Node{
			ID: "branch", Kind: plan.KindBranch,
			Condition: &plan.Expr{Op: "gt", Left: noul, Right: &plan.Expr{Op: "literal", Value: json.RawMessage(`0.5`)}},
			ThenRef:   "then", ElseRef: "else",
		})
		output["branch"] = plan.Binding{Ref: &plan.ValueRef{Node: "branch", Port: "result"}}
	}
	subs := map[string]plan.Subgraph{
		"root": {Nodes: nodes, Output: output},
		"then": {Nodes: []plan.Node{{
			ID: "ok", Kind: plan.KindExecute, Executor: "command",
			Params: json.RawMessage(`{"program":"/usr/bin/true","onNonZero":"return"}`),
		}}, Output: map[string]plan.Binding{"result": {Ref: &plan.ValueRef{Node: "ok", Port: "passed"}}}},
		"else": {Nodes: []plan.Node{}, Output: map[string]plan.Binding{}},
	}
	return &plan.Plan{IRVersion: plan.CurrentIRVersion, Name: "decision-worker", Root: "root", Subgraphs: subs}
}

func decisionExecuteRequest(endpoint, task string) workers.ExecuteRequest {
	return workers.ExecuteRequest{
		Context:       context.Background(),
		Executor:      "decision-systemone",
		WorkspaceMode: "empty",
		Task:          task,
		Params:        json.RawMessage(`{"provider":"typesafe","questions":{"gate":{"type":"noul","instructions":"x"}}}`),
		Inputs:        map[string]any{"state": map[string]any{"value": 1}},
		Outputs:       map[string]workers.OutputDecl{"decision": {Mime: "application/json"}},
	}
}

func buildIntegrationAdapter(t *testing.T, root, destination, name string) {
	t.Helper()
	build := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(destination, name), "./cmd/"+name)
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", name, err, out)
	}
	descriptor, err := os.ReadFile(filepath.Join(root, "cmd", name, "adapter.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, name+".json"), descriptor, 0o600); err != nil {
		t.Fatal(err)
	}
}