package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/schedule"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
)

func TestF17DeclarativeDeploymentValidateDiffApplyDriftConflictAndRemove(t *testing.T) {
	s, err := sqlite.Open(filepath.Join(t.TempDir(), "f17.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	router := WithAuth(NewRouter(s, nil), "admin-token", "worker-token",
		AccessGrant{Token: "auto-read", Permissions: []string{"automations:read"}},
		AccessGrant{Token: "auto-admin", Permissions: []string{"automations:admin", "workflows:register"}},
	)

	callAPI := func(method, path, token string, payload any, wantStatus int) []byte {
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
		req.RemoteAddr = "192.0.2.1:1234"
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, rec.Code, wantStatus, rec.Body.String())
		}
		return rec.Body.Bytes()
	}

	ingestPlan := &plan.Plan{
		Name:        "record-ingest",
		IRVersion:   "1.0",
		Root:        "root",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"recordId":{"type":"string"}},"required":["recordId"]}`),
		Subgraphs: map[string]plan.Subgraph{
			"root": {Nodes: []plan.Node{{ID: "normalize", Kind: plan.KindExecute, Executor: "service/records"}}},
		},
	}
	digestPlan := &plan.Plan{
		Name:        "record-digest",
		IRVersion:   "1.0",
		Root:        "root",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"window":{"type":"string"}},"required":["window"]}`),
		Subgraphs: map[string]plan.Subgraph{
			"root": {Nodes: []plan.Node{{ID: "summarize", Kind: plan.KindExecute, Executor: "service/records"}}},
		},
	}

	// 1. Coordinator must reject uncompiled workflow source, unknown fields, and unauthorized callers.
	callAPI(http.MethodPost, "/v1/deployments/validate", "auto-read", map[string]any{"version": "1", "name": "x"}, http.StatusForbidden)
	uncompiledRej := callAPI(http.MethodPost, "/v1/deployments/validate", "admin-token", map[string]any{
		"version": "1",
		"name":    "record-ops",
		"workflows": []map[string]any{
			{"id": "record-ingest", "source": "./workflows/ingest.ts"},
		},
	}, http.StatusBadRequest)
	if !bytes.Contains(uncompiledRej, []byte("compile workflows locally")) {
		t.Fatalf("expected coordinator rejection of uncompiled source, got %s", uncompiledRej)
	}
	callAPI(http.MethodPost, "/v1/deployments/validate", "admin-token", map[string]any{
		"version":      "1",
		"name":         "record-ops",
		"unknownField": true,
	}, http.StatusBadRequest)

	// 2. Validate + Diff + Apply full multi-resource deployment (with secretRef metadata, zero secret leakage).
	const trigSecret = "deploy-trig-secret-012345"
	const subSecret = "deploy-subs-secret-012345"
	startTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	makeBundle := func(includeSecrets, includeSub bool) map[string]any {
		trigEntry := map[string]any{
			"id":             "records-webhook",
			"workflowId":     "record-ingest",
			"dedupMode":      "event-id",
			"eventIdPointer": "/id",
			"inputMapping":   map[string]any{"recordId": "{{/id}}"},
			"secretRef":      "file:hook.secret",
			"correlation": map[string]any{
				"namespace":        "deployment:record-ops",
				"keyPointer":       "/streamKey",
				"maxActiveKeys":    10,
				"retentionSeconds": 3600,
			},
		}
		if includeSecrets {
			trigEntry["secret"] = trigSecret
		}
		var subs []map[string]any
		if includeSub {
			subEntry := map[string]any{
				"id":          "records-sink",
				"target":      "https://example.com/events",
				"payloadMode": "notification",
				"eventTypes":  []string{"run.succeeded", "run.failed"},
				"secretRef":   "env:SINK_SECRET",
			}
			if includeSecrets {
				subEntry["secret"] = subSecret
			}
			subs = append(subs, subEntry)
		}
		return map[string]any{
			"version": "1",
			"name":    "record-ops",
			"workflows": []map[string]any{
				{"id": "record-ingest", "plan": ingestPlan},
				{"id": "record-digest", "plan": digestPlan},
			},
			"schedules": []schedule.Definition{{
				ID:              "daily-digest",
				WorkflowID:      "record-digest",
				Input:           json.RawMessage(`{"window":"24h"}`),
				Kind:            "interval",
				StartAt:         startTime,
				IntervalSeconds: 86400,
				Overlap:         "skip",
				MaxCatchUp:      1,
			}},
			"triggers":      []map[string]any{trigEntry},
			"subscriptions": subs,
		}
	}

	// Secret-free validate and diff work before apply!
	valOut := callAPI(http.MethodPost, "/v1/deployments/validate", "admin-token", makeBundle(false, true), http.StatusOK)
	if !bytes.Contains(valOut, []byte(`"valid":true`)) {
		t.Fatalf("expected valid:true, got %s", valOut)
	}
	diffOut := callAPI(http.MethodPost, "/v1/deployments/diff", "admin-token", makeBundle(false, true), http.StatusOK)
	if !bytes.Contains(diffOut, []byte(`"create":5`)) || !bytes.Contains(diffOut, []byte(`"noop":false`)) {
		t.Fatalf("expected 5 create actions in initial diff, got %s", diffOut)
	}

	// Apply with secrets creates deployment revision 1 and never leaks secrets!
	apply1 := callAPI(http.MethodPost, "/v1/deployments/apply", "admin-token", makeBundle(true, true), http.StatusCreated)
	status1 := callAPI(http.MethodGet, "/v1/deployments/record-ops", "auto-read", nil, http.StatusOK)
	list1 := callAPI(http.MethodGet, "/v1/deployments", "auto-read", nil, http.StatusOK)
	for _, b := range [][]byte{apply1, status1, list1} {
		if bytes.Contains(b, []byte(trigSecret)) || bytes.Contains(b, []byte(subSecret)) {
			t.Fatalf("secret leaked in deployment response: %s", b)
		}
	}
	if !bytes.Contains(status1, []byte(`"inSync":true`)) {
		t.Fatalf("expected inSync:true after apply, got %s", status1)
	}

	// Fire a signed webhook against the deployed trigger to create an active run (used later to verify remove leaves active runs untouched).
	evPayload := []byte(`{"id":"rec-1","streamKey":"s-1"}`)
	hookReq := httptest.NewRequest(http.MethodPost, "/webhooks/records-webhook", bytes.NewReader(evPayload))
	hookReq.Header.Set("X-Muxlio-Signature", signAutomationBody(evPayload, trigSecret))
	hookRec := httptest.NewRecorder()
	router.ServeHTTP(hookRec, hookReq)
	if hookRec.Code != http.StatusCreated {
		t.Fatalf("deployed webhook failed: %d %s", hookRec.Code, hookRec.Body.String())
	}
	var hookResp map[string]any
	_ = json.Unmarshal(hookRec.Body.Bytes(), &hookResp)
	activeRunID := hookResp["runId"].(string)

	// 3. Identical normalized reapply is a NO-OP (revisions do not increment!).
	reapply := callAPI(http.MethodPost, "/v1/deployments/apply", "admin-token", makeBundle(false, true), http.StatusOK)
	if !bytes.Contains(reapply, []byte(`"noop":true`)) || !bytes.Contains(reapply, []byte(`"revision":1`)) {
		t.Fatalf("expected idempotent noop at revision 1, got %s", reapply)
	}

	// 4. Unmanaged resource conflict rejected with 409 MUXLIO_DEPLOYMENT_OWNERSHIP without partial mutation.
	unmanagedPlanDigest, _ := ingestPlan.ComputeDigest()
	callAPI(http.MethodPost, "/v1/triggers", "admin-token", map[string]any{
		"id":             "unmanaged-trig",
		"workflowDigest": unmanagedPlanDigest,
		"secret":         "unmanaged-secret-012345",
	}, http.StatusCreated)
	conflictBundle := makeBundle(false, true)
	conflictBundle["triggers"] = append(conflictBundle["triggers"].([]map[string]any), map[string]any{
		"id":         "unmanaged-trig",
		"workflowId": "record-ingest",
	})
	ownRej := callAPI(http.MethodPost, "/v1/deployments/apply", "admin-token", conflictBundle, http.StatusConflict)
	if !bytes.Contains(ownRej, []byte(CodeDeploymentOwnership)) {
		t.Fatalf("expected %s on unmanaged conflict, got %s", CodeDeploymentOwnership, ownRej)
	}

	// 5. Out-of-band manual drift detected in status & rejected on apply without force; reconciled with force=true!
	callAPI(http.MethodPost, "/v1/schedules/daily-digest/pause", "admin-token", map[string]any{"expectedRevision": int64(1)}, http.StatusOK)
	driftedStatus := callAPI(http.MethodGet, "/v1/deployments/record-ops", "admin-token", nil, http.StatusOK)
	if !bytes.Contains(driftedStatus, []byte(`"inSync":false`)) || !bytes.Contains(driftedStatus, []byte(`"driftCount":1`)) {
		t.Fatalf("expected out-of-band drift reported in status, got %s", driftedStatus)
	}
	driftRej := callAPI(http.MethodPost, "/v1/deployments/apply", "admin-token", makeBundle(false, true), http.StatusConflict)
	if !bytes.Contains(driftRej, []byte(CodeAutomationRevisionConflict)) {
		t.Fatalf("expected %s on drifted apply without force, got %s", CodeAutomationRevisionConflict, driftRej)
	}

	// Apply with force=true AND omit subscription -> reconciles schedule AND archives omitted subscription!
	forcedBundle := makeBundle(false, false)
	forcedBundle["force"] = true
	apply2 := callAPI(http.MethodPost, "/v1/deployments/apply", "admin-token", forcedBundle, http.StatusOK)
	if !bytes.Contains(apply2, []byte(`"archive":1`)) {
		t.Fatalf("expected omitted subscription archived, got %s", apply2)
	}
	subAfterOmit, err := s.GetSubscription("records-sink")
	if err != nil || !subAfterOmit.Archived {
		t.Fatalf("expected omitted subscription to be archived, got %+v err=%v", subAfterOmit, err)
	}

	// 6. Invalid partial update must not mutate existing resources!
	badUpdate := makeBundle(false, false)
	badUpdate["schedules"] = []map[string]any{{
		"id":              "daily-digest",
		"workflowId":      "does-not-exist",
		"input":           map[string]any{"window": "1h"},
		"kind":            "interval",
		"startAt":         "2026-12-01T00:00:00Z",
		"intervalSeconds": 3600,
		"overlap":         "skip",
		"maxCatchUp":      1,
	}}
	callAPI(http.MethodPost, "/v1/deployments/apply", "admin-token", badUpdate, http.StatusNotFound)
	schedStillValid, _ := s.GetSchedule("daily-digest")
	if schedStillValid.IntervalSeconds != 86400 {
		t.Fatalf("failed apply mutated existing schedule: %+v", schedStillValid)
	}

	// 7. Remove deployment archives managed resources, retains history, and does NOT cancel active runs!
	removeResp := callAPI(http.MethodPost, "/v1/deployments/record-ops/remove", "admin-token", map[string]any{}, http.StatusOK)
	if !bytes.Contains(removeResp, []byte(`"state":"archived"`)) {
		t.Fatalf("expected archived deployment state after remove, got %s", removeResp)
	}
	trigAfterRem, _ := s.GetTrigger("records-webhook")
	schedAfterRem, _ := s.GetSchedule("daily-digest")
	if !trigAfterRem.Archived || !schedAfterRem.Archived {
		t.Fatalf("expected managed trigger & schedule archived on remove: trig=%v sched=%v", trigAfterRem.Archived, schedAfterRem.Archived)
	}
	activeRun, err := s.GetRun(activeRunID)
	if err != nil || activeRun.State == "cancelled" || activeRun.State == "failed" {
		t.Fatalf("remove deployment must not cancel or fail active runs: run=%+v err=%v", activeRun, err)
	}
	delivs, err := s.ListDeliveries("records-webhook")
	if err != nil || len(delivs) == 0 {
		t.Fatalf("remove deployment must retain trigger delivery history: count=%d err=%v", len(delivs), err)
	}
	callAPI(http.MethodPost, "/v1/deployments/apply", "admin-token", makeBundle(false, true), http.StatusOK)
	restoredTrigger, _ := s.GetTrigger("records-webhook")
	restoredSchedule, _ := s.GetSchedule("daily-digest")
	restoredSubscription, _ := s.GetSubscription("records-sink")
	if restoredTrigger.Archived || !restoredTrigger.Enabled || restoredTrigger.Revision <= trigAfterRem.Revision ||
		restoredSchedule.Archived || restoredSchedule.Paused || restoredSchedule.Revision <= schedAfterRem.Revision ||
		restoredSubscription.Archived || restoredSubscription.Revision <= subAfterOmit.Revision {
		t.Fatal("reapplying an earlier manifest must reactivate only its owned resources at new revisions")
	}
	delivsAfterRollback, err := s.ListDeliveries("records-webhook")
	if err != nil || len(delivsAfterRollback) != len(delivs) {
		t.Fatalf("rollback changed historical deliveries: count=%d err=%v", len(delivsAfterRollback), err)
	}
}
