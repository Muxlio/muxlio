package plan

import (
	"context"
	"fmt"
	"github.com/muxlio/muxlio-adapters/contract"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

type countingExecutor struct {
	ids []string
}

func TestExplicitRetryAfterCancelledAttempt(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		t.Run(map[bool]string{false: "memory", true: "sqlite"}[persistent], func(t *testing.T) {
			var s state.Store = state.New()
			if persistent {
				db, err := sqlite.Open(filepath.Join(t.TempDir(), "retry.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				s = db
			}
			id := identity.Activation("run", nil, "node")
			if err := s.CreateRun(&state.Run{ID: "run"}); err != nil {
				t.Fatal(err)
			}
			if err := s.CreateActivation(&state.Activation{ID: id, RunID: "run", NodeID: "node", State: ActCancelled}); err != nil {
				t.Fatal(err)
			}
			if err := s.RecordExecutionAttempt(state.ExecutionAttempt{ID: id + "-attempt-1", RunID: "run", ActivationID: id, RetryNumber: 1, State: "cancelled", Failure: "cancelled", Effect: "pure"}); err != nil {
				t.Fatal(err)
			}
			if err := s.SetRunState("run", RunCancelled); err != nil {
				t.Fatal(err)
			}
			if err := s.RetryRun("run"); err != nil {
				t.Fatal(err)
			}
			x := &countingExecutor{}
			e := NewEngineWithStore(&Plan{}, x, s)
			if _, err := e.executeExecute("run", &Node{ID: "node", Executor: "test", Retry: &RetryPolicy{Effect: "pure"}}, nil, &EvalContext{}); err != nil {
				t.Fatal(err)
			}
			if len(x.ids) != 1 || x.ids[0] != id+"-attempt-2" {
				t.Fatalf("dispatches = %v", x.ids)
			}
			attempts, err := s.ListExecutionAttempts("run", id)
			if err != nil || len(attempts) != 2 || attempts[0].State != "cancelled" {
				t.Fatalf("attempts = %+v: %v", attempts, err)
			}
		})
	}
}

func TestExplicitRetryAfterReconciliation(t *testing.T) {
	for _, outcome := range []string{"completed", "not-applied"} {
		t.Run(outcome, func(t *testing.T) {
			s, err := sqlite.Open(filepath.Join(t.TempDir(), "retry.db"))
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
			id := identity.Activation("run", nil, "node")
			first := identity.Attempt(id, 1)
			must(s.CreateRun(&state.Run{ID: "run"}))
			must(s.CreateActivation(&state.Activation{ID: id, RunID: "run", NodeID: "node", State: ActCancelled}))
			must(s.RecordExecutionAttempt(state.ExecutionAttempt{ID: first, RunID: "run", ActivationID: id, RetryNumber: 1,
				State: "cancelled", AwaitReconciliationReason: "outcome unknown", Effect: "reconcilable"}))
			must(s.AppendLogChunk(state.LogChunk{RunID: "run", ActivationID: id, AttemptID: first, Stream: "stdout", Seq: 1, Data: []byte("first invocation")}))

			resolution := state.AttemptResolution{Outcome: outcome, Reason: "verified external outcome"}
			if outcome == "completed" {
				resolution.Result = &state.AttemptResult{ExecutionSucceeded: true, Outputs: map[string]any{"value": "resolved"}}
			}
			must(s.ResolveExecutionAttempt("run", first, resolution))
			must(s.SetRunState("run", RunCancelled))
			must(s.RetryRun("run"))
			x := &countingExecutor{}
			e := NewEngineWithStore(&Plan{}, x, s)
			out, err := e.executeExecute("run", &Node{ID: "node", Executor: "test", Retry: &RetryPolicy{Effect: "reconcilable"}}, nil, &EvalContext{})
			must(err)
			if outcome == "completed" {
				if len(x.ids) != 0 || out["value"] != "resolved" {
					t.Fatalf("completed resolution was not reused: outputs=%v dispatched=%v", out, x.ids)
				}
			} else if len(x.ids) != 1 || x.ids[0] != identity.Attempt(id, 2) {
				t.Fatalf("retry was not dispatched with a fresh identity: %v", x.ids)
			}
			logs, err := s.GetAttemptLogPage("run", id, first, false, 0, 1)
			must(err)
			if len(logs) != 1 || string(logs[0].Data) != "first invocation" {
				t.Fatalf("reconciled transcript: %+v", logs)
			}
		})
	}
}

func (c *countingExecutor) Execute(r workers.ExecuteRequest) (workers.ExecuteResult, error) {
	c.ids = append(c.ids, r.AttemptID)
	return workers.ExecuteResult{}, nil
}

func TestRecordedFailureIsNotReexecuted(t *testing.T) {
	s := state.New()
	id := identity.Activation("run", nil, "node")
	if err := s.RecordExecutionAttempt(state.ExecutionAttempt{
		ID: id + "-attempt-1", RunID: "run", ActivationID: id, RetryNumber: 1,
		State: "failed", Failure: "build failed", Executor: "test", Effect: "retryable",
	}); err != nil {
		t.Fatal(err)
	}
	exec := &countingExecutor{}
	e := NewEngineWithStore(&Plan{}, exec, s)
	_, err := e.executeExecute("run", &Node{ID: "node", Executor: "test", Retry: &RetryPolicy{MaxAttempts: 1, Effect: "retryable"}}, nil, &EvalContext{})
	if err == nil || !strings.Contains(err.Error(), "build failed") {
		t.Fatalf("err = %v", err)
	}
	if len(exec.ids) != 0 {
		t.Fatalf("re-executed recorded failure: %v", exec.ids)
	}
	attempts, err := s.ListExecutionAttempts("run", id)
	if err != nil || len(attempts) != 1 || attempts[0].Failure != "build failed" {
		t.Fatalf("stored failure changed: %+v %v", attempts, err)
	}
}

func TestRetryableRecoveryUsesTheNextAttemptID(t *testing.T) {
	s := state.New()
	id := identity.Activation("run", nil, "node")
	if err := s.RecordExecutionAttempt(state.ExecutionAttempt{
		ID: id + "-attempt-1", RunID: "run", ActivationID: id, RetryNumber: 1,
		State: "failed", Failure: "again", Executor: "test", Effect: "retryable",
	}); err != nil {
		t.Fatal(err)
	}
	exec := &countingExecutor{}
	e := NewEngineWithStore(&Plan{}, exec, s)
	if _, err := e.executeExecute("run", &Node{ID: "node", Executor: "test", Retry: &RetryPolicy{MaxAttempts: 3, Effect: "retryable"}}, nil, &EvalContext{}); err != nil {
		t.Fatal(err)
	}
	if len(exec.ids) != 1 || !strings.HasSuffix(exec.ids[0], "-attempt-2") {
		t.Fatalf("attempts = %v", exec.ids)
	}
	attempts, err := s.ListExecutionAttempts("run", id)
	if err != nil || len(attempts) != 2 || attempts[0].Failure != "again" {
		t.Fatalf("original failure was overwritten: %+v %v", attempts, err)
	}
}

func TestCancelledAttemptIsNotRedispatched(t *testing.T) {
	s := state.New()
	id := identity.Activation("run", nil, "node")
	if err := s.RecordExecutionAttempt(state.ExecutionAttempt{
		ID: id + "-attempt-1", RunID: "run", ActivationID: id, RetryNumber: 1,
		State: "cancelled", Failure: "run deadline exceeded", Executor: "test",
	}); err != nil {
		t.Fatal(err)
	}
	exec := &countingExecutor{}
	e := NewEngineWithStore(&Plan{}, exec, s)
	_, err := e.executeExecute("run", &Node{ID: "node", Executor: "test", Retry: &RetryPolicy{MaxAttempts: 3, Effect: "retryable"}}, nil, &EvalContext{})
	if err == nil || !strings.Contains(err.Error(), "run deadline exceeded") {
		t.Fatalf("err = %v", err)
	}
	if len(exec.ids) != 0 {
		t.Fatalf("cancelled attempt was dispatched again: %v", exec.ids)
	}
}

// manualClock is a deterministic clock for durable retry scheduling tests.
type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// scriptedExecutor fails the first failures[executor] dispatches to each
// executor, then succeeds, recording every dispatch.
type scriptedExecutor struct {
	mu           sync.Mutex
	failures     map[string]int
	availability *contract.Availability
	calls        []workers.ExecuteRequest
}

func (x *scriptedExecutor) Execute(r workers.ExecuteRequest) (workers.ExecuteResult, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.calls = append(x.calls, r)
	if x.failures[r.Executor] > 0 {
		x.failures[r.Executor]--
		if x.availability != nil {
			return workers.ExecuteResult{Availability: x.availability}, fmt.Errorf("dispatch rejected by %s", r.Executor)
		}
		return workers.ExecuteResult{}, fmt.Errorf("HTTP 429 rate limit exceeded for %s", r.Executor)
	}
	return workers.ExecuteResult{}, nil
}

func (x *scriptedExecutor) dispatched() []workers.ExecuteRequest {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := make([]workers.ExecuteRequest, len(x.calls))
	copy(out, x.calls)
	return out
}

// recordingSleeper fakes the retry wait: it advances the injected clock by the
// requested eligibility time. crashAfter aborts the Nth wait to simulate a
// coordinator crash during that backoff window.
type recordingSleeper struct {
	clock      *manualClock
	crashAfter int
	err        error

	mu    sync.Mutex
	total time.Duration
	waits int
}

func (s *recordingSleeper) wait(d time.Duration) error {
	s.mu.Lock()
	s.waits++
	s.total += d
	crash := s.crashAfter > 0 && s.waits == s.crashAfter
	s.mu.Unlock()
	if crash {
		return s.err
	}
	s.clock.Advance(d)
	return nil
}

func (s *recordingSleeper) waited() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

func newRetryEngine(store state.Store, exec workers.Executor, clock *manualClock, sleeper *recordingSleeper) *Engine {
	e := NewEngineWithStore(&Plan{}, exec, store)
	e.nowFn = clock.Now
	e.waitFn = sleeper.wait
	return e
}

func openRetryStore(t *testing.T, dir string) *sqlite.Store {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(dir, "retry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func runUntilCrash(t *testing.T, e *Engine, node *Node, cause error) {
	t.Helper()
	if _, err := e.executeExecute("run", node, nil, &EvalContext{}); err == nil {
		t.Fatal("crash simulation expected an error")
	} else if cause != nil && err != cause {
		t.Fatalf("crash error = %v", err)
	}
}

func retryTestNode(backoff float64) *Node {
	return &Node{ID: "node", Executor: "primary", Retry: &RetryPolicy{MaxAttempts: 3, Effect: "retryable", BackoffSeconds: backoff}}
}

func attemptRows(t *testing.T, store state.Store) []state.ExecutionAttempt {
	t.Helper()
	rows, err := store.ListExecutionAttempts("run", identity.Activation("run", nil, "node"))
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// TestRetryBackoffNotRestartedAfterCrashDuringBackoff verifies the persisted
// absolute retry-not-before timestamp: a coordinator that crashes after the
// failed-attempt checkpoint, mid-backoff, and restarts waits only the
// remaining window, never a fresh backoff, and no new attempt exists while
// the retry is ineligible.
func TestRetryBackoffNotRestartedAfterCrashDuringBackoff(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		name := map[bool]string{false: "memory", true: "sqlite"}[persistent]
		t.Run(name, func(t *testing.T) {
			var store state.Store = state.New()
			if persistent {
				store = openRetryStore(t, t.TempDir())
				if err := store.CreateRun(&state.Run{ID: "run"}); err != nil {
					t.Fatal(err)
				}
			}
			start := time.Now().UTC().Truncate(time.Millisecond)
			clock := &manualClock{now: start}
			node := retryTestNode(2)

			exec1 := &scriptedExecutor{failures: map[string]int{"primary": 1}}
			sleeper1 := &recordingSleeper{clock: clock, crashAfter: 1, err: context.Canceled}
			e1 := newRetryEngine(store, exec1, clock, sleeper1)
			runUntilCrash(t, e1, node, context.Canceled)
			rows := attemptRows(t, store)
			if len(rows) != 1 || rows[0].State != "failed" {
				t.Fatalf("failed checkpoint missing: %+v", rows)
			}
			if rows[0].RetryNotBefore == nil {
				t.Fatalf("retry-not-before was not persisted on the failed attempt: %+v", rows[0])
			}
			if want := start.Add(2 * time.Second); !rows[0].RetryNotBefore.Equal(want) {
				t.Fatalf("retry-not-before = %v, want %v", rows[0].RetryNotBefore, want)
			}

			// Restart 500ms into the window: only the remaining 1.5s may be
			// waited, and no new attempt may exist while waiting.
			clock.Advance(500 * time.Millisecond)
			exec2 := &scriptedExecutor{}
			sleeper2 := &recordingSleeper{clock: clock}
			e2 := newRetryEngine(store, exec2, clock, sleeper2)
			e2.waitFn = func(d time.Duration) error {
				if got := len(attemptRows(t, store)); got != 1 {
					t.Fatalf("attempt created while waiting for eligibility: %d attempts", got)
				}
				return sleeper2.wait(d)
			}
			if _, err := e2.executeExecute("run", node, nil, &EvalContext{}); err != nil {
				t.Fatal(err)
			}
			if got := sleeper2.waited(); got != 1500*time.Millisecond {
				t.Fatalf("restarted backoff waited %v, want the remaining 1.5s", got)
			}
			calls := exec2.dispatched()
			if len(calls) != 1 || calls[0].AttemptID != identity.Attempt(identity.Activation("run", nil, "node"), 2) {
				t.Fatalf("recovered dispatch = %+v", calls)
			}
			rows = attemptRows(t, store)
			if len(rows) != 2 || rows[1].State != "succeeded" {
				t.Fatalf("attempts after recovery: %+v", rows)
			}
		})
	}
}

// TestRepeatRestartKeepsTheSameEligibilityDeadline restarts the coordinator
// twice inside one backoff window; every restart must target the single
// persisted instant.
func TestRepeatRestartKeepsTheSameEligibilityDeadline(t *testing.T) {
	dir := t.TempDir()
	store := openRetryStore(t, dir)
	if err := store.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Truncate(time.Millisecond)
	clock := &manualClock{now: start}
	node := retryTestNode(2)

	exec1 := &scriptedExecutor{failures: map[string]int{"primary": 1}}
	sleeper1 := &recordingSleeper{clock: clock, crashAfter: 1, err: context.Canceled}
	e1 := newRetryEngine(store, exec1, clock, sleeper1)
	runUntilCrash(t, e1, node, context.Canceled)
	rows := attemptRows(t, store)
	if len(rows) != 1 || rows[0].RetryNotBefore == nil {
		t.Fatalf("failed attempt not checkpointed: %+v", rows)
	}
	deadline := *rows[0].RetryNotBefore

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openRetryStore(t, dir)
	// Second crash, later in the same window.
	clock.Advance(600 * time.Millisecond)
	exec2 := &scriptedExecutor{}
	sleeper2 := &recordingSleeper{clock: clock, crashAfter: 1, err: context.Canceled}
	e2 := newRetryEngine(store, exec2, clock, sleeper2)
	runUntilCrash(t, e2, node, context.Canceled)
	if got := sleeper2.waited(); got != 1400*time.Millisecond {
		t.Fatalf("second restart waited %v, want 1.4s to the persisted deadline", got)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openRetryStore(t, dir)
	// Third restart completes the run against the unchanged deadline.
	clock.Advance(900 * time.Millisecond)
	exec3 := &scriptedExecutor{}
	sleeper3 := &recordingSleeper{clock: clock}
	e3 := newRetryEngine(store, exec3, clock, sleeper3)
	if _, err := e3.executeExecute("run", node, nil, &EvalContext{}); err != nil {
		t.Fatal(err)
	}
	if got := sleeper3.waited(); got != 500*time.Millisecond {
		t.Fatalf("third restart waited %v, want 0.5s to the persisted deadline", got)
	}
	rows = attemptRows(t, store)
	if len(rows) != 2 || rows[1].State != "succeeded" {
		t.Fatalf("final attempts: %+v", rows)
	}
	if !rows[0].RetryNotBefore.Equal(deadline) {
		t.Fatalf("persisted deadline changed across restarts: %v -> %v", deadline, rows[0].RetryNotBefore)
	}
}

// TestThrottledFailureKeepsPacingAcrossRestart covers the failure
// classification: a 429 with no configured backoff must still pace the retry
// after a restart, where the in-memory failure is gone.
func TestThrottledFailureKeepsPacingAcrossRestart(t *testing.T) {
	store := openRetryStore(t, t.TempDir())
	if err := store.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Truncate(time.Millisecond)
	clock := &manualClock{now: start}
	node := retryTestNode(0)

	exec1 := &scriptedExecutor{failures: map[string]int{"primary": 1}}
	sleeper1 := &recordingSleeper{clock: clock, crashAfter: 1, err: context.Canceled}
	e1 := newRetryEngine(store, exec1, clock, sleeper1)
	runUntilCrash(t, e1, node, context.Canceled)
	rows := attemptRows(t, store)
	if len(rows) != 1 {
		t.Fatalf("failed attempt not recorded: %+v", rows)
	}
	if rows[0].RetryNotBefore == nil || !rows[0].RetryNotBefore.Equal(start.Add(time.Second)) {
		t.Fatalf("throttle pacing not persisted: %+v", rows[0])
	}

	clock.Advance(200 * time.Millisecond)
	exec2 := &scriptedExecutor{}
	sleeper2 := &recordingSleeper{clock: clock}
	e2 := newRetryEngine(store, exec2, clock, sleeper2)
	if _, err := e2.executeExecute("run", node, nil, &EvalContext{}); err != nil {
		t.Fatal(err)
	}
	if got := sleeper2.waited(); got != 800*time.Millisecond {
		t.Fatalf("throttle pacing after restart waited %v, want 0.8s", got)
	}
}

// TestLegacyFailedAttemptDerivesEligibilityFromCompletionTime covers attempts
// recorded before the persisted deadline existed: the anchor derives
// deterministically from the durable completion timestamp, so a restart must
// not restart the full backoff.
func TestLegacyFailedAttemptDerivesEligibilityFromCompletionTime(t *testing.T) {
	store := state.New()
	id := identity.Activation("run", nil, "node")
	finished := time.Now().UTC().Add(-5 * time.Second)
	if err := store.RecordExecutionAttempt(state.ExecutionAttempt{
		ID: identity.Attempt(id, 1), RunID: "run", ActivationID: id, RetryNumber: 1,
		State: "failed", Failure: "HTTP 429 rate limit exceeded", Executor: "primary", Effect: "retryable",
		FinishedAt: finished, StartedAt: finished,
	}); err != nil {
		t.Fatal(err)
	}
	start := finished.Add(6 * time.Second)
	clock := &manualClock{now: start}
	exec := &scriptedExecutor{}
	sleeper := &recordingSleeper{clock: clock}
	e := newRetryEngine(store, exec, clock, sleeper)
	node := retryTestNode(30)
	if _, err := e.executeExecute("run", node, nil, &EvalContext{}); err != nil {
		t.Fatal(err)
	}
	// finished+30s is 24s in the future: only that remainder may be waited.
	if got := sleeper.waited(); got != 24*time.Second {
		t.Fatalf("legacy derivation waited %v, want 24s remainder", got)
	}
	if calls := exec.dispatched(); len(calls) != 1 || calls[0].AttemptID != identity.Attempt(id, 2) {
		t.Fatalf("dispatch after legacy eligibility: %+v", calls)
	}
}

func TestRetryWaitHonorsPauseAndCancellation(t *testing.T) {
	for _, action := range []string{"resume", "cancel", "deadline"} {
		t.Run(action, func(t *testing.T) {
			store := state.New()
			start := time.Now()
			clock := &manualClock{now: start}
			node := retryTestNode(2)
			exec := &scriptedExecutor{failures: map[string]int{"primary": 1}}
			e := NewEngineWithStore(&Plan{}, exec, store)
			e.nowFn = clock.Now
			e.waitFn = func(d time.Duration) error {
				e.Pause()
				clock.Advance(d)
				if rows := attemptRows(t, store); len(rows) != 1 {
					t.Fatalf("attempts while paused: %+v", rows)
				}
				switch action {
				case "resume":
					e.Resume()
				case "cancel":
					e.Cancel()
				case "deadline":
					<-e.context().Done()
				}
				return nil
			}
			if action == "deadline" {
				e.applyRunDeadline(start.Add(100 * time.Millisecond))
			}
			_, err := e.executeExecute("run", node, nil, &EvalContext{})
			switch action {
			case "resume":
				if err != nil || len(exec.dispatched()) != 2 {
					t.Fatalf("resume: %v, dispatches: %d", err, len(exec.dispatched()))
				}
			case "cancel", "deadline":
				want := context.Canceled
				if action == "deadline" {
					want = context.DeadlineExceeded
				}
				if err != want || len(exec.dispatched()) != 1 {
					t.Fatalf("%s: %v, dispatches: %d", action, err, len(exec.dispatched()))
				}
			}
		})
	}
}

// TestFallbackOrderingContinuesAcrossRestart verifies that the fallback
// progression is recovered from the attempt ordinal: after the primary and
// the first fallback failed before a crash, the restarted run dispatches to
// the next fallback at its original retry ordinal.
func TestFallbackOrderingContinuesAcrossRestart(t *testing.T) {
	store := openRetryStore(t, t.TempDir())
	if err := store.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Truncate(time.Millisecond)
	clock := &manualClock{now: start}
	node := &Node{ID: "node", Executor: "primary", FallbackExecutors: []string{"fallback/a", "fallback/b"},
		Retry: &RetryPolicy{MaxAttempts: 4, Effect: "retryable", BackoffSeconds: 1}}

	exec1 := &scriptedExecutor{failures: map[string]int{"primary": 1, "fallback/a": 1}}
	sleeper1 := &recordingSleeper{clock: clock, crashAfter: 2, err: context.Canceled}
	e1 := newRetryEngine(store, exec1, clock, sleeper1)
	runUntilCrash(t, e1, node, context.Canceled)
	rows := attemptRows(t, store)
	if len(rows) != 2 || rows[0].Executor != "primary" || rows[1].Executor != "fallback/a" {
		t.Fatalf("pre-crash attempts: %+v", rows)
	}

	clock.Advance(200 * time.Millisecond)
	exec2 := &scriptedExecutor{}
	sleeper2 := &recordingSleeper{clock: clock}
	e2 := newRetryEngine(store, exec2, clock, sleeper2)
	if _, err := e2.executeExecute("run", node, nil, &EvalContext{}); err != nil {
		t.Fatal(err)
	}
	calls := exec2.dispatched()
	if len(calls) != 1 || calls[0].Executor != "fallback/b" {
		t.Fatalf("recovered fallback progression dispatched: %+v", calls)
	}
	if calls[0].AttemptID != identity.Attempt(identity.Activation("run", nil, "node"), 3) {
		t.Fatalf("recovered retry ordinal = %s", calls[0].AttemptID)
	}
	if got := sleeper2.waited(); got != 1800*time.Millisecond {
		t.Fatalf("second backoff not paced from its own failure: %v", got)
	}
}

func TestManualRetryOverridesPacingButKeepsAttemptBudgetAndKey(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			store := state.New()
			node := retryTestNode(60)
			node.Kind, node.Retry.Effect, node.Retry.IdempotencyKey = KindExecute, "idempotency-key", "original-key"
			p := &Plan{
				Name: "test", Root: "root", IRVersion: "1.0", Limits: &RunLimits{MaxAttempts: &limit},
				Subgraphs: map[string]Subgraph{"root": {Nodes: []Node{*node}}},
			}
			exec := &scriptedExecutor{}
			e := NewEngineWithStore(p, exec, store)
			runID, err := e.CreateRun([]byte("{}"))
			if err != nil {
				t.Fatal(err)
			}
			actID := identity.Activation(runID, nil, node.ID)
			now := time.Now()
			if err := store.CreateActivation(&state.Activation{
				ID: actID, RunID: runID, NodeID: node.ID, State: ActFailed,
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.RecordExecutionAttempt(state.ExecutionAttempt{
				ID: identity.Attempt(actID, 1), RunID: runID, ActivationID: actID, RetryNumber: 1,
				Executor: node.Executor, Effect: node.Retry.Effect, IdempotencyKey: "persisted-key",
				State: "failed", Failure: "execution failed", FinishedAt: now, RetryNotBefore: retryNotBeforePtr(now.Add(time.Hour)),
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.SetRunState(runID, RunFailed); err != nil {
				t.Fatal(err)
			}
			if err := e.Retry(runID); err != nil {
				t.Fatal(err)
			}
			e.waitFn = func(time.Duration) error {
				t.Fatal("manual retry waited for the previous sequence's eligibility")
				return nil
			}
			err = e.Run(runID)
			calls := exec.dispatched()
			if limit == 1 {
				if err == nil || !strings.Contains(err.Error(), "maxAttempts") || len(calls) != 0 {
					t.Fatalf("budget result = %v, calls = %+v", err, calls)
				}
			} else if err != nil || len(calls) != 1 || calls[0].IdempotencyKey != "persisted-key" || calls[0].AttemptID != identity.Attempt(actID, 2) {
				t.Fatalf("manual retry = %v, calls = %+v", err, calls)
			}
		})
	}
}

func TestRecoveredTerminalFailureDoesNotRetry(t *testing.T) {
	store := openRetryStore(t, t.TempDir())
	if err := store.CreateRun(&state.Run{ID: "run"}); err != nil {
		t.Fatal(err)
	}
	actID := identity.Activation("run", nil, "node")
	if err := store.RecordExecutionAttempt(state.ExecutionAttempt{
		ID: identity.Attempt(actID, 1), RunID: "run", ActivationID: actID, RetryNumber: 1,
		State: "failed", Failure: "original failure", Result: &state.AttemptResult{AutomaticRetryStopped: true},
	}); err != nil {
		t.Fatal(err)
	}
	exec := &scriptedExecutor{}
	_, err := NewEngineWithStore(&Plan{}, exec, store).executeExecute("run", retryTestNode(1), nil, &EvalContext{})
	if err == nil || !strings.Contains(err.Error(), "original failure") || len(exec.dispatched()) != 0 {
		t.Fatalf("recovered terminal failure = %v, dispatches = %+v", err, exec.dispatched())
	}
}
