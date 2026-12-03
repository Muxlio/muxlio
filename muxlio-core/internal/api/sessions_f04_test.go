package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestRecoveredWorkerTurnEvidenceDoesNotPublishFencedOutputs(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "sessions-recovery.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const runID, activationID, attemptID, workerID, executor = "run", "activation", "attempt", "worker", "test/session"
	if err := store.CreateRun(&state.Run{ID: runID, WorkflowName: "batch"}); err != nil {
		t.Fatal(err)
	}
	binding := state.SessionBinding{RunID: runID, LogicalKey: "conversation", Generation: 1,
		State: state.SessionBindingPending, InFlightAttemptID: attemptID, UpdatedAt: time.Now().UTC()}
	if err := store.CompareAndSaveSessionBinding(binding, nil); err != nil {
		t.Fatal(err)
	}
	first := NewCoordinator(store)
	manifest := &contract.AdapterManifest{ManifestVersion: "1", Executor: executor, ExecutorVersion: "1.0.0",
		Capabilities: map[string]bool{contract.CapabilitySession: true}}
	if _, err := first.Register(WorkerRegistration{WorkerID: workerID, Capacity: 1,
		Capabilities: []WorkerCapability{{Name: executor, Contract: manifest}}}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(workers.ExecuteRequest{Executor: executor, SessionLogicalKey: binding.LogicalKey, Session: &contract.SessionRequest{
		Mode: "create", Generation: 1, TurnNumber: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.EnqueueDispatch(state.Dispatch{AssignmentID: attemptID, RunID: runID, ActivationID: activationID,
		AttemptID: attemptID, Executor: executor, Request: raw}); err != nil {
		t.Fatal(err)
	}
	assignment, err := first.NextAssignment(workerID)
	if err != nil || assignment == nil {
		t.Fatalf("claiming turn: %v, %v", assignment, err)
	}
	restarted := NewCoordinator(store)
	evidence := WorkerCompletion{EvidenceOnly: true, AssignmentID: assignment.AssignmentID, RunID: runID,
		ActivationID: activationID, AttemptID: attemptID, CoordinatorEpoch: assignment.CoordinatorEpoch,
		Generation: assignment.Generation, State: "failed", TurnCompleted: true,
		Session: &contract.SessionHandle{ID: "native-id", Executor: executor, OwnerWorker: workerID,
			OwnerEnvironment: "runtime", RunnerVersion: "1.0.0", Recoverable: true, ExpiresAt: time.Now().Add(time.Hour)}}
	if err := restarted.Complete(workerID, evidence); err != nil {
		t.Fatal(err)
	}
	receipt, err := store.GetSessionTurnReceipt(attemptID)
	if err != nil || receipt == nil || !receipt.ProviderCompleted || receipt.OutputValidated ||
		receipt.AssignmentGeneration != assignment.Generation || !receipt.Handle.Equal(*evidence.Session) {
		t.Fatalf("recovered turn evidence = %+v, %v", receipt, err)
	}
	if raw, err := store.WorkerResult(attemptID); err != nil || raw != nil {
		t.Fatalf("fenced assignment acquired a workflow result: %s, %v", raw, err)
	}
}

func TestRunSessionsAPIAndPreflightDiagnostics(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "api-sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().UTC()
	if err := store.CreateRun(&state.Run{
		ID:           "run-sess-1",
		WorkflowName: "wf",
		State:        "failed",
		CreatedAt:    now,
		UpdatedAt:    now,
	}); err != nil {
		t.Fatal(err)
	}
	handle := &contract.SessionHandle{
		ID:               "thread-1",
		Executor:         "agent/codex",
		RunnerVersion:    "0.170.0",
		OwnerWorker:      "worker-a",
		OwnerEnvironment: "env-a",
		ExpiresAt:        now.Add(time.Hour),
		Recoverable:      true,
	}
	if err := store.SaveSessionBinding(state.SessionBinding{
		RunID:             "run-sess-1",
		LogicalKey:        "session-v1:run-sess-1:main/implementer",
		AffinityID:        "implementer",
		Policy:            "reuse",
		Generation:        1,
		State:             state.SessionBindingUncertain,
		Reason:            "worker lost",
		SelectedExecutor:  "agent/codex",
		OwnerWorker:       "worker-a",
		OwnerEnvironment:  "env-a",
		RunnerVersion:     "0.170.0",
		Handle:            handle,
		LastCommittedTurn: 1,
		InFlightAttemptID: "att-2",
		UpdatedAt:         now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordSessionTurnReceipt(state.SessionTurnReceipt{
		AttemptID:         "att-1",
		RunID:             "run-sess-1",
		ActivationID:      "act-1",
		LogicalKey:        "session-v1:run-sess-1:main/implementer",
		SessionGeneration: 1,
		TurnNumber:        1,
		Mode:              "create",
		WorkerID:          "worker-a",
		Executor:          "agent/codex",
		Handle:            handle,
		ProviderCompleted: true,
		OutputValidated:   true,
		RecordedAt:        now,
	}); err != nil {
		t.Fatal(err)
	}

	router := NewRouter(store, nil)

	// 1. GET /v1/runs/:id/sessions
	getRec := httptest.NewRecorder()
	router.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/v1/runs/run-sess-1/sessions", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET sessions = %d: %s", getRec.Code, getRec.Body.String())
	}
	var listed runSessionsResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Bindings) != 1 || listed.Bindings[0].State != state.SessionBindingUncertain || len(listed.Receipts) != 1 {
		t.Fatalf("unexpected sessions payload: %+v", listed)
	}

	// 2. POST /v1/runs/:id/sessions/reset
	resetBody := bytes.NewBufferString(`{"logicalKey":"session-v1:run-sess-1:main/implementer","reason":"manual reset after worker loss"}`)
	resetRec := httptest.NewRecorder()
	router.ServeHTTP(resetRec, httptest.NewRequest(http.MethodPost, "/v1/runs/run-sess-1/sessions/reset", resetRecBody(resetBody)))
	if resetRec.Code != http.StatusOK {
		t.Fatalf("POST sessions/reset = %d: %s", resetRec.Code, resetRec.Body.String())
	}
	reloaded, err := store.GetSessionBinding("run-sess-1", "session-v1:run-sess-1:main/implementer")
	if err != nil || reloaded == nil || reloaded.Generation != 2 || reloaded.State != state.SessionBindingPending || len(reloaded.InvalidatedGenerations) != 1 {
		t.Fatalf("unexpected reset binding: %+v (%v)", reloaded, err)
	}

	// 3. Preflight distinguishes no_live_workers, unsupported_session_adapter, session_owner_offline, and incompatible_session.
	requiredPlan := &plan.Plan{
		IRVersion: plan.CurrentIRVersion,
		Name:      "preflight-sessions",
		Root:      "main",
		Subgraphs: map[string]plan.Subgraph{
			"main": {
				Nodes: []plan.Node{{
					ID:            "n1",
					Kind:          "execute",
					Executor:      "agent/cursor",
					WorkspaceMode: "empty",
					SessionPolicy: plan.SessionPolicyRequired,
					Task:          "work",
				}},
			},
		},
	}

	// 3a. No live workers
	pfNoWorkers := PreflightRun(requiredPlan, nil, store)
	if pfNoWorkers.Feasible || !slices.Contains(pfNoWorkers.Executors[0].BlockingReasons, "no_live_workers") {
		t.Fatalf("expected no_live_workers, got %+v", pfNoWorkers.Executors)
	}

	// 3b. Worker registered with stateless adapter -> unsupported_session_adapter
	statelessManifest := &contract.AdapterManifest{
		ManifestVersion: "1",
		Executor:        "agent/cursor",
		ExecutorVersion: "1.0.0",
		Capabilities:    map[string]bool{"artifacts": true, "session": false},
	}
	if err := store.RegisterWorker(state.Worker{
		ID:         "worker-stateless",
		InstanceID: "worker-stateless-inst",
		Capacity:   2,
		LastSeen:   time.Now().UTC(),
		Capabilities: []state.WorkerCapability{{
			Name:      "agent/cursor",
			Version:   "1.0.0",
			Contract:  statelessManifest,
			Readiness: &contract.ProbeResult{Ready: true, Checks: []contract.ProbeCheck{{Name: "version", Passed: true}}},
		}},
		Labels: map[string]string{workers.SessionEnvironmentLabel: "env-stateless"},
	}); err != nil {
		t.Fatal(err)
	}
	pfUnsupported := PreflightRun(requiredPlan, nil, store)
	if pfUnsupported.Feasible || !slices.Contains(pfUnsupported.Executors[0].BlockingReasons, "unsupported_session_adapter") {
		t.Fatalf("expected unsupported_session_adapter, got %+v", pfUnsupported.Executors)
	}

	// 3c. Resume handle whose owner worker is offline -> session_owner_offline
	sessionManifest := &contract.AdapterManifest{
		ManifestVersion: "1",
		Executor:        "agent/codex",
		ExecutorVersion: "1.0.0",
		Capabilities:    map[string]bool{"artifacts": true, "session": true},
	}
	resumePlan := &plan.Plan{
		IRVersion: plan.CurrentIRVersion,
		Name:      "preflight-resume",
		Root:      "main",
		Subgraphs: map[string]plan.Subgraph{
			"main": {
				Nodes: []plan.Node{{
					ID:            "n1",
					Kind:          "execute",
					Executor:      "agent/codex",
					WorkspaceMode: "empty",
					Session:       &contract.SessionRequest{Mode: "resume", Handle: handle},
					Task:          "resume",
				}},
			},
		},
	}
	pfOffline := PreflightRun(resumePlan, nil, store)
	if pfOffline.Feasible || !slices.Contains(pfOffline.Executors[0].BlockingReasons, "session_owner_offline") {
		t.Fatalf("expected session_owner_offline, got %+v", pfOffline.Executors)
	}

	// 3d. Owner worker comes online with a DIFFERENT session environment -> incompatible_session
	if err := store.RegisterWorker(state.Worker{
		ID:         "worker-a",
		InstanceID: "worker-a-inst",
		Capacity:   2,
		LastSeen:   time.Now().UTC(),
		Capabilities: []state.WorkerCapability{{
			Name:      "agent/codex",
			Version:   "1.0.0",
			Contract:  sessionManifest,
			Readiness: &contract.ProbeResult{Ready: true, Checks: []contract.ProbeCheck{{Name: "version", Passed: true}}},
		}},
		Labels: map[string]string{workers.SessionEnvironmentLabel: "different-env"},
	}); err != nil {
		t.Fatal(err)
	}
	pfIncompat := PreflightRun(resumePlan, nil, store)
	if pfIncompat.Feasible || !slices.Contains(pfIncompat.Executors[0].BlockingReasons, "incompatible_session") {
		t.Fatalf("expected incompatible_session, got %+v", pfIncompat.Executors)
	}
}

func resetRecBody(b *bytes.Buffer) *bytes.Reader {
	return bytes.NewReader(b.Bytes())
}

func TestSessionAttributionDeduplicatesReplayPreservesUnknownAndMixedModels(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	workerStarted1 := t0.Add(50 * time.Millisecond)
	firstOut1 := workerStarted1.Add(180 * time.Millisecond)
	finished1 := workerStarted1.Add(900 * time.Millisecond)

	workerStarted2 := t0.Add(2 * time.Second)
	finished2 := workerStarted2.Add(700 * time.Millisecond)

	mkCount := func(v string) contract.Measure[contract.Count] {
		return contract.Measure[contract.Count]{
			Collected: &contract.Reading[contract.Count]{Value: contract.Count(v), Source: "provider", Fidelity: "metered"},
		}
	}
	mkCost := func(v string) contract.CostMeasure {
		return contract.CostMeasure{
			Currency: "USD",
			Basis:    "api-equivalent",
			Amount: contract.Measure[contract.Amount]{
				Estimated: &contract.Reading[contract.Amount]{Value: contract.Amount(v), Source: "muxlio", Fidelity: "estimated"},
			},
		}
	}

	attempts := []state.ExecutionAttempt{
		{
			ID:              "att-turn-1",
			RunID:           "run-attr",
			ActivationID:    "act-1",
			Executor:        "agent/claude",
			State:           "succeeded",
			StartedAt:       t0,
			WorkerStartedAt: &workerStarted1,
			FinishedAt:      finished1,
			Accounting: &contract.Accounting{
				Revision: 1,
				Final:    true,
				Models:   []contract.AccountingModel{{ID: "claude-sonnet-4-5", Role: "served", Source: "provider"}},
				Entries: []contract.AccountingEntry{{
					ID: "turn-1",
					Tokens: &contract.TokenMeasures{
						Input:      mkCount("1000"),
						CacheRead:  mkCount("800"),
						CacheWrite: mkCount("100"),
						Output:     mkCount("200"),
					},
					Costs: []contract.CostMeasure{mkCost("0.005")},
				}},
			},
		},
		{
			// Turn 2 has a different served model and estimated cache traffic.
			ID:              "att-turn-2",
			RunID:           "run-attr",
			ActivationID:    "act-2",
			Executor:        "agent/claude",
			State:           "succeeded",
			StartedAt:       t0.Add(1900 * time.Millisecond),
			WorkerStartedAt: &workerStarted2,
			FinishedAt:      finished2,
			Accounting: &contract.Accounting{
				Revision: 1,
				Final:    true,
				Models:   []contract.AccountingModel{{ID: "claude-opus-4-6", Role: "served", Source: "provider"}},
				Entries: []contract.AccountingEntry{{
					ID: "turn-2",
					Tokens: &contract.TokenMeasures{
						Input: mkCount("500"),
						CacheRead: contract.Measure[contract.Count]{
							Estimated: &contract.Reading[contract.Count]{Value: "250", Source: "estimate", Fidelity: "estimated"},
						},
						Output: mkCount("150"),
					},
					Costs: []contract.CostMeasure{mkCost("0.015")},
				}},
			},
		},
	}

	handle := &contract.SessionHandle{ID: "secret-provider-thread-id", Executor: "agent/claude", OwnerWorker: "w1", ExpiresAt: t0.Add(time.Hour)}
	bindings := []state.SessionBinding{{
		RunID:             "run-attr",
		LogicalKey:        "lk-1",
		AffinityID:        "explicit:implementer",
		Policy:            "reuse",
		Generation:        1,
		State:             state.SessionBindingActive,
		SelectedExecutor:  "agent/claude",
		OwnerWorker:       "w1",
		Handle:            handle,
		LastCommittedTurn: 2,
	}}
	receipts := []state.SessionTurnReceipt{
		{
			AttemptID:         "att-turn-1",
			RunID:             "run-attr",
			ActivationID:      "act-1",
			LogicalKey:        "lk-1",
			SessionGeneration: 1,
			TurnNumber:        1,
			Mode:              "create",
			Executor:          "agent/claude",
			WorkerID:          "w1",
			Handle:            handle,
			ProviderCompleted: true,
			OutputValidated:   true,
			FirstOutputAt:     &firstOut1,
		},
		{
			// Replayed duplicate receipt for Turn 1 must NOT double-count cost or tokens!
			AttemptID:         "att-turn-1",
			RunID:             "run-attr",
			ActivationID:      "act-1",
			LogicalKey:        "lk-1",
			SessionGeneration: 1,
			TurnNumber:        1,
			Mode:              "create",
			Executor:          "agent/claude",
			WorkerID:          "w1",
			Handle:            handle,
			ProviderCompleted: true,
			OutputValidated:   true,
			FirstOutputAt:     &firstOut1,
		},
		{
			AttemptID:         "att-turn-2",
			RunID:             "run-attr",
			ActivationID:      "act-2",
			LogicalKey:        "lk-1",
			SessionGeneration: 1,
			TurnNumber:        2,
			Mode:              "resume",
			Executor:          "agent/claude",
			WorkerID:          "w1",
			Handle:            handle,
			ProviderCompleted: true,
			OutputValidated:   true,
		},
	}

	summaries := buildSessionAttributions(bindings, receipts, attempts)
	if len(summaries) != 1 {
		t.Fatalf("expected 1 generation summary, got %d", len(summaries))
	}
	s := summaries[0]
	if s.TurnCount != 2 || s.ReplayedReceipts != 1 {
		t.Fatalf("expected 2 unique turns and 1 replayed receipt skipped, got %+v", s)
	}
	if s.ProviderSessionRef == "" || s.ProviderSessionRef == handle.ID {
		t.Fatalf("expected redacted provider session ref, got %q", s.ProviderSessionRef)
	}
	if len(s.ModelsObserved) != 2 || s.ModelsObserved[0] != "claude-opus-4-6" || s.ModelsObserved[1] != "claude-sonnet-4-5" {
		t.Fatalf("expected both served models preserved, got %+v", s.ModelsObserved)
	}
	// Cost must equal 0.005 + 0.015 = 0.02 (NOT 0.025 from replayed receipt!).
	if len(s.Accounting.Costs) != 1 || s.Accounting.Costs[0].Value.KnownSubtotal == nil || *s.Accounting.Costs[0].Value.KnownSubtotal != "0.02" {
		t.Fatalf("expected deduplicated cost 0.02, got %+v", s.Accounting.Costs)
	}
	cacheRead := s.Accounting.TokenDimensions.CacheRead
	if cacheRead.CollectedSubtotal == nil || *cacheRead.CollectedSubtotal != "800" ||
		cacheRead.EstimatedFallbackSubtotal == nil || *cacheRead.EstimatedFallbackSubtotal != "250" {
		t.Fatalf("expected separate measured and estimated cache accounting, got %+v", cacheRead)
	}

	// Cache coverage: Turn 1 is compatible (800 / 1000 = 0.8), Turn 2 is unavailable (excluded, NOT 0!).
	if s.CacheCoverage.CompatibleTurns != 1 || s.CacheCoverage.UnavailableTurns != 1 || s.CacheCoverage.HitRate == nil || *s.CacheCoverage.HitRate != "0.8" {
		t.Fatalf("expected compatible cache coverage 0.8 across 1/2 turns, got %+v", s.CacheCoverage)
	}
	// Turn 1 uncached input = 1000 - 800 - 100 = 100, TTFO = 180ms; Turn 2 uncached input & TTFO = nil!
	if s.Turns[0].UncachedInputTokens == nil || *s.Turns[0].UncachedInputTokens != "100" || s.Turns[0].TimeToFirstOutputMs == nil || *s.Turns[0].TimeToFirstOutputMs != 180 {
		t.Fatalf("unexpected turn 1 observability: %+v", s.Turns[0])
	}
	if s.Turns[1].UncachedInputTokens != nil || s.Turns[1].CacheReadTokens != nil || s.Turns[1].TimeToFirstOutputMs != nil {
		t.Fatalf("turn 2 missing cache/TTFO must remain nil (unavailable), got %+v", s.Turns[1])
	}
}

func TestSessionResetRejectsActiveAssignmentLease(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "sessions-reset-active.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const (
		runID      = "run-reset-active"
		logicalKey = "session-v1:run-reset-active:main/chat"
		assignID   = "as-active"
	)
	now := time.Now().UTC()
	if err := store.CreateRun(&state.Run{ID: runID, WorkflowName: "wf", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	lease := now.Add(time.Minute)
	if _, err := store.ClaimAssignment(state.Assignment{
		RunID: runID, ActivationID: "act-1", WorkerID: "worker-1",
		AssignmentID: assignID, AttemptID: "att-active", LeaseUntil: lease,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSessionBinding(state.SessionBinding{
		RunID: runID, LogicalKey: logicalKey, Generation: 1,
		State: state.SessionBindingActive, InFlightAssignmentID: assignID,
		InFlightGeneration: 1, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	router := NewRouter(store, nil)
	resetRec := httptest.NewRecorder()
	router.ServeHTTP(resetRec, httptest.NewRequest(http.MethodPost, "/v1/runs/"+runID+"/sessions/reset",
		bytes.NewBufferString(`{"logicalKey":"`+logicalKey+`","reason":"during active turn"}`)))
	if resetRec.Code != http.StatusConflict {
		t.Fatalf("reset during active assignment: status=%d body=%s", resetRec.Code, resetRec.Body.String())
	}
	assertErrorEnvelope(t, decodeError(t, resetRec), CodeSessionResetRejected)
}
