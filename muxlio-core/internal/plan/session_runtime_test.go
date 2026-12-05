package plan

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/testaccounting"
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

func TestManagedSessionExcludesPreviousExecutor(t *testing.T) {
	for _, policy := range []string{SessionPolicyReuse, SessionPolicyRequired} {
		t.Run(policy, func(t *testing.T) {
			nodes := []Node{
				{ID: "start", Kind: KindExecute, Executor: "agent/a", SessionAffinity: "shared", SessionPolicy: policy,
					Outputs: map[string]OutputDecl{"out": {Mime: "application/json"}}},
				{ID: "next", Kind: KindExecute, Executor: "agent/any", SessionAffinity: "shared", SessionPolicy: policy,
					ExcludedExecutors: []string{"agent/a"},
					Inputs:            map[string]Binding{"prior": {Ref: &ValueRef{Node: "start", Port: "out"}}}},
			}
			p := &Plan{IRVersion: CurrentIRVersion, Name: "session-exclusions", Root: "root",
				Subgraphs: map[string]Subgraph{"root": {Nodes: nodes}}}
			fake := workers.NewFake().WithSessionSupport("agent/a", "agent/b").
				ByExecutor("agent/a", workers.ExecuteResult{Outputs: map[string]any{"out": "value"}}).
				ByExecutor("agent/b", workers.ExecuteResult{})
			engine := NewEngine(p, fake)
			runID, err := engine.CreateRun(json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			err = engine.Run(runID)
			calls := fake.Calls()
			if policy == SessionPolicyRequired {
				if err == nil || !strings.Contains(err.Error(), "executor_excluded:agent/a") || len(calls) != 1 {
					t.Fatalf("required session should stop before a second dispatch: calls=%+v, err=%v", calls, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(calls) != 2 || calls[1].Executor != "agent/b" || calls[1].Session == nil ||
				calls[1].Session.Mode != "create" || calls[1].Session.Generation != 2 {
				t.Fatalf("expected a fresh session on an eligible agent: %+v", calls)
			}
		})
	}
}

func TestFailedSessionTurnsPreserveReceiptsAndRunRetryCreatesSession(t *testing.T) {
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

	// An interrupted turn preserves its evidence until the failed run is retried.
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

	if err := engineUncertain.Retry(runUnc); err != nil {
		t.Fatal(err)
	}
	failOnce = false
	if err := engineUncertain.Run(runUnc); err != nil {
		t.Fatalf("run retry should create a new conversation: %v", err)
	}
	finalBindings, err := store.ListSessionBindings(runUnc)
	if err != nil || len(finalBindings) != 1 {
		t.Fatalf("expected one session binding: %+v, %v", finalBindings, err)
	}
	binding := finalBindings[0]
	if binding.Generation != 2 || binding.State != state.SessionBindingActive || binding.Handle == nil || binding.Handle.ID != "gen2-handle" ||
		len(binding.InvalidatedGenerations) != 1 || binding.InvalidatedGenerations[0].LastAttemptID != bindingsUnc[0].InFlightAttemptID {
		t.Fatalf("unexpected binding after run retry: %+v", binding)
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

func TestManagedSessionRetrySelectsAnotherAgent(t *testing.T) {
	for _, tc := range []struct {
		name       string
		result     workers.ExecuteResult
		err        error
		fallback   bool
		required   bool
		unresolved bool
	}{
		{name: "returned failure", result: workers.ExecuteResult{Error: "execution failed"}},
		{name: "execution error", err: errors.New("execution failed")},
		{name: "invalid output", result: workers.ExecuteResult{Outputs: map[string]any{"out": 42}}},
		{name: "queue timeout", err: workers.QueueTimeoutError{}},
		{name: "pre-launch reconciliation", result: workers.ExecuteResult{Error: "local session state missing"}},
		{name: "execution timeout", err: context.DeadlineExceeded},
		{name: "configured fallback", result: workers.ExecuteResult{Error: "execution failed"}, fallback: true},
		{name: "required continuity", result: workers.ExecuteResult{Error: "execution failed"}, required: true},
		{name: "unresolved execution", err: workers.UncertainExecutionError{}, unresolved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := state.New()
			p := &Plan{IRVersion: CurrentIRVersion, Name: "session-retry", Root: "main",
				Subgraphs: map[string]Subgraph{"main": {Nodes: []Node{
					{ID: "start", Kind: KindExecute, Executor: "agent/any", SessionAffinity: "shared",
						Outputs: map[string]OutputDecl{"out": {Mime: "application/json"}}},
					{ID: "next", Kind: KindExecute, Executor: "agent/any", SessionAffinity: "shared",
						Retry:   &RetryPolicy{Effect: "pure", MaxAttempts: 2},
						Inputs:  map[string]Binding{"prior": {Ref: &ValueRef{Node: "start", Port: "out"}}},
						Outputs: map[string]OutputDecl{"out": {Mime: "application/json", Schema: json.RawMessage(`{"type":"string"}`)}}},
					{ID: "finish", Kind: KindExecute, Executor: "agent/any", SessionAffinity: "shared",
						Inputs: map[string]Binding{"prior": {Ref: &ValueRef{Node: "next", Port: "out"}}}},
				}}}}
			nodes := p.Subgraphs["main"].Nodes
			if tc.name == "pre-launch reconciliation" {
				nodes[1].Retry.Effect = "reconcile"
			}
			if tc.fallback {
				nodes[1].Executor = "agent/a"
				nodes[1].FallbackExecutors = []string{"agent/b"}
			}
			if tc.required {
				for i := range nodes {
					nodes[i].SessionPolicy = SessionPolicyRequired
				}
			}
			fake := workers.NewFake().WithSessionSupport("agent/a", "agent/b").
				ByExecutor("agent/a", workers.ExecuteResult{}).ByExecutor("agent/b", workers.ExecuteResult{})
			fake.WithHandler(func(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
				if req.NodeID == "next" && req.Executor == "agent/a" {
					result := tc.result
					started := time.Now()
					switch tc.name {
					case "invalid output":
						result.Session, result.TurnCompleted = req.Session.Handle, true
					case "queue timeout", "pre-launch reconciliation":
					default:
						result.WorkerStartedAt = &started
					}
					return result, tc.err
				}
				handle := req.Session.Handle
				if handle == nil {
					handle = &contract.SessionHandle{ID: req.Executor, Executor: req.Executor, RunnerVersion: "1",
						OwnerWorker: req.Executor, OwnerEnvironment: "env", ExpiresAt: time.Now().Add(time.Hour)}
				}
				result := workers.ExecuteResult{Session: handle, TurnCompleted: true}
				if req.NodeID != "finish" {
					result.Outputs = map[string]any{"out": "value"}
				}
				return result, nil
			})
			engine := NewEngineWithStore(p, fake, store)
			runID, err := engine.CreateRun(json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			err = engine.Run(runID)
			calls := fake.Calls()
			if tc.required || tc.unresolved {
				if err == nil || len(calls) != 2 {
					t.Fatalf("expected the run to stop after the failed turn: calls=%+v, err=%v", calls, err)
				}
				if tc.unresolved {
					attempts, err := store.ListExecutionAttempts(runID, calls[1].ActivationID)
					if err != nil || len(attempts) != 1 || attempts[0].State != "awaiting_reconciliation" {
						t.Fatalf("expected an execution awaiting reconciliation: %+v, %v", attempts, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("automatic retry failed: %v", err)
			}
			if len(calls) != 4 {
				t.Fatalf("expected four calls, got %+v", calls)
			}
			failed, retry, next := calls[1], calls[2], calls[3]
			if failed.Executor != "agent/a" || failed.Session.Mode != "resume" || failed.Session.Generation != 1 {
				t.Fatalf("expected the original conversation on the first attempt: %+v", failed)
			}
			if retry.Executor != "agent/b" || retry.AttemptID == failed.AttemptID || retry.Session.Mode != "create" ||
				retry.Session.Handle != nil || retry.Session.Generation != 2 || retry.Session.TurnNumber != 1 ||
				len(retry.Session.PriorInputDigests) != 0 || retry.Inputs["prior"] != "value" {
				t.Fatalf("expected a fresh session with the original workflow inputs: %+v", retry)
			}
			if next.Executor != "agent/b" || next.Session.Mode != "resume" || next.Session.Generation != 2 || next.Session.TurnNumber != 2 {
				t.Fatalf("expected subsequent turns to reuse the replacement session: %+v", next)
			}
			receipt, err := store.GetSessionTurnReceipt(failed.AttemptID)
			if err != nil || receipt == nil || receipt.SessionGeneration != 1 ||
				receipt.ProviderCompleted != (tc.name == "invalid output") || receipt.NotStarted != (tc.name == "queue timeout" || tc.name == "pre-launch reconciliation") {
				t.Fatalf("unexpected failed turn receipt: %+v, %v", receipt, err)
			}
		})
	}
}

func TestManagedSessionReattachesPrelaunchFailureAfterBindingCommit(t *testing.T) {
	store := state.New()
	node := Node{ID: "step", Kind: KindExecute, Executor: "agent/example", SessionAffinity: "shared",
		Retry: &RetryPolicy{Effect: "pure", MaxAttempts: 2}}
	p := &Plan{IRVersion: CurrentIRVersion, Name: "session-recovery", Root: "main",
		Subgraphs: map[string]Subgraph{"main": {Nodes: []Node{node}}}}
	e := NewEngineWithStore(p, workers.NewFake().WithSessionSupport(node.Executor), store)
	runID, err := e.CreateRun(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req := workers.ExecuteRequest{Executor: node.Executor, Effect: "pure"}
	ms, err := e.prepareManagedSession(runID, "main", &node, nil, &req, nil)
	if err != nil {
		t.Fatal(err)
	}
	actID := identity.Activation(runID, nil, node.ID)
	attemptID := identity.Attempt(actID, 1)
	ms.binding.State = state.SessionBindingActive
	ms.binding.LastCommittedTurn = 1
	ms.binding.LastAttemptID = "previous-turn"
	ms.binding.SelectedExecutor = node.Executor
	ms.binding.Handle = &contract.SessionHandle{ID: "old-session", Executor: node.Executor, RunnerVersion: "1",
		OwnerWorker: "worker", OwnerEnvironment: "env", ExpiresAt: time.Now().Add(time.Hour)}
	ms.mode, ms.turnNumber = "resume", 2
	if err := e.markManagedSessionInFlight(ms, attemptID); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordExecutionAttempt(state.ExecutionAttempt{ID: attemptID, RunID: runID, ActivationID: actID,
		RetryNumber: 1, Executor: node.Executor, State: "queued", Effect: "pure"}); err != nil {
		t.Fatal(err)
	}
	if err := e.finalizeManagedSessionAttempt(ms, runID, actID, attemptID, node.Executor,
		workers.ExecuteResult{Error: "local session state missing"}, nil, false, false, "local session state missing"); err != nil {
		t.Fatal(err)
	}
	e.executor = queuedSessionProbe{}
	req = workers.ExecuteRequest{Executor: node.Executor, Effect: "pure"}
	recovered, err := e.prepareManagedSession(runID, "main", &node, nil, &req, nil)
	if err != nil {
		t.Fatalf("durable pre-launch failure should be recoverable: %v", err)
	}
	if recovered.committedAttemptID != attemptID || req.Session.Mode != "resume" || req.Session.Generation != 1 {
		t.Fatalf("expected to reattach the completed dispatch: %+v, %+v", recovered, req.Session)
	}
	if err := e.markManagedSessionInFlight(recovered, attemptID); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordExecutionAttempt(state.ExecutionAttempt{ID: attemptID, RunID: runID, ActivationID: actID,
		RetryNumber: 1, Executor: node.Executor, State: "failed", Effect: "pure", FinishedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	e.executor = workers.NewFake().WithSessionSupport(node.Executor)
	req = workers.ExecuteRequest{Executor: node.Executor, Effect: "pure"}
	retry, err := e.prepareManagedSession(runID, "main", &node, nil, &req, nil)
	if err != nil || retry.mode != "create" || req.Session.Generation != 2 || req.Session.Handle != nil {
		t.Fatalf("expected a fresh session after recording the recovered failure: %+v, %v", req.Session, err)
	}
}

type queuedSessionBudgetExecutor struct {
	queuedSessionProbe
	ids []string
}

func (q *queuedSessionBudgetExecutor) SupportsSession(string) bool { return true }

func (q *queuedSessionBudgetExecutor) ExecuteQueued(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
	q.ids = append(q.ids, req.AttemptID)
	if len(q.ids) == 1 {
		started := time.Now()
		return workers.ExecuteResult{Error: "recovered worker failure", WorkerStartedAt: &started}, nil
	}
	return workers.ExecuteResult{Session: &contract.SessionHandle{
		ID: "extra", Executor: req.Executor, RunnerVersion: "1", OwnerWorker: "worker", OwnerEnvironment: "env",
		ExpiresAt: time.Now().Add(time.Hour),
	}, TurnCompleted: true}, nil
}

func TestReattachPreservesManagedSessionAttemptBudget(t *testing.T) {
	store := state.New()
	node := Node{ID: "step", Kind: KindExecute, Executor: "agent/example", SessionAffinity: "shared",
		Retry: &RetryPolicy{Effect: "pure", MaxAttempts: 2}}
	p := &Plan{IRVersion: CurrentIRVersion, Name: "session-budget", Root: "main",
		Subgraphs: map[string]Subgraph{"main": {Nodes: []Node{node}}}}
	q := &queuedSessionBudgetExecutor{}
	e := NewEngineWithStore(p, q, store)
	runID, err := e.CreateRun(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	actID := identity.Activation(runID, nil, node.ID)
	for i, status := range []string{"failed", "queued"} {
		if err := store.RecordExecutionAttempt(state.ExecutionAttempt{
			ID: identity.Attempt(actID, i+1), RunID: runID, ActivationID: actID, RetryNumber: i + 1,
			Executor: node.Executor, Effect: "pure", State: status,
		}); err != nil {
			t.Fatal(err)
		}
	}
	req := workers.ExecuteRequest{Executor: node.Executor, Effect: "pure"}
	ms, err := e.prepareManagedSession(runID, "main", &node, nil, &req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.markManagedSessionInFlight(ms, identity.Attempt(actID, 2)); err != nil {
		t.Fatal(err)
	}
	_, err = e.executeExecute(runID, &node, nil, &EvalContext{subgraph: "main"})
	if err == nil || len(q.ids) != 1 || q.ids[0] != identity.Attempt(actID, 2) {
		t.Fatalf("recovered second attempt should exhaust the original budget: attempts=%v, err=%v", q.ids, err)
	}
}

type lateSessionAccountingExecutor struct {
	retryStarted chan struct{}
	recorded     chan error
	done         chan struct{}
}

func (q *lateSessionAccountingExecutor) SupportsSession(string) bool { return true }

func (q *lateSessionAccountingExecutor) Execute(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
	if req.AttemptID == identity.Attempt(req.ActivationID, 1) {
		select {
		case <-q.retryStarted:
		case <-q.done:
			return workers.ExecuteResult{}, nil
		}
		q.recorded <- req.AccountingSink.Append(*testaccounting.Tokens(11, 0, 0))
		return workers.ExecuteResult{}, nil
	}
	close(q.retryStarted)
	if err := <-q.recorded; err != nil {
		return workers.ExecuteResult{}, err
	}
	return workers.ExecuteResult{Session: &contract.SessionHandle{
		ID: "replacement", Executor: req.Executor, RunnerVersion: "1", OwnerWorker: "worker", OwnerEnvironment: "env",
		ExpiresAt: time.Now().Add(time.Hour),
	}, TurnCompleted: true}, nil
}

func TestLateAccountingStaysWithTimedOutAttempt(t *testing.T) {
	store := state.New()
	seconds := 0.3
	node := Node{ID: "step", Kind: KindExecute, Executor: "agent/example", SessionAffinity: "shared",
		TimeoutSeconds: &seconds, Retry: &RetryPolicy{Effect: "pure", MaxAttempts: 2}}
	p := &Plan{IRVersion: CurrentIRVersion, Name: "late-accounting", Root: "main",
		Subgraphs: map[string]Subgraph{"main": {Nodes: []Node{node}}}}
	q := &lateSessionAccountingExecutor{retryStarted: make(chan struct{}), recorded: make(chan error, 1), done: make(chan struct{})}
	defer close(q.done)
	e := NewEngineWithStore(p, q, store)
	runID, err := e.CreateRun(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Run(runID); err != nil {
		t.Fatal(err)
	}
	attempts, err := store.ListExecutionAttempts(runID, identity.Activation(runID, nil, node.ID))
	if err != nil || len(attempts) != 2 || attempts[0].Accounting == nil || attempts[1].Accounting != nil {
		t.Fatalf("late usage must stay with first attempt: %+v, %v", attempts, err)
	}
}

func TestManagedSessionRecoveryRestoresCommittedInputDigests(t *testing.T) {
	store := state.New()
	node := Node{ID: "step", Kind: KindExecute, Executor: "agent/example", SessionAffinity: "shared"}
	p := &Plan{IRVersion: CurrentIRVersion, Name: "session-recovery", Root: "main",
		Subgraphs: map[string]Subgraph{"main": {Nodes: []Node{node}}}}
	e := NewEngineWithStore(p, workers.NewFake().WithSessionSupport(node.Executor), store)
	runID, err := e.CreateRun(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req := workers.ExecuteRequest{Executor: node.Executor}
	ms, err := e.prepareManagedSession(runID, "main", &node, nil, &req, nil)
	if err != nil {
		t.Fatal(err)
	}
	handle := &contract.SessionHandle{ID: "fixture", Executor: node.Executor, RunnerVersion: "1",
		OwnerWorker: "worker", OwnerEnvironment: "env", ExpiresAt: time.Now().Add(time.Hour)}
	ms.binding.State = state.SessionBindingActive
	ms.binding.LastCommittedTurn = 1
	ms.binding.SelectedExecutor = node.Executor
	ms.binding.Handle = handle
	ms.binding.PriorInputDigests = contract.ComputeSessionInputDigests(map[string]any{"value": "old", "other": true})
	if err := e.markManagedSessionInFlight(ms, "previous-attempt"); err != nil {
		t.Fatal(err)
	}
	digests := contract.ComputeSessionInputDigests(map[string]any{"value": "new"})
	if err := store.RecordSessionTurnReceipt(state.SessionTurnReceipt{
		AttemptID: "previous-attempt", RunID: runID, ActivationID: "previous-activation",
		LogicalKey: ms.logicalKey, SessionGeneration: ms.binding.Generation, TurnNumber: 2,
		Mode: "resume", Executor: node.Executor, Handle: handle, ProviderCompleted: true,
		OutputValidated: true, InputDigests: digests, RecordedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	req = workers.ExecuteRequest{Executor: node.Executor}
	if _, err := e.prepareManagedSession(runID, "main", &node, nil, &req, nil); err != nil {
		t.Fatal(err)
	}
	if req.Session == nil || req.Session.TurnNumber != 3 ||
		req.Session.PriorInputDigests["value"] != digests["value"] ||
		req.Session.PriorInputDigests["other"] != ms.binding.PriorInputDigests["other"] {
		t.Fatalf("unexpected recovered session request: %+v", req.Session)
	}
}
