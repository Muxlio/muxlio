package plan

import (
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
