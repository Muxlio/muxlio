package plan

import (
	"context"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestResolveAvailableExecutorAllowsPastRetryAt(t *testing.T) {
	store := state.New()
	now := time.Now()
	retry := now.Add(-time.Minute)
	if err := workers.RecordAvailability(store, "local", "agent/primary", &contract.Availability{
		Reason: contract.AvailabilityQuotaExhausted, Message: "quota", RetryAt: &retry,
	}, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	engine := NewEngineWithStore(&Plan{IRVersion: "1.0", Name: "t", Root: "root", Subgraphs: map[string]Subgraph{
		"root": {Nodes: []Node{{ID: "step", Kind: KindExecute, Executor: "agent/primary"}}},
	}}, workers.NewFake(), store)
	resolved, err := engine.resolveAvailableExecutor("agent/primary", &Node{ID: "step", Kind: KindExecute, Executor: "agent/primary"})
	if err != nil {
		t.Fatal(err)
	}
	if resolved != "agent/primary" {
		t.Fatalf("past RetryAt should remain eligible for probe recovery, got %q", resolved)
	}
}

func TestResolveAvailableExecutorStillBlocksAuth(t *testing.T) {
	store := state.New()
	if err := workers.RecordAvailability(store, "local", "agent/primary", &contract.Availability{
		Reason: contract.AvailabilityAuthenticationFailed, Message: "auth",
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	engine := NewEngineWithStore(&Plan{IRVersion: "1.0", Name: "t", Root: "root", Subgraphs: map[string]Subgraph{
		"root": {Nodes: []Node{{ID: "step", Kind: KindExecute, Executor: "agent/primary"}}},
	}}, workers.NewFake(), store)
	if _, err := engine.resolveAvailableExecutor("agent/primary", &Node{ID: "step", Kind: KindExecute, Executor: "agent/primary"}); err == nil {
		t.Fatal("auth block without RetryAt must still reject admission")
	}
}

func TestProviderResetLaterThanBackoffSurvivesRestart(t *testing.T) {
	for _, next := range []string{"primary", "fallback"} {
		t.Run(next, func(t *testing.T) {
			store := state.New()
			start := time.Now()
			reset := start.Add(3 * time.Second)
			clock := &manualClock{now: start}
			node := retryTestNode(1)
			deadline := reset
			if next == "fallback" {
				node.FallbackExecutors = []string{next}
				deadline = start.Add(time.Second)
			}
			exec := &scriptedExecutor{
				failures:     map[string]int{"primary": 1},
				availability: &contract.Availability{Reason: contract.AvailabilityQuotaExhausted, RetryAt: &reset},
			}
			crash := &recordingSleeper{clock: clock, crashAfter: 1, err: context.Canceled}
			runUntilCrash(t, newRetryEngine(store, exec, clock, crash), node, context.Canceled)
			rows := attemptRows(t, store)
			if len(rows) != 1 || rows[0].RetryNotBefore == nil || !rows[0].RetryNotBefore.Equal(deadline) {
				t.Fatalf("incorrect eligibility in failed checkpoint: %+v", rows)
			}
			clock.Advance(500 * time.Millisecond)
			sleeper := &recordingSleeper{clock: clock}
			wantWait := deadline.Sub(clock.Now())
			if _, err := newRetryEngine(store, exec, clock, sleeper).executeExecute("run", node, nil, &EvalContext{}); err != nil {
				t.Fatal(err)
			}
			if calls := exec.dispatched(); sleeper.waited() != wantWait || len(calls) != 2 || calls[1].Executor != next {
				t.Fatalf("wait = %v, dispatches = %+v", sleeper.waited(), calls)
			}
		})
	}
}
