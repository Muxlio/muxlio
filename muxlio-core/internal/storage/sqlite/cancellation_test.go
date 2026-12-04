package sqlite

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestQueueAndExecutionTimeoutsHaveIndependentWindows(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "timeouts.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterWorker(state.Worker{ID: "worker", Capacity: 1, Capabilities: []state.WorkerCapability{{Name: "test"}}, LastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	queueDeadline := time.Now().Add(time.Second)
	seconds := 0.01
	raw, _ := json.Marshal(workers.ExecuteRequest{Executor: "test", QueueDeadline: &queueDeadline, TimeoutSeconds: &seconds})
	if err := s.EnqueueDispatch(state.Dispatch{AssignmentID: "a", ActivationID: "act", RunID: "run", AttemptID: "attempt", Executor: "test", Request: raw}); err != nil {
		t.Fatal(err)
	}
	d, g, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute))
	if err != nil || d == nil {
		t.Fatalf("dispatch=%+v err=%v", d, err)
	}
	var req workers.ExecuteRequest
	if err := json.Unmarshal(d.Request, &req); err != nil {
		t.Fatal(err)
	}
	if req.ExecutionDeadline == nil {
		t.Fatal("missing persisted execution deadline")
	}
	if expired, err := s.ExpireQueuedAttempt("attempt", queueDeadline.Add(time.Second)); err != nil || expired {
		t.Fatalf("queue timeout affected admitted work: %v %v", expired, err)
	}
	// Completion observed at the deadline loses deterministically, even before
	// a coordinator timeout sweep has run.
	a := state.Assignment{RunID: "run", ActivationID: "act", WorkerID: "worker", AssignmentID: "a", AttemptID: "attempt", Generation: g}
	ok, err := s.CompleteWorkerAssignment(a, "succeeded", *req.ExecutionDeadline, []byte(`{"outputs":{"value":"late"}}`))
	if err != nil || ok {
		t.Fatalf("late completion accepted: %v %v", ok, err)
	}
	if raw, _ := s.WorkerResult("attempt"); len(raw) != 0 {
		t.Fatalf("late result committed: %s", raw)
	}
}
func TestCancelledScopeCannotBeResurrected(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "cancel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"parent", "child"} {
		if err := s.CreateActivation(&state.Activation{ID: id, NodeID: id, RunID: "run", State: "queued"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CancelRunWork("run"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetActivationState("child", "running"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetActivationOutputs("child", map[string]any{"late": true}); err != nil {
		t.Fatal(err)
	}
	if err := s.ScheduleTimer("late", "run", "child", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	timer, err := s.GetTimer("late")
	if err != nil || timer.State != "cancelled" {
		t.Fatalf("timer=%+v err=%v", timer, err)
	}
	act, _ := s.GetActivation("child")
	if act.State != "cancelled" || act.Outputs != nil {
		t.Fatalf("act=%+v", act)
	}
}

func TestExpiredQueueCannotBeClaimedBeforeTimeoutSweep(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterWorker(state.Worker{ID: "worker", Capacity: 1, Capabilities: []state.WorkerCapability{{Name: "test"}}, LastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(-time.Second)
	raw, _ := json.Marshal(workers.ExecuteRequest{Executor: "test", QueueDeadline: &deadline})
	if err := s.EnqueueDispatch(state.Dispatch{AssignmentID: "a", ActivationID: "act", RunID: "run", AttemptID: "attempt", Executor: "test", Request: raw}); err != nil {
		t.Fatal(err)
	}
	d, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute))
	if err != nil || d != nil {
		t.Fatalf("expired queued work dispatched: %+v %v", d, err)
	}
	if expired, err := s.ExpireQueuedAttempt("attempt", time.Now()); err != nil || !expired {
		t.Fatalf("expiry=%v err=%v", expired, err)
	}
}

func TestLostWorkerCannotEscapeTimeoutOrCancellation(t *testing.T) {
	for _, effect := range []string{"retryable", "none"} {
		for _, action := range []string{"timeout", "cancel", "fence"} {
			t.Run(effect+"/"+action, func(t *testing.T) {
				s, err := Open(filepath.Join(t.TempDir(), "lost.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
					t.Fatal(err)
				}
				if err := s.RegisterWorker(state.Worker{ID: "worker", Capacity: 1, Capabilities: []state.WorkerCapability{{Name: "test"}}, LastSeen: time.Now()}); err != nil {
					t.Fatal(err)
				}
				raw, _ := json.Marshal(workers.ExecuteRequest{Executor: "test", Effect: effect})
				if err := s.EnqueueDispatch(state.Dispatch{AssignmentID: "a", ActivationID: "act", RunID: "run", AttemptID: "attempt", Executor: "test", Request: raw}); err != nil {
					t.Fatal(err)
				}
				d, generation, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute))
				if err != nil || d == nil {
					t.Fatalf("claim=%+v err=%v", d, err)
				}
				// Persist an expired deadline and simulate a lost worker before the sweep.
				past := time.Now().Add(-time.Second)
				raw, _ = json.Marshal(workers.ExecuteRequest{Executor: "test", Effect: effect, ExecutionDeadline: &past})
				if _, err := s.db.Exec(`UPDATE dispatches SET request_json=? WHERE attempt_id='attempt'`, string(raw)); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec(`UPDATE assignments SET lease_until=? WHERE attempt_id='attempt'`, rfc3339(past)); err != nil {
					t.Fatal(err)
				}
				if err := s.RecoverWorkerLeases(); err != nil {
					t.Fatal(err)
				}
				var dispatchState string
				if err := s.db.QueryRow(`SELECT state FROM dispatches WHERE attempt_id='attempt'`).Scan(&dispatchState); err != nil {
					t.Fatal(err)
				}
				if dispatchState != "uncertain" {
					t.Fatalf("expired work requeued: %s", dispatchState)
				}
				expected := "cancelled"
				switch action {
				case "timeout":
					if expired, err := s.ExpireExecutingAttempt("attempt", time.Now()); err != nil || !expired {
						t.Fatalf("expired=%v err=%v", expired, err)
					}
				case "cancel":
					if err := s.CancelRunWork("run"); err != nil {
						t.Fatal(err)
					}
				case "fence":
					expected = "completed"
					outcome := []byte(`{"error":"lost worker"}`)
					for i := 0; i < 2; i++ {
						if err := s.FenceLostAttempt("attempt", 0, outcome); err != nil {
							t.Fatal(err)
						}
					}
					a := state.Assignment{RunID: "run", ActivationID: "act", WorkerID: "worker", AssignmentID: "a", AttemptID: "attempt", Generation: generation}
					if ok, err := s.CompleteWorkerAssignment(a, "succeeded", time.Now(), []byte(`{"outputs":{"value":"late"}}`)); err != nil || ok {
						t.Fatalf("fenced assignment published a result: %v, %v", ok, err)
					}
					if saved, err := s.WorkerResult("attempt"); err != nil || string(saved) != string(outcome) {
						t.Fatalf("expected durable interruption: %s, %v", saved, err)
					}
				}
				assignments, err := s.ListAssignments("run")
				if err != nil || len(assignments) != 1 || assignments[0].State != "cancelled" || assignments[0].Generation <= generation {
					t.Fatalf("assignments=%+v err=%v", assignments, err)
				}
				if err := s.db.QueryRow(`SELECT state FROM dispatches WHERE attempt_id='attempt'`).Scan(&dispatchState); err != nil {
					t.Fatal(err)
				}
				if dispatchState != expected {
					t.Fatalf("dispatch=%s", dispatchState)
				}
				d, _, err = s.ClaimDispatch("worker", time.Now().Add(time.Minute))
				if err != nil || d != nil {
					t.Fatalf("cancelled work dispatched: %+v %v", d, err)
				}
			})
		}
	}
}

func TestQueueTimeoutAllowsFreshFallbackDispatch(t *testing.T) {
	s := openTemp(t)
	if err := s.CreateRun(&state.Run{ID: "run", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateActivation(&state.Activation{ID: "act", RunID: "run", NodeID: "node", State: "running"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(-time.Second)
	raw, _ := json.Marshal(workers.ExecuteRequest{QueueDeadline: &deadline})
	d := state.Dispatch{AssignmentID: "first", RunID: "run", ActivationID: "act", AttemptID: "first", Executor: "primary", Request: raw}
	if err := s.EnqueueDispatch(d); err != nil {
		t.Fatal(err)
	}
	acts, err := s.ListActivations("run")
	if err != nil || len(acts) != 1 || acts[0].State != "queued" {
		t.Fatalf("queued activations=%+v err=%v", acts, err)
	}
	if expired, err := s.ExpireQueuedAttempt("first", time.Now()); err != nil || !expired {
		t.Fatalf("expired=%v err=%v", expired, err)
	}
	if err := s.RecordExecutionAttempt(state.ExecutionAttempt{ID: "second", RunID: "run", ActivationID: "act", Executor: "fallback", State: "queued", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	d.AssignmentID = "second"
	d.AttemptID = "second"
	d.Executor = "fallback"
	d.Request = []byte(`{}`)
	if err := s.EnqueueDispatch(d); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterWorker(state.Worker{ID: "worker", Capacity: 1, Capabilities: []state.WorkerCapability{{Name: "fallback"}}, LastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	claimed, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute))
	if err != nil || claimed == nil || claimed.AttemptID != "second" {
		t.Fatalf("claim=%+v err=%v", claimed, err)
	}
	acts, err = s.ListActivations("run")
	if err != nil || len(acts) != 1 || acts[0].State != "running" {
		t.Fatalf("running activations=%+v err=%v", acts, err)
	}
	attempts, err := s.ListExecutionAttempts("run", "")
	if err != nil || len(attempts) != 1 || attempts[0].State != "running" {
		t.Fatalf("claimed state=%+v err=%v", attempts, err)
	}
}

func TestRecoveredQueueWithoutDeadlineUsesOriginalQueuedAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-queue.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.CreateRun(&state.Run{ID: "run", State: "running"}); err != nil {
		t.Fatal(err)
	}
	queuedAt := time.Now().Add(-4 * time.Minute)
	raw, _ := json.Marshal(workers.ExecuteRequest{Executor: "test", QueuedAt: &queuedAt})
	dispatch := state.Dispatch{AssignmentID: "attempt", RunID: "run", ActivationID: "act", AttemptID: "attempt", Executor: "test", Request: raw}
	if err := s.EnqueueDispatch(dispatch); err != nil {
		t.Fatal(err)
	}
	// Model a dispatch persisted by a release with no default queue deadline.
	if _, err := s.db.Exec(`UPDATE dispatches SET request_json=? WHERE attempt_id='attempt'`, string(raw)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// The new coordinator supplies a bounded request when reattaching. The
	// previously persisted timestamp remains authoritative for this attempt.
	newDeadline := time.Now().Add(3 * time.Minute)
	dispatch.Request, _ = json.Marshal(workers.ExecuteRequest{Executor: "test", QueueDeadline: &newDeadline})
	if err := s.EnqueueDispatch(dispatch); err != nil {
		t.Fatal(err)
	}
	persisted, err := s.AssignmentRequest("attempt")
	if err != nil {
		t.Fatal(err)
	}
	var req workers.ExecuteRequest
	if err := json.Unmarshal(persisted, &req); err != nil {
		t.Fatal(err)
	}
	if req.QueueDeadline == nil || !req.QueueDeadline.Equal(queuedAt.Add(3*time.Minute)) {
		t.Fatalf("recovery extended the queue wait: %+v", req.QueueDeadline)
	}
	if err := s.EnqueueDispatch(dispatch); err != nil {
		t.Fatal(err)
	}
	again, err := s.AssignmentRequest("attempt")
	if err != nil || string(again) != string(persisted) {
		t.Fatalf("reattachment reset deadline: %s %v", again, err)
	}
	if err := s.RegisterWorker(state.Worker{ID: "worker", Capacity: 1, Capabilities: []state.WorkerCapability{{Name: "test"}}, LastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	claimed, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute))
	if err != nil || claimed != nil {
		t.Fatalf("expired queued work reached worker: %+v %v", claimed, err)
	}
	if expired, err := s.ExpireQueuedAttempt("attempt", time.Now()); err != nil || !expired {
		t.Fatalf("legacy queue did not expire: %v %v", expired, err)
	}
}

func TestAlreadyCancelledDispatchIsNotATimeout(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "cancel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateRun(&state.Run{ID: "run", State: "running"}); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Minute)
	deadline := time.Now().Add(time.Minute)
	raw, _ := json.Marshal(workers.ExecuteRequest{Executor: "test", QueueDeadline: &past})
	if err := s.EnqueueDispatch(state.Dispatch{AssignmentID: "queued", ActivationID: "queued", AttemptID: "queued", RunID: "run", Executor: "test", Request: raw}); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelAttemptWork("queued"); err != nil {
		t.Fatal(err)
	}
	if expired, err := s.ExpireQueuedAttempt("queued", time.Now()); err != nil || expired {
		t.Fatalf("cancelled queue item looked like a timeout: %v %v", expired, err)
	}
	runningRaw, _ := json.Marshal(workers.ExecuteRequest{Executor: "test", ExecutionDeadline: &deadline})
	if err := s.EnqueueDispatch(state.Dispatch{AssignmentID: "running", ActivationID: "running", AttemptID: "running", RunID: "run", Executor: "test", Request: runningRaw}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterWorker(state.Worker{ID: "worker", Capacity: 1, Capabilities: []state.WorkerCapability{{Name: "test"}}, LastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if claimed, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute)); err != nil || claimed == nil || claimed.AttemptID != "running" {
		t.Fatalf("claim=%+v %v", claimed, err)
	}
	if err := s.CancelAttemptWork("running"); err != nil {
		t.Fatal(err)
	}
	if expired, err := s.ExpireExecutingAttempt("running", deadline.Add(time.Second)); err != nil || !expired {
		t.Fatalf("deadline-rejected execution did not unblock the waiter: %v %v", expired, err)
	}
	future := time.Now().Add(time.Minute)
	futureRaw, _ := json.Marshal(workers.ExecuteRequest{Executor: "test", ExecutionDeadline: &future})
	if err := s.EnqueueDispatch(state.Dispatch{AssignmentID: "early", ActivationID: "early", AttemptID: "early", RunID: "run", Executor: "test", Request: futureRaw}); err != nil {
		t.Fatal(err)
	}
	if claimed, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute)); err != nil || claimed == nil || claimed.AttemptID != "early" {
		t.Fatalf("claim=%+v %v", claimed, err)
	}
	if err := s.CancelAttemptWork("early"); err != nil {
		t.Fatal(err)
	}
	if expired, err := s.ExpireExecutingAttempt("early", time.Now()); err != nil || expired {
		t.Fatalf("cancel before the execution deadline looked like a timeout: %v %v", expired, err)
	}
}

// TestCancelRunWithWorkIsAtomic verifies that the run-state transition and work
// revocation happen in a single transaction: a run re-opened after the call must
// be cancelled with no live assignments or claimable dispatches.
func TestCancelRunWithWorkIsAtomic(t *testing.T) {
	s := openTemp(t)
	if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateActivation(&state.Activation{ID: "act", NodeID: "node", RunID: "run", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterWorker(state.Worker{ID: "worker", Capacity: 2, Capabilities: []state.WorkerCapability{{Name: "test"}}, LastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(workers.ExecuteRequest{Executor: "test"})
	if err := s.EnqueueDispatch(state.Dispatch{AssignmentID: "a", ActivationID: "act", RunID: "run", AttemptID: "attempt", Executor: "test", Request: raw}); err != nil {
		t.Fatal(err)
	}
	d, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute))
	if err != nil || d == nil {
		t.Fatalf("claim=%+v %v", d, err)
	}

	changed, err := s.CancelRunWithWork("run", []string{"created", "running", "waiting", "paused"})
	if err != nil || !changed {
		t.Fatalf("CancelRunWithWork: changed=%v err=%v", changed, err)
	}

	run, err := s.GetRun("run")
	if err != nil || run.State != "cancelled" {
		t.Fatalf("run=%+v err=%v", run, err)
	}
	assignments, err := s.ListAssignments("run")
	if err != nil || len(assignments) != 1 || assignments[0].State != "cancelled" {
		t.Fatalf("assignments=%+v err=%v", assignments, err)
	}
	// No new claim should be possible after atomic cancellation.
	d2, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute))
	if err != nil || d2 != nil {
		t.Fatalf("cancelled dispatch still claimable: %+v %v", d2, err)
	}
}

// TestCancelRunWithWorkIdempotentOnAlreadyCancelled verifies the crash-gap
// recovery path: re-applying CancelRunWithWork on a run already in "cancelled"
// fences any work that was left by a crash between the original transition and
// the original work revocation.
func TestCancelRunWithWorkIdempotentOnAlreadyCancelled(t *testing.T) {
	s := openTemp(t)
	if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateActivation(&state.Activation{ID: "act", NodeID: "node", RunID: "run", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterWorker(state.Worker{ID: "worker", Capacity: 2, Capabilities: []state.WorkerCapability{{Name: "test"}}, LastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(workers.ExecuteRequest{Executor: "test"})
	if err := s.EnqueueDispatch(state.Dispatch{AssignmentID: "a", ActivationID: "act", RunID: "run", AttemptID: "attempt", Executor: "test", Request: raw}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash: transition the run to cancelled but skip CancelRunWork.
	if _, err := s.db.Exec(`UPDATE runs SET state='cancelled' WHERE id='run'`); err != nil {
		t.Fatal(err)
	}

	// CancelRunWithWork on an already-cancelled run must fence outstanding work.
	changed, err := s.CancelRunWithWork("run", []string{"created", "running", "waiting", "paused"})
	if err != nil || !changed {
		t.Fatalf("idempotent CancelRunWithWork: changed=%v err=%v", changed, err)
	}
	assignments, err := s.ListAssignments("run")
	if err != nil || len(assignments) != 1 || assignments[0].State != "cancelled" {
		t.Fatalf("assignments after idempotent cancel=%+v err=%v", assignments, err)
	}
	// No new dispatch claim possible after idempotent fencing.
	d, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute))
	if err != nil || d != nil {
		t.Fatalf("stranded dispatch still claimable after idempotent fencing: %+v %v", d, err)
	}
}

// TestCancelRunWithWorkReturnsAlreadyTerminalRunsAsNoOp verifies that
// succeeded and failed runs are not affected.
func TestCancelRunWithWorkReturnsAlreadyTerminalRunsAsNoOp(t *testing.T) {
	for _, terminal := range []string{"succeeded", "failed"} {
		t.Run(terminal, func(t *testing.T) {
			s := openTemp(t)
			if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
				t.Fatal(err)
			}
			// Drive the run to a terminal state using SetRunState.
			if err := s.SetRunState("run", terminal); err != nil {
				t.Fatal(err)
			}
			changed, err := s.CancelRunWithWork("run", []string{"created", "running", "waiting", "paused"})
			if err != nil || changed {
				t.Fatalf("terminal run modified: changed=%v err=%v", changed, err)
			}
			run, _ := s.GetRun("run")
			if run.State != terminal {
				t.Fatalf("terminal state mutated: %q", run.State)
			}
		})
	}
}

// TestCancelRunWithWorkSerializesAgainstConcurrentClaim verifies that after an
// atomic cancel, a concurrent worker claim for the same run is blocked.
func TestCancelRunWithWorkSerializesAgainstConcurrentClaim(t *testing.T) {
	s := openTemp(t)
	if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterWorker(state.Worker{ID: "worker", Capacity: 2, Capabilities: []state.WorkerCapability{{Name: "test"}}, LastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(workers.ExecuteRequest{Executor: "test"})
	for i := 0; i < 3; i++ {
		d := state.Dispatch{AssignmentID: fmt.Sprintf("a%d", i), ActivationID: fmt.Sprintf("act%d", i), RunID: "run", AttemptID: fmt.Sprintf("att%d", i), Executor: "test", Request: raw}
		if err := s.EnqueueDispatch(d); err != nil {
			t.Fatal(err)
		}
	}
	claimDone := make(chan error, 1)
	go func() {
		_, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute))
		claimDone <- err
	}()
	changed, err := s.CancelRunWithWork("run", []string{"created", "running", "waiting", "paused"})
	if err != nil || !changed {
		t.Fatalf("CancelRunWithWork: changed=%v err=%v", changed, err)
	}
	if err := <-claimDone; err != nil {
		t.Fatal(err)
	}
	assignments, err := s.ListAssignments("run")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range assignments {
		if a.State != "cancelled" {
			t.Fatalf("concurrent claim escaped cancellation: %+v", a)
		}
	}
	// All pending dispatches must be cancelled and unavailable to workers.
	for i := 0; i < 5; i++ {
		d, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute))
		if err != nil || d != nil {
			t.Fatalf("claim %d: cancelled dispatch dispatched %+v %v", i, d, err)
		}
	}
}

// TestCancelRunWithWorkPreservesSucceededActivations ensures that activations
// that completed before cancellation are not retroactively revoked.
func TestCancelRunWithWorkPreservesSucceededActivations(t *testing.T) {
	s := openTemp(t)
	if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"done", "pending"} {
		act := &state.Activation{ID: id, NodeID: id, RunID: "run", State: "running"}
		if err := s.CreateActivation(act); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetActivationOutputs("done", map[string]any{"v": 1}); err != nil {
		t.Fatal(err)
	}
	changed, err := s.CancelRunWithWork("run", []string{"created", "running", "waiting", "paused"})
	if err != nil || !changed {
		t.Fatalf("CancelRunWithWork: changed=%v err=%v", changed, err)
	}
	done, err := s.GetActivation("done")
	if err != nil || done.State != "succeeded" {
		t.Fatalf("succeeded activation was cancelled: %+v err=%v", done, err)
	}
	pending, err := s.GetActivation("pending")
	if err != nil || pending.State != "cancelled" {
		t.Fatalf("pending activation not cancelled: %+v err=%v", pending, err)
	}
}

// TestCancelRunWithWorkRepeatedCancellationReportsRecordedState verifies that
// calling CancelRunWithWork twice returns the already-cancelled state without
// error on the second call.
func TestCancelRunWithWorkRepeatedCancellationReportsRecordedState(t *testing.T) {
	s := openTemp(t)
	if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		changed, err := s.CancelRunWithWork("run", []string{"created", "running", "waiting", "paused"})
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if !changed {
			t.Fatalf("call %d: expected changed=true", i)
		}
	}
	run, _ := s.GetRun("run")
	if run.State != "cancelled" {
		t.Fatalf("run state=%q after repeated cancel", run.State)
	}
}

// TestCancelRunWithWorkWaitingAndPausedRuns verifies the transition from
// waiting and paused states.
func TestCancelRunWithWorkWaitingAndPausedRuns(t *testing.T) {
	for _, from := range []string{"waiting", "paused"} {
		t.Run(from, func(t *testing.T) {
			s := openTemp(t)
			if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
				t.Fatal(err)
			}
			// Drive to the desired state via SetRunState.
			if err := s.SetRunState("run", from); err != nil {
				t.Fatal(err)
			}
			changed, err := s.CancelRunWithWork("run", []string{"created", "running", "waiting", "paused"})
			if err != nil || !changed {
				t.Fatalf("CancelRunWithWork from %q: changed=%v err=%v", from, changed, err)
			}
			run, _ := s.GetRun("run")
			if run.State != "cancelled" {
				t.Fatalf("run state=%q after cancel from %q", run.State, from)
			}
		})
	}
}

// TestRecoverRunsReconcilesOrphanedCancelledWorkAfterCrash verifies the
// crash-gap reconciliation path in RecoverRuns: a run left in "cancelled"
// with live assignments (simulating a crash between state transition and
// CancelRunWork) is fully fenced on the next startup.
func TestRecoverRunsReconcilesOrphanedCancelledWorkAfterCrash(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "crash.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateActivation(&state.Activation{ID: "act", NodeID: "node", RunID: "run", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterWorker(state.Worker{ID: "worker", Capacity: 1, Capabilities: []state.WorkerCapability{{Name: "test"}}, LastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(workers.ExecuteRequest{Executor: "test"})
	if err := s.EnqueueDispatch(state.Dispatch{AssignmentID: "a", ActivationID: "act", RunID: "run", AttemptID: "attempt", Executor: "test", Request: raw}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Simulate a crash between TransitionRunState and CancelRunWork by
	// writing the cancelled state directly without fencing the assignment.
	if _, err := s.db.Exec(`UPDATE runs SET state='cancelled' WHERE id='run'`); err != nil {
		t.Fatal(err)
	}
	// Confirm that work is still live before recovery.
	assignments, err := s.ListAssignments("run")
	if err != nil || len(assignments) != 1 || assignments[0].State != "active" {
		t.Fatalf("assignment state before recovery=%+v err=%v", assignments, err)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.StartCoordinator(); err != nil {
		t.Fatal(err)
	}
	s = reopened
	assignments, err = s.ListAssignments("run")
	if err != nil || len(assignments) != 1 || assignments[0].State != "cancelled" {
		t.Fatalf("stranded assignment not fenced: %+v err=%v", assignments, err)
	}
	d, _, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute))
	if err != nil || d != nil {
		t.Fatalf("stranded dispatch claimable after recovery fencing: %+v %v", d, err)
	}
}

func TestRunCancellationRollsBackWhenDispatchFenceFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cancel.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.CreateRun(&state.Run{ID: "run"}))
	must(s.RegisterWorker(state.Worker{ID: "worker", Capacity: 1, Capabilities: []state.WorkerCapability{{Name: "test"}}, LastSeen: time.Now()}))
	must(s.EnqueueDispatch(state.Dispatch{AssignmentID: "a", ActivationID: "act", RunID: "run", AttemptID: "attempt", Executor: "test", Request: []byte(`{}`)}))
	d, generation, err := s.ClaimDispatch("worker", time.Now().Add(time.Minute))
	if err != nil || d == nil {
		t.Fatalf("claim = %+v, %v", d, err)
	}
	_, err = s.db.Exec(`CREATE TRIGGER fail_dispatch_fence BEFORE UPDATE OF state ON dispatches
		WHEN NEW.state='cancelled' BEGIN SELECT RAISE(ABORT, 'injected dispatch fence failure'); END`)
	must(err)
	if ok, err := s.CancelRunWithWork("run", []string{"created"}); err == nil || ok {
		t.Fatalf("cancellation = %v, %v", ok, err)
	}
	must(s.Close())
	reopened, err := Open(path)
	must(err)
	defer reopened.Close()
	run, err := reopened.GetRun("run")
	if err != nil || run.State != "created" {
		t.Fatalf("run after rollback = %+v, %v", run, err)
	}
	assignments, err := reopened.ListAssignments("run")
	if err != nil || len(assignments) != 1 || assignments[0].State != "active" || assignments[0].Generation != generation {
		t.Fatalf("assignments after rollback = %+v, %v", assignments, err)
	}
	_, err = reopened.db.Exec(`DROP TRIGGER fail_dispatch_fence`)
	must(err)
	if ok, err := reopened.CancelRunWithWork("run", []string{"created"}); err != nil || !ok {
		t.Fatalf("cancellation after reopen = %v, %v", ok, err)
	}
}

func TestCancellationSerializesWithResultCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "completion.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	completer, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer completer.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(store.RegisterWorker(state.Worker{ID: "worker", Capacity: 1, Capabilities: []state.WorkerCapability{{Name: "test"}}, LastSeen: time.Now()}))
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("work-%d", i)
		must(store.CreateRun(&state.Run{ID: id}))
		must(store.EnqueueDispatch(state.Dispatch{AssignmentID: id, ActivationID: id, RunID: id, AttemptID: id, Executor: "test", Request: []byte(`{}`)}))
		d, generation, err := store.ClaimDispatch("worker", time.Now().Add(time.Minute))
		if err != nil || d == nil {
			t.Fatalf("claim = %+v, %v", d, err)
		}
		a := state.Assignment{RunID: id, ActivationID: id, WorkerID: "worker", AssignmentID: id, AttemptID: id, Generation: generation}
		type completion struct {
			ok  bool
			err error
		}
		done := make(chan completion, 1)
		go func() {
			ok, err := completer.CompleteWorkerAssignment(a, "succeeded", time.Now(), []byte(`{"outputs":{"value":true}}`))
			done <- completion{ok, err}
		}()
		if ok, err := store.CancelRunWithWork(id, []string{"created"}); err != nil || !ok {
			t.Fatalf("cancel = %v, %v", ok, err)
		}
		finished := <-done
		must(finished.err)
		raw, err := store.WorkerResult(id)
		must(err)
		if (raw != nil) != finished.ok {
			t.Fatalf("committed = %v, stored = %s", finished.ok, raw)
		}
		expected := "cancelled"
		if finished.ok {
			expected = "succeeded"
		}
		assignments, err := store.ListAssignments(id)
		if err != nil || len(assignments) != 1 || assignments[0].State != expected {
			t.Fatalf("assignments = %+v, %v, expected %q", assignments, err, expected)
		}
	}
}
