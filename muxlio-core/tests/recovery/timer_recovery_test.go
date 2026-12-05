package recovery

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

// TestTimerRecoveryAcrossCoordinatorRestart tests that pending timers for
// interrupted runs are preserved across store reopen and can be due/fired.
func TestTimerRecoveryAcrossCoordinatorRestart(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "coordinator.db")

	store1, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	timerPlan := &plan.Plan{
		Name:      "timer-workflow",
		IRVersion: "1.0",
		Root:      "root",
		Subgraphs: map[string]plan.Subgraph{
			"root": {
				Nodes: []plan.Node{
					{
						ID:           "wait_1",
						Kind:         plan.KindWait,
						WaitFor:      "timer",
						TimerSeconds: floatPtr(60), // long timer
					},
				},
			},
		},
	}
	if _, err := timerPlan.ComputeDigest(); err != nil {
		t.Fatal(err)
	}

	exec := workers.NewFake()
	eng1 := plan.NewEngineWithStore(timerPlan, exec, store1)
	runID, err := eng1.CreateRun([]byte("{}"))
	if err != nil {
		t.Fatal(err)
	}

	// Schedule a timer simulating an active wait node
	dueAt := time.Now().Add(-1 * time.Second) // Due in the past (already elapsed)
	timerID := runID + "/wait_1:timer"
	if err := store1.ScheduleTimer(timerID, runID, runID+"/wait_1", dueAt, nil); err != nil {
		t.Fatal(err)
	}

	// Close store1 simulating coordinator crash / reboot
	if err := store1.Close(); err != nil {
		t.Fatal(err)
	}

	// Coordinator restarts and reopens store
	store2, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()

	// Verify that timers survive and can be polled/fired
	dueTimers, err := store2.DueTimers(time.Now())
	if err != nil {
		t.Fatalf("polling due timers failed after restart: %v", err)
	}
	if len(dueTimers) != 1 {
		t.Fatalf("expected 1 due timer after restart, got %d", len(dueTimers))
	}
	if dueTimers[0].ID != timerID {
		t.Errorf("expected timer ID %s, got %s", timerID, dueTimers[0].ID)
	}

	// Verify run recovery reconstructed the engine
	recovered, err := plan.RecoverRuns(store2, exec)
	if err != nil {
		t.Fatalf("RecoverRuns failed: %v", err)
	}
	if _, ok := recovered[runID]; !ok {
		t.Errorf("expected run %s to be recovered, recovered: %v", runID, recovered)
	}
}

func floatPtr(f float64) *float64 {
	return &f
}

// Recovery of a failed execution uses its checkpoint directly. The timer
// subsystem owns workflow waits and must have no timer to fire for a retry.
func TestElapsedRetryEligibilityAcrossCoordinatorRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coordinator.db")
	first, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	p := &plan.Plan{
		Name: "retry-workflow", IRVersion: "1.0", Root: "root",
		Subgraphs: map[string]plan.Subgraph{"root": {Nodes: []plan.Node{{
			ID: "step", Kind: plan.KindExecute, Executor: "example",
			Retry: &plan.RetryPolicy{MaxAttempts: 2, BackoffSeconds: 30, Effect: "pure"},
		}}}},
	}
	if _, err := p.ComputeDigest(); err != nil {
		t.Fatal(err)
	}
	exec := workers.NewFake()
	runID, err := plan.NewEngineWithStore(p, exec, first).CreateRun([]byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	actID := identity.Activation(runID, nil, "step")
	if err := first.SetRunState(runID, plan.RunRunning); err != nil {
		t.Fatal(err)
	}
	if err := first.CreateActivation(&state.Activation{
		ID: actID, RunID: runID, NodeID: "step", State: plan.ActRunning,
	}); err != nil {
		t.Fatal(err)
	}
	eligible := time.Now().Add(-time.Second)
	if err := first.RecordExecutionAttempt(state.ExecutionAttempt{
		ID: identity.Attempt(actID, 1), RunID: runID, ActivationID: actID, RetryNumber: 1,
		Executor: "example", State: "failed", Effect: "pure", Failure: "execution failed",
		StartedAt: eligible.Add(-2 * time.Second), FinishedAt: eligible.Add(-time.Second), RetryNotBefore: &eligible,
	}); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if timers, err := reopened.DueTimers(time.Now().Add(time.Hour)); err != nil || len(timers) != 0 {
		t.Fatalf("unexpected workflow timers: %v, %v", timers, err)
	}
	recovered, err := plan.RecoverRuns(reopened, exec)
	if err != nil {
		t.Fatal(err)
	}
	engine := recovered[runID]
	if engine == nil {
		t.Fatal("run missing from recovery")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	engine.Context = ctx
	if err := engine.Run(runID); err != nil {
		t.Fatal(err)
	}
	if calls := exec.Calls(); len(calls) != 1 || calls[0].AttemptID != identity.Attempt(actID, 2) {
		t.Fatalf("recovered calls: %+v", calls)
	}
}
