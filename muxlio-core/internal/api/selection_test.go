package api

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/diagnostic"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestAnyAgentWorkflowRetryRespectsFailureAndKeyAffinity(t *testing.T) {
	for _, tc := range []struct {
		name, effect                                    string
		session, statelessFallback, timeout, lostWorker bool
	}{
		{name: "retryable", effect: "retryable"},
		{name: "idempotent-with-key", effect: "idempotent-with-key"},
		{name: "session retry", effect: "retryable", session: true},
		{name: "keyed session retry", effect: "idempotent-with-key", session: true},
		{name: "stateless alternative", effect: "retryable", session: true, statelessFallback: true},
		{name: "execution timeout", effect: "pure", session: true, timeout: true},
		{name: "lost worker", effect: "pure", session: true, lostWorker: true},
		{name: "keyed lost worker", effect: "idempotent-with-key", session: true, lostWorker: true},
		{name: "confirmed pre-launch failure", effect: "reconcile", session: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSQLiteStoreForPreflight(t)
			c := NewCoordinator(s)
			if tc.lostWorker {
				c.lease = 500 * time.Millisecond
			}
			caps := []state.WorkerCapability{readyCapability("agent/a", "1"), readyCapability("agent/b", "1")}
			for i := range caps {
				caps[i].Contract = &contract.AdapterManifest{Capabilities: map[string]bool{
					contract.CapabilityIdempotencyKey: true, contract.CapabilitySession: i == 0 || !tc.statelessFallback,
				}}
			}
			registerWorker(t, s, "worker", caps, map[string]string{workers.SessionEnvironmentLabel: "test-environment"})
			p := minimalPlan("any")
			node := &p.Subgraphs["root"].Nodes[0]
			node.Retry = &plan.RetryPolicy{Effect: tc.effect, MaxAttempts: 2}
			if tc.session {
				node.SessionPolicy = plan.SessionPolicyReuse
			}
			if tc.timeout {
				seconds := 1.0
				node.TimeoutSeconds = &seconds
			}
			e := plan.NewEngineWithStore(&p, c, s)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			e.Context = ctx
			id, err := e.CreateRun(json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			exited := make(chan struct{})
			go func() {
				defer close(exited)
				done <- e.Run(id)
			}()
			defer func() {
				cancel()
				<-exited
			}()
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			want := []string{"agent/a", "agent/b"}
			if tc.effect == "idempotent-with-key" {
				want[1] = "agent/a"
			}
			for index, name := range want {
				var a *WorkerAssignment
				for a == nil {
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case err := <-done:
						t.Fatalf("workflow ended before retry: %v", err)
					case <-ticker.C:
						a, err = c.NextAssignmentForInstance("worker", "worker-inst")
						if err != nil {
							t.Fatal(err)
						}
					}
				}
				var req workers.ExecuteRequest
				if err := json.Unmarshal(a.Request, &req); err != nil {
					t.Fatal(err)
				}
				if req.Executor != name {
					t.Fatalf("attempt %d selected %s, want %s", index+1, req.Executor, name)
				}
				completion := WorkerCompletion{AssignmentID: a.AssignmentID, RunID: id, ActivationID: a.ActivationID,
					AttemptID: a.AttemptID, CoordinatorEpoch: a.CoordinatorEpoch, Generation: a.Generation, State: "succeeded"}
				if tc.session {
					generation := index + 1
					if tc.effect == "reconcile" {
						generation = 1 // The rejected create never opened a conversation.
					}
					if req.Session == nil || req.Session.Mode != "create" || req.Session.Generation != generation || req.Session.TurnNumber != 1 {
						t.Fatalf("attempt %d must create a new conversation: %+v", index+1, req.Session)
					}
					started := time.Now()
					completion.WorkerStartedAt = &started
					if index > 0 && tc.statelessFallback {
						if !req.Session.AllowStateless {
							t.Fatal("optional retry lost stateless fallback permission")
						}
						completion.SessionUnavailable = true
					} else if index > 0 {
						completion.Session = &contract.SessionHandle{ID: "replacement", Executor: req.Executor, RunnerVersion: "1",
							OwnerWorker: "worker", OwnerEnvironment: "test-environment", ExpiresAt: time.Now().Add(time.Hour)}
						completion.TurnCompleted = true
					}
				}
				if index == 0 {
					if tc.timeout || tc.lostWorker {
						continue
					}
					completion.State = "failed"
					if tc.effect == "reconcile" {
						completion.WorkerStartedAt = nil
						detail := diagnostic.New("MUXLIO_INCOMPATIBLE_REQUIREMENTS", "runtime", "session setup failed", "")
						completion.Error = &WorkerError{Message: detail.Message, Diagnostic: &detail}
					}
				}
				if err := c.Complete("worker", completion); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			attempts, err := s.ListExecutionAttempts(id, "")
			if err != nil || len(attempts) != 2 || attempts[0].Executor != want[0] || attempts[1].Executor != want[1] || attempts[1].State != "succeeded" {
				t.Fatalf("incorrect persisted identities: %+v %v", attempts, err)
			}
			if tc.statelessFallback {
				receipt, err := s.GetSessionTurnReceipt(attempts[1].ID)
				if err != nil || receipt == nil || receipt.Mode != "stateless" || !receipt.OutputValidated {
					t.Fatalf("expected a successful stateless receipt: %+v, %v", receipt, err)
				}
			}
			if tc.lostWorker {
				receipt, err := s.GetSessionTurnReceipt(attempts[0].ID)
				if err != nil || receipt == nil || receipt.NotStarted || receipt.ProviderCompleted ||
					attempts[0].State != "failed" || attempts[0].AwaitReconciliationReason != "" {
					t.Fatalf("lost attempt must retain its unconfirmed outcome without blocking retry: %+v, %+v, %v", attempts[0], receipt, err)
				}
			}
			if tc.effect == "reconcile" {
				receipt, err := s.GetSessionTurnReceipt(attempts[0].ID)
				if err != nil || receipt == nil || !receipt.NotStarted || attempts[0].AwaitReconciliationReason != "" {
					t.Fatalf("expected a pre-launch failure without reconciliation: %+v, %+v, %v", attempts[0], receipt, err)
				}
			}
		})
	}
}

func TestAnyAgentWorkflowDispatchesConcreteAgents(t *testing.T) {
	s := newSQLiteStoreForPreflight(t)
	c := NewCoordinator(s)
	registerWorker(t, s, "worker", []state.WorkerCapability{readyCapability("agent/a", "1"), readyCapability("agent/b", "1")}, nil)
	var p plan.Plan
	if err := json.Unmarshal([]byte(`{"irVersion":"1.0","name":"automatic","root":"root","subgraphs":{"root":{"nodes":[{"id":"first","kind":"execute","executor":"any","task":"Return result","outputs":{"result":{}}},{"id":"second","kind":"execute","executor":"agent/any","task":"Return result","inputs":{"previous":{"ref":{"node":"first","port":"result"}}},"outputs":{"result":{}}}]}}}`), &p); err != nil {
		t.Fatal(err)
	}
	e := plan.NewEngineWithStore(&p, c, s)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	e.Context = ctx
	id, err := e.CreateRun(json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- e.Run(id) }()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for _, want := range []string{"agent/a", "agent/b"} {
		var assignment *WorkerAssignment
		for assignment == nil {
			select {
			case <-ctx.Done():
				t.Fatal("workflow did not dispatch", ctx.Err())
			case err := <-done:
				t.Fatalf("workflow ended before dispatch: %v", err)
			case <-ticker.C:
				assignment, err = c.NextAssignmentForInstance("worker", "worker-inst")
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		var req workers.ExecuteRequest
		if err := json.Unmarshal(assignment.Request, &req); err != nil {
			t.Fatal(err)
		}
		if req.Executor != want {
			t.Fatalf("dispatched %q, want %q", req.Executor, want)
		}
		attempts, err := s.ListExecutionAttempts(id, assignment.ActivationID)
		if err != nil || len(attempts) != 1 || attempts[0].Executor != want {
			t.Fatalf("selection not durable: %+v %v", attempts, err)
		}
		if err := c.Complete("worker", WorkerCompletion{AssignmentID: assignment.AssignmentID, RunID: id, ActivationID: assignment.ActivationID, AttemptID: assignment.AttemptID, CoordinatorEpoch: assignment.CoordinatorEpoch, Generation: assignment.Generation, State: "succeeded", Outputs: map[string]any{"result": "done"}}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestAnyAgentPreflightAndSelectionAgree(t *testing.T) {
	s := newSQLiteStoreForPreflight(t)
	c := NewCoordinator(s)
	registerWorker(t, s, "worker", []state.WorkerCapability{unreadyCapability("agent/a"), readyCapability("agent/b", "1"), readyCapability("command", "1")}, nil)
	for _, selector := range []string{"any", "agent/any"} {
		p := minimalPlan(selector)
		p.Subgraphs["root"].Nodes[0].Params = json.RawMessage(`{"executionPolicy":{"required":true,"allowedCapabilities":["agent/b"]}}`)
		preflight := PreflightRun(&p, nil, s)
		if !preflight.Feasible {
			t.Fatalf("preflight rejected selector: %+v", preflight)
		}
		req := workers.ExecuteRequest{Executor: selector, Policy: &workers.ExecutionPolicy{Required: true, AllowedCapabilities: []string{"agent/b"}}}
		if err := c.prepareAgentSelection(&req, false); err != nil {
			t.Fatalf("selection validation: %v", err)
		}
	}
	if err := c.store.RegisterWorker(state.Worker{ID: "worker", Draining: true, Capacity: 4, LastSeen: time.Now(), Capabilities: []state.WorkerCapability{readyCapability("agent/b", "1")}}); err != nil {
		t.Fatal(err)
	}
	req := workers.ExecuteRequest{Executor: "any"}
	if err := c.prepareAgentSelection(&req, false); err == nil {
		t.Fatal("selected draining worker")
	}
	p := minimalPlan("any")
	if result := PreflightRun(&p, nil, s); result.Feasible {
		t.Fatal("preflight accepted draining worker")
	}
}

func TestAnyAgentPreflightShowsRuntimeAvailability(t *testing.T) {
	s := newSQLiteStoreForPreflight(t)
	registerWorker(t, s, "worker", []state.WorkerCapability{readyCapability("agent/a", "1"), readyCapability("agent/b", "1")}, nil)
	now := time.Now()
	reset := now.Add(72 * time.Hour)
	binding := state.ExecutorBinding{WorkerID: "worker", Executor: "agent/a"}
	if err := s.(state.AvailabilityStore).MarkExecutorUnavailable(binding, contract.Availability{Reason: contract.AvailabilityQuotaExhausted, RetryAt: &reset}, now); err != nil {
		t.Fatal(err)
	}
	p := minimalPlan("agent/any")
	resp := PreflightRun(&p, nil, s)
	if !resp.Feasible {
		t.Fatalf("healthy alternative should remain eligible: %+v", resp)
	}
	found := false
	for _, evidence := range resp.Executors[0].WorkerEvidence {
		if evidence.Capability.Name == "agent/a" {
			found = true
			block := evidence.Availability
			if !evidence.AvailabilityBlocked || block == nil || block.RetrySource != state.RetrySourceCooldown ||
				block.ProviderResetAt == nil || !block.ProviderResetAt.Equal(reset) {
				t.Fatalf("missing runtime availability evidence: %+v", evidence)
			}
		}
	}
	if !found {
		t.Fatal("blocked candidate missing from preflight")
	}
	p.Subgraphs["root"].Nodes[0].Params = json.RawMessage(`{"executionPolicy":{"required":true,"allowedCapabilities":["agent/a"]}}`)
	if resp := PreflightRun(&p, nil, s); resp.Feasible {
		t.Fatalf("blocked candidate should be ineligible: %+v", resp)
	}
}
