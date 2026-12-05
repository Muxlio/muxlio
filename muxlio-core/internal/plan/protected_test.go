package plan

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

type competeAfterReleaseStore struct {
	*state.Memory
}

func (s *competeAfterReleaseStore) FinalizeProtectedEffect(key, attemptID, next string, receipt json.RawMessage, failure string, now time.Time) error {
	if err := s.Memory.FinalizeProtectedEffect(key, attemptID, next, receipt, failure, now); err != nil {
		return err
	}
	if next == state.ProtectedEffectNotApplied {
		_, err := s.ReserveProtectedEffect(state.ProtectedEffectRecord{
			EffectKey: "competing-effect", RunID: "run", AttemptID: "competing-attempt", ProfileName: "operation",
		}, state.ProtectedQuotaSpec{MaxPerRun: 1}, "")
		return err
	}
	return nil
}

func TestProtectedRetryReservesQuotaBeforeDispatch(t *testing.T) {
	store := &competeAfterReleaseStore{Memory: state.New()}
	if err := store.CreateRun(&state.Run{ID: "run", State: "running"}); err != nil {
		t.Fatal(err)
	}
	executor := workers.NewFake().WithHandler(func(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
		reservation, err := store.GetProtectedEffect(protectedEffectKey(req.RunID, req.ActivationID, "operation"))
		if err != nil || reservation == nil || reservation.State != state.ProtectedEffectReserved ||
			reservation.AttemptID != req.AttemptID {
			t.Fatalf("dispatch started without its reservation: %+v %v", reservation, err)
		}
		return workers.ExecuteResult{}, workers.QueueTimeoutError{Deadline: time.Now()}
	})
	engine := NewEngineWithStore(&Plan{}, executor, store)
	engine.ProtectedProfiles = map[string]workers.ProtectedProfile{"operation": {
		Executor: "test", InputSchema: json.RawMessage(`{"type":"object"}`), Quota: workers.ProtectedQuotaPolicy{MaxPerRun: 1},
	}}
	node := &Node{ID: "node", Executor: "protected/operation", Retry: &RetryPolicy{MaxAttempts: 2, Effect: "reconcilable"}}
	if _, err := engine.executeExecute("run", node, nil, &EvalContext{}); err == nil || !strings.Contains(err.Error(), "quota") {
		t.Fatalf("expected the retry to be denied by quota: %v", err)
	}
	if calls := executor.Calls(); len(calls) != 1 {
		t.Fatalf("executor received %d attempts", len(calls))
	}
}

func TestProtectedProfileSuppliesIdempotencyKeyWithoutRetryPolicy(t *testing.T) {
	store := state.New()
	if err := store.CreateRun(&state.Run{ID: "run", State: "running"}); err != nil {
		t.Fatal(err)
	}
	executor := workers.NewFake().WithHandler(func(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
		expected := protectedEffectKey(req.RunID, req.ActivationID, "operation")
		if req.IdempotencyKey != expected {
			t.Fatalf("idempotency key = %q, want %q", req.IdempotencyKey, expected)
		}
		return workers.ExecuteResult{}, nil
	})
	engine := NewEngineWithStore(&Plan{}, executor, store)
	engine.ProtectedProfiles = map[string]workers.ProtectedProfile{"operation": {
		Executor: "test", InputSchema: json.RawMessage(`{"type":"object"}`), Effect: "idempotent-with-key",
	}}
	node := &Node{ID: "node", Executor: "protected/operation"}
	if _, err := engine.executeExecute("run", node, nil, &EvalContext{}); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.executeExecute("run", node, nil, &EvalContext{}); err != nil {
		t.Fatal(err)
	}
	if calls := executor.Calls(); len(calls) != 1 {
		t.Fatalf("expected one dispatch and a replayed receipt, got %d calls", len(calls))
	}
}

type queuedProtectedTestExecutor struct{ *workers.FakeExecutor }

func (e queuedProtectedTestExecutor) ExecuteQueued(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
	return e.Execute(req)
}

func TestProtectedCrashReservationFollowsAttemptResolution(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "coordinator.db")
	store, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.CreateRun(&state.Run{ID: "run", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateActivation(&state.Activation{ID: "run:node", RunID: "run", NodeID: "node", State: "running"}); err != nil {
		t.Fatal(err)
	}
	hostContext, stop := context.WithCancel(context.Background())
	defer stop()
	executor := queuedProtectedTestExecutor{workers.NewFake().WithHandler(func(workers.ExecuteRequest) (workers.ExecuteResult, error) {
		stop()
		return workers.ExecuteResult{}, context.Canceled
	})}
	engine := NewEngineWithStore(&Plan{}, executor, store)
	engine.Context = hostContext
	engine.ProtectedProfiles = map[string]workers.ProtectedProfile{"operation": {
		Executor: "test", InputSchema: json.RawMessage(`{"type":"object"}`),
	}}
	node := &Node{ID: "node", Executor: "protected/operation"}
	if _, err := engine.executeExecute("run", node, nil, &EvalContext{}); err != context.Canceled {
		t.Fatalf("expected coordinator shutdown at dispatch: %v", err)
	}
	calls := executor.Calls()
	if len(calls) != 1 {
		t.Fatalf("expected one dispatch before shutdown, got %d calls", len(calls))
	}
	attempt := calls[0]
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	store = reopened
	key := protectedEffectKey(attempt.RunID, attempt.ActivationID, "operation")
	reservation, err := store.GetProtectedEffect(key)
	if err != nil || reservation == nil || reservation.AttemptID != attempt.AttemptID || reservation.State != state.ProtectedEffectReserved {
		t.Fatalf("lost the dispatched reservation after restart: %+v %v", reservation, err)
	}
	if err := store.RecordExecutionAttempt(state.ExecutionAttempt{
		ID: attempt.AttemptID, RunID: attempt.RunID, ActivationID: attempt.ActivationID,
		State: "awaiting_reconciliation", AwaitReconciliationReason: "dispatch interrupted before receipt",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.ResolveExecutionAttempt(attempt.RunID, attempt.AttemptID, state.AttemptResolution{
		Outcome: "not-applied", Reason: "external system confirmed no effect",
	}); err != nil {
		t.Fatal(err)
	}
	reservation, err = store.GetProtectedEffect(key)
	if err != nil || reservation == nil || reservation.State != state.ProtectedEffectNotApplied || reservation.ConsumesQuota() {
		t.Fatalf("attempt resolution did not release its reservation: %+v %v", reservation, err)
	}
}

func TestProtectedReconciledReceiptMustValidateOutputs(t *testing.T) {
	store := state.New()
	if err := store.CreateRun(&state.Run{ID: "run", State: "running"}); err != nil {
		t.Fatal(err)
	}
	executor := workers.NewFake()
	engine := NewEngineWithStore(&Plan{}, executor, store)
	engine.ProtectedProfiles = map[string]workers.ProtectedProfile{"operation": {
		Executor: "test", InputSchema: json.RawMessage(`{"type":"object"}`),
	}}
	node := &Node{ID: "node", Executor: "protected/operation",
		Outputs: map[string]OutputDecl{"receipt": {Schema: json.RawMessage(`{"type":"string"}`)}},
	}
	ctx := &EvalContext{}
	pi, err := engine.prepareProtectedInvocation("run", "", "run:node", node, &workers.ExecuteRequest{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	attemptID := identity.Attempt("run:node", 1)
	if err := store.RecordExecutionAttempt(state.ExecutionAttempt{
		ID: attemptID, RunID: "run", ActivationID: "run:node", RetryNumber: 1,
		State: "awaiting_reconciliation", AwaitReconciliationReason: "dispatch interrupted before receipt",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.reserveProtectedAttempt(pi, workers.ExecuteRequest{AttemptID: attemptID}, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.ResolveExecutionAttempt("run", attemptID, state.AttemptResolution{
		Outcome: "completed", Reason: "completion confirmed", Result: &state.AttemptResult{ExecutionSucceeded: true, Outputs: map[string]any{"receipt": false}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.executeExecute("run", node, nil, ctx); err == nil {
		t.Fatal("accepted a reconciled receipt with an invalid output")
	}
	if len(executor.Calls()) != 0 {
		t.Fatal("replayed the completed protected operation")
	}
}
