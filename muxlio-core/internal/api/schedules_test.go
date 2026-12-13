package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/schedule"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
)

func TestSchedulesAPI(t *testing.T) {
	s, err := sqlite.Open(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	router := NewRouter(s, nil)
	request := func(method, path string, body []byte, status int) []byte {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(body)))
		if rec.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	p := &plan.Plan{Name: "scheduled", IRVersion: "1.0", Root: "root", InputSchema: json.RawMessage(`{"type":"boolean"}`), Subgraphs: map[string]plan.Subgraph{"root": {Nodes: []plan.Node{{ID: "task", Kind: plan.KindExecute, Executor: "test/task"}}}}}
	digest, err := p.ComputeDigest()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(p)
	request(http.MethodPost, "/v1/workflow-versions", raw, http.StatusCreated)
	d := schedule.Definition{ID: "daily", WorkflowDigest: digest, Input: json.RawMessage(`false`), Kind: "cron", StartAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), Cron: "30 1 * * *", Timezone: "America/New_York", Overlap: "allow", MaxCatchUp: 2}
	raw, _ = json.Marshal(d)
	request(http.MethodPost, "/v1/schedules", raw, http.StatusCreated)
	request(http.MethodPost, "/v1/schedules", raw, http.StatusBadRequest)
	request(http.MethodPost, "/v1/schedules", append(raw, []byte(` {}`)...), http.StatusBadRequest)
	request(http.MethodPost, "/v1/schedules", []byte(`{"unknown":true}`), http.StatusBadRequest)
	request(http.MethodPut, "/v1/schedules", nil, http.StatusMethodNotAllowed)
	request(http.MethodGet, "/v1/schedules/missing/fires", nil, http.StatusNotFound)
	request(http.MethodGet, "/v1/schedules/missing", nil, http.StatusNotFound)
	request(http.MethodGet, "/v1/schedules/daily", nil, http.StatusOK)
	var listed struct {
		Schedules []schedule.Schedule `json:"schedules"`
	}
	if err := json.Unmarshal(request(http.MethodGet, "/v1/schedules", nil, 200), &listed); err != nil || len(listed.Schedules) != 1 {
		t.Fatalf("list=%+v %v", listed, err)
	}
	now := time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC)
	if ids, err := s.TickSchedules(now); err != nil || len(ids) != 2 {
		t.Fatalf("DST repeat lost: %v %v", ids, err)
	}
	var history struct {
		Fires []schedule.Fire `json:"fires"`
	}
	if err := json.Unmarshal(request(http.MethodGet, "/v1/schedules/daily/fires", nil, 200), &history); err != nil || len(history.Fires) != 2 {
		t.Fatalf("history=%+v %v", history, err)
	}
	if !history.Fires[1].DueAt.Equal(history.Fires[0].DueAt.Add(time.Hour)) {
		t.Fatalf("DST identities=%+v", history)
	}
	d.ID = "bad-input"
	d.Input = json.RawMessage(`0`)
	raw, _ = json.Marshal(d)
	request(http.MethodPost, "/v1/schedules", raw, 400)
}

func TestSchedulesRequireAdministrator(t *testing.T) {
	s, err := sqlite.Open(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	handler := WithAuth(NewRouter(s, nil), "admin-token", "worker-token",
		AccessGrant{Token: "run-token", RunID: "run-1", Permissions: []string{"read", "control"}},
		AccessGrant{Token: "scoped-worker-token", WorkerID: "worker-1", Permissions: []string{"worker"}},
	)
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodGet, "/v1/schedules"},
		{http.MethodPost, "/v1/schedules"},
		{http.MethodGet, "/v1/schedules/missing/fires"},
	} {
		for _, token := range []string{"", "worker-token", "run-token", "scoped-worker-token", "admin-token"} {
			t.Run(endpoint.method+endpoint.path+"/"+token, func(t *testing.T) {
				req := httptest.NewRequest(endpoint.method, endpoint.path, bytes.NewBufferString(`{}`))
				req.RemoteAddr = "192.0.2.1:1234"
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				want := http.StatusForbidden
				if token == "" {
					want = http.StatusUnauthorized
				} else if token == "admin-token" {
					switch {
					case endpoint.method == http.MethodPost:
						want = http.StatusBadRequest
					case endpoint.path == "/v1/schedules":
						want = http.StatusOK
					default:
						want = http.StatusNotFound
					}
				}
				if rec.Code != want {
					t.Fatalf("status=%d want=%d body=%s", rec.Code, want, rec.Body.String())
				}
			})
		}
	}
}

func TestPaginateQueryOverflowAndInvalidLimit(t *testing.T) {
	items := []int{1, 2, 3}
	// A huge limit must not overflow offset+limit into a negative bound.
	req := httptest.NewRequest(http.MethodGet, "/v1/schedules?limit=9223372036854775807&offset=1", nil)
	page, total, hasMore := paginateQuery(items, req)
	if total != 3 || hasMore || len(page) != 2 || page[0] != 2 {
		t.Fatalf("overflow page = %v total=%d hasMore=%v", page, total, hasMore)
	}
	// Invalid/zero limits fall back to the default page size (50), which is
	// only observable with more than 50 items.
	many := make([]int, 120)
	for i := range many {
		many[i] = i
	}
	for _, q := range []string{"limit=0", "limit=abc", "limit=-5"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/schedules?"+q, nil)
		page, total, hasMore := paginateQuery(many, req)
		if len(page) != 50 || total != 120 || !hasMore {
			t.Fatalf("%s: page len=%d total=%d hasMore=%v, want 50/120/true", q, len(page), total, hasMore)
		}
	}
}

func TestScheduleLifecycleAndPreviewAPI(t *testing.T) {
	s, err := sqlite.Open(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	router := NewRouter(s, nil)
	request := func(method, path string, body []byte, status int) []byte {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(body)))
		if rec.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		return rec.Body.Bytes()
	}

	p := &plan.Plan{
		Name:      "lifecycle-flow",
		IRVersion: "1.0",
		Root:      "root",
		Subgraphs: map[string]plan.Subgraph{
			"root": {Nodes: []plan.Node{{ID: "task", Kind: plan.KindExecute, Executor: "test/task"}}},
		},
	}
	digest, err := p.ComputeDigest()
	if err != nil {
		t.Fatal(err)
	}
	planRaw, _ := json.Marshal(p)
	request(http.MethodPost, "/v1/workflow-versions", planRaw, http.StatusCreated)

	// 1. Bounded non-mutating preview of an unsaved schedule definition.
	previewReq := map[string]any{
		"workflowDigest": digest,
		"input":          map[string]any{"job": "preview"},
		"kind":           "cron",
		"startAt":        "2026-12-01T00:00:00Z",
		"cron":           "*/15 * * * *",
		"timezone":       "UTC",
		"overlap":        "skip",
		"maxCatchUp":     2,
		"from":           "2026-12-01T00:00:00Z",
		"count":          200,
	}
	previewRaw, _ := json.Marshal(previewReq)
	previewResBytes := request(http.MethodPost, "/v1/schedules/preview", previewRaw, http.StatusOK)
	var previewRes struct {
		Valid           bool     `json:"valid"`
		Error           string   `json:"error"`
		NextOccurrences []string `json:"nextOccurrences"`
	}
	if err := json.Unmarshal(previewResBytes, &previewRes); err != nil {
		t.Fatal(err)
	}
	if !previewRes.Valid || len(previewRes.NextOccurrences) != 50 {
		t.Fatalf("expected valid bounded 50 occurrences, got %+v", previewRes)
	}
	// Preview must be non-mutating.
	var listedBefore struct {
		Schedules []schedule.Schedule `json:"schedules"`
	}
	if err := json.Unmarshal(request(http.MethodGet, "/v1/schedules", nil, http.StatusOK), &listedBefore); err != nil || len(listedBefore.Schedules) != 0 {
		t.Fatalf("preview must not persist schedules, got %+v err=%v", listedBefore, err)
	}

	// Invalid cron returns valid=false without mutating state.
	previewReq["cron"] = "invalid cron"
	badPreviewRaw, _ := json.Marshal(previewReq)
	badPreviewRes := request(http.MethodPost, "/v1/schedules/preview", badPreviewRaw, http.StatusOK)
	if !bytes.Contains(badPreviewRes, []byte(`"valid":false`)) {
		t.Fatalf("expected valid:false for invalid cron, got %s", badPreviewRes)
	}

	// 2. Create schedule preserving large integer JSON input literal.
	createRaw := []byte(`{"id":"lifecycle-sched","workflowDigest":"` + digest + `","managedBy":"deploy-a","input":{"bigId":9007199254740993},"kind":"cron","startAt":"2026-12-01T00:00:00Z","cron":"0 */2 * * *","timezone":"UTC","overlap":"skip","maxCatchUp":1}`)
	request(http.MethodPost, "/v1/schedules", createRaw, http.StatusCreated)
	got := request(http.MethodGet, "/v1/schedules/lifecycle-sched", nil, http.StatusOK)
	if !bytes.Contains(got, []byte(`9007199254740993`)) {
		t.Fatalf("expected large integer preserved on GET, got %s", got)
	}

	// 3. PATCH updates cron and input while bumping revision; stale revision fails with 409.
	// Client-supplied managedBy is server-managed and must not persist.
	patchRaw := []byte(`{"expectedRevision":1,"cron":"15 */3 * * *","input":{"bigId":9007199254740995}}`)
	patched := request(http.MethodPatch, "/v1/schedules/lifecycle-sched", patchRaw, http.StatusOK)
	if !bytes.Contains(patched, []byte(`"revision":2`)) || bytes.Contains(patched, []byte(`"managedBy":"deploy-a"`)) || !bytes.Contains(patched, []byte(`9007199254740995`)) {
		t.Fatalf("unexpected PATCH response: %s", patched)
	}
	request(http.MethodPatch, "/v1/schedules/lifecycle-sched", patchRaw, http.StatusConflict)

	// 3b. A stored deployment-managed schedule keeps its owner across PATCH
	// (clients cannot set or clear it, and edits must not wipe it).
	startAt, _ := time.Parse(time.RFC3339, "2026-12-01T00:00:00Z")
	managedDef := schedule.Definition{
		ID:             "managed-sched",
		ManagedBy:      "deploy-a",
		WorkflowDigest: digest,
		Input:          json.RawMessage(`{}`),
		Kind:           "cron",
		StartAt:        startAt,
		Cron:           "0 * * * *",
		Timezone:       "UTC",
		Overlap:        "skip",
		MaxCatchUp:     1,
	}
	if err := s.CreateSchedule(managedDef); err != nil {
		t.Fatal(err)
	}
	managedPatched := request(http.MethodPatch, "/v1/schedules/managed-sched", []byte(`{"expectedRevision":1,"cron":"30 * * * *"}`), http.StatusOK)
	if !bytes.Contains(managedPatched, []byte(`"managedBy":"deploy-a"`)) {
		t.Fatalf("PATCH must preserve stored managedBy, got %s", managedPatched)
	}

	// 4. Test persisted schedule occurrences.
	testRes := request(http.MethodPost, "/v1/schedules/lifecycle-sched/test", []byte(`{"from":"2026-12-01T00:00:00Z","count":2}`), http.StatusOK)
	if !bytes.Contains(testRes, []byte(`"valid":true`)) || !bytes.Contains(testRes, []byte(`"2026-12-01T00:15:00Z"`)) {
		t.Fatalf("unexpected persisted test response: %s", testRes)
	}

	// 5. Pause -> Resume with missedFirePolicy -> RunNow -> Fires -> Archive.
	paused := request(http.MethodPost, "/v1/schedules/lifecycle-sched/pause", []byte(`{"expectedRevision":2}`), http.StatusOK)
	if !bytes.Contains(paused, []byte(`"paused":true`)) || !bytes.Contains(paused, []byte(`"revision":3`)) {
		t.Fatalf("unexpected pause response: %s", paused)
	}
	resumed := request(http.MethodPost, "/v1/schedules/lifecycle-sched/resume", []byte(`{"expectedRevision":3,"missedFirePolicy":"skip"}`), http.StatusOK)
	if !bytes.Contains(resumed, []byte(`"paused":false`)) || !bytes.Contains(resumed, []byte(`"revision":4`)) {
		t.Fatalf("unexpected resume response: %s", resumed)
	}
	runNow := request(http.MethodPost, "/v1/schedules/lifecycle-sched/run-now", []byte(`{}`), http.StatusCreated)
	if !bytes.Contains(runNow, []byte(`"triggerKind":"manual"`)) || !bytes.Contains(runNow, []byte(`"state":"started"`)) {
		t.Fatalf("unexpected run-now response: %s", runNow)
	}
	fires := request(http.MethodGet, "/v1/schedules/lifecycle-sched/fires", nil, http.StatusOK)
	if !bytes.Contains(fires, []byte(`"manual"`)) {
		t.Fatalf("expected manual fire in history, got %s", fires)
	}
	archived := request(http.MethodPost, "/v1/schedules/lifecycle-sched/archive", []byte(`{"expectedRevision":4}`), http.StatusOK)
	if !bytes.Contains(archived, []byte(`"archived":true`)) || !bytes.Contains(archived, []byte(`"revision":5`)) {
		t.Fatalf("unexpected archive response: %s", archived)
	}
	request(http.MethodPatch, "/v1/schedules/lifecycle-sched", []byte(`{"expectedRevision":5,"overlap":"allow"}`), http.StatusConflict)
	request(http.MethodPost, "/v1/schedules/lifecycle-sched/pause", []byte(`{"expectedRevision":5}`), http.StatusConflict)
}

// TestSchedulePatchMissedFireEffectiveDigestAndOwnership pins three PATCH
// contracts: an explicit empty missedFirePolicy is rejected (omission is
// not), a digest-only PATCH detaches workflowId without retaining the
// stale effectivePlanDigest, and a client-supplied managedBy is stripped
// (the stored deployment owner is preserved).
func TestSchedulePatchMissedFireEffectiveDigestAndOwnership(t *testing.T) {
	s, err := sqlite.Open(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	router := NewRouter(s, nil)
	request := func(method, path string, body []byte, status int) []byte {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, path, bytes.NewReader(body)))
		if rec.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	mkPlan := func(name string) (string, []byte) {
		p := &plan.Plan{
			Name:      name,
			IRVersion: "1.0",
			Root:      "root",
			Subgraphs: map[string]plan.Subgraph{
				"root": {Nodes: []plan.Node{{ID: "task", Kind: plan.KindExecute, Executor: "test/task"}}},
			},
		}
		digest, err := p.ComputeDigest()
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(p)
		request(http.MethodPost, "/v1/workflow-versions", raw, http.StatusCreated)
		return digest, raw
	}
	digest1, _ := mkPlan("patch-flow-v1")
	digest2, _ := mkPlan("patch-flow-v2")

	// Stored schedule pins a named workflow at v1, carries the matching
	// effective digest, and is deployment-managed.
	def := schedule.Definition{
		ID:                  "patch-sched",
		ManagedBy:           "deploy-a",
		WorkflowID:          "example",
		WorkflowDigest:      digest1,
		EffectivePlanDigest: digest1,
		Input:               json.RawMessage(`{}`),
		Kind:                "cron",
		StartAt:             time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Cron:                "0 * * * *",
		Timezone:            "UTC",
		Overlap:             "skip",
		MaxCatchUp:          1,
	}
	if err := s.CreateSchedule(def); err != nil {
		t.Fatal(err)
	}
	get := func() schedule.Schedule {
		t.Helper()
		var got schedule.Schedule
		if err := json.Unmarshal(request(http.MethodGet, "/v1/schedules/patch-sched", nil, http.StatusOK), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := get(); got.Revision != 1 || got.WorkflowID != "example" || got.EffectivePlanDigest != digest1 {
		t.Fatalf("unexpected stored schedule: %+v", got)
	}

	// An explicit empty (or bogus) missedFirePolicy on PATCH is rejected
	// and leaves the schedule untouched; omission below remains allowed.
	request(http.MethodPatch, "/v1/schedules/patch-sched", []byte(`{"expectedRevision":1,"missedFirePolicy":""}`), http.StatusBadRequest)
	request(http.MethodPatch, "/v1/schedules/patch-sched", []byte(`{"expectedRevision":1,"missedFirePolicy":"bogus"}`), http.StatusBadRequest)
	if got := get(); got.Revision != 1 {
		t.Fatalf("rejected PATCH must not bump revision, got %+v", got)
	}

	// Digest-only PATCH: detaches the named workflow, drops the stale
	// effective digest (even though the client echoes the old one), and
	// strips the client-supplied managedBy.
	patchedRaw := request(http.MethodPatch, "/v1/schedules/patch-sched",
		[]byte(`{"expectedRevision":1,"workflowDigest":"`+digest2+`","effectivePlanDigest":"`+digest1+`","managedBy":"evil"}`), http.StatusOK)
	var patched schedule.Schedule
	if err := json.Unmarshal(patchedRaw, &patched); err != nil {
		t.Fatal(err)
	}
	if patched.WorkflowID != "" || patched.WorkflowDigest != digest2 || patched.EffectivePlanDigest != digest2 || patched.ManagedBy != "deploy-a" || patched.Revision != 2 {
		t.Fatalf("digest-only PATCH = %+v, want workflowId cleared, digests at v2, owner preserved, revision 2", patched)
	}
	if got := get(); got.WorkflowID != "" || got.EffectivePlanDigest != digest2 || got.ManagedBy != "deploy-a" {
		t.Fatalf("persisted schedule after digest-only PATCH = %+v", got)
	}

	// Omission of missedFirePolicy remains allowed, as does an explicit
	// valid policy.
	request(http.MethodPatch, "/v1/schedules/patch-sched", []byte(`{"expectedRevision":2,"cron":"30 * * * *"}`), http.StatusOK)
	request(http.MethodPatch, "/v1/schedules/patch-sched", []byte(`{"expectedRevision":3,"missedFirePolicy":"catch_up"}`), http.StatusOK)

	// Pause/resume apply the same explicit-empty rejection.
	request(http.MethodPost, "/v1/schedules/patch-sched/pause", []byte(`{"expectedRevision":4,"missedFirePolicy":""}`), http.StatusBadRequest)
	request(http.MethodPost, "/v1/schedules/patch-sched/pause", []byte(`{"expectedRevision":4}`), http.StatusOK)
	request(http.MethodPost, "/v1/schedules/patch-sched/resume", []byte(`{"expectedRevision":5,"missedFirePolicy":""}`), http.StatusBadRequest)
	resumed := request(http.MethodPost, "/v1/schedules/patch-sched/resume", []byte(`{"expectedRevision":5,"missedFirePolicy":"skip"}`), http.StatusOK)
	if !bytes.Contains(resumed, []byte(`"revision":6`)) {
		t.Fatalf("unexpected resume response: %s", resumed)
	}
}
