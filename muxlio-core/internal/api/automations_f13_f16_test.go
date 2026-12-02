package api

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/environments"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/schedule"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/subscription"
	"github.com/muxlio/muxlio-core/internal/trigger"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func signAutomationBody(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func signAutomationBodyPrefixed(body []byte, secret string) string {
	return "sha256=" + signAutomationBody(body, secret)
}

type automationTestRunner struct {
	Runner
	coord *Coordinator
}

func (r automationTestRunner) Coordinator() *Coordinator { return r.coord }

func TestF13AutomationLifecycleRevisionCASRotationPinningArchiveAndMigration(t *testing.T) {
	// 1. Pre-F13 SQLite schema migration test: create legacy tables without revision/archived/workspace_id,
	// insert legacy rows, then open via sqlite.Open and verify revision=1 and lossless access.
	legacyPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`
		CREATE TABLE triggers (
			id TEXT PRIMARY KEY,
			definition_json BLOB NOT NULL,
			secret TEXT NOT NULL,
			created_at TEXT NOT NULL
		);
		INSERT INTO triggers(id, definition_json, secret, created_at)
		VALUES ('legacy-trig', '{"id":"legacy-trig","workflowDigest":"sha256:0000000000000000000000000000000000000000000000000000000000000000","enabled":true,"signatureHeader":"X-Muxlio-Signature","signaturePrefix":"sha256=","dedupWindowSeconds":86400,"payloadLimitBytes":65536,"createdAt":"2026-01-01T00:00:00Z"}', '0123456789abcdef', '2026-01-01T00:00:00Z');
	`)
	_ = rawDB.Close()
	if err != nil {
		t.Fatal(err)
	}
	migrated, err := sqlite.Open(legacyPath)
	if err != nil {
		t.Fatalf("migration open failed: %v", err)
	}
	legTr, err := migrated.GetTrigger("legacy-trig")
	if err != nil {
		t.Fatalf("legacy trigger load failed: %v", err)
	}
	if legTr.Revision != 1 || legTr.Archived {
		t.Fatalf("expected migrated legacy trigger revision=1 archived=false, got %+v", legTr)
	}
	_ = migrated.Close()

	// 2. Full F13 lifecycle across triggers, schedules, and subscriptions.
	dbPath := filepath.Join(t.TempDir(), "f13.db")
	s, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	router := WithAuth(NewRouter(s, nil), "admin-token", "worker-token")
	reqJSON := func(method, path string, payload any, wantStatus int) []byte {
		t.Helper()
		var body io.Reader
		if payload != nil {
			b, mErr := json.Marshal(payload)
			if mErr != nil {
				t.Fatal(mErr)
			}
			body = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, body)
		req.Header.Set("Authorization", "Bearer admin-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, rec.Code, wantStatus, rec.Body.String())
		}
		return rec.Body.Bytes()
	}

	// Store two workflow versions for safe pinned updates.
	p1 := &plan.Plan{
		Name:        "analysis-v1",
		IRVersion:   "1.0",
		Root:        "root",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"tag":{"type":"string"}},"required":["tag"]}`),
		Subgraphs: map[string]plan.Subgraph{
			"root": {Nodes: []plan.Node{{ID: "step", Kind: plan.KindExecute, Executor: "service/records"}}},
		},
	}
	d1, err := p1.ComputeDigest()
	if err != nil {
		t.Fatal(err)
	}
	reqJSON(http.MethodPost, "/v1/workflow-versions", p1, http.StatusCreated)

	p2 := &plan.Plan{
		Name:        "analysis-v2",
		IRVersion:   "1.0",
		Root:        "root",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"tag":{"type":"string"},"priority":{"type":"integer"}},"required":["tag"]}`),
		Subgraphs: map[string]plan.Subgraph{
			"root": {Nodes: []plan.Node{{ID: "step2", Kind: plan.KindExecute, Executor: "service/records"}}},
		},
	}
	d2, err := p2.ComputeDigest()
	if err != nil {
		t.Fatal(err)
	}
	reqJSON(http.MethodPost, "/v1/workflow-versions", p2, http.StatusCreated)

	// --- Trigger CAS, secret rotation (0 overlap vs bounded grace), dry-run test, disable/enable, archive ---
	const secretV1 = "secret-v1-0123456789"
	const secretV2 = "secret-v2-0123456789"
	const secretV3 = "secret-v3-0123456789"

	trigCreated := reqJSON(http.MethodPost, "/v1/triggers", map[string]any{
		"id":              "ingest-events",
		"workflowDigest":  d1,
		"secret":          secretV1,
		"signatureHeader": "X-Event-Signature",
		"signaturePrefix": "sha256=",
		"inputMapping":    map[string]any{"tag": "{{/event/tag}}"},
	}, http.StatusCreated)
	var trView trigger.Trigger
	if err := json.Unmarshal(trigCreated, &trView); err != nil {
		t.Fatal(err)
	}
	if trView.Revision != 1 {
		t.Fatalf("expected initial trigger revision 1, got %d", trView.Revision)
	}

	// Dry-run /v1/triggers/:id/test must evaluate mapping without creating a run or delivery record.
	testResp := reqJSON(http.MethodPost, "/v1/triggers/ingest-events/test", map[string]any{
		"payload": map[string]any{"event": map[string]any{"tag": "preview"}},
	}, http.StatusOK)
	if !bytes.Contains(testResp, []byte(`"matched":true`)) || !bytes.Contains(testResp, []byte(`"preview"`)) {
		t.Fatalf("unexpected trigger test response: %s", testResp)
	}
	if runs, _ := s.ListRuns(); len(runs) != 0 {
		t.Fatalf("dry-run trigger test must not create runs, got %d", len(runs))
	}

	// CAS update with expectedRevision=1 -> revision=2; stale expectedRevision=1 rejected with 409.
	reqJSON(http.MethodPut, "/v1/triggers/ingest-events", map[string]any{
		"expectedRevision": int64(1),
		"workflowDigest":   d2,
		"signatureHeader":  "X-Event-Signature",
		"signaturePrefix":  "sha256=",
		"inputMapping":     map[string]any{"tag": "{{/event/tag}}", "priority": 2},
	}, http.StatusOK)
	staleBody := reqJSON(http.MethodPut, "/v1/triggers/ingest-events", map[string]any{
		"expectedRevision": int64(1),
		"workflowDigest":   d1,
	}, http.StatusConflict)
	if !bytes.Contains(staleBody, []byte(CodeAutomationRevisionConflict)) {
		t.Fatalf("expected %s on stale revision, got %s", CodeAutomationRevisionConflict, staleBody)
	}

	// Rotate secret with zero overlap (default): old secret rejected immediately, new secret accepted, secret never returned.
	rot1 := reqJSON(http.MethodPost, "/v1/triggers/ingest-events/rotate-secret", map[string]any{
		"expectedRevision": int64(2),
		"secret":           secretV2,
	}, http.StatusOK)
	if bytes.Contains(rot1, []byte(secretV2)) || bytes.Contains(rot1, []byte(secretV1)) {
		t.Fatalf("secret leaked in rotate response: %s", rot1)
	}
	webhookCall := func(payload []byte, secret, idemKey string, wantStatus int) []byte {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/webhooks/ingest-events", bytes.NewReader(payload))
		req.Header.Set("X-Event-Signature", signAutomationBodyPrefixed(payload, secret))
		if idemKey != "" {
			req.Header.Set("Idempotency-Key", idemKey)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("webhook status=%d want=%d body=%s", rec.Code, wantStatus, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	ev1 := []byte(`{"event":{"tag":"alpha"}}`)
	webhookCall(ev1, secretV1, "ev-1", http.StatusUnauthorized) // zero overlap -> old secret rejected
	accepted1 := webhookCall(ev1, secretV2, "ev-1", http.StatusCreated)
	if !bytes.Contains(accepted1, []byte(`"revision":3`)) {
		t.Fatalf("expected pinned revision 3 on delivery, got %s", accepted1)
	}

	// Rotate secret with bounded grace window (graceSeconds=60): previous secret accepted during grace window.
	reqJSON(http.MethodPost, "/v1/triggers/ingest-events/rotate-secret", map[string]any{
		"expectedRevision": int64(3),
		"secret":           secretV3,
		"graceSeconds":     60,
	}, http.StatusOK)
	ev2 := []byte(`{"event":{"tag":"beta"}}`)
	webhookCall(ev2, secretV2, "ev-2", http.StatusCreated)

	// Disable -> rejects webhook without mutating; re-enable -> works; archive -> preserves history and returns 410 on future deliveries.
	reqJSON(http.MethodPost, "/v1/triggers/ingest-events/disable", map[string]any{"expectedRevision": int64(4)}, http.StatusOK)
	webhookCall([]byte(`{"event":{"tag":"gamma"}}`), secretV3, "ev-3", http.StatusForbidden)
	reqJSON(http.MethodPost, "/v1/triggers/ingest-events/enable", map[string]any{"expectedRevision": int64(5)}, http.StatusOK)
	reqJSON(http.MethodPost, "/v1/triggers/ingest-events/archive", map[string]any{"expectedRevision": int64(6)}, http.StatusOK)
	archRej := webhookCall([]byte(`{"event":{"tag":"delta"}}`), secretV3, "ev-4", http.StatusForbidden)
	if !bytes.Contains(archRej, []byte(CodeAutomationArchived)) {
		t.Fatalf("expected archived error code, got %s", archRej)
	}
	delivBody := reqJSON(http.MethodGet, "/v1/triggers/ingest-events/deliveries", nil, http.StatusOK)
	if !bytes.Contains(delivBody, []byte(`"ev-1"`)) || !bytes.Contains(delivBody, []byte(`"ev-2"`)) {
		t.Fatalf("archive must preserve trigger delivery history: %s", delivBody)
	}

	// --- Schedule CAS, pause/resume across SQLite restart, test next occurrences, run-now without advancing nextFire, archive ---
	baseStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	reqJSON(http.MethodPost, "/v1/schedules", schedule.Definition{
		ID:              "hourly-sync",
		WorkflowDigest:  d1,
		Input:           json.RawMessage(`{"tag":"sched"}`),
		Kind:            "interval",
		StartAt:         baseStart,
		IntervalSeconds: 3600,
		Overlap:         "allow",
		MaxCatchUp:      3,
	}, http.StatusCreated)

	// Dry-run schedule test returns next occurrences without mutating state.
	schedTest := reqJSON(http.MethodPost, "/v1/schedules/hourly-sync/test", map[string]any{
		"from":  "2026-12-01T00:00:00Z",
		"count": 3,
	}, http.StatusOK)
	if !bytes.Contains(schedTest, []byte(`"2026-12-01T01:00:00Z"`)) {
		t.Fatalf("expected next occurrences in schedule test: %s", schedTest)
	}

	// Manual run-now creates a manual fire without advancing nextFire!
	beforeSched, err := s.GetSchedule("hourly-sync")
	if err != nil {
		t.Fatal(err)
	}
	runNowBody := reqJSON(http.MethodPost, "/v1/schedules/hourly-sync/run-now", map[string]any{}, http.StatusCreated)
	if !bytes.Contains(runNowBody, []byte(`"triggerKind":"manual"`)) {
		t.Fatalf("expected manual fire triggerKind: %s", runNowBody)
	}
	var manualFire schedule.Fire
	if err := json.Unmarshal(runNowBody, &manualFire); err != nil {
		t.Fatal(err)
	}
	// Mark manual run started (since router has nil runner in this unit test) so TickSchedules recovery query only reports newly created scheduled runs.
	if err := s.SetRunState(manualFire.RunID, "running"); err != nil {
		t.Fatal(err)
	}
	afterRunNow, err := s.GetSchedule("hourly-sync")
	if err != nil {
		t.Fatal(err)
	}
	if beforeSched.NextFire == nil || afterRunNow.NextFire == nil || !afterRunNow.NextFire.Equal(*beforeSched.NextFire) {
		t.Fatalf("run-now must not advance nextFire: before=%v after=%v", beforeSched.NextFire, afterRunNow.NextFire)
	}

	// Pause -> close & reopen SQLite -> TickSchedules skips while paused -> resume -> TickSchedules fires!
	reqJSON(http.MethodPost, "/v1/schedules/hourly-sync/pause", map[string]any{"expectedRevision": int64(1)}, http.StatusOK)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	router = WithAuth(NewRouter(s, nil), "admin-token", "worker-token")
	if ids, err := s.TickSchedules(baseStart.Add(2 * time.Hour)); err != nil || len(ids) != 0 {
		t.Fatalf("paused schedule must not fire across restart, got ids=%v err=%v", ids, err)
	}
	reqJSON(http.MethodPost, "/v1/schedules/hourly-sync/resume", map[string]any{"expectedRevision": int64(2)}, http.StatusOK)
	firedIDs, err := s.TickSchedules(baseStart.Add(2 * time.Hour))
	if err != nil || len(firedIDs) == 0 {
		t.Fatalf("resumed schedule should fire due occurrences, got ids=%v err=%v", firedIDs, err)
	}
	for _, fid := range firedIDs {
		_ = s.SetRunState(fid, "running")
	}
	// Archive schedule preserves fire history and prevents future ticks.
	curSched, _ := s.GetSchedule("hourly-sync")
	reqJSON(http.MethodPost, "/v1/schedules/hourly-sync/archive", map[string]any{"expectedRevision": curSched.Revision}, http.StatusOK)
	if ids, err := s.TickSchedules(baseStart.Add(10 * time.Hour)); err != nil || len(ids) != 0 {
		t.Fatalf("archived schedule must not fire, got ids=%v err=%v", ids, err)
	}
	firesBody := reqJSON(http.MethodGet, "/v1/schedules/hourly-sync/fires", nil, http.StatusOK)
	if !bytes.Contains(firesBody, []byte(`"manual"`)) {
		t.Fatalf("archived schedule must retain fire history: %s", firesBody)
	}

	// --- Subscription target pinning across update, cancelPending, secret rotation, and archive ---
	var muSub sync.Mutex
	var v1Attempts, v1Delivered, v2Delivered int
	const subSec1 = "sub-secret-v1-012345"
	const subSec2 = "sub-secret-v2-012345"
	recvV1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if got := r.Header.Get("X-Muxlio-Signature"); got != signAutomationBodyPrefixed(b, subSec1) {
			t.Errorf("recvV1 expected V1 signature %q, got %q", signAutomationBodyPrefixed(b, subSec1), got)
		}
		muSub.Lock()
		v1Attempts++
		attemptNum := v1Attempts
		if attemptNum > 1 {
			v1Delivered++
		}
		muSub.Unlock()
		if attemptNum == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer recvV1.Close()

	recvV2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if got := r.Header.Get("X-Muxlio-Signature"); got != signAutomationBodyPrefixed(b, subSec2) {
			t.Errorf("recvV2 expected V2 signature %q, got %q", signAutomationBodyPrefixed(b, subSec2), got)
		}
		muSub.Lock()
		v2Delivered++
		muSub.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer recvV2.Close()

	disp := subscription.Dispatcher{Store: s, Events: s}
	nowSub := time.Now().UTC()

	reqJSON(http.MethodPost, "/v1/subscriptions", map[string]any{
		"id":          "audit-sink",
		"target":      recvV1.URL,
		"secret":      subSec1,
		"payloadMode": "notification",
		"eventTypes":  []string{"run.succeeded"},
		"maxRetries":  2,
	}, http.StatusCreated)

	// Emit one run.succeeded event while subscription is at revision 1 (recvV1 + subSec1).
	// First Tick enqueues the delivery pinned to rev 1 & recvV1.URL; recvV1 returns 503 so it remains queued for retry!
	if err := s.CreateRun(&state.Run{ID: "sub-run-1", WorkflowName: "analysis", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvent("sub-run-1", state.EventRunSucceeded, "run", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := disp.Tick(t.Context(), nowSub); err != nil {
		t.Fatal(err)
	}

	// Now update target to recvV2 (cancelPending=false) and rotate secret to subSec2!
	reqJSON(http.MethodPut, "/v1/subscriptions/audit-sink", map[string]any{
		"expectedRevision": int64(1),
		"target":           recvV2.URL,
		"eventTypes":       []string{"run.succeeded"},
		"payloadMode":      "notification",
		"maxRetries":       2,
		"cancelPending":    false,
	}, http.StatusOK)
	reqJSON(http.MethodPost, "/v1/subscriptions/audit-sink/rotate-secret", map[string]any{
		"expectedRevision": int64(2),
		"secret":           subSec2,
	}, http.StatusOK)

	// Retrying the already-queued rev-1 delivery MUST deliver to recvV1 signed with subSec1 (NOT silently retargeted to recvV2)!
	if err := disp.Tick(t.Context(), nowSub.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	muSub.Lock()
	gotV1, gotV2 := v1Delivered, v2Delivered
	muSub.Unlock()
	if gotV1 != 1 || gotV2 != 0 {
		t.Fatalf("already-queued delivery must stay pinned to V1 target & secret: v1=%d v2=%d", gotV1, gotV2)
	}

	// Emit a new event AFTER revision 3 -> must deliver to recvV2 signed with subSec2!
	if err := s.CreateRun(&state.Run{ID: "sub-run-2", WorkflowName: "analysis", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvent("sub-run-2", state.EventRunSucceeded, "run", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := disp.Tick(t.Context(), nowSub.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	muSub.Lock()
	gotV1, gotV2 = v1Delivered, v2Delivered
	muSub.Unlock()
	if gotV1 != 1 || gotV2 != 1 {
		t.Fatalf("new events after update must deliver to V2 target & secret: v1=%d v2=%d", gotV1, gotV2)
	}

	// Archive subscription preserves delivery history.
	reqJSON(http.MethodPost, "/v1/subscriptions/audit-sink/archive", map[string]any{"expectedRevision": int64(3)}, http.StatusOK)
	subDelivs := reqJSON(http.MethodGet, "/v1/subscriptions/audit-sink/deliveries", nil, http.StatusOK)
	if !bytes.Contains(subDelivs, []byte(`"delivered"`)) {
		t.Fatalf("archived subscription must preserve delivery history: %s", subDelivs)
	}
}

func TestF14AutomationLaunchContextWorkspaceDerivationAndBackpressure(t *testing.T) {
	s, err := sqlite.Open(filepath.Join(t.TempDir(), "f14.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	// Create two distinct workspace roots on disk and register them in the workspace catalog.
	wsAlphaDir := filepath.Join(t.TempDir(), "ws-alpha")
	wsBetaDir := filepath.Join(t.TempDir(), "ws-beta")
	if err := os.MkdirAll(wsAlphaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wsBetaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	coord := NewCoordinator(s)
	coord.Workspaces = workers.WorkspaceRegistry{
		"ws-alpha": {WorkerID: "w-1", Path: wsAlphaDir},
		"ws-beta":  {WorkerID: "w-1", Path: wsBetaDir},
	}
	if _, err := coord.Register(WorkerRegistration{
		WorkerID: "w-1",
		Capacity: 4,
		Labels: map[string]string{
			workers.WorkspaceIdentityLabelPrefix + "ws-alpha": "true",
			workers.WorkspaceIdentityLabelPrefix + "ws-beta":  "true",
		},
		Capabilities: []WorkerCapability{{Name: "service/records"}},
	}); err != nil {
		t.Fatal(err)
	}
	coord.EnvironmentProfiles = map[string]environments.RuntimeProfile{
		"sandbox-std": {
			Runtime:             environments.RuntimeDockerSandbox,
			BaseWorkload:        "sbx/shell",
			AllowedCapabilities: []string{"service/records"},
			Network: environments.EnvironmentNetworkPolicy{
				CoordinatorEndpoint: "http://127.0.0.1:8080",
			},
		},
	}

	router := WithAuth(NewRouter(s, automationTestRunner{coord: coord}), "admin-token", "worker-token")

	reqJSON := func(method, path string, payload any, wantStatus int) []byte {
		t.Helper()
		var body io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			body = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, body)
		req.Header.Set("Authorization", "Bearer admin-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, rec.Code, wantStatus, rec.Body.String())
		}
		return rec.Body.Bytes()
	}

	// Authored workflow without hardcoded workspace; uses default workspace mode so workspaceId derives effective plan.
	authored := &plan.Plan{
		Name:        "dataset-transform",
		IRVersion:   "1.0",
		Root:        "root",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"job":{"type":"string"}},"required":["job"]}`),
		Subgraphs: map[string]plan.Subgraph{
			"root": {Nodes: []plan.Node{{
				ID:       "transform",
				Kind:     plan.KindExecute,
				Executor: "service/records",
			}}},
		},
	}
	authoredDigest, err := authored.ComputeDigest()
	if err != nil {
		t.Fatal(err)
	}
	reqJSON(http.MethodPost, "/v1/workflow-versions", authored, http.StatusCreated)
	ceiling := state.ExecutionAuthority{
		AllowedPlanDigests: []string{authoredDigest}, AllowedWorkspaces: []string{"ws-alpha"},
		AllowedCapabilities: []string{"service/records"}, AllowedSecretHandles: []string{"permitted"},
	}
	requested := ceiling
	requested.GrantID = "unrelated"
	requested.AllowedSecretHandles = []string{"permitted", "unrelated"}
	resolved, ok := resolveAutomationLaunchContext(httptest.NewRecorder(), s, automationTestRunner{coord: coord},
		Caller{ID: "author", GrantID: "automation-author", ScopedGrant: true, SubmissionAuthority: &ceiling},
		"", authoredDigest, "ws-alpha", "", nil, &requested)
	if !ok || resolved.Authority.GrantID != "automation-author" ||
		len(resolved.Authority.AllowedSecretHandles) != 1 || resolved.Authority.AllowedSecretHandles[0] != "permitted" {
		t.Fatal("submitted authority must remain inside the originating grant")
	}

	// Unknown workspaceId or unknown environmentProfile must be rejected at registration.
	reqJSON(http.MethodPost, "/v1/triggers", map[string]any{
		"id":             "bad-ws",
		"workflowDigest": authoredDigest,
		"workspaceId":    "ws-unknown",
		"secret":         "0123456789abcdef",
	}, http.StatusBadRequest)
	reqJSON(http.MethodPost, "/v1/triggers", map[string]any{
		"id":                 "bad-env",
		"workflowDigest":     authoredDigest,
		"workspaceId":        "ws-alpha",
		"environmentProfile": "missing-profile",
		"secret":             "0123456789abcdef",
	}, http.StatusBadRequest)

	// Register two triggers for the SAME authored workflow targeting distinct workspaces + backpressure MaxOutstandingRuns=2.
	const trigSec = "0123456789abcdef"
	createTrigA := reqJSON(http.MethodPost, "/v1/triggers", map[string]any{
		"id":                 "trig-alpha",
		"workflowDigest":     authoredDigest,
		"workspaceId":        "ws-alpha",
		"environmentProfile": "sandbox-std",
		"secret":             trigSec,
		"inputMapping":       map[string]any{"job": "{{/job}}"},
		"backpressure": map[string]any{
			"maxOutstandingRuns": 2,
		},
	}, http.StatusCreated)
	createTrigB := reqJSON(http.MethodPost, "/v1/triggers", map[string]any{
		"id":             "trig-beta",
		"workflowDigest": authoredDigest,
		"workspaceId":    "ws-beta",
		"secret":         trigSec,
		"inputMapping":   map[string]any{"job": "{{/job}}"},
	}, http.StatusCreated)

	var trA, trB trigger.Trigger
	_ = json.Unmarshal(createTrigA, &trA)
	_ = json.Unmarshal(createTrigB, &trB)
	if trA.WorkflowDigest != authoredDigest || trB.WorkflowDigest != authoredDigest {
		t.Fatalf("authored workflowDigest must be retained: trA=%s trB=%s want=%s", trA.WorkflowDigest, trB.WorkflowDigest, authoredDigest)
	}
	if trA.EffectivePlanDigest == "" || trB.EffectivePlanDigest == "" || trA.EffectivePlanDigest == trB.EffectivePlanDigest {
		t.Fatalf("distinct workspaces must derive distinct effectivePlanDigests: A=%s B=%s", trA.EffectivePlanDigest, trB.EffectivePlanDigest)
	}

	postHook := func(trigID, job, idem string, wantStatus int) map[string]any {
		t.Helper()
		b := []byte(fmt.Sprintf(`{"job":%q}`, job))
		req := httptest.NewRequest(http.MethodPost, "/webhooks/"+trigID, bytes.NewReader(b))
		req.Header.Set("X-Muxlio-Signature", signAutomationBody(b, trigSec))
		req.Header.Set("Idempotency-Key", idem)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("webhook %s/%s: status=%d want=%d body=%s", trigID, idem, rec.Code, wantStatus, rec.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	rA1 := postHook("trig-alpha", "j1", "k-a1", http.StatusCreated)
	rB1 := postHook("trig-beta", "j1", "k-b1", http.StatusCreated)
	runA1, err := s.GetRun(rA1["runId"].(string))
	if err != nil {
		t.Fatal(err)
	}
	runB1, err := s.GetRun(rB1["runId"].(string))
	if err != nil {
		t.Fatal(err)
	}
	var planA1, planB1 plan.Plan
	if err := json.Unmarshal(runA1.PlanJSON, &planA1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(runB1.PlanJSON, &planB1); err != nil {
		t.Fatal(err)
	}
	if err := planA1.VerifyDigest(); err != nil {
		t.Fatalf("runA1 effective plan failed VerifyDigest: %v", err)
	}
	if err := planB1.VerifyDigest(); err != nil {
		t.Fatalf("runB1 effective plan failed VerifyDigest: %v", err)
	}
	if runA1.WorkspaceID != "ws-alpha" || runB1.WorkspaceID != "ws-beta" || runA1.EnvironmentProfile != "sandbox-std" {
		t.Fatalf("unexpected run launch context: A=(ws=%s env=%s) B=(ws=%s)", runA1.WorkspaceID, runA1.EnvironmentProfile, runB1.WorkspaceID)
	}

	// Fill trig-alpha capacity (2nd active run succeeds; 3rd new delivery returns 429 MUXLIO_AUTOMATION_BACKPRESSURE).
	_ = postHook("trig-alpha", "j2", "k-a2", http.StatusCreated)
	bpRej := postHook("trig-alpha", "j3", "k-a3", http.StatusTooManyRequests)
	if bpRej["code"] != CodeAutomationBackpressure {
		t.Fatalf("expected %s at capacity, got %+v", CodeAutomationBackpressure, bpRej)
	}

	// Replaying an already-accepted duplicate event (k-a1) WHILE at capacity MUST return 200 OK with original runId!
	dupAtCap := postHook("trig-alpha", "j1", "k-a1", http.StatusOK)
	if dupAtCap["duplicate"] != true || dupAtCap["runId"] != rA1["runId"] {
		t.Fatalf("duplicate replay during backpressure must return original outcome: %+v", dupAtCap)
	}
	current, err := s.GetTrigger("trig-alpha")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetTriggerEnabledCAS(current.ID, false, current.Revision); err != nil {
		t.Fatal(err)
	}
	_, err = s.RouteWebhook(trigger.RoutedWebhookRequest{
		TriggerID: current.ID, TriggerRevision: current.Revision, RouteMode: trigger.RouteModeStart,
	})
	if !errors.Is(err, state.ErrAutomationRevisionConflict) {
		t.Fatalf("delivery authenticated against an obsolete revision committed: %v", err)
	}
}

func TestF15WebhookAuthenticationFilteringEventIDDedupSignalAndAppend(t *testing.T) {
	s, err := sqlite.Open(filepath.Join(t.TempDir(), "f15.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	router := WithAuth(NewRouter(s, nil), "admin-token", "worker-token")
	reqAdmin := func(method, path string, payload any, wantStatus int) []byte {
		t.Helper()
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(method, path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer admin-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, rec.Code, wantStatus, rec.Body.String())
		}
		return rec.Body.Bytes()
	}

	// Store a collection-enabled workflow plan for start, signal, and append tests.
	colPlan := collectionPlan(5, 30)
	colPlan.InputSchema = json.RawMessage(`{"type":"object","properties":{"items":{"type":"array"}}}`)
	colDigest, err := colPlan.ComputeDigest()
	if err != nil {
		t.Fatal(err)
	}
	reqAdmin(http.MethodPost, "/v1/workflow-versions", colPlan, http.StatusCreated)

	const hookSec = "f15-webhook-secret-012345"

	// 1. Filtered start trigger with dedupMode="event-id" (`eventIdPointer: "/id"`).
	reqAdmin(http.MethodPost, "/v1/triggers", map[string]any{
		"id":             "filtered-start",
		"workflowDigest": colDigest,
		"secret":         hookSec,
		"dedupMode":      "event-id",
		"eventIdPointer": "/id",
		"filter": map[string]any{
			"all": []map[string]any{
				{"pointer": "/kind", "op": "eq", "value": "record.ready"},
				{"pointer": "/region", "op": "prefix", "value": "eu-"},
			},
			"any": []map[string]any{
				{"pointer": "/tier", "op": "in", "value": []any{"gold", "silver"}},
				{"pointer": "/force", "op": "exists", "value": true},
			},
		},
		"inputMapping": map[string]any{"items": []any{}},
	}, http.StatusCreated)

	sendWebhook := func(trigID string, raw []byte, sig string, wantStatus int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/webhooks/"+trigID, bytes.NewReader(raw))
		if sig != "" {
			req.Header.Set("X-Muxlio-Signature", sig)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("webhook %s: status=%d want=%d body=%s", trigID, rec.Code, wantStatus, rec.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	// Invalid signature rejected 401 BEFORE inspecting/recording or creating runs.
	badBody := []byte(`{"id":"e-bad","kind":"record.ready","region":"eu-west","tier":"gold"}`)
	sendWebhook("filtered-start", badBody, signAutomationBody(badBody, "wrong-secret-0123456"), http.StatusUnauthorized)

	// Non-matching signed payload -> 202 filtered=true, zero runs created!
	nonMatch := []byte(`{"id":"e-skip","kind":"record.draft","region":"eu-west","tier":"gold"}`)
	filtOut := sendWebhook("filtered-start", nonMatch, signAutomationBody(nonMatch, hookSec), http.StatusAccepted)
	if filtOut["filtered"] != true {
		t.Fatalf("expected filtered=true, got %+v", filtOut)
	}
	if runs, _ := s.ListRuns(); len(runs) != 0 {
		t.Fatalf("filtered event must not create a run, got %d", len(runs))
	}

	// Matching signed payload with event-id "e-1" -> 201 started;
	// Replay same event-id + same body -> 200 duplicate;
	// Replay same event-id + different body -> 409 conflict;
	// Distinct event-id ("e-2") with otherwise identical attributes -> 201 distinct run!
	match1 := []byte(`{"id":"e-1","kind":"record.ready","region":"eu-west","tier":"gold"}`)
	res1 := sendWebhook("filtered-start", match1, signAutomationBody(match1, hookSec), http.StatusCreated)
	dup1 := sendWebhook("filtered-start", match1, signAutomationBody(match1, hookSec), http.StatusOK)
	if dup1["duplicate"] != true || dup1["runId"] != res1["runId"] {
		t.Fatalf("expected duplicate=true for same event-id + body: %+v", dup1)
	}
	conflict1 := []byte(`{"id":"e-1","kind":"record.ready","region":"eu-central","tier":"gold"}`)
	sendWebhook("filtered-start", conflict1, signAutomationBody(conflict1, hookSec), http.StatusConflict)

	match2 := []byte(`{"id":"e-2","kind":"record.ready","region":"eu-west","tier":"gold"}`)
	res2 := sendWebhook("filtered-start", match2, signAutomationBody(match2, hookSec), http.StatusCreated)
	if res2["runId"] == res1["runId"] {
		t.Fatalf("distinct signed event IDs must be accepted as distinct events: r1=%v r2=%v", res1["runId"], res2["runId"])
	}

	// 2. Route mode "signal" (latest-state supersession + schema validation) & "append" (validated collection item append + conflict detection).
	targetRunID := res1["runId"].(string)

	// External payloads can NEVER select targetRunId dynamically; templated or missing targetRunId rejected 400!
	reqAdmin(http.MethodPost, "/v1/triggers", map[string]any{
		"id":     "bad-dynamic-target",
		"secret": hookSec,
		"route": map[string]any{
			"mode":        "signal",
			"targetRunId": "{{/runId}}",
			"signalName":  "checkpoint",
		},
	}, http.StatusBadRequest)

	reqAdmin(http.MethodPost, "/v1/triggers", map[string]any{
		"id":             "route-signal",
		"secret":         hookSec,
		"dedupMode":      "event-id",
		"eventIdPointer": "/id",
		"inputMapping":   map[string]any{"version": "{{/version}}"},
		"route": map[string]any{
			"mode":            "signal",
			"targetRunId":     targetRunID,
			"signalName":      "checkpoint",
			"signalSchema":    map[string]any{"type": "object", "properties": map[string]any{"version": map[string]any{"type": "integer"}}, "required": []string{"version"}},
			"onMissingTarget": "reject",
			"onClosedTarget":  "ignore",
		},
	}, http.StatusCreated)

	sig1 := []byte(`{"id":"s-1","version":1}`)
	sig2 := []byte(`{"id":"s-2","version":2}`)
	sendWebhook("route-signal", sig1, signAutomationBody(sig1, hookSec), http.StatusOK)
	sendWebhook("route-signal", sig2, signAutomationBody(sig2, hookSec), http.StatusOK)

	// Schema-invalid signal payload rejected 400 without mutating signals.
	sigBadSchema := []byte(`{"id":"s-bad","version":"not-an-int"}`)
	sendWebhook("route-signal", sigBadSchema, signAutomationBody(sigBadSchema, hookSec), http.StatusBadRequest)

	signals, err := s.ConsumeSignals(targetRunID, "checkpoint")
	if err != nil || len(signals) != 2 {
		t.Fatalf("expected 2 durable signals with latest-state supersession, got %+v err=%v", signals, err)
	}
	if fmt.Sprint(signals[len(signals)-1].Payload["version"]) != "2" {
		t.Fatalf("expected superseded latest signal version=2, got %+v", signals[len(signals)-1].Payload)
	}

	// Route mode "append" into operator-pinned targetRunID's "items" collection.
	reqAdmin(http.MethodPost, "/v1/triggers", map[string]any{
		"id":             "route-append",
		"secret":         hookSec,
		"dedupMode":      "event-id",
		"eventIdPointer": "/id",
		"route": map[string]any{
			"mode":           "append",
			"targetRunId":    targetRunID,
			"collectionName": "items",
			"itemMapping":    map[string]any{"key": "{{/itemKey}}", "n": "{{/n}}"},
		},
	}, http.StatusCreated)

	ap1 := []byte(`{"id":"a-1","itemKey":"k1","n":10}`)
	ap2 := []byte(`{"id":"a-2","itemKey":"k2","n":20}`)
	sendWebhook("route-append", ap1, signAutomationBody(ap1, hookSec), http.StatusOK)
	sendWebhook("route-append", ap2, signAutomationBody(ap2, hookSec), http.StatusOK)

	// Conflicting item payload for existing item key "k1" under a new event ID -> 409 conflict without corrupting collection!
	apConflict := []byte(`{"id":"a-3","itemKey":"k1","n":999}`)
	sendWebhook("route-append", apConflict, signAutomationBody(apConflict, hookSec), http.StatusConflict)

	var colWrap struct {
		Collection state.RunCollection `json:"collection"`
	}
	if err := json.Unmarshal(reqAdmin(http.MethodGet, "/v1/runs/"+targetRunID+"/collections/items", nil, http.StatusOK), &colWrap); err != nil || len(colWrap.Collection.Items) != 2 {
		t.Fatalf("expected 2 appended items in collection, got items=%d err=%v", len(colWrap.Collection.Items), err)
	}
}

func TestF16DurableRunCorrelationConcurrentStartOrAppendRolloverAndIsolation(t *testing.T) {
	s, err := sqlite.Open(filepath.Join(t.TempDir(), "f16.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	router := WithAuth(NewRouter(s, nil), "admin-token", "worker-token")
	reqAdmin := func(method, path string, payload any, wantStatus int) []byte {
		t.Helper()
		var body io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			body = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, body)
		req.Header.Set("Authorization", "Bearer admin-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, rec.Code, wantStatus, rec.Body.String())
		}
		return rec.Body.Bytes()
	}

	colPlan := collectionPlan(25, 30)
	colPlan.InputSchema = json.RawMessage(`{"type":"object","properties":{"batch":{"type":"string"},"items":{"type":"array"}},"required":["batch","items"]}`)
	colDigest, err := colPlan.ComputeDigest()
	if err != nil {
		t.Fatal(err)
	}
	reqAdmin(http.MethodPost, "/v1/workflow-versions", colPlan, http.StatusCreated)

	const corrSec = "f16-corr-secret-0123456789"

	// Register correlated start-or-append trigger in namespace "ns-alpha" with maxActiveKeys=2 and onClosedTarget="new-generation".
	reqAdmin(http.MethodPost, "/v1/triggers", map[string]any{
		"id":             "corr-append-alpha",
		"workflowDigest": colDigest,
		"secret":         corrSec,
		"dedupMode":      "event-id",
		"eventIdPointer": "/eventId",
		"inputMapping":   map[string]any{"batch": "{{/corrKey}}", "items": []any{}},
		"route": map[string]any{
			"mode":             "start-or-append",
			"collectionName":   "items",
			"itemMapping":      map[string]any{"key": "{{/eventId}}", "n": "{{/seq}}"},
			"firstEventPolicy": "input-and-route",
			"onClosedTarget":   "new-generation",
		},
		"correlation": map[string]any{
			"namespace":        "ns-alpha",
			"keyPointer":       "/corrKey",
			"maxActiveKeys":    2,
			"retentionSeconds": 3600,
		},
	}, http.StatusCreated)

	// Register second trigger in distinct namespace "ns-beta" for namespace isolation verification.
	reqAdmin(http.MethodPost, "/v1/triggers", map[string]any{
		"id":             "corr-signal-beta",
		"workflowDigest": colDigest,
		"secret":         corrSec,
		"dedupMode":      "event-id",
		"eventIdPointer": "/eventId",
		"inputMapping":   map[string]any{"batch": "{{/corrKey}}", "items": []any{}, "latestSeq": "{{/seq}}"},
		"route": map[string]any{
			"mode":             "start-or-signal",
			"signalName":       "cursor",
			"firstEventPolicy": "input-and-route",
			"onClosedTarget":   "new-generation",
		},
		"correlation": map[string]any{
			"namespace":        "ns-beta",
			"keyPointer":       "/corrKey",
			"maxActiveKeys":    5,
			"retentionSeconds": 3600,
		},
	}, http.StatusCreated)

	// 1. 10 concurrent distinct events for correlation key "batch-42" in ns-alpha:
	// MUST create AT MOST 1 active run and append all 10 items once at ingress!
	const fanIn = 10
	var wg sync.WaitGroup
	runIDs := make([]string, fanIn)
	errs := make([]error, fanIn)
	for i := 0; i < fanIn; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			raw := []byte(fmt.Sprintf(`{"eventId":"ev-%02d","corrKey":"batch-42","seq":%d}`, idx, idx+1))
			req := httptest.NewRequest(http.MethodPost, "/webhooks/corr-append-alpha", bytes.NewReader(raw))
			req.Header.Set("X-Muxlio-Signature", signAutomationBody(raw, corrSec))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
				errs[idx] = fmt.Errorf("idx=%d status=%d body=%s", idx, rec.Code, rec.Body.String())
				return
			}
			var out map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			runIDs[idx], _ = out["runId"].(string)
		}(i)
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	gen1RunID := runIDs[0]
	if gen1RunID == "" {
		t.Fatal("expected non-empty correlated runId")
	}
	for i, id := range runIDs {
		if id != gen1RunID {
			t.Fatalf("concurrent start-or-append split correlation key across runs: runIDs[0]=%s runIDs[%d]=%s", gen1RunID, i, id)
		}
	}
	var colGen1 struct {
		Collection state.RunCollection `json:"collection"`
	}
	if err := json.Unmarshal(reqAdmin(http.MethodGet, "/v1/runs/"+gen1RunID+"/collections/items", nil, http.StatusOK), &colGen1); err != nil || len(colGen1.Collection.Items) != fanIn {
		t.Fatalf("expected all %d concurrent items appended once to %s, got count=%d err=%v", fanIn, gen1RunID, len(colGen1.Collection.Items), err)
	}

	// 2. Namespace isolation: sending the SAME external key "batch-42" to ns-beta (start-or-signal) creates an isolated run and retains latest signal!
	sendHook := func(trigID string, raw []byte, wantStatus int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/webhooks/"+trigID, bytes.NewReader(raw))
		req.Header.Set("X-Muxlio-Signature", signAutomationBody(raw, corrSec))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("webhook %s: status=%d want=%d body=%s", trigID, rec.Code, wantStatus, rec.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	b1 := sendHook("corr-signal-beta", []byte(`{"eventId":"b-1","corrKey":"batch-42","seq":100}`), http.StatusCreated)
	b2 := sendHook("corr-signal-beta", []byte(`{"eventId":"b-2","corrKey":"batch-42","seq":200}`), http.StatusOK)
	betaRunID := b1["runId"].(string)
	if betaRunID == gen1RunID || b2["runId"] != betaRunID {
		t.Fatalf("namespace isolation violated: alpha=%s beta1=%s beta2=%v", gen1RunID, betaRunID, b2["runId"])
	}
	betaSigs, err := s.ConsumeSignals(betaRunID, "cursor")
	if err != nil || len(betaSigs) != 2 || fmt.Sprint(betaSigs[len(betaSigs)-1].Payload["latestSeq"]) != "200" {
		t.Fatalf("expected latest signal retained on start-or-signal run, got %+v err=%v", betaSigs, err)
	}

	// 3. MaxActiveKeys capacity bound on ns-alpha (maxActiveKeys=2): second key succeeds, third active key rejected 429 MUXLIO_CORRELATION_CAPACITY!
	_ = sendHook("corr-append-alpha", []byte(`{"eventId":"other-1","corrKey":"batch-43","seq":1}`), http.StatusCreated)
	capRej := sendHook("corr-append-alpha", []byte(`{"eventId":"other-2","corrKey":"batch-44","seq":1}`), http.StatusTooManyRequests)
	if capRej["code"] != CodeCorrelationCapacity {
		t.Fatalf("expected %s when maxActiveKeys saturated, got %+v", CodeCorrelationCapacity, capRej)
	}

	// 4. Generation rollover after terminal completion + cross-generation replay safety!
	if err := s.SetRunState(gen1RunID, "succeeded"); err != nil {
		t.Fatal(err)
	}
	gen2Out := sendHook("corr-append-alpha", []byte(`{"eventId":"ev-gen2-01","corrKey":"batch-42","seq":500}`), http.StatusCreated)
	gen2RunID := gen2Out["runId"].(string)
	if gen2RunID == "" || gen2RunID == gen1RunID || fmt.Sprint(gen2Out["correlationGeneration"]) != "2" {
		t.Fatalf("expected new generation=2 run after gen1 completed, got %+v (gen1=%s)", gen2Out, gen1RunID)
	}

	// Replaying an event from generation 1 ("ev-00") AFTER generation 2 is active MUST return generation 1's duplicate outcome
	// and MUST NOT append to or overwrite generation 2!
	replayGen1 := sendHook("corr-append-alpha", []byte(`{"eventId":"ev-00","corrKey":"batch-42","seq":1}`), http.StatusOK)
	if replayGen1["duplicate"] != true || replayGen1["runId"] != gen1RunID {
		t.Fatalf("replay of gen1 event must return gen1 runId (%s), got %+v", gen1RunID, replayGen1)
	}
	var colGen2 struct {
		Collection state.RunCollection `json:"collection"`
	}
	if err := json.Unmarshal(reqAdmin(http.MethodGet, "/v1/runs/"+gen2RunID+"/collections/items", nil, http.StatusOK), &colGen2); err != nil || len(colGen2.Collection.Items) != 1 {
		t.Fatalf("gen1 replay must not mutate gen2 collection: count=%d err=%v", len(colGen2.Collection.Items), err)
	}

	// Input-only routes may use separate schemas for the first and later deliveries.
	reqAdmin(http.MethodPost, "/v1/triggers", map[string]any{
		"id":             "corr-signal-split",
		"workflowDigest": colDigest,
		"secret":         corrSec,
		"dedupMode":      "event-id",
		"eventIdPointer": "/eventId",
		"inputMapping":   map[string]any{"batch": "{{/initial}}", "items": []any{}},
		"route": map[string]any{
			"mode":             "start-or-signal",
			"signalName":       "cursor",
			"signalSchema":     json.RawMessage(`{"type":"object","properties":{"message":{"type":"string"}},"required":["message"]}`),
			"itemMapping":      map[string]any{"message": "{{/message}}"},
			"firstEventPolicy": "input-only",
		},
		"correlation": map[string]any{"keyPointer": "/corrKey"},
	}, http.StatusCreated)
	sendHook("corr-signal-split", []byte(`{"eventId":"split-0","corrKey":"split","message":"no initial value"}`), http.StatusBadRequest)
	first := sendHook("corr-signal-split", []byte(`{"eventId":"split-1","corrKey":"split","initial":"seed"}`), http.StatusCreated)
	sendHook("corr-signal-split", []byte(`{"eventId":"split-2","corrKey":"split","initial":"unused"}`), http.StatusBadRequest)
	next := sendHook("corr-signal-split", []byte(`{"eventId":"split-3","corrKey":"split","message":"follow-up"}`), http.StatusOK)
	if next["runId"] != first["runId"] {
		t.Fatalf("follow-up was not routed to the original run: %v", next)
	}
	sigs, err := s.ConsumeSignals(first["runId"].(string), "cursor")
	if err != nil || len(sigs) != 1 || sigs[0].Payload["message"] != "follow-up" {
		t.Fatalf("expected one valid follow-up, got %+v err=%v", sigs, err)
	}

	// Inspect /v1/correlations endpoint.
	corrList := reqAdmin(http.MethodGet, "/v1/correlations?namespace=ns-alpha", nil, http.StatusOK)
	if !bytes.Contains(corrList, []byte(gen2RunID)) || !bytes.Contains(corrList, []byte(`"generation":2`)) {
		t.Fatalf("expected generation 2 correlation in /v1/correlations: %s", corrList)
	}
}
