package api

import (
	"context"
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

func TestHeartbeatDeliversCancelForRevokedAssignment(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "cancel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateRun(&state.Run{ID: "run", WorkflowName: "test"}); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(store)
	if _, err := c.Register(WorkerRegistration{WorkerID: "worker", Capacity: 1, Capabilities: []WorkerCapability{{Name: "test"}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.EnqueueDispatch(state.Dispatch{AssignmentID: "assignment", RunID: "run", ActivationID: "activation", AttemptID: "attempt", Executor: "test", Request: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	a, err := c.NextAssignment("worker")
	if err != nil || a == nil {
		t.Fatalf("assignment: %+v %v", a, err)
	}
	hb, err := c.Heartbeat("worker", WorkerHeartbeat{Active: []string{a.AssignmentID}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hb.Commands) != 0 {
		t.Fatalf("unexpected commands before cancel: %#v", hb.Commands)
	}
	if err := store.CancelRunWork("run"); err != nil {
		t.Fatal(err)
	}
	hb, err = c.Heartbeat("worker", WorkerHeartbeat{Active: []string{a.AssignmentID}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hb.Commands) != 1 {
		t.Fatalf("commands = %#v", hb.Commands)
	}
	raw, _ := json.Marshal(hb.Commands[0])
	if !json.Valid(raw) || string(raw) != `{"cancel":{"assignmentId":"`+a.AssignmentID+`"}}` {
		t.Fatalf("cancel command = %s", raw)
	}
}

func TestStaleEpochCompletionStoredAsDiagnostic(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "epoch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateRun(&state.Run{ID: "run", WorkflowName: "test"}); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(store)
	if _, err := c.Register(WorkerRegistration{WorkerID: "worker", Capacity: 1, Capabilities: []WorkerCapability{{Name: "test"}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.EnqueueDispatch(state.Dispatch{AssignmentID: "assignment", RunID: "run", ActivationID: "activation", AttemptID: "attempt", Executor: "test", Request: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	a, err := c.NextAssignment("worker")
	if err != nil || a == nil {
		t.Fatalf("assignment: %+v %v", a, err)
	}
	epoch := a.CoordinatorEpoch
	newEpoch, err := store.StartCoordinator()
	if err != nil {
		t.Fatal(err)
	}
	c.epoch = newEpoch
	if newEpoch != epoch+1 {
		t.Fatalf("epoch = %d want %d", newEpoch, epoch+1)
	}
	err = c.Complete("worker", WorkerCompletion{
		AssignmentID: a.AssignmentID, RunID: a.RunID, ActivationID: a.ActivationID, AttemptID: a.AttemptID,
		CoordinatorEpoch: epoch, Generation: a.Generation, State: "succeeded", Outputs: map[string]any{"answer": "late"},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := store.WorkerResult(a.AttemptID)
	if err != nil || len(result) != 0 {
		t.Fatalf("worker result should be empty: %q %v", result, err)
	}
	diagnostic, err := store.WorkerDiagnostic(a.AttemptID)
	if err != nil || len(diagnostic) == 0 {
		t.Fatalf("diagnostic missing: %q %v", diagnostic, err)
	}
	assignments, err := store.ListAssignments("run")
	if err != nil || len(assignments) != 1 {
		t.Fatal(err)
	}
	if assignments[0].State != "uncertain" {
		t.Fatalf("assignment state = %q", assignments[0].State)
	}
}

func TestHeartbeatDeliversPauseForPausedRun(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "pause.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateRun(&state.Run{ID: "run", WorkflowName: "test"}); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(store)
	if _, err := c.Register(WorkerRegistration{WorkerID: "worker", Capacity: 1, Capabilities: []WorkerCapability{{Name: "test"}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.EnqueueDispatch(state.Dispatch{AssignmentID: "assignment", RunID: "run", ActivationID: "activation", AttemptID: "attempt", Executor: "test", Request: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	a, err := c.NextAssignment("worker")
	if err != nil || a == nil {
		t.Fatalf("assignment: %+v %v", a, err)
	}
	if err := store.SetRunState("run", "paused"); err != nil {
		t.Fatal(err)
	}
	hb, err := c.Heartbeat("worker", WorkerHeartbeat{Active: []string{a.AssignmentID}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hb.Commands) != 1 {
		t.Fatalf("commands = %#v", hb.Commands)
	}
	raw, _ := json.Marshal(hb.Commands[0])
	if string(raw) != `{"pause":{"assignmentId":"`+a.AssignmentID+`"}}` {
		t.Fatalf("pause command = %s", raw)
	}
}

func TestRevokedAssignmentAcceptsCancelledCompletion(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "revoked.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateRun(&state.Run{ID: "run", WorkflowName: "test"}); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(store)
	if _, err := c.Register(WorkerRegistration{WorkerID: "worker", Capacity: 1, Capabilities: []WorkerCapability{{Name: "test"}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.EnqueueDispatch(state.Dispatch{AssignmentID: "assignment", RunID: "run", ActivationID: "activation", AttemptID: "attempt", Executor: "test", Request: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	a, err := c.NextAssignment("worker")
	if err != nil || a == nil {
		t.Fatalf("assignment: %+v %v", a, err)
	}
	if err := store.CancelRunWork("run"); err != nil {
		t.Fatal(err)
	}
	err = c.Complete("worker", WorkerCompletion{
		AssignmentID: a.AssignmentID, RunID: a.RunID, ActivationID: a.ActivationID, AttemptID: a.AttemptID,
		CoordinatorEpoch: a.CoordinatorEpoch, Generation: a.Generation, State: "cancelled",
	})
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := store.WorkerResult(a.AttemptID); len(raw) != 0 {
		t.Fatalf("unexpected worker result %q", raw)
	}
	assignments, err := store.ListAssignments("run")
	if err != nil {
		t.Fatal(err)
	}
	if len(assignments) != 1 || assignments[0].State != "cancelled" {
		t.Fatalf("assignments = %+v", assignments)
	}
	// Idempotent retry.
	if err := c.Complete("worker", WorkerCompletion{
		AssignmentID: a.AssignmentID, RunID: a.RunID, ActivationID: a.ActivationID, AttemptID: a.AttemptID,
		CoordinatorEpoch: a.CoordinatorEpoch, Generation: a.Generation, State: "cancelled",
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
}

func TestLateSuccessAfterCancellationIsDiagnosticOnly(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "late.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(store)
	if _, err := c.Register(WorkerRegistration{WorkerID: "worker", Capacity: 1, Capabilities: []WorkerCapability{{Name: "test"}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.EnqueueDispatch(state.Dispatch{AssignmentID: "a", RunID: "run", ActivationID: "act", AttemptID: "attempt", Executor: "test", Request: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	a, err := c.NextAssignment("worker")
	if err != nil || a == nil {
		t.Fatalf("assignment=%+v %v", a, err)
	}
	if err := store.SetRunState("run", "cancelled"); err != nil {
		t.Fatal(err)
	}
	if err := store.CancelRunWork("run"); err != nil {
		t.Fatal(err)
	}
	if err := c.Complete("worker", WorkerCompletion{AssignmentID: a.AssignmentID, RunID: a.RunID, ActivationID: a.ActivationID, AttemptID: a.AttemptID, Generation: a.Generation, CoordinatorEpoch: a.CoordinatorEpoch, State: "succeeded", Outputs: map[string]any{"value": "late"}}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := store.WorkerResult("attempt"); len(raw) != 0 {
		t.Fatalf("late result committed: %s", raw)
	}
	if raw, _ := store.WorkerDiagnostic("attempt"); len(raw) == 0 {
		t.Fatal("late external completion not retained")
	}
	run, _ := store.GetRun("run")
	if run.State != "cancelled" || run.Output != nil {
		t.Fatalf("run=%+v", run)
	}
}

func TestCoordinatorExecutionTimeoutReturnsAfterLateCompletionWinsSweepRace(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "timeout-race.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(store)
	if _, err := c.Register(WorkerRegistration{WorkerID: "worker", Capacity: 1, Capabilities: []WorkerCapability{{Name: "test"}}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	seconds := 0.01
	done := make(chan error, 1)
	go func() {
		_, err := c.Execute(workers.ExecuteRequest{Context: ctx, RunID: "run", ActivationID: "act", AttemptID: "attempt", Executor: "test", TimeoutSeconds: &seconds})
		done <- err
	}()
	var a *WorkerAssignment
	for a == nil {
		a, err = c.NextAssignment("worker")
		if err != nil {
			t.Fatal(err)
		}
		if ctx.Err() != nil {
			t.Fatal("attempt never queued")
		}
		if a == nil {
			time.Sleep(time.Millisecond)
		}
	}
	time.Sleep(20 * time.Millisecond)
	if err := c.Complete("worker", WorkerCompletion{AssignmentID: a.AssignmentID, RunID: a.RunID, ActivationID: a.ActivationID, AttemptID: a.AttemptID, Generation: a.Generation, CoordinatorEpoch: a.CoordinatorEpoch, State: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "execution timeout") {
			t.Fatalf("err=%v", err)
		}
	case <-ctx.Done():
		t.Fatal("coordinator waited indefinitely after late completion")
	}
}

func TestCoordinatorQueueTimeoutDoesNotWaitForWorker(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "queue-timeout.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(store)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	seconds := 0.001
	_, err = c.Execute(workers.ExecuteRequest{Context: ctx, RunID: "run", ActivationID: "act", AttemptID: "attempt", Executor: "test", QueueTimeoutSeconds: &seconds})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "queue timeout: no worker admitted") {
		t.Fatalf("err=%v", err)
	}
	assignments, err := store.ListAssignments("run")
	if err != nil || len(assignments) != 0 {
		t.Fatalf("assignments=%+v err=%v", assignments, err)
	}
}

func TestCoordinatorPersistsBoundedQueuePolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seconds *float64
		want    float64
	}{
		{name: "default", want: 180},
		{name: "zero", seconds: queueTimeoutValue(0), want: 180},
		{name: "override", seconds: queueTimeoutValue(600), want: 600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := sqlite.Open(filepath.Join(t.TempDir(), "queue-policy.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := store.CreateRun(&state.Run{ID: "run"}); err != nil {
				t.Fatal(err)
			}
			c := NewCoordinator(store)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := c.Execute(workers.ExecuteRequest{Context: ctx, RunID: "run", ActivationID: "act", AttemptID: "attempt", Executor: "test", QueueTimeoutSeconds: tc.seconds})
				done <- err
			}()
			defer func() {
				cancel()
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Error("dispatch did not stop after cancellation")
				}
			}()
			until := time.Now().Add(time.Second)
			var persisted *workers.ExecuteRequest
			for time.Now().Before(until) {
				persisted, err = c.assignmentRequest("attempt")
				if err != nil {
					t.Fatal(err)
				}
				if persisted != nil {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if persisted == nil || persisted.QueueDeadline == nil || persisted.QueuedAt == nil {
				t.Fatalf("queue deadline must be durable: %+v", persisted)
			}
			if persisted.QueueTimeoutSeconds == nil || *persisted.QueueTimeoutSeconds != tc.want {
				t.Fatalf("queue timeout=%v want=%v", persisted.QueueTimeoutSeconds, tc.want)
			}
			window := persisted.QueueDeadline.Sub(*persisted.QueuedAt).Seconds()
			if window < tc.want-1 || window > tc.want {
				t.Fatalf("window=%v want=%v", window, tc.want)
			}
			// Expire the persisted request at its boundary without a three-minute sleep.
			expired, err := store.ExpireQueuedAttempt("attempt", *persisted.QueueDeadline)
			if err != nil || !expired {
				t.Fatalf("queue failed to expire: %v %v", expired, err)
			}
		})
	}
}

func queueTimeoutValue(value float64) *float64 { return &value }

// TestCancelRunAtomicFencesActiveWorkerAssignment verifies that
// CancelRunWithWork fences the assignment so a subsequent heartbeat delivers
// a cancel command to the worker, and a late success from that worker is
// treated as diagnostic-only.
func TestCancelRunAtomicFencesActiveWorkerAssignment(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "atomic-cancel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateRun(&state.Run{ID: "run", WorkflowName: "test"}); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(store)
	if _, err := c.Register(WorkerRegistration{WorkerID: "worker", Capacity: 1, Capabilities: []WorkerCapability{{Name: "test"}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.EnqueueDispatch(state.Dispatch{AssignmentID: "a", RunID: "run", ActivationID: "act", AttemptID: "attempt", Executor: "test", Request: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	a, err := c.NextAssignment("worker")
	if err != nil || a == nil {
		t.Fatalf("assignment: %+v %v", a, err)
	}

	changed, err := store.CancelRunWithWork("run", []string{"created", "running", "waiting", "paused"})
	if err != nil || !changed {
		t.Fatalf("CancelRunWithWork: changed=%v err=%v", changed, err)
	}

	// The heartbeat must deliver a cancel command.
	hb, err := c.Heartbeat("worker", WorkerHeartbeat{Active: []string{a.AssignmentID}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hb.Commands) != 1 {
		t.Fatalf("commands = %#v", hb.Commands)
	}
	raw, _ := json.Marshal(hb.Commands[0])
	if !strings.Contains(string(raw), `"cancel"`) {
		t.Fatalf("expected cancel command: %s", raw)
	}

	// A late success from the worker after atomic cancellation is diagnostic only.
	if err := c.Complete("worker", WorkerCompletion{
		AssignmentID: a.AssignmentID, RunID: a.RunID, ActivationID: a.ActivationID, AttemptID: a.AttemptID,
		CoordinatorEpoch: a.CoordinatorEpoch, Generation: a.Generation, State: "succeeded",
		Outputs: map[string]any{"value": "late"},
	}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := store.WorkerResult(a.AttemptID); len(raw) != 0 {
		t.Fatalf("late result committed after atomic cancel: %s", raw)
	}
	if raw, _ := store.WorkerDiagnostic(a.AttemptID); len(raw) == 0 {
		t.Fatal("late external completion not retained as diagnostic")
	}
	run, _ := store.GetRun("run")
	if run.State != "cancelled" {
		t.Fatalf("run state=%q", run.State)
	}
}

// TestRecoverRunsReconcilesOrphanedCancelledWork verifies that after a
// CancelRunWithWork call in the coordinator, a concurrent worker claim is
// rejected and a late success from that worker is diagnostic-only.
// (The crash-gap reconciliation test lives in sqlite/cancellation_test.go
// where direct DB access is available.)
func TestCancelRunFencesBeforeWorkerHeartbeat(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "fence-hb.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateRun(&state.Run{ID: "run", WorkflowName: "test"}); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(store)
	if _, err := c.Register(WorkerRegistration{WorkerID: "w", Capacity: 1, Capabilities: []WorkerCapability{{Name: "test"}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.EnqueueDispatch(state.Dispatch{AssignmentID: "a", RunID: "run", ActivationID: "act", AttemptID: "att", Executor: "test", Request: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	a, err := c.NextAssignment("w")
	if err != nil || a == nil {
		t.Fatalf("assignment: %+v %v", a, err)
	}

	changed, err := store.CancelRunWithWork("run", []string{"created", "running", "waiting", "paused"})
	if err != nil || !changed {
		t.Fatalf("CancelRunWithWork: changed=%v err=%v", changed, err)
	}

	// A late success after atomic cancel is diagnostic-only.
	if err := c.Complete("w", WorkerCompletion{
		AssignmentID: a.AssignmentID, RunID: a.RunID, ActivationID: a.ActivationID, AttemptID: a.AttemptID,
		CoordinatorEpoch: a.CoordinatorEpoch, Generation: a.Generation, State: "succeeded",
		Outputs: map[string]any{"v": "late"},
	}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := store.WorkerResult(a.AttemptID); len(raw) != 0 {
		t.Fatalf("late result committed: %s", raw)
	}
	if raw, _ := store.WorkerDiagnostic(a.AttemptID); len(raw) == 0 {
		t.Fatal("late completion not retained as diagnostic")
	}
	run, _ := store.GetRun("run")
	if run.State != "cancelled" || run.Output != nil {
		t.Fatalf("run=%+v", run)
	}
}

func TestLateDetachedCompletionRetainsUnsettledEffect(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "detached.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(store.CreateRun(&state.Run{ID: "run"}))
	c := NewCoordinator(store)
	_, err = c.Register(WorkerRegistration{WorkerID: "worker", Capacity: 1, Capabilities: []WorkerCapability{{Name: "test"}}})
	must(err)
	must(store.RecordExecutionAttempt(state.ExecutionAttempt{ID: "attempt", RunID: "run", ActivationID: "act", Executor: "test", State: "running", Effect: "pure"}))
	must(c.EnqueueDispatch(state.Dispatch{AssignmentID: "a", RunID: "run", ActivationID: "act", AttemptID: "attempt", Executor: "test", Request: []byte(`{"effect":"pure"}`)}))
	a, err := c.NextAssignment("worker")
	if err != nil || a == nil {
		t.Fatalf("assignment = %+v, %v", a, err)
	}
	if ok, err := store.CancelRunWithWork("run", []string{"created"}); err != nil || !ok {
		t.Fatalf("cancel = %v, %v", ok, err)
	}
	must(c.Complete("worker", WorkerCompletion{
		RunID: a.RunID, ActivationID: a.ActivationID, AssignmentID: a.AssignmentID, AttemptID: a.AttemptID,
		CoordinatorEpoch: a.CoordinatorEpoch, Generation: a.Generation, State: "succeeded",
		RemoteTask: &contract.RemoteTaskReference{ID: "remote", Pending: true},
	}))
	attempts, err := store.ListExecutionAttempts("run", "")
	if err != nil || len(attempts) != 1 || attempts[0].AwaitReconciliationReason == "" ||
		attempts[0].OperationRef == nil || attempts[0].OperationRef.ID != "remote" {
		t.Fatalf("detached effect evidence = %+v, %v", attempts, err)
	}
	if raw, err := store.WorkerResult(a.AttemptID); err != nil || raw != nil {
		t.Fatalf("workflow result = %s, %v", raw, err)
	}
	if err := store.RetryRun("run"); err == nil {
		t.Fatal("retry accepted without settling the detached effect")
	}
}
