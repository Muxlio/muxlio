package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

// triggerServer returns a test server that simulates the coordinator trigger API.
func triggerServer(t *testing.T, handler http.Handler) (*httptest.Server, *server) {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, &server{api: newAPIClient(ts.URL)}
}

func newTriggerMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/triggers", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			w.Write([]byte(`{"triggers":[{"id":"t1","enabled":true,"revision":1}]}`))
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"id":"t1","enabled":true,"revision":1,"signatureScheme":"hmac-sha256","signatureHeader":"X-Muxlio-Signature"}`))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/v1/triggers/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1/triggers/")
		parts := strings.SplitN(path, "/", 2)
		id := parts[0]
		if len(parts) == 1 {
			switch r.Method {
			case http.MethodGet:
				w.Write([]byte(`{"id":"` + id + `","enabled":true,"revision":2}`))
			case http.MethodPatch:
				w.Write([]byte(`{"id":"` + id + `","enabled":true,"revision":3}`))
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
			return
		}
		action := parts[1]
		switch action {
		case "enable", "disable", "archive":
			w.Write([]byte(`{"id":"` + id + `","enabled":` + jsonBool(action == "enable") + `,"revision":3}`))
		case "test":
			body, _ := io.ReadAll(r.Body)
			var req struct {
				Payload json.RawMessage `json:"payload"`
			}
			json.Unmarshal(body, &req)
			w.Write([]byte(`{"valid":true,"matched":true,"filtered":false,"revision":2}`))
		case "deliveries":
			w.Write([]byte(`{"deliveries":[{"triggerId":"` + id + `","state":"delivered","timestamp":"2024-01-01T00:00:00Z"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	return mux
}

func newSubscriptionMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/subscriptions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			w.Write([]byte(`{"subscriptions":[{"id":"s1","enabled":true,"revision":1,"target":"https://example.com/hook","eventTypes":["run.succeeded"]}]}`))
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"id":"s1","enabled":true,"revision":1,"target":"https://example.com/hook","eventTypes":["run.succeeded"]}`))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/v1/subscriptions/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1/subscriptions/")
		parts := strings.SplitN(path, "/", 2)
		id := parts[0]
		if id == "deadletters" {
			w.Write([]byte(`{"deliveries":[]}`))
			return
		}
		if len(parts) == 1 {
			switch r.Method {
			case http.MethodGet:
				w.Write([]byte(`{"id":"` + id + `","enabled":true,"revision":2,"target":"https://example.com/hook","eventTypes":["run.succeeded"]}`))
			case http.MethodPatch:
				w.Write([]byte(`{"id":"` + id + `","enabled":true,"revision":3,"target":"https://example.com/hook","eventTypes":["run.succeeded"]}`))
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
			return
		}
		action := parts[1]
		switch action {
		case "enable", "disable", "archive":
			w.Write([]byte(`{"id":"` + id + `","enabled":` + jsonBool(action == "enable") + `,"revision":3}`))
		case "test":
			w.Write([]byte(`{"valid":true,"revision":2,"enabled":true,"archived":false,"target":"https://example.com/hook","matchesEvent":true}`))
		case "deliveries":
			w.Write([]byte(`{"deliveries":[{"id":"d1","subscriptionId":"` + id + `","state":"delivered"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	return mux
}

func jsonBool(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// ---------------------------------------------------------------------------
// Trigger tool tests
// ---------------------------------------------------------------------------

func TestListTriggersForwardsRequest(t *testing.T) {
	_, srv := triggerServer(t, newTriggerMux())
	res := srv.dispatchTool("list_triggers", json.RawMessage(`{}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if !strings.Contains(res.Content[0].Text, `"triggers"`) {
		t.Fatalf("expected triggers field: %s", res.Content[0].Text)
	}
}

func TestGetTriggerForwardsRequest(t *testing.T) {
	_, srv := triggerServer(t, newTriggerMux())
	res := srv.dispatchTool("get_trigger", json.RawMessage(`{"triggerId":"t1"}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if !strings.Contains(res.Content[0].Text, `"id": "t1"`) {
		t.Fatalf("expected trigger id: %s", res.Content[0].Text)
	}
}

func TestGetTriggerMissingID(t *testing.T) {
	_, srv := triggerServer(t, newTriggerMux())
	res := srv.dispatchTool("get_trigger", json.RawMessage(`{}`))
	if !res.IsError {
		t.Fatal("expected error for missing triggerId")
	}
}

func TestCreateTriggerForwardsRequest(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"t1","revision":1,"signatureScheme":"hmac-sha256"}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	args := json.RawMessage(`{"id":"t1","workflowDigest":"sha256:abc","signatureHeader":"X-Hub-Signature-256","signaturePrefix":"sha256=","signatureEncoding":"hex"}`)
	res := srv.dispatchTool("create_trigger", args)
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/triggers" {
		t.Fatalf("unexpected forwarding: method=%s path=%s", gotMethod, gotPath)
	}
	// Verify no secret is included in the forwarded body
	if strings.Contains(gotBody, "secret") {
		t.Fatalf("create_trigger must not forward a secret field: %s", gotBody)
	}
	if !strings.Contains(gotBody, `"id":"t1"`) {
		t.Fatalf("trigger id not forwarded: %s", gotBody)
	}
}

func TestCreateTriggerForwardsSecretWithoutEcho(t *testing.T) {
	// The secret is forwarded to the coordinator (which requires it) and
	// must never appear in the tool result.
	const secret = "do-not-forward-0123456789"
	var gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"t1","revision":1}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}
	res := srv.dispatchTool("create_trigger", json.RawMessage(`{"id":"t1","secret":"`+secret+`"}`))
	if res.IsError || strings.Contains(res.Content[0].Text, secret) {
		t.Fatalf("secret must be forwarded without being echoed: %+v", res)
	}
	if !strings.Contains(gotBody, `"secret":"`+secret+`"`) {
		t.Fatalf("create_trigger must forward the secret to the coordinator, got body %s", gotBody)
	}
	for _, tool := range tools {
		if tool.Name != "create_trigger" {
			continue
		}
		props, _ := tool.InputSchema["properties"].(map[string]any)
		if _, hasSecret := props["secret"]; !hasSecret {
			t.Fatal("create_trigger schema must expose the secret field required by the coordinator")
		}
		required, _ := tool.InputSchema["required"].([]string)
		found := false
		for _, r := range required {
			if r == "secret" {
				found = true
			}
		}
		if !found {
			t.Fatal("create_trigger schema must require the secret field")
		}
	}
}

func TestUpdateTriggerStripsID(t *testing.T) {
	var gotPath, gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"t1","revision":3}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("update_trigger", json.RawMessage(`{"triggerId":"t1","expectedRevision":2,"signatureHeader":"X-Custom-Sig"}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if gotPath != "/v1/triggers/t1" {
		t.Fatalf("unexpected path: %s", gotPath)
	}
	// triggerId must be removed from the body (coordinator uses DisallowUnknownFields equivalent)
	if strings.Contains(gotBody, "triggerId") {
		t.Fatalf("triggerId should be stripped from body: %s", gotBody)
	}
	if !strings.Contains(gotBody, "expectedRevision") {
		t.Fatalf("expectedRevision must be forwarded: %s", gotBody)
	}
}

func TestUpdateTriggerRequiresExpectedRevision(t *testing.T) {
	_, srv := triggerServer(t, newTriggerMux())
	res := srv.dispatchTool("update_trigger", json.RawMessage(`{"triggerId":"t1"}`))
	if !res.IsError {
		t.Fatal("expected error when expectedRevision is missing")
	}
}

func TestEnableTriggerForwardsAction(t *testing.T) {
	var gotPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"t1","enabled":true,"revision":3}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("enable_trigger", json.RawMessage(`{"triggerId":"t1","expectedRevision":2}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if gotPath != "/v1/triggers/t1/enable" {
		t.Fatalf("unexpected path: %s", gotPath)
	}
}

func TestDisableTriggerForwardsAction(t *testing.T) {
	var gotPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"t1","enabled":false,"revision":3}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("disable_trigger", json.RawMessage(`{"triggerId":"t1","expectedRevision":2}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if gotPath != "/v1/triggers/t1/disable" {
		t.Fatalf("unexpected path: %s", gotPath)
	}
}

func TestArchiveTriggerForwardsAction(t *testing.T) {
	var gotPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"t1","archived":true,"revision":4}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("archive_trigger", json.RawMessage(`{"triggerId":"t1","expectedRevision":3}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if gotPath != "/v1/triggers/t1/archive" {
		t.Fatalf("unexpected path: %s", gotPath)
	}
}

func TestArchiveTriggerRequiresExpectedRevision(t *testing.T) {
	_, srv := triggerServer(t, newTriggerMux())
	res := srv.dispatchTool("archive_trigger", json.RawMessage(`{"triggerId":"t1"}`))
	if !res.IsError {
		t.Fatal("expected error when expectedRevision is missing")
	}
}

func TestTestTriggerForwardsPayload(t *testing.T) {
	var gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"valid":true,"matched":true,"filtered":false,"revision":2,"routeMode":"start"}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("test_trigger", json.RawMessage(`{"triggerId":"t1","payload":{"action":"push","ref":"refs/heads/main"}}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if !strings.Contains(gotBody, `"payload"`) {
		t.Fatalf("payload not forwarded: %s", gotBody)
	}
	if strings.Contains(gotBody, "triggerId") {
		t.Fatalf("triggerId should not appear in test body: %s", gotBody)
	}
	if !strings.Contains(res.Content[0].Text, `"valid": true`) {
		t.Fatalf("expected valid response: %s", res.Content[0].Text)
	}
}

func TestTestTriggerRequiresPayload(t *testing.T) {
	_, srv := triggerServer(t, newTriggerMux())
	res := srv.dispatchTool("test_trigger", json.RawMessage(`{"triggerId":"t1"}`))
	if !res.IsError {
		t.Fatal("expected error when payload is missing")
	}
}

func TestTestTriggerIsNonMutating(t *testing.T) {
	// test_trigger must POST to /test (dry-run), never to the webhooks data-plane.
	var gotPath, gotMethod string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"valid":true,"matched":true,"filtered":false,"revision":1}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	srv.dispatchTool("test_trigger", json.RawMessage(`{"triggerId":"t1","payload":{"x":1}}`))
	if !strings.HasPrefix(gotPath, "/v1/triggers/") || !strings.HasSuffix(gotPath, "/test") {
		t.Fatalf("test_trigger must POST to /v1/triggers/<id>/test, got %s %s", gotMethod, gotPath)
	}
	if strings.HasPrefix(gotPath, "/webhooks/") {
		t.Fatalf("test_trigger must never hit the data-plane webhooks endpoint: %s", gotPath)
	}
}

func TestGetTriggerDeliveries(t *testing.T) {
	_, srv := triggerServer(t, newTriggerMux())
	res := srv.dispatchTool("get_trigger_deliveries", json.RawMessage(`{"triggerId":"t1"}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if !strings.Contains(res.Content[0].Text, "deliveries") {
		t.Fatalf("expected deliveries field: %s", res.Content[0].Text)
	}
}

func TestGetTriggerDeliveriesNeverContainsSecrets(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Simulate a coordinator response that happens to contain no secrets
		// (the coordinator already strips them, but we verify MCP doesn't add them)
		w.Write([]byte(`{"deliveries":[{"triggerId":"t1","state":"delivered","revision":1,"workflowDigest":"sha256:abc"}]}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("get_trigger_deliveries", json.RawMessage(`{"triggerId":"t1"}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	for _, secret := range []string{"secret", "token", "password", "authorization", "apiKey", "api_key"} {
		if strings.Contains(strings.ToLower(res.Content[0].Text), `"`+secret+`"`) {
			t.Fatalf("delivery history must not contain %q field: %s", secret, res.Content[0].Text)
		}
	}
}

func TestTriggerRevisionConflictSurfacedAsError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"code":"automation_revision_conflict","message":"revision conflict"}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("enable_trigger", json.RawMessage(`{"triggerId":"t1","expectedRevision":1}`))
	if !res.IsError {
		t.Fatal("expected error for revision conflict")
	}
	if !strings.Contains(res.Content[0].Text, "409") && !strings.Contains(res.Content[0].Text, "conflict") {
		t.Fatalf("expected conflict indication in error: %s", res.Content[0].Text)
	}
}

func TestDeploymentManagedTriggerRejectedByCoordinator(t *testing.T) {
	// A deployment-managed trigger update is rejected by the coordinator, not
	// the MCP layer. The MCP tool forwards the request and surfaces the error.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"code":"bad_request","message":"trigger is managed by deployment:deploy1 and cannot be modified directly"}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("update_trigger", json.RawMessage(`{"triggerId":"t1","expectedRevision":2,"workflowDigest":"sha256:new"}`))
	if !res.IsError {
		t.Fatal("expected error for deployment-managed trigger")
	}
}

func TestScopedGrantCannotManageUnrelatedTrigger(t *testing.T) {
	// A 403 from the coordinator is surfaced as an error without escalation.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"code":"submission_unauthorized","message":"scoped grant cannot manage this trigger"}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("enable_trigger", json.RawMessage(`{"triggerId":"other-trigger","expectedRevision":1}`))
	if !res.IsError {
		t.Fatal("expected error for forbidden operation")
	}
	if !strings.Contains(res.Content[0].Text, "403") && !strings.Contains(res.Content[0].Text, "unauthorized") {
		t.Fatalf("expected 403/unauthorized in error: %s", res.Content[0].Text)
	}
}

// ---------------------------------------------------------------------------
// Subscription tool tests
// ---------------------------------------------------------------------------

func TestListSubscriptionsForwardsRequest(t *testing.T) {
	ts, srv := triggerServer(t, newSubscriptionMux())
	_ = ts
	res := srv.dispatchTool("list_subscriptions", json.RawMessage(`{}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if !strings.Contains(res.Content[0].Text, `"subscriptions"`) {
		t.Fatalf("expected subscriptions field: %s", res.Content[0].Text)
	}
}

func TestGetSubscriptionForwardsRequest(t *testing.T) {
	_, srv := triggerServer(t, newSubscriptionMux())
	res := srv.dispatchTool("get_subscription", json.RawMessage(`{"subscriptionId":"s1"}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if !strings.Contains(res.Content[0].Text, `"id": "s1"`) {
		t.Fatalf("expected subscription id: %s", res.Content[0].Text)
	}
}

func TestGetSubscriptionMissingID(t *testing.T) {
	_, srv := triggerServer(t, newSubscriptionMux())
	res := srv.dispatchTool("get_subscription", json.RawMessage(`{}`))
	if !res.IsError {
		t.Fatal("expected error for missing subscriptionId")
	}
}

func TestGetSubscriptionNeverReturnsSecret(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// The coordinator omits Secret via json:"-", so it won't be in the
		// response. Verify MCP doesn't introduce credentials.
		w.Write([]byte(`{"id":"s1","enabled":true,"revision":1,"target":"https://example.com/hook","eventTypes":["*"]}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("get_subscription", json.RawMessage(`{"subscriptionId":"s1"}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	text := res.Content[0].Text
	for _, field := range []string{`"secret"`, `"previousSecret"`, `"token"`, `"password"`, `"authorization"`} {
		if strings.Contains(strings.ToLower(text), field) {
			t.Fatalf("get_subscription response must not contain %s: %s", field, text)
		}
	}
}

func TestCreateSubscriptionForwardsRequest(t *testing.T) {
	var gotMethod, gotPath, gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"s1","revision":1,"target":"https://example.com/hook","eventTypes":["run.succeeded"]}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	args := json.RawMessage(`{"id":"s1","target":"https://example.com/hook","eventTypes":["run.succeeded","run.failed"],"maxRetries":3}`)
	res := srv.dispatchTool("create_subscription", args)
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/subscriptions" {
		t.Fatalf("unexpected forwarding: %s %s", gotMethod, gotPath)
	}
	// Secret must never be in the body forwarded through MCP
	if strings.Contains(gotBody, `"secret"`) {
		t.Fatalf("create_subscription must not forward a secret field: %s", gotBody)
	}
}

func TestCreateSubscriptionForwardsSecretWithoutEcho(t *testing.T) {
	const secret = "do-not-forward-0123456789"
	var gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"s1","revision":1}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}
	res := srv.dispatchTool("create_subscription", json.RawMessage(`{"id":"s1","target":"https://example.com/hook","eventTypes":["run.succeeded"],"secret":"`+secret+`"}`))
	if res.IsError || strings.Contains(res.Content[0].Text, secret) {
		t.Fatalf("secret must be forwarded to the coordinator without being echoed: %+v", res)
	}
	if !strings.Contains(gotBody, `"secret":"`+secret+`"`) {
		t.Fatalf("create_subscription must forward the secret to the coordinator, got body %s", gotBody)
	}
}

func TestCreateSubscriptionSchemaHasSecretField(t *testing.T) {
	for _, tool := range tools {
		if tool.Name != "create_subscription" {
			continue
		}
		props, _ := tool.InputSchema["properties"].(map[string]any)
		if _, hasSecret := props["secret"]; !hasSecret {
			t.Fatal("create_subscription schema must expose the secret field required by the coordinator")
		}
		return
	}
	t.Fatal("create_subscription tool not found")
}

func TestUpdateSubscriptionStripsSubscriptionID(t *testing.T) {
	var gotPath, gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"s1","revision":3}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("update_subscription", json.RawMessage(`{"subscriptionId":"s1","expectedRevision":2,"maxRetries":5}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if gotPath != "/v1/subscriptions/s1" {
		t.Fatalf("unexpected path: %s", gotPath)
	}
	if strings.Contains(gotBody, "subscriptionId") {
		t.Fatalf("subscriptionId should be stripped from body: %s", gotBody)
	}
	if !strings.Contains(gotBody, "expectedRevision") {
		t.Fatalf("expectedRevision must be forwarded: %s", gotBody)
	}
}

func TestEnableSubscriptionForwardsAction(t *testing.T) {
	var gotPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"s1","enabled":true,"revision":3}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("enable_subscription", json.RawMessage(`{"subscriptionId":"s1","expectedRevision":2}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if gotPath != "/v1/subscriptions/s1/enable" {
		t.Fatalf("unexpected path: %s", gotPath)
	}
}

func TestDisableSubscriptionForwardsAction(t *testing.T) {
	var gotPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"s1","enabled":false,"revision":3}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("disable_subscription", json.RawMessage(`{"subscriptionId":"s1","expectedRevision":2,"cancelPending":true}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if gotPath != "/v1/subscriptions/s1/disable" {
		t.Fatalf("unexpected path: %s", gotPath)
	}
}

func TestArchiveSubscriptionForwardsAction(t *testing.T) {
	var gotPath, gotBody string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"s1","archived":true,"revision":4}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("archive_subscription", json.RawMessage(`{"subscriptionId":"s1","expectedRevision":3,"cancelPending":true}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if gotPath != "/v1/subscriptions/s1/archive" {
		t.Fatalf("unexpected path: %s", gotPath)
	}
	if !strings.Contains(gotBody, "cancelPending") {
		t.Fatalf("cancelPending should be forwarded: %s", gotBody)
	}
}

func TestTestSubscriptionIsNonMutating(t *testing.T) {
	var gotMethod, gotPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"valid":true,"revision":2,"enabled":true,"archived":false,"target":"https://example.com/hook","matchesEvent":true,"redactedPreview":{"status":"ok"}}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("test_subscription", json.RawMessage(`{"subscriptionId":"s1","eventType":"run.succeeded","payload":{"status":"ok"}}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/subscriptions/s1/test" {
		t.Fatalf("test_subscription must POST to /v1/subscriptions/<id>/test, got %s %s", gotMethod, gotPath)
	}
	// No actual HTTP delivery should be attempted
	if !strings.Contains(res.Content[0].Text, `"valid": true`) {
		t.Fatalf("expected valid:true in response: %s", res.Content[0].Text)
	}
}

func TestTestSubscriptionRedactedPreviewNeverContainsSecrets(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Coordinator returns redacted preview; MCP layer must not expose signing material
		w.Write([]byte(`{"valid":true,"revision":1,"redactedPreview":{"status":"ok"}}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("test_subscription", json.RawMessage(`{"subscriptionId":"s1"}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	for _, secret := range []string{`"secret"`, `"signature"`, `"token"`, `"password"`, `"authorization"`} {
		if strings.Contains(strings.ToLower(res.Content[0].Text), `"`+strings.Trim(secret, `"`)+`"`) {
			// Only flag if it looks like a credential field with a value, not a reference to signature config
			if strings.Contains(strings.ToLower(res.Content[0].Text), `"`+strings.Trim(secret, `"`)+`":"`) {
				t.Fatalf("test_subscription response must not contain credential field %s: %s", secret, res.Content[0].Text)
			}
		}
	}
}

func TestGetSubscriptionDeliveries(t *testing.T) {
	_, srv := triggerServer(t, newSubscriptionMux())
	res := srv.dispatchTool("get_subscription_deliveries", json.RawMessage(`{"subscriptionId":"s1"}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if !strings.Contains(res.Content[0].Text, "deliveries") {
		t.Fatalf("expected deliveries field: %s", res.Content[0].Text)
	}
}

func TestGetSubscriptionDeliveriesNeverContainsSecrets(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"deliveries":[{"id":"d1","subscriptionId":"s1","state":"delivered","attempts":1,"maxRetries":5}]}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("get_subscription_deliveries", json.RawMessage(`{"subscriptionId":"s1"}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	for _, field := range []string{`"secret"`, `"token"`, `"password"`, `"authorization"`} {
		if strings.Contains(strings.ToLower(res.Content[0].Text), field) {
			t.Fatalf("delivery history must not contain %s: %s", field, res.Content[0].Text)
		}
	}
}

func TestListDeadLetters(t *testing.T) {
	_, srv := triggerServer(t, newSubscriptionMux())
	res := srv.dispatchTool("list_dead_letters", json.RawMessage(`{}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content[0].Text)
	}
	if !strings.Contains(res.Content[0].Text, "deliveries") {
		t.Fatalf("expected deliveries field: %s", res.Content[0].Text)
	}
}

func TestSubscriptionRevisionConflictSurfacedAsError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"code":"automation_revision_conflict","message":"revision conflict"}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("enable_subscription", json.RawMessage(`{"subscriptionId":"s1","expectedRevision":1}`))
	if !res.IsError {
		t.Fatal("expected error for revision conflict")
	}
}

func TestArchivedSubscriptionRejectedByCoordinator(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"code":"automation_archived","message":"archived subscription cannot be modified"}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("enable_subscription", json.RawMessage(`{"subscriptionId":"s1","expectedRevision":5}`))
	if !res.IsError {
		t.Fatal("expected error for archived subscription")
	}
}

func TestScopedGrantCannotManageUnrelatedSubscription(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"code":"submission_unauthorized","message":"scoped grant cannot manage this subscription"}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	res := srv.dispatchTool("disable_subscription", json.RawMessage(`{"subscriptionId":"other-sub","expectedRevision":1}`))
	if !res.IsError {
		t.Fatal("expected error for forbidden operation")
	}
}

// ---------------------------------------------------------------------------
// Tool registry consistency checks
// ---------------------------------------------------------------------------

func TestAutomationToolsInRegistry(t *testing.T) {
	expected := []string{
		"list_triggers", "get_trigger", "create_trigger", "update_trigger",
		"enable_trigger", "disable_trigger", "archive_trigger",
		"test_trigger", "get_trigger_deliveries",
		"list_subscriptions", "get_subscription", "create_subscription", "update_subscription",
		"enable_subscription", "disable_subscription", "archive_subscription",
		"test_subscription", "get_subscription_deliveries", "list_dead_letters",
	}
	registered := map[string]bool{}
	for _, tool := range tools {
		registered[tool.Name] = true
	}
	for _, name := range expected {
		if !registered[name] {
			t.Errorf("tool %q missing from registry", name)
		}
	}
}

func TestAutomationToolAnnotations(t *testing.T) {
	readOnlyTools := map[string]bool{
		"list_triggers":               true,
		"get_trigger":                 true,
		"test_trigger":                true,
		"get_trigger_deliveries":      true,
		"list_subscriptions":          true,
		"get_subscription":            true,
		"test_subscription":           true,
		"get_subscription_deliveries": true,
		"list_dead_letters":           true,
	}
	mutatingTools := map[string]bool{
		"create_trigger":       true,
		"update_trigger":       true,
		"enable_trigger":       true,
		"disable_trigger":      true,
		"archive_trigger":      true,
		"create_subscription":  true,
		"update_subscription":  true,
		"enable_subscription":  true,
		"disable_subscription": true,
		"archive_subscription": true,
	}
	for _, tool := range tools {
		if readOnlyTools[tool.Name] {
			if tool.Annotations == nil || !tool.Annotations.ReadOnly {
				t.Errorf("tool %q should be annotated read-only", tool.Name)
			}
		}
		if mutatingTools[tool.Name] {
			if tool.Annotations == nil || tool.Annotations.ReadOnly {
				t.Errorf("tool %q should not be annotated read-only", tool.Name)
			}
		}
	}
}

func TestAutomationToolsHaveDescriptions(t *testing.T) {
	automation := map[string]bool{
		"list_triggers": true, "get_trigger": true, "create_trigger": true,
		"update_trigger": true, "enable_trigger": true, "disable_trigger": true,
		"archive_trigger": true, "test_trigger": true, "get_trigger_deliveries": true,
		"list_subscriptions": true, "get_subscription": true, "create_subscription": true,
		"update_subscription": true, "enable_subscription": true, "disable_subscription": true,
		"archive_subscription": true, "test_subscription": true,
		"get_subscription_deliveries": true, "list_dead_letters": true,
	}
	for _, tool := range tools {
		if !automation[tool.Name] {
			continue
		}
		if tool.Description == "" {
			t.Errorf("tool %q has no description", tool.Name)
		}
		// Secret-creating tools must call out that secrets are never returned.
		if tool.Name == "create_trigger" || tool.Name == "create_subscription" {
			if !strings.Contains(tool.Description, "never returned") {
				t.Errorf("tool %q description must state the secret is never returned", tool.Name)
			}
		}
	}
}

func TestRotateSecretNotExposedAsMCPTool(t *testing.T) {
	// Secret rotation must not be accessible through MCP to prevent secrets
	// from being pasted into conversational prompts.
	for _, tool := range tools {
		if strings.Contains(tool.Name, "rotate") || strings.Contains(tool.Name, "secret") {
			t.Errorf("tool %q must not expose secret rotation through MCP: use the CLI --secret-file mechanism", tool.Name)
		}
	}
}

func TestCreateToolsAcceptOnlySecretCredential(t *testing.T) {
	createTools := []string{"create_trigger", "create_subscription"}
	for _, toolName := range createTools {
		for _, tool := range tools {
			if tool.Name != toolName {
				continue
			}
			props, _ := tool.InputSchema["properties"].(map[string]any)
			if _, ok := props["secret"]; !ok {
				t.Errorf("tool %q schema must accept the secret field the coordinator requires", toolName)
			}
			for field := range props {
				lower := strings.ToLower(field)
				if lower == "previoussecret" || lower == "token" || lower == "password" || lower == "authorization" {
					t.Errorf("tool %q schema must not accept credential field %q", toolName, field)
				}
			}
		}
	}
}

func TestDeliveryHistoryToolsHaveCorrectPaths(t *testing.T) {
	for _, tc := range []struct {
		tool    string
		argsKey string
		argsVal string
		want    string
	}{
		{"get_trigger_deliveries", "triggerId", "myTrigger", "/v1/triggers/myTrigger/deliveries"},
		{"get_subscription_deliveries", "subscriptionId", "mySub", "/v1/subscriptions/mySub/deliveries"},
		{"list_dead_letters", "", "", "/v1/subscriptions/deadletters"},
	} {
		tc := tc
		t.Run(tc.tool, func(t *testing.T) {
			var gotPath string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"deliveries":[]}`))
			}))
			defer ts.Close()
			srv := &server{api: newAPIClient(ts.URL)}

			var args json.RawMessage
			if tc.argsKey != "" {
				args = json.RawMessage(`{"` + tc.argsKey + `":"` + tc.argsVal + `"}`)
			} else {
				args = json.RawMessage(`{}`)
			}
			res := srv.dispatchTool(tc.tool, args)
			if res.IsError {
				t.Fatalf("unexpected error: %s", res.Content[0].Text)
			}
			if gotPath != tc.want {
				t.Fatalf("expected path %s, got %s", tc.want, gotPath)
			}
		})
	}
}

func TestOutboundDeliverySecurityPreserved(t *testing.T) {
	// The MCP create_subscription tool must forward target validation to the
	// coordinator. An invalid target (file://, ftp://, etc.) is rejected
	// by the coordinator, not bypassed by MCP.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"code":"bad_request","message":"target must be an http(s) URL or a local hook"}`))
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	// Attempt to create a subscription with an invalid target
	res := srv.dispatchTool("create_subscription", json.RawMessage(`{"id":"s1","target":"file:///etc/passwd","eventTypes":["run.succeeded"]}`))
	if !res.IsError {
		t.Fatal("expected error for invalid outbound target")
	}
}

func TestCreateAutomationRejectsNonObjectJSON(t *testing.T) {
	called := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	for _, tool := range []string{"create_trigger", "create_subscription"} {
		for _, bad := range []json.RawMessage{nil, json.RawMessage(`null`), json.RawMessage(`[]`), json.RawMessage(`"str"`), json.RawMessage(`{invalid`)} {
			res := srv.dispatchTool(tool, bad)
			if !res.IsError {
				t.Errorf("%s(%s): expected error for non-object/invalid JSON", tool, string(bad))
			}
		}
	}
	if called {
		t.Fatal("invalid JSON must be rejected before calling coordinator")
	}
}

func TestUpdateAutomationCredentialFields(t *testing.T) {
	called := false
	var bodies []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	srv := &server{api: newAPIClient(ts.URL)}

	// Disallowed credential fields are rejected before calling the coordinator.
	for _, tc := range []struct {
		tool string
		args string
	}{
		{"update_trigger", `{"triggerId":"t1","expectedRevision":1,"previousSecret":"leaked-val"}`},
		{"update_subscription", `{"subscriptionId":"s1","expectedRevision":1,"authorization":"leaked-val"}`},
	} {
		res := srv.dispatchTool(tc.tool, json.RawMessage(tc.args))
		if !res.IsError || strings.Contains(res.Content[0].Text, "leaked-val") {
			t.Errorf("%s(%s): expected error without echoing secret, got %+v", tc.tool, tc.args, res)
		}
	}
	if called {
		t.Fatal("disallowed-credential update must be rejected before calling coordinator")
	}

	// The signing secret itself is forwarded for rotation, never echoed back.
	for _, tc := range []struct {
		tool string
		args string
	}{
		{"update_trigger", `{"triggerId":"t1","expectedRevision":1,"secret":"leaked-val-0123456789"}`},
		{"update_subscription", `{"subscriptionId":"s1","expectedRevision":1,"secret":"leaked-val-0123456789"}`},
	} {
		res := srv.dispatchTool(tc.tool, json.RawMessage(tc.args))
		if res.IsError || strings.Contains(res.Content[0].Text, "leaked-val") {
			t.Errorf("%s(%s): expected forwarded secret rotation without echo, got %+v", tc.tool, tc.args, res)
		}
	}
	if !called {
		t.Fatal("secret rotation update must reach the coordinator")
	}
	for _, b := range bodies[len(bodies)-2:] {
		if !strings.Contains(b, `"secret":"leaked-val-0123456789"`) {
			t.Fatalf("secret rotation must be forwarded to the coordinator, got body %s", b)
		}
	}
}

func TestAutomationDescriptionsDoNotReferenceMissingTools(t *testing.T) {
	for _, tool := range tools {
		if strings.Contains(tool.Description, "rotate_trigger_secret") || strings.Contains(tool.Description, "rotate_subscription_secret") {
			t.Errorf("tool %q description references non-existent MCP tool", tool.Name)
		}
	}
}
