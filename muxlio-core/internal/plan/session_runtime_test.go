package plan

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestManagedSessionReuseAcrossLoopAndMapIsolation(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	maxIter := 3
	concurrency := 2
	p := &Plan{
		IRVersion: CurrentIRVersion,
		Name:      "session-loop-map",
		Root:      "main",
		Subgraphs: map[string]Subgraph{
			"main": {
				Nodes: []Node{{
					ID:          "items",
					Kind:        "map",
					Items:       &Expr{Op: "literal", Value: json.RawMessage(`["alpha","beta"]`)},
					Key:         &Expr{Op: "item"},
					BodyRef:     "per_item",
					Concurrency: &concurrency,
				}},
			},
			"per_item": {
				Nodes: []Node{{
					ID:            "iterate",
					Kind:          "loop",
					InitState:     &Expr{Op: "literal", Value: json.RawMessage(`{"done":false,"round":0}`)},
					While:         &Expr{Op: "not", Expr: &Expr{Op: "field", Expr: &Expr{Op: "state"}, Name: "done"}},
					BodyRef:       "loop_body",
					StateRef:      "state",
					MaxIterations: &maxIter,
				}},
			},
			"loop_body": {
				Nodes: []Node{
					{
						ID:              "implement",
						Kind:            "execute",
						Executor:        "agent/codex",
						SessionAffinity: "worker_role",
						Task:            "produce draft",
						Inputs: map[string]Binding{
							"item":  {Expr: &Expr{Op: "item"}},
							"state": {Expr: &Expr{Op: "state"}},
						},
						Outputs: map[string]OutputDecl{"draft": {Mime: "application/json"}},
					},
					{
						ID:              "check",
						Kind:            "execute",
						Executor:        "agent/claude",
						SessionAffinity: "checker_role",
						Task:            "inspect draft",
						Inputs: map[string]Binding{
							"draft": {Ref: &ValueRef{Node: "implement", Port: "draft"}},
							"state": {Expr: &Expr{Op: "state"}},
						},
						Outputs: map[string]OutputDecl{"next": {Mime: "application/json"}},
					},
				},
				Output: map[string]Binding{"state": {Ref: &ValueRef{Node: "check", Port: "next"}}},
			},
		},
	}

	fake := workers.NewFake().WithSessionSupport("agent/codex", "agent/claude")
	fake.WithHandler(func(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
		st, _ := req.Inputs["state"].(map[string]any)
		var round int
		switch r := st["round"].(type) {
		case float64:
			round = int(r)
		case int:
			round = r
		case json.Number:
			v, _ := r.Int64()
			round = int(v)
		}
		var sess *contract.SessionHandle
		if req.Session != nil {
			if req.Session.Mode == "resume" && req.Session.Handle != nil {
				cp := *req.Session.Handle
				sess = &cp
			} else {
				sess = &contract.SessionHandle{
					ID:               req.Executor + "-" + req.ActivationID,
					Executor:         req.Executor,
					RunnerVersion:    "1.0",
					OwnerWorker:      "w1",
					OwnerEnvironment: "env1",
					ExpiresAt:        time.Now().UTC().Add(time.Hour),
					Recoverable:      true,
				}
			}
		}
		if req.NodeID == "implement" {
			return workers.ExecuteResult{
				Outputs:       map[string]any{"draft": map[string]any{"round": round + 1}},
				Session:       sess,
				TurnCompleted: sess != nil,
			}, nil
		}
		nextRound := round + 1
		return workers.ExecuteResult{
			Outputs:       map[string]any{"next": map[string]any{"done": nextRound >= 2, "round": nextRound}},
			Session:       sess,
			TurnCompleted: sess != nil,
		}, nil
	})

	engine := NewEngineWithStore(p, fake, store)
	runID, err := engine.CreateRun(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Run(runID); err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	bindings, err := store.ListSessionBindings(runID)
	if err != nil {
		t.Fatal(err)
	}
	// 2 map items x 2 affinities (worker_role, checker_role) = 4 isolated bindings, each with 2 committed turns!
	if len(bindings) != 4 {
		t.Fatalf("expected 4 isolated session bindings across 2 map items x 2 roles, got %d: %+v", len(bindings), bindings)
	}
	seenHandles := map[string]bool{}
	for _, b := range bindings {
		if b.State != state.SessionBindingActive || b.LastCommittedTurn != 2 || b.Handle == nil {
			t.Fatalf("expected active binding with 2 committed turns, got %+v", b)
		}
		if seenHandles[b.Handle.ID] {
			t.Fatalf("duplicate session handle shared across isolated scopes: %s", b.Handle.ID)
		}
		seenHandles[b.Handle.ID] = true
		if len(b.PriorInputDigests) == 0 {
			t.Fatalf("expected PriorInputDigests recorded on session binding: %+v", b)
		}
	}

	receipts, err := store.ListSessionTurnReceipts(runID)
	if err != nil || len(receipts) != 8 {
		t.Fatalf("expected 8 turn receipts (4 bindings x 2 turns), got %d (err=%v)", len(receipts), err)
	}
}

func TestAgentAnyPrefersSessionCapableAndPinsExecutorAcrossResume(t *testing.T) {
	store := state.New()
	p := &Plan{
		IRVersion: CurrentIRVersion,
		Name:      "any-agent-session",
		Root:      "main",
		Subgraphs: map[string]Subgraph{
			"main": {
				Nodes: []Node{
					{
						ID:              "step1",
						Kind:            "execute",
						Executor:        "agent/any",
						SessionAffinity: "shared",
						Task:            "first turn",
						Outputs:         map[string]OutputDecl{"out": {Mime: "application/json"}},
					},
					{
						ID:              "step2",
						Kind:            "execute",
						Executor:        "agent/any",
						SessionAffinity: "shared",
						Task:            "second turn",
						Inputs:          map[string]Binding{"prev": {Ref: &ValueRef{Node: "step1", Port: "out"}}},
						Outputs:         map[string]OutputDecl{"out": {Mime: "application/json"}},
					},
				},
			},
		},
	}

	// Register both stateless agent/cursor and session-capable agent/codex.
	fake := workers.NewFake().
		ByExecutor("agent/cursor", workers.ExecuteResult{Outputs: map[string]any{"out": "cursor"}}).
		ByExecutor("agent/codex", workers.ExecuteResult{Outputs: map[string]any{"out": "codex"}}).
		WithSessionSupport("agent/codex")

	engine := NewEngineWithStore(p, fake, store)
	runID, err := engine.CreateRun(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Run(runID); err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	calls := fake.Calls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 calls, got %d", len(calls))
	}
	if calls[0].Executor != "agent/codex" || calls[0].Session == nil || calls[0].Session.Mode != "create" {
		t.Fatalf("turn 1 should select session-capable agent/codex with create, got %+v", calls[0])
	}
	if calls[1].Executor != "agent/codex" || calls[1].Session == nil || calls[1].Session.Mode != "resume" {
		t.Fatalf("turn 2 should stay pinned to agent/codex with resume, got %+v", calls[1])
	}
}

func TestCompletedTurnOutputValidationFailureCommitsHandleAndUncertainFences(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "fencing.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Part 1: Provider turn completes, scalar output fails JSON Schema validation ->
	// handle is committed (Turn 1), task fails, and after reset/corrective step we verify state.
	pValidation := &Plan{
		IRVersion: CurrentIRVersion,
		Name:      "validation-after-commit",
		Root:      "main",
		Subgraphs: map[string]Subgraph{
			"main": {
				Nodes: []Node{{
					ID:              "step1",
					Kind:            "execute",
					Executor:        "agent/codex",
					SessionAffinity: "role_a",
					Task:            "produce string",
					Outputs: map[string]OutputDecl{
						"answer": {Mime: "application/json", Schema: json.RawMessage(`{"type":"string"}`)},
					},
				}},
			},
		},
	}
	fakeVal := workers.NewFake().WithSessionSupport("agent/codex").
		ByNode("step1", workers.ExecuteResult{Outputs: map[string]any{"answer": 12345}})

	engineVal := NewEngineWithStore(pValidation, fakeVal, store)
	runVal, err := engineVal.CreateRun(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := engineVal.Run(runVal); err == nil {
		t.Fatal("expected output schema validation error")
	}
	bindingsVal, err := store.ListSessionBindings(runVal)
	if err != nil || len(bindingsVal) != 1 {
		t.Fatalf("expected 1 session binding, got %+v (%v)", bindingsVal, err)
	}
	if bindingsVal[0].State != state.SessionBindingActive || bindingsVal[0].LastCommittedTurn != 1 || bindingsVal[0].Handle == nil {
		t.Fatalf("completed provider turn must commit advanced handle even on output validation failure, got %+v", bindingsVal[0])
	}
	receiptsVal, _ := store.ListSessionTurnReceipts(runVal)
	if len(receiptsVal) != 1 || !receiptsVal[0].ProviderCompleted || receiptsVal[0].OutputValidated {
		t.Fatalf("expected ProviderCompleted=true OutputValidated=false receipt, got %+v", receiptsVal)
	}

	// Part 2: Interrupted turn without confirmed completion -> fences binding in uncertain,
	// blocks subsequent execution until operator ResetSessionBinding advances generation!
	fakeUncertain := workers.NewFake().WithSessionSupport("agent/codex")
	failOnce := true
	fakeUncertain.WithHandler(func(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
		if failOnce {
			return workers.ExecuteResult{}, errors.New("worker connection dropped mid-turn")
		}
		return workers.ExecuteResult{
			Outputs: map[string]any{"answer": "valid string"},
			Session: &contract.SessionHandle{
				ID:               "gen2-handle",
				Executor:         req.Executor,
				RunnerVersion:    "1.0",
				OwnerWorker:      "w1",
				OwnerEnvironment: "env1",
				ExpiresAt:        time.Now().UTC().Add(time.Hour),
				Recoverable:      true,
			},
			TurnCompleted: true,
		}, nil
	})
	engineUncertain := NewEngineWithStore(pValidation, fakeUncertain, store)
	runUnc, err := engineUncertain.CreateRun(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := engineUncertain.Run(runUnc); err == nil {
		t.Fatal("expected interrupted turn failure")
	}
	bindingsUnc, _ := store.ListSessionBindings(runUnc)
	if len(bindingsUnc) != 1 || bindingsUnc[0].State != state.SessionBindingUncertain {
		t.Fatalf("expected uncertain fenced session binding, got %+v", bindingsUnc)
	}

	// Retry WITHOUT operator session reset must refuse automatic replay!
	if err := engineUncertain.Retry(runUnc); err != nil {
		t.Fatal(err)
	}
	failOnce = false
	retryErr := engineUncertain.Run(runUnc)
	if retryErr == nil || !strings.Contains(retryErr.Error(), "unconfirmed turn") {
		t.Fatalf("expected MUXLIO_SESSION_UNCERTAIN fence before operator reset, got: %v", retryErr)
	}

	// Operator explicitly resets the session -> Generation advances to 2 -> Retry succeeds!
	resetBinding, err := store.ResetSessionBinding(runUnc, bindingsUnc[0].LogicalKey, "operator_verified_clean", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if resetBinding.Generation != 2 || len(resetBinding.InvalidatedGenerations) != 1 {
		t.Fatalf("expected generation 2 with invalidation provenance, got %+v", resetBinding)
	}
	if err := engineUncertain.Retry(runUnc); err != nil {
		t.Fatal(err)
	}
	if err := engineUncertain.Run(runUnc); err != nil {
		t.Fatalf("expected clean generation 2 execution after operator reset, got: %v", err)
	}
	finalBindings, _ := store.ListSessionBindings(runUnc)
	if finalBindings[0].Generation != 2 || finalBindings[0].State != state.SessionBindingActive || finalBindings[0].Handle.ID != "gen2-handle" {
		t.Fatalf("unexpected final binding after reset: %+v", finalBindings[0])
	}
}

type queuedSessionProbe struct{}

func (queuedSessionProbe) Execute(workers.ExecuteRequest) (workers.ExecuteResult, error) {
	return workers.ExecuteResult{}, errors.New("unexpected direct execution")
}

func (queuedSessionProbe) ExecuteQueued(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
	if req.Session != nil {
		return workers.ExecuteResult{}, errors.New("best-effort turn queued with a persistent session requirement")
	}
	return workers.ExecuteResult{}, nil
}

func TestManagedSessionReuseFallsBackWithoutContinuity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		executor workers.Executor
	}{
		{"empty registry", queuedSessionProbe{}},
		{"runtime capability unavailable", workers.NewFake().WithSessionSupport("agent/example").
			WithHandler(func(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
				if req.Session == nil || !req.Session.AllowStateless || req.Session.Mode != "create" {
					return workers.ExecuteResult{}, errors.New("expected optional create")
				}
				return workers.ExecuteResult{SessionUnavailable: true}, nil
			})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := sqlite.Open(filepath.Join(t.TempDir(), "sessions.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()

			p := &Plan{IRVersion: CurrentIRVersion, Name: "session-fallback", Root: "main",
				Subgraphs: map[string]Subgraph{"main": {Nodes: []Node{
					{ID: "step", Kind: "execute", Executor: "agent/example", SessionAffinity: "shared", SessionPolicy: SessionPolicyReuse},
				}}}}
			engine := NewEngineWithStore(p, tc.executor, store)
			runID, err := engine.CreateRun(json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			if err := engine.Run(runID); err != nil {
				t.Fatal(err)
			}

			bindings, err := store.ListSessionBindings(runID)
			if err != nil || len(bindings) != 1 || bindings[0].State != state.SessionBindingUnsupported ||
				bindings[0].Handle != nil || bindings[0].InFlightAttemptID != "" {
				t.Fatalf("expected a cleared, non-resumable binding: %+v, %v", bindings, err)
			}
			receipts, err := store.ListSessionTurnReceipts(runID)
			if err != nil || len(receipts) != 1 || receipts[0].Mode != "stateless" || !receipts[0].ProviderCompleted {
				t.Fatalf("expected one successful stateless turn: %+v, %v", receipts, err)
			}
		})
	}
}
