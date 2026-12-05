package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
)

func TestOperatorCanInspectAndResolveUncertainAttempt(t *testing.T) {
	s := state.New()
	if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordExecutionAttempt(state.ExecutionAttempt{ID: "attempt", RunID: "run", ActivationID: "act", State: "awaiting_reconciliation", Effect: "nonretryable", AwaitReconciliationReason: "worker lost after external effect; verify the external ledger"}); err != nil {
		t.Fatal(err)
	}
	h := NewRouter(s, nil)
	response := httptest.NewRecorder()
	h.ServeHTTP(response, httptest.NewRequest("GET", "/v1/runs/run/attempts", nil))
	if response.Code != 200 || !strings.Contains(response.Body.String(), "verify the external ledger") {
		t.Fatalf("hold hidden: %d %s", response.Code, response.Body.String())
	}
	for _, tc := range []struct {
		body   string
		status int
	}{
		{`{"outcome":"not-applied"}`, 409},
		{`{"outcome":"completed","reason":"checked"}`, 409},
		{`{"outcome":"not-applied","reason":"operator confirmed old operation cannot commit"}`, 200},
	} {
		response = httptest.NewRecorder()
		h.ServeHTTP(response, httptest.NewRequest("POST", "/v1/runs/run/attempts/attempt/resolve", strings.NewReader(tc.body)))
		if response.Code != tc.status {
			t.Fatalf("resolve %s: %d %s", tc.body, response.Code, response.Body.String())
		}
	}
	attempts, _ := s.ListExecutionAttempts("run", "")
	if len(attempts) != 1 || attempts[0].State != "resolved" || attempts[0].AwaitReconciliationReason != "" {
		t.Fatalf("hold not resolved: %+v", attempts)
	}
}

func TestScopedControlCredentialCanResolveOwnAttempt(t *testing.T) {
	s := state.New()
	if err := s.CreateRun(&state.Run{ID: "own"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordExecutionAttempt(state.ExecutionAttempt{ID: "attempt", RunID: "own", ActivationID: "act", State: "awaiting_reconciliation", Effect: "nonretryable", AwaitReconciliationReason: "verify ledger"}); err != nil {
		t.Fatal(err)
	}
	h := WithAuth(NewRouter(s, nil), "admin", "worker",
		AccessGrant{Token: "scoped", RunID: "own", Permissions: []string{"control"}})
	body := `{"outcome":"not-applied","reason":"operator confirmed old operation cannot commit"}`
	call := func(token string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/runs/own/attempts/attempt/resolve", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		h.ServeHTTP(w, req)
		return w.Code
	}
	if code := call("scoped"); code != 200 {
		t.Fatalf("scoped resolve: %d", code)
	}
	if code := call("admin"); code != 409 {
		t.Fatalf("repeat resolve: %d", code)
	}
}

func TestCompletedResolutionRequiresStoredArtifact(t *testing.T) {
	s := state.New()
	p := &plan.Plan{IRVersion: "1.0", Name: "artifact resolution", Root: "root", Subgraphs: map[string]plan.Subgraph{
		"root": {Nodes: []plan.Node{{ID: "work", Kind: plan.KindExecute, Executor: "test/echo", Outputs: map[string]plan.OutputDecl{
			"file": {Path: "out.txt", Mime: "text/plain"},
		}}}},
	}}
	runID, err := plan.NewEngineWithStore(p, nil, s).CreateRun(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	actID := identity.Activation(runID, nil, "work")
	if err := s.CreateActivation(&state.Activation{ID: actID, RunID: runID, NodeID: "work", State: plan.ActRunning}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordExecutionAttempt(state.ExecutionAttempt{ID: "attempt", RunID: runID, ActivationID: actID, State: "awaiting_reconciliation", AwaitReconciliationReason: "worker lost"}); err != nil {
		t.Fatal(err)
	}
	blobs := artifacts.New()
	blob, err := blobs.Put([]byte("ok"), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	h := NewRouterWithArtifacts(s, nil, blobs)
	for _, test := range []struct {
		name    string
		outputs map[string]any
		status  int
	}{
		{"missing port", nil, 400},
		{"missing content", map[string]any{"file": artifacts.Ref{Digest: "sha256:" + strings.Repeat("0", 64), Size: 2, Mime: "text/plain"}}, 400},
		{"wrong size", map[string]any{"file": artifacts.Ref{Digest: blob.Digest, Size: 1, Mime: "text/plain"}}, 400},
		{"verified", map[string]any{"file": artifacts.Ref{Digest: blob.Digest, Size: 2, Mime: "text/plain"}}, 200},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, err := json.Marshal(state.AttemptResolution{Outcome: "completed", Reason: "verified output", Result: &state.AttemptResult{
				ExecutionSucceeded: true, Outputs: test.outputs,
			}})
			if err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			h.ServeHTTP(response, httptest.NewRequest("POST", "/v1/runs/"+runID+"/attempts/attempt/resolve", strings.NewReader(string(body))))
			if response.Code != test.status {
				t.Fatalf("got %d, want %d: %s", response.Code, test.status, response.Body.String())
			}
		})
	}
}
