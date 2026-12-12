package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func diagnosticsServer(t *testing.T, handler http.HandlerFunc) (*server, *httptest.Server) {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	return &server{api: newAPIClient(upstream.URL, "admin")}, upstream
}

func decodeToolJSON(t *testing.T, result toolCallResult) map[string]any {
	t.Helper()
	if result.IsError {
		t.Fatalf("unexpected tool error: %s", result.Content[0].Text)
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(result.Content[0].Text), &value); err != nil {
		t.Fatalf("invalid tool JSON: %s", result.Content[0].Text)
	}
	return value
}

func assertState(t *testing.T, result toolCallResult, state, reasonCode string) map[string]any {
	t.Helper()
	value := decodeToolJSON(t, result)
	if value["state"] != state {
		t.Fatalf("want state %q, got %v in %s", state, value["state"], result.Content[0].Text)
	}
	if reasonCode == "" {
		if _, exists := value["reasonCode"]; exists {
			t.Fatalf("unexpected reasonCode for %q: %s", state, result.Content[0].Text)
		}
	} else if value["reasonCode"] != reasonCode {
		t.Fatalf("want reasonCode %q, got %v in %s", reasonCode, value["reasonCode"], result.Content[0].Text)
	}
	return value
}

func TestCoordinatorDiagnosticsStates(t *testing.T) {
	body := `{"subsystems":[{"name":"storage","status":"stuck","updatedAt":"2026-01-01T00:00:00Z"}],"admission":{"ready":false,"reason":"Coordinator storage is unavailable","code":"storage_unavailable"}}`
	s, upstream := diagnosticsServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/operations" || r.URL.Query().Get("kind") != "subsystems" {
			t.Errorf("unexpected diagnostics request %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(body))
	})
	_ = upstream
	assertState(t, s.dispatchTool("coordinator_diagnostics", json.RawMessage(`{}`)), "admission_blocked", "admission_blocked")

	body = `{"subsystems":[{"name":"storage","status":"stuck"}],"admission":{"ready":false,"reason":"Coordinator is draining","code":"draining"}}`
	assertState(t, s.dispatchTool("coordinator_diagnostics", json.RawMessage(`{}`)), "draining", "coordinator_draining")

	// Coordinators predating the machine-readable code still map draining text.
	body = `{"subsystems":[],"admission":{"ready":false,"reason":"Coordinator is draining"}}`
	assertState(t, s.dispatchTool("coordinator_diagnostics", json.RawMessage(`{}`)), "draining", "coordinator_draining")

	body = `{"subsystems":[{"name":"storage","status":"degraded"}],"admission":{"ready":true}}`
	assertState(t, s.dispatchTool("coordinator_diagnostics", json.RawMessage(`{}`)), "degraded", "subsystem_unhealthy")

	body = `{"subsystems":[{"name":"storage","status":"ok"}],"admission":{"ready":true}}`
	assertState(t, s.dispatchTool("coordinator_diagnostics", json.RawMessage(`{}`)), "operational_ready", "")

	// Ready admission with no readings yet is partial, not degraded.
	body = `{"subsystems":[],"admission":{"ready":true}}`
	assertState(t, s.dispatchTool("coordinator_diagnostics", json.RawMessage(`{}`)), "diagnostics_partial", "diagnostics_partial")

	// Missing admission data is partial, not healthy.
	body = `{"subsystems":[{"name":"storage","status":"ok"}]}`
	assertState(t, s.dispatchTool("coordinator_diagnostics", json.RawMessage(`{}`)), "degraded", "diagnostics_partial")
}

func TestCoordinatorDiagnosticsPreservesObservations(t *testing.T) {
	s, _ := diagnosticsServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"subsystems":[{"name":"outbox_replay","status":"ok","latestFailure":"worker lost token=[REDACTED]","updatedAt":"2026-02-03T04:05:06Z","pendingCount":2}],"admission":{"ready":true}}`))
	})
	value := assertState(t, s.dispatchTool("coordinator_diagnostics", json.RawMessage(`{}`)), "operational_ready", "")
	subsystems, _ := value["subsystems"].([]any)
	if len(subsystems) != 1 {
		t.Fatalf("subsystem readings were dropped: %s", value)
	}
	reading, _ := subsystems[0].(map[string]any)
	if reading["name"] != "outbox_replay" || reading["status"] != "ok" || reading["updatedAt"] != "2026-02-03T04:05:06Z" {
		t.Fatalf("observation timestamps or identities were altered: %v", reading)
	}
	if !strings.Contains(reading["latestFailure"].(string), "[REDACTED]") {
		t.Fatalf("redacted failure text was altered: %v", reading["latestFailure"])
	}
}

func TestCoordinatorDiagnosticsUnreachable(t *testing.T) {
	s := &server{api: newAPIClient("http://127.0.0.1:1", "admin")}
	assertState(t, s.dispatchTool("coordinator_diagnostics", json.RawMessage(`{}`)), "unreachable", "coordinator_unreachable")
}

func TestCoordinatorDiagnosticsReportsAuthorizationFailure(t *testing.T) {
	s, _ := diagnosticsServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"unauthorized","message":"credential does not authorize this resource"}`))
	})
	result := s.dispatchTool("coordinator_diagnostics", json.RawMessage(`{}`))
	if !result.IsError {
		t.Fatalf("scoped credential must surface an authorization error: %+v", result)
	}
}

func TestExecutionDiagnosticsPagingAndReferences(t *testing.T) {
	seen := map[string]string{}
	s, _ := diagnosticsServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/operations" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		seen[r.URL.Query().Get("kind")] = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"items":[{"kind":"` + r.URL.Query().Get("kind") + `","runId":"run-a","activationId":"activation-a","attemptId":"attempt-a","state":"await_reconciliation","reason":"Verify external outcome token=[REDACTED]","at":"2026-01-01T00:00:00Z"}],"offset":3,"limit":1,"nextOffset":4,"hasMore":true,"counts":{"attention":2,"queue":1,"detached":1,"recovery":1}}`))
	})
	for _, category := range []string{"queue", "detached", "recovery", "attention"} {
		result := s.dispatchTool("execution_diagnostics", json.RawMessage(`{"category":"`+category+`","limit":1,"offset":3}`))
		value := decodeToolJSON(t, result)
		if query, ok := seen[category]; !ok || !strings.Contains(query, "limit=1") || !strings.Contains(query, "offset=3") {
			t.Fatalf("paging parameters were not forwarded for %s: %v %q", category, seen, query)
		}
		items, _ := value["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("items were dropped for %s: %s", category, result.Content[0].Text)
		}
		item, _ := items[0].(map[string]any)
		if item["runId"] != "run-a" || item["attemptId"] != "attempt-a" || item["state"] != "await_reconciliation" {
			t.Fatalf("run and attempt references were lost: %v", item)
		}
		if !strings.Contains(item["reason"].(string), "[REDACTED]") {
			t.Fatalf("redacted reason was altered: %v", item["reason"])
		}
		if value["nextOffset"] != float64(4) || value["hasMore"] != true || value["counts"] == nil {
			t.Fatalf("pagination or counts were lost: %s", result.Content[0].Text)
		}
	}
	// Omitted bounds fall back to a bounded page.
	result := s.dispatchTool("execution_diagnostics", json.RawMessage(`{"category":"queue"}`))
	decodeToolJSON(t, result)
	if query := seen["queue"]; !strings.Contains(query, "limit=50") || !strings.Contains(query, "offset=0") {
		t.Fatalf("default bounds were not applied: %q", query)
	}
}

func TestExecutionDiagnosticsRejectsInvalidArguments(t *testing.T) {
	s, _ := diagnosticsServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("invalid arguments must not reach the coordinator: %s", r.URL.RawQuery)
	})
	for _, args := range []string{
		`{}`,
		`{"category":"runs"}`,
		`{"category":"subsystems"}`,
		`{"category":"queue","limit":0}`,
		`{"category":"queue","limit":-1}`,
		`{"category":"queue","limit":101}`,
		`{"category":"queue","offset":-1}`,
		`{"category":"queue","limit":"1"}`,
	} {
		if result := s.dispatchTool("execution_diagnostics", json.RawMessage(args)); !result.IsError {
			t.Fatalf("invalid args accepted: %s", args)
		}
	}
	if result := s.dispatchTool("execution_diagnostics", nil); !result.IsError {
		t.Fatal("missing arguments accepted")
	}
}

func TestExecutionDiagnosticsReportsFailures(t *testing.T) {
	s, _ := diagnosticsServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"unauthorized","message":"credential does not authorize this resource"}`))
	})
	result := s.dispatchTool("execution_diagnostics", json.RawMessage(`{"category":"queue"}`))
	if !result.IsError {
		t.Fatalf("scoped credential must surface an authorization error: %+v", result)
	}
	unreachable := &server{api: newAPIClient("http://127.0.0.1:1", "admin")}
	if result := unreachable.dispatchTool("execution_diagnostics", json.RawMessage(`{"category":"queue"}`)); !result.IsError {
		t.Fatalf("unreachable coordinator must surface an error: %+v", result)
	}
}
