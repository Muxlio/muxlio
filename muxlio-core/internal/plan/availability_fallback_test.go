package plan

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestExecuteFallsBackWhenPrimaryAlreadyUnavailable(t *testing.T) {
	store := state.New()
	if err := workers.RecordAvailability(store, "local", "agent/primary", &contract.Availability{
		Reason: contract.AvailabilityQuotaExhausted, Message: "quota",
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	fake := workers.NewFake().ByExecutor("agent/fallback", workers.ExecuteResult{
		Outputs: map[string]any{"result": "ok"},
	})
	engine := NewEngineWithStore(&Plan{IRVersion: "1.0", Name: "t", Root: "root", Subgraphs: map[string]Subgraph{
		"root": {Nodes: []Node{{ID: "step", Kind: KindExecute, Executor: "agent/primary"}}},
	}}, fake, store)
	node := &Node{
		ID: "step", Kind: KindExecute, Executor: "agent/primary",
		FallbackExecutors: []string{"agent/fallback"},
		Retry:             &RetryPolicy{MaxAttempts: 2, Effect: "retryable"},
	}
	if _, err := engine.executeExecute("run", node, nil, &EvalContext{}); err != nil {
		t.Fatal(err)
	}
	attempts, err := store.ListExecutionAttempts("run", "run:step")
	if err != nil {
		t.Fatal(err)
	}
	var sawPrimaryFail, sawFallbackOK bool
	for _, a := range attempts {
		if a.Executor == "agent/primary" && a.State == "failed" && strings.Contains(a.Failure, "executor unavailable") {
			sawPrimaryFail = true
		}
		if a.Executor == "agent/fallback" && a.State == "succeeded" {
			sawFallbackOK = true
		}
	}
	if !sawPrimaryFail || !sawFallbackOK {
		t.Fatalf("expected primary unavailable failure then fallback success: %+v", attempts)
	}
}

func TestEmptyLocalAgentPoolRespectsFallbackRetryPolicy(t *testing.T) {
	for _, effect := range []string{"retryable", "nonretryable"} {
		t.Run(effect, func(t *testing.T) {
			store := state.New()
			fake := workers.NewFake().
				ByExecutor("agent/a", workers.ExecuteResult{}).
				ByExecutor("generic/backup", workers.ExecuteResult{})
			engine := NewEngineWithStore(&Plan{}, fake, store)
			node := &Node{
				ID: "step", Executor: "agent/any", ExcludedExecutors: []string{"agent/a"},
				FallbackExecutors: []string{"generic/backup"},
				Retry:             &RetryPolicy{MaxAttempts: 2, Effect: effect},
			}
			_, err := engine.executeExecute("run", node, nil, &EvalContext{})
			calls := fake.Calls()
			if effect == "nonretryable" {
				if !errors.Is(err, state.ErrExecutorUnavailable) || len(calls) != 0 {
					t.Fatalf("expected an unavailable error without dispatch: err=%v calls=%+v", err, calls)
				}
				return
			}
			if err != nil || len(calls) != 1 || calls[0].Executor != "generic/backup" {
				t.Fatalf("expected only the backup to run: err=%v calls=%+v", err, calls)
			}
			attempts, err := store.ListExecutionAttempts("run", "run:step")
			if err != nil || len(attempts) != 2 || attempts[0].Executor != "agent/any" ||
				attempts[0].State != "failed" || attempts[1].State != "succeeded" {
				t.Fatalf("expected failed selection and successful backup attempts: err=%v attempts=%+v", err, attempts)
			}
		})
	}
}

func TestUnavailableAttemptsRespectRunBudget(t *testing.T) {
	store := state.New()
	if err := workers.RecordAvailability(store, "local", "agent/primary", &contract.Availability{
		Reason: contract.AvailabilityQuotaExhausted,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	limit := 1
	fake := workers.NewFake()
	engine := NewEngineWithStore(&Plan{Limits: &RunLimits{MaxAttempts: &limit}}, fake, store)
	node := &Node{
		ID: "step", Kind: KindExecute, Executor: "agent/primary",
		Retry: &RetryPolicy{MaxAttempts: 3, Effect: "retryable"},
	}
	_, err := engine.executeExecute("run", node, nil, &EvalContext{})
	if err == nil || !strings.Contains(err.Error(), "maxAttempts") {
		t.Fatalf("expected attempt budget error, got %v", err)
	}
	attempts, err := store.ListExecutionAttempts("run", "run:step")
	if err != nil || len(attempts) != limit || len(fake.Calls()) != 0 {
		t.Fatalf("attempts=%+v launches=%d err=%v", attempts, len(fake.Calls()), err)
	}
}

func TestResolveAvailableExecutorAllowsOtherWorkerWhenOneBlocked(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now()
	if err := store.RegisterWorker(state.Worker{
		ID: "w1", Capacity: 1, LastSeen: now,
		Capabilities: []state.WorkerCapability{{Name: "agent/primary"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterWorker(state.Worker{
		ID: "w2", Capacity: 1, LastSeen: now,
		Capabilities: []state.WorkerCapability{{Name: "agent/primary"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := workers.RecordAvailability(store, "w1", "agent/primary", &contract.Availability{
		Reason: contract.AvailabilityQuotaExhausted, Message: "quota",
	}, now); err != nil {
		t.Fatal(err)
	}
	engine := NewEngineWithStore(&Plan{IRVersion: "1.0", Name: "t", Root: "root", Subgraphs: map[string]Subgraph{
		"root": {Nodes: []Node{{ID: "step", Kind: KindExecute, Executor: "agent/primary"}}},
	}}, workers.NewFake(), store)
	got, err := engine.resolveAvailableExecutor("agent/primary", &Node{Executor: "agent/primary"})
	if err != nil || got != "agent/primary" {
		t.Fatalf("eligible worker must keep prepare open: got %q err %v", got, err)
	}
}

func TestResolveAvailableExecutorRejectsWhenAllWorkersBlocked(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now()
	if err := store.RegisterWorker(state.Worker{
		ID: "w1", Capacity: 1, LastSeen: now,
		Capabilities: []state.WorkerCapability{{Name: "agent/primary"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := workers.RecordAvailability(store, "w1", "agent/primary", &contract.Availability{
		Reason: contract.AvailabilityAuthenticationFailed, Message: "auth",
	}, now); err != nil {
		t.Fatal(err)
	}
	engine := NewEngineWithStore(&Plan{IRVersion: "1.0", Name: "t", Root: "root", Subgraphs: map[string]Subgraph{
		"root": {Nodes: []Node{{ID: "step", Kind: KindExecute, Executor: "agent/primary"}}},
	}}, workers.NewFake(), store)
	if _, err := engine.resolveAvailableExecutor("agent/primary", &Node{Executor: "agent/primary"}); err == nil {
		t.Fatal("all capable workers blocked must reject prepare")
	}
}

func placementPlan(poll float64) *Plan {
	return &Plan{IRVersion: "1.0", Name: "placement", Placement: &PlacementPolicy{Version: "1", PollSeconds: &poll}}
}

func placementEngine(t *testing.T, plan *Plan, fake *workers.FakeExecutor, store *state.Memory) *Engine {
	t.Helper()
	return NewEngineWithStore(plan, fake, store)
}

func TestPlacementWaitsUntilExecutorEligible(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fallbacks []string
		expect    string
	}{
		{name: "primary only", expect: "agent/primary"},
		{name: "both blocked", fallbacks: []string{"agent/other"}, expect: "agent/primary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := state.New()
			eligible := time.Now().Add(150 * time.Millisecond)
			if err := workers.RecordAvailability(store, "local", "agent/primary", &contract.Availability{
				Reason: contract.AvailabilityQuotaExhausted, Message: "quota", RetryAt: &eligible,
			}, time.Now()); err != nil {
				t.Fatal(err)
			}
			for _, fb := range tc.fallbacks {
				if err := workers.RecordAvailability(store, "local", fb, &contract.Availability{
					Reason: contract.AvailabilityQuotaExhausted, Message: "quota", RetryAt: &eligible,
				}, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			fake := workers.NewFake().ByExecutor("agent/primary", workers.ExecuteResult{
				Outputs: map[string]any{"result": "ok"},
			}).ByExecutor("agent/other", workers.ExecuteResult{
				Outputs: map[string]any{"result": "ok"},
			})
			engine := placementEngine(t, placementPlan(0.02), fake, store)
			qt := 0.8
			node := &Node{
				ID: "step", Kind: KindExecute, Executor: "agent/primary",
				FallbackExecutors: tc.fallbacks, QueueTimeoutSeconds: &qt,
			}
			start := time.Now()
			if _, err := engine.executeExecute("run", node, nil, &EvalContext{}); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
				t.Fatalf("placement should have waited for eligibility, finished after %s", elapsed)
			}
			attempts, err := store.ListExecutionAttempts("run", "run:step")
			if err != nil {
				t.Fatal(err)
			}
			if len(attempts) != 1 || attempts[0].Executor != tc.expect || attempts[0].State != "succeeded" {
				t.Fatalf("expected a single successful attempt on %s without consumed slots: %+v", tc.expect, attempts)
			}
			calls := fake.Calls()
			if len(calls) != 1 || calls[0].Executor != tc.expect {
				t.Fatalf("expected a single invocation on %s: %+v", tc.expect, calls)
			}
		})
	}
}

// selectFailExecutor simulates deferred any-agent selection finding no admissible agent.
type selectFailExecutor struct {
	workers.Executor
	selectErr error
}

func (s *selectFailExecutor) SelectExecutor(workers.ExecuteRequest, map[string]int) (string, error) {
	return "", s.selectErr
}

func TestPlacementAnyAgentSelectFailureUsesAuthorizedFallback(t *testing.T) {
	fake := workers.NewFake().ByExecutor("agent/fallback", workers.ExecuteResult{
		Outputs: map[string]any{"result": "ok"},
	})
	store := state.New()
	engine := NewEngineWithStore(placementPlan(0.02), &selectFailExecutor{
		Executor:  fake,
		selectErr: fmt.Errorf("%w: no compatible agent", state.ErrExecutorUnavailable),
	}, store)
	node := &Node{
		ID: "step", Kind: KindExecute, Executor: "any",
		FallbackExecutors: []string{"agent/fallback"},
		Retry:             &RetryPolicy{MaxAttempts: 2, Effect: "retryable"},
	}
	if _, err := engine.executeExecute("run", node, nil, &EvalContext{}); err != nil {
		t.Fatal(err)
	}
	attempts, err := engine.store.ListExecutionAttempts("run", "run:step")
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 1 || attempts[0].Executor != "agent/fallback" || attempts[0].State != "succeeded" {
		t.Fatalf("expected fallback to run without a failed attempt slot: %+v", attempts)
	}
	if calls := fake.Calls(); len(calls) != 1 || calls[0].Executor != "agent/fallback" {
		t.Fatalf("expected a single fallback invocation: %+v", calls)
	}
}

func TestPlacementUsesAuthorizedFallbackWithoutConsumingAttempt(t *testing.T) {
	store := state.New()
	far := time.Now().Add(time.Hour)
	if err := workers.RecordAvailability(store, "local", "agent/primary", &contract.Availability{
		Reason: contract.AvailabilityQuotaExhausted, Message: "quota", RetryAt: &far,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	fake := workers.NewFake().ByExecutor("agent/fallback", workers.ExecuteResult{
		Outputs: map[string]any{"result": "ok"},
	})
	engine := placementEngine(t, placementPlan(0.02), fake, store)
	node := &Node{
		ID: "step", Kind: KindExecute, Executor: "agent/primary",
		FallbackExecutors: []string{"agent/fallback"},
		Retry:             &RetryPolicy{MaxAttempts: 2, Effect: "retryable"},
	}
	if _, err := engine.executeExecute("run", node, nil, &EvalContext{}); err != nil {
		t.Fatal(err)
	}
	attempts, err := store.ListExecutionAttempts("run", "run:step")
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 1 || attempts[0].Executor != "agent/fallback" || attempts[0].State != "succeeded" {
		t.Fatalf("expected the fallback to take the first attempt without a failed slot: %+v", attempts)
	}
	if calls := fake.Calls(); len(calls) != 1 || calls[0].Executor != "agent/fallback" {
		t.Fatalf("expected a single fallback invocation: %+v", calls)
	}
}

func TestPlacementRefusesUnauthorizedFallback(t *testing.T) {
	store := state.New()
	far := time.Now().Add(time.Hour)
	if err := workers.RecordAvailability(store, "local", "agent/primary", &contract.Availability{
		Reason: contract.AvailabilityQuotaExhausted, Message: "quota", RetryAt: &far,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	fake := workers.NewFake().ByExecutor("protected/ops", workers.ExecuteResult{
		Outputs: map[string]any{"result": "ok"},
	})
	engine := placementEngine(t, placementPlan(0.02), fake, store)
	engine.AuthorityChecker = func(string, *state.ExecutionAuthority) (*state.ExecutionAuthority, string, error) {
		return &state.ExecutionAuthority{}, "rev1", nil
	}
	qt := 0.3
	node := &Node{
		ID: "step", Kind: KindExecute, Executor: "agent/primary",
		FallbackExecutors: []string{"protected/ops"}, QueueTimeoutSeconds: &qt,
	}
	start := time.Now()
	_, err := engine.executeExecute("run", node, nil, &EvalContext{})
	if err == nil || !errors.Is(err, state.ErrExecutorUnavailable) || !strings.Contains(err.Error(), "queue deadline") {
		t.Fatalf("expected a bounded unavailability error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("wait should be bounded by the queue deadline, took %s", elapsed)
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Fatalf("unauthorized fallback must not be invoked: %+v", calls)
	}
	attempts, listErr := store.ListExecutionAttempts("run", "run:step")
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(attempts) != 0 {
		t.Fatalf("no attempt may be consumed while waiting: %+v", attempts)
	}
	events, listErr := store.GetEvents("run", 0, 0)
	if listErr != nil {
		t.Fatal(listErr)
	}
	sawWaiting := false
	for _, ev := range events {
		if ev.Type == "placement.waiting" {
			sawWaiting = true
		}
	}
	if !sawWaiting {
		t.Fatalf("the blocking reason must stay visible while waiting: %+v", events)
	}
}

func TestPlacementRespectsExecutorRestrictions(t *testing.T) {
	far := time.Now().Add(time.Hour)
	blocked := func(t *testing.T, store *state.Memory, executors ...string) {
		t.Helper()
		for _, ex := range executors {
			if err := workers.RecordAvailability(store, "local", ex, &contract.Availability{
				Reason: contract.AvailabilityQuotaExhausted, Message: "quota", RetryAt: &far,
			}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("fixed executor waits instead of failing over", func(t *testing.T) {
		store := state.New()
		blocked(t, store, "agent/primary")
		fake := workers.NewFake().ByExecutor("agent/other", workers.ExecuteResult{Outputs: map[string]any{"result": "ok"}})
		engine := placementEngine(t, placementPlan(0.02), fake, store)
		qt := 0.25
		node := &Node{ID: "step", Kind: KindExecute, Executor: "agent/primary", QueueTimeoutSeconds: &qt}
		_, err := engine.executeExecute("run", node, nil, &EvalContext{})
		if err == nil || !errors.Is(err, state.ErrExecutorUnavailable) {
			t.Fatalf("a fixed executor must wait for itself, got %v", err)
		}
		if calls := fake.Calls(); len(calls) != 0 {
			t.Fatalf("no other executor may run: %+v", calls)
		}
	})
	t.Run("excluded fallback is not a candidate", func(t *testing.T) {
		store := state.New()
		blocked(t, store, "agent/primary")
		fake := workers.NewFake().ByExecutor("agent/other", workers.ExecuteResult{Outputs: map[string]any{"result": "ok"}})
		engine := placementEngine(t, placementPlan(0.02), fake, store)
		qt := 0.25
		node := &Node{ID: "step", Kind: KindExecute, Executor: "agent/primary",
			FallbackExecutors: []string{"agent/other"}, ExcludedExecutors: []string{"agent/other"}, QueueTimeoutSeconds: &qt}
		_, err := engine.executeExecute("run", node, nil, &EvalContext{})
		if err == nil || !errors.Is(err, state.ErrExecutorUnavailable) {
			t.Fatalf("excluded fallbacks must not be placed, got %v", err)
		}
		if calls := fake.Calls(); len(calls) != 0 {
			t.Fatalf("excluded fallback must not run: %+v", calls)
		}
	})
	t.Run("keyed effect replays on its bound executor", func(t *testing.T) {
		store := state.New()
		blocked(t, store, "agent/pinned")
		if err := store.RecordExecutionAttempt(state.ExecutionAttempt{
			ID: "run:step:2", RunID: "run", ActivationID: "run:step", RetryNumber: 1,
			Executor: "agent/pinned", State: "failed", StartedAt: time.Now(), FinishedAt: time.Now(),
			Failure: "quota", Effect: "idempotency-key", IdempotencyKey: "key-1",
		}); err != nil {
			t.Fatal(err)
		}
		fake := workers.NewFake().ByExecutor("agent/other", workers.ExecuteResult{Outputs: map[string]any{"result": "ok"}})
		engine := placementEngine(t, placementPlan(0.02), fake, store)
		qt := 0.25
		node := &Node{ID: "step", Kind: KindExecute, Executor: "agent/pinned",
			FallbackExecutors: []string{"agent/other"}, QueueTimeoutSeconds: &qt,
			Retry: &RetryPolicy{MaxAttempts: 2, Effect: "idempotency-key", IdempotencyKey: "key-1"}}
		_, err := engine.executeExecute("run", node, nil, &EvalContext{})
		if err == nil || !errors.Is(err, state.ErrExecutorUnavailable) {
			t.Fatalf("keyed replay must stay on its executor, got %v", err)
		}
		if calls := fake.Calls(); len(calls) != 0 {
			t.Fatalf("keyed replay must not fall back: %+v", calls)
		}
	})
}

func TestPlacementQueueDeadlineSurvivesRestart(t *testing.T) {
	store := state.New()
	far := time.Now().Add(time.Hour)
	if err := workers.RecordAvailability(store, "local", "agent/primary", &contract.Availability{
		Reason: contract.AvailabilityQuotaExhausted, Message: "quota", RetryAt: &far,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	fake := workers.NewFake()
	plan := placementPlan(0.02)
	engine := placementEngine(t, plan, fake, store)
	qt := 0.6
	node := &Node{ID: "step", Kind: KindExecute, Executor: "agent/primary", QueueTimeoutSeconds: &qt}
	done := make(chan error, 1)
	go func() {
		_, err := engine.executeExecute("run", node, nil, &EvalContext{})
		done <- err
	}()
	deadlinePersisted := false
	for i := 0; i < 100 && !deadlinePersisted; i++ {
		events, err := store.GetEvents("run", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range events {
			if ev.Type == "placement.wait" {
				deadlinePersisted = true
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !deadlinePersisted {
		t.Fatal("placement wait must persist its queue deadline")
	}
	engine.Cancel()
	if err := <-done; err == nil {
		t.Fatal("cancelled run must fail")
	}

	restarted := placementEngine(t, placementPlan(0.02), workers.NewFake(), store)
	start := time.Now()
	_, err := restarted.executeExecute("run", node, nil, &EvalContext{})
	if err == nil || !errors.Is(err, state.ErrExecutorUnavailable) || !strings.Contains(err.Error(), "queue deadline") {
		t.Fatalf("recovered placement must fail at the original queue deadline, got %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 600*time.Millisecond {
		t.Fatalf("the original queue deadline must bound the recovered wait, took %s", elapsed)
	}
}

func TestPlacementRealInvocationReturningQuotaConsumesBudget(t *testing.T) {
	store := state.New()
	fake := workers.NewFake().ByExecutor("agent/primary", workers.ExecuteResult{
		Error:        "quota exhausted",
		Availability: &contract.Availability{Reason: contract.AvailabilityQuotaExhausted, Message: "quota"},
	})
	engine := placementEngine(t, placementPlan(0.02), fake, store)
	node := &Node{
		ID: "step", Kind: KindExecute, Executor: "agent/primary",
		Retry: &RetryPolicy{MaxAttempts: 1, Effect: "nonretryable"},
	}
	_, err := engine.executeExecute("run", node, nil, &EvalContext{})
	if err == nil || !strings.Contains(err.Error(), "quota exhausted") {
		t.Fatalf("an invoked operation failing with quota is a real failure, got %v", err)
	}
	attempts, listErr := store.ListExecutionAttempts("run", "run:step")
	if listErr != nil {
		t.Fatal(listErr)
	}
	if len(attempts) != 1 {
		t.Fatalf("the invoked attempt must be recorded: %+v", attempts)
	}
	if attempts[0].State != "failed" && attempts[0].State != "awaiting_reconciliation" {
		t.Fatalf("an invoked operation with unknown effects must hold or fail its attempt: %+v", attempts)
	}
	if calls := fake.Calls(); len(calls) != 1 {
		t.Fatalf("exactly one invocation expected: %+v", calls)
	}
	blocked, lookupErr := store.GetExecutorUnavailability(state.ExecutorBinding{WorkerID: "local", Executor: "agent/primary"})
	if lookupErr != nil {
		t.Fatal(lookupErr)
	}
	if blocked == nil || blocked.Reason != contract.AvailabilityQuotaExhausted {
		t.Fatalf("the quota report must be recorded for future placement: %+v", blocked)
	}
}

func TestPlacementValidationRejectsUnknownPolicy(t *testing.T) {
	p := placementPlan(0.02)
	p.Placement.Version = "2"
	if err := p.Placement.validate(); err == nil {
		t.Fatal("unknown placement version must be rejected")
	}
	p.Placement.Version = "1"
	p.Placement.Mode = "batch"
	if err := p.Placement.validate(); err == nil {
		t.Fatal("unknown placement mode must be rejected")
	}
	p.Placement.Mode = ""
	if err := p.Placement.validate(); err != nil {
		t.Fatalf("version 1 wait policy must validate: %v", err)
	}
}

func TestLegacyUnavailabilityStillConsumesAttempt(t *testing.T) {
	store := state.New()
	if err := workers.RecordAvailability(store, "local", "agent/primary", &contract.Availability{
		Reason: contract.AvailabilityQuotaExhausted,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	fake := workers.NewFake().ByExecutor("agent/fallback", workers.ExecuteResult{
		Outputs: map[string]any{"result": "ok"},
	})
	// No placement policy: legacy plan.
	engine := NewEngineWithStore(&Plan{IRVersion: "1.0", Name: "t"}, fake, store)
	node := &Node{
		ID: "step", Kind: KindExecute, Executor: "agent/primary",
		FallbackExecutors: []string{"agent/fallback"},
		Retry:             &RetryPolicy{MaxAttempts: 2, Effect: "retryable"},
	}
	if _, err := engine.executeExecute("run", node, nil, &EvalContext{}); err != nil {
		t.Fatal(err)
	}
	attempts, err := store.ListExecutionAttempts("run", "run:step")
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2 || attempts[0].State != "failed" || attempts[1].State != "succeeded" {
		t.Fatalf("legacy plans must keep failed-attempt semantics: %+v", attempts)
	}
}
