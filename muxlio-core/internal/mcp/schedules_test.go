package mcp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScheduleToolsForwardCoordinatorContract(t *testing.T) {
	var gotMethod, gotPath, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"revision":2,"workflowDigest":"authored","effectivePlanDigest":"effective"}`))
	}))
	defer upstream.Close()
	s := &server{api: newAPIClient(upstream.URL)}
	res := s.dispatchTool("create_schedule", []byte(`{"workflowDigest":"authored","workspaceId":"ws","kind":"cron","cron":"0 9 * * 1-5","timezone":"Europe/Dublin","startAt":"2026-12-12T09:00:00Z","overlap":"skip","maxCatchUp":2,"input":{"x":0}}`))
	if res.IsError || gotMethod != http.MethodPost || gotPath != "/v1/schedules" || !strings.Contains(gotBody, `"input":{"x":0}`) || !strings.Contains(res.Content[0].Text, `"effectivePlanDigest": "effective"`) {
		t.Fatalf("unexpected create forwarding: %#v %s %s %s", res, gotMethod, gotPath, gotBody)
	}
	res = s.dispatchTool("update_schedule", []byte(`{"scheduleId":"s1","expectedRevision":2,"cron":"0 10 * * 1-5"}`))
	if res.IsError || gotMethod != http.MethodPatch || gotPath != "/v1/schedules/s1" || strings.Contains(gotBody, "scheduleId") || !strings.Contains(gotBody, `"expectedRevision":2`) {
		t.Fatalf("unexpected update forwarding: %#v %s %s %s", res, gotMethod, gotPath, gotBody)
	}
	res = s.dispatchTool("run_schedule_now", []byte(`{"scheduleId":"s1","input":{"x":false},"bypassOverlap":true}`))
	if res.IsError || gotMethod != http.MethodPost || gotPath != "/v1/schedules/s1/run-now" || strings.Contains(gotBody, "scheduleId") {
		t.Fatalf("unexpected run-now forwarding: %#v %s %s %s", res, gotMethod, gotPath, gotBody)
	}
}

func TestScheduleStateOperationsStripScheduleID(t *testing.T) {
	// The coordinator uses DisallowUnknownFields on pause/resume/archive request
	// bodies. scheduleId must not appear in the forwarded body.
	for _, op := range []string{"pause_schedule", "resume_schedule", "archive_schedule"} {
		op := op
		t.Run(op, func(t *testing.T) {
			var gotBody string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				gotBody = string(b)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"s1","revision":3}`))
			}))
			defer upstream.Close()
			s := &server{api: newAPIClient(upstream.URL)}
			res := s.dispatchTool(op, []byte(`{"scheduleId":"s1","expectedRevision":2}`))
			if res.IsError {
				t.Fatalf("%s returned error: %s", op, res.Content[0].Text)
			}
			if strings.Contains(gotBody, "scheduleId") {
				t.Fatalf("%s forwarded scheduleId in body (would fail DisallowUnknownFields): %s", op, gotBody)
			}
			if !strings.Contains(gotBody, "expectedRevision") {
				t.Fatalf("%s did not forward expectedRevision: %s", op, gotBody)
			}
		})
	}
}

func TestScheduleListingPaginatesWithoutHidingRecords(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"schedules":[{"id":"a"},{"id":"b"},{"id":"c"},{"id":"d"}]}`))
	}))
	defer upstream.Close()
	s := &server{api: newAPIClient(upstream.URL)}
	result := s.dispatchTool("list_schedules", []byte(`{"limit":2,"offset":1}`))
	if result.IsError || !strings.Contains(result.Content[0].Text, `"total":4`) || !strings.Contains(result.Content[0].Text, `"nextOffset":3`) || !strings.Contains(result.Content[0].Text, `"id":"b"`) || !strings.Contains(result.Content[0].Text, `"id":"c"`) || strings.Contains(result.Content[0].Text, `"id":"d"`) {
		t.Fatalf("schedule page should be bounded and discoverable: %#v", result)
	}
}
