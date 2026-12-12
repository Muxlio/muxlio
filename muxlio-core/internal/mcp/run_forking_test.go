package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func forkComparisonPlan(t *testing.T) *plan.Plan {
	t.Helper()
	var p plan.Plan
	if err := json.Unmarshal([]byte(`{"irVersion":"1.0","name":"mcp-fork","root":"root","subgraphs":{"root":{"nodes":[{"id":"work","kind":"execute","executor":"test","workspaceMode":"empty","retry":{"effect":"pure"},"outputs":{"result":{}}}],"output":{"result":{"ref":{"node":"work","port":"result"}}}}}}`), &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func TestForkRunForwardsContractAndReportsState(t *testing.T) {
	var seenPath, seenQuery string
	var bodies []map[string]json.RawMessage
	var calls int
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		seenPath, seenQuery = r.URL.Path, r.URL.RawQuery
		body := map[string]json.RawMessage{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		bodies = append(bodies, body)
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Error("missing coordinator credentials")
		}
		if r.URL.Path == "/v1/runs/src/fork" {
			if calls == 1 {
				_, _ = w.Write([]byte(`{"runId":"fork-1","started":true}`))
				return
			}
			_, _ = w.Write([]byte(`{"runId":"fork-2","started":false}`))
			return
		}
	}))
	defer coordinator.Close()
	s := &server{api: newAPIClient(coordinator.URL, "token")}

	got := s.dispatchTool("fork_run", json.RawMessage(`{"runId":"src","input":{"n":9007199254740993},"reuseActivations":["act-1","act-2"],"start":true}`))
	if got.IsError {
		t.Fatalf("fork_run: %+v", got)
	}
	var created map[string]any
	if err := json.Unmarshal([]byte(got.Content[0].Text), &created); err != nil {
		t.Fatal(err)
	}
	if created["runId"] != "fork-1" || created["started"] != true ||
		!strings.Contains(created["status"].(string), "execution was requested") {
		t.Fatalf("started fork result: %s", got.Content[0].Text)
	}
	body := bodies[len(bodies)-1]
	if string(body["input"]) != `{"n":9007199254740993}` {
		t.Errorf("input forwarded: %s", body["input"])
	}
	if string(body["reuseActivations"]) != `["act-1","act-2"]` || string(body["start"]) != "true" {
		t.Errorf("reuse or start forwarded: %s", body)
	}

	got = s.dispatchTool("fork_run", json.RawMessage(`{"runId":"src","planDigest":"sha256:version","reuseActivations":[]}`))
	if got.IsError {
		t.Fatalf("fork_run dormant: %+v", got)
	}
	if err := json.Unmarshal([]byte(got.Content[0].Text), &created); err != nil {
		t.Fatal(err)
	}
	if created["runId"] != "fork-2" || created["started"] != false ||
		!strings.Contains(created["status"].(string), "dormant") ||
		!strings.Contains(created["status"].(string), "start_persisted_run") {
		t.Fatalf("dormant fork result: %s", got.Content[0].Text)
	}
	body = bodies[len(bodies)-1]
	if _, ok := body["input"]; ok {
		t.Errorf("omitted input serialized: %s", body)
	}
	if _, ok := body["reuseActivations"]; !ok {
		t.Errorf("explicit empty reuse list dropped: %s", body)
	}
	if string(body["planDigest"]) != `"sha256:version"` {
		t.Errorf("plan digest forwarded: %s", body["planDigest"])
	}
	if seenPath == "" || seenQuery != "" {
		t.Fatalf("request routing: %s %s", seenPath, seenQuery)
	}
}

func TestForkRunValidatesSelectorsWithoutSendingRequests(t *testing.T) {
	calls := 0
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
	}))
	defer coordinator.Close()
	s := &server{api: newAPIClient(coordinator.URL, "token")}
	for _, args := range []string{
		`{"runId":"src","input":{},"plan":{},"planDigest":"sha256:one"}`,
		`{"runId":"src","input":{},"plan":{},"workflowId":"wf"}`,
		`{"runId":"src","input":{},"planDigest":"sha256:one","workflowId":"wf"}`,
		`{"input":{}}`,
		`not json`,
	} {
		if got := s.dispatchTool("fork_run", json.RawMessage(args)); !got.IsError {
			t.Fatalf("accepted %s", args)
		}
	}
	if calls != 0 {
		t.Fatalf("invalid fork requests reached the coordinator %d times", calls)
	}
	// Whitespace-only selectors and explicit nulls denote inheritance, not
	// conflicting selections, and must not add fields to the forwarded body.
	if got := s.dispatchTool("fork_run", json.RawMessage(`{"runId":"src","input":null,"plan":null,"planDigest":"  ","workflowId":" "}`)); got.IsError {
		t.Fatalf("inheritance fork rejected: %+v", got)
	}
	if calls != 1 {
		t.Fatalf("inheritance fork requests=%d", calls)
	}
}

func TestForkRunReportsUncertainTransportFailure(t *testing.T) {
	calls := 0
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer coordinator.Close()
	s := &server{api: newAPIClient(coordinator.URL, "token")}
	got := s.dispatchTool("fork_run", json.RawMessage(`{"runId":"src","input":{}}`))
	if !got.IsError {
		t.Fatalf("dropped connection reported success: %+v", got)
	}
	text := got.Content[0].Text
	if !strings.Contains(text, "uncertain") || !strings.Contains(text, "list_runs") {
		t.Fatalf("uncertainty guidance missing: %s", text)
	}
	if calls != 1 {
		t.Fatalf("fork request retried automatically: calls=%d", calls)
	}
}

type mcpForkRunner struct {
	store    state.Store
	started  []string
	setState func(id, state string) error
}

func (r *mcpForkRunner) CreateRun(json.RawMessage) (string, error) { return "", nil }
func (r *mcpForkRunner) Run(string) error                          { return nil }
func (r *mcpForkRunner) StartPersistedRun(id string) error {
	if err := r.setState(id, plan.RunRunning); err != nil {
		return err
	}
	r.started = append(r.started, id)
	return nil
}

func TestForkDormantStartAndAuthorizedComparison(t *testing.T) {
	store := state.New()
	exec := workers.NewFake().ByNode("work", workers.ExecuteResult{Outputs: map[string]any{"result": "original"}})
	engine := plan.NewEngineWithStore(forkComparisonPlan(t), exec, store)
	source, err := engine.CreateRun(json.RawMessage(`{"n":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Run(source); err != nil {
		t.Fatal(err)
	}
	other, err := engine.CreateRun(json.RawMessage(`{"n":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetRunState(other, plan.RunSucceeded); err != nil {
		t.Fatal(err)
	}
	runner := &mcpForkRunner{store: store, setState: store.SetRunState}
	scoped := api.AccessGrant{Token: "scoped", RunID: source, Permissions: []string{"read"}}
	admin := api.WithAuth(api.NewRouter(store, runner), "admin", "worker")
	limited := api.WithAuth(api.NewRouter(store, runner), "admin", "worker", scoped)
	adminServer := httptest.NewServer(admin)
	defer adminServer.Close()
	limitedServer := httptest.NewServer(limited)
	defer limitedServer.Close()
	adminClient := &server{api: newAPIClient(adminServer.URL, "admin")}
	limitedClient := &server{api: newAPIClient(limitedServer.URL, "scoped")}

	fork := adminClient.dispatchTool("fork_run", json.RawMessage(`{"runId":`+quote(source)+`,"input":{"n":2}}`))
	if fork.IsError {
		t.Fatalf("fork_run: %+v", fork)
	}
	var created struct {
		RunID   string `json:"runId"`
		Started bool   `json:"started"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal([]byte(fork.Content[0].Text), &created); err != nil {
		t.Fatal(err)
	}
	if created.Started || len(runner.started) != 0 {
		t.Fatalf("dormant fork started execution: %+v", created)
	}
	forkRun, err := store.GetRun(created.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if forkRun.State != plan.RunCreated || forkRun.Fork == nil || forkRun.Fork.SourceRunID != source {
		t.Fatalf("fork record: %+v", forkRun)
	}
	inherited := adminClient.dispatchTool("fork_run", json.RawMessage(`{"runId":`+quote(source)+`}`))
	if inherited.IsError {
		t.Fatalf("input-inheriting fork_run: %+v", inherited)
	}
	var inheritedCreated struct {
		RunID string `json:"runId"`
	}
	if err := json.Unmarshal([]byte(inherited.Content[0].Text), &inheritedCreated); err != nil {
		t.Fatal(err)
	}
	inheritedRun, err := store.GetRun(inheritedCreated.RunID)
	if err != nil {
		t.Fatal(err)
	}
	sourceRun, err := store.GetRun(source)
	if err != nil {
		t.Fatal(err)
	}
	inheritedInput, _ := json.Marshal(inheritedRun.Input)
	sourceInput, _ := json.Marshal(sourceRun.Input)
	if string(inheritedInput) != string(sourceInput) {
		t.Fatalf("omitted input did not inherit source inputs: %s vs %s", inheritedInput, sourceInput)
	}
	started := adminClient.dispatchTool("start_persisted_run", json.RawMessage(`{"runId":`+quote(created.RunID)+`}`))
	if started.IsError {
		t.Fatalf("start_persisted_run: %+v", started)
	}
	if len(runner.started) != 1 || runner.started[0] != created.RunID {
		t.Fatalf("dormant run start duplicated or misdirected: %v", runner.started)
	}
	if again := adminClient.dispatchTool("start_persisted_run", json.RawMessage(`{"runId":`+quote(created.RunID)+`}`)); !again.IsError {
		t.Fatal("already started run accepted a second start")
	}

	compare := adminClient.dispatchTool("compare_runs", json.RawMessage(`{"runId":`+quote(source)+`,"otherRunId":`+quote(created.RunID)+`}`))
	if compare.IsError {
		t.Fatalf("compare_runs: %+v", compare)
	}
	var projection struct {
		Before struct {
			RunID string `json:"runId"`
			State string `json:"state"`
		} `json:"before"`
		After struct {
			RunID      string `json:"runId"`
			ForkedFrom string `json:"forkedFromRunId"`
		} `json:"after"`
		InputsChanged  bool `json:"inputsChanged"`
		PlanChanged    bool `json:"planChanged"`
		ResultsChanged bool `json:"resultsChanged"`
		ActivationRows []struct {
			NodeID string `json:"nodeId"`
		} `json:"activationRows"`
		ActivationTotal int               `json:"activationTotal"`
		References      map[string]string `json:"references"`
	}
	if err := json.Unmarshal([]byte(compare.Content[0].Text), &projection); err != nil {
		t.Fatalf("comparison projection decode %v: %s", err, compare.Content[0].Text)
	}
	if projection.Before.RunID != source || projection.After.RunID != created.RunID ||
		projection.After.ForkedFrom != source || !projection.InputsChanged || projection.PlanChanged {
		t.Fatalf("comparison projection: %s", compare.Content[0].Text)
	}
	if projection.ActivationTotal != len(projection.ActivationRows) || len(projection.ActivationRows) == 0 {
		t.Fatalf("activation rows: %s", compare.Content[0].Text)
	}
	for _, reference := range []string{"get_run", "get_activations", "get_attempts", "get_workflow_version"} {
		if !containsValue(projection.References, reference) {
			t.Fatalf("missing detail reference %q: %s", reference, compare.Content[0].Text)
		}
	}
	if strings.Contains(compare.Content[0].Text, "beforePlan") || strings.Contains(compare.Content[0].Text, "afterPlan") {
		t.Fatalf("comparison embedded plan documents: %s", compare.Content[0].Text)
	}

	if got := limitedClient.dispatchTool("compare_runs", json.RawMessage(`{"runId":`+quote(source)+`,"otherRunId":`+quote(created.RunID)+`}`)); !got.IsError {
		t.Fatal("run-scoped credential compared another run's history")
	}
	if got := limitedClient.dispatchTool("fork_run", json.RawMessage(`{"runId":`+quote(source)+`,"input":{}}`)); !got.IsError {
		t.Fatal("read-only run-scoped credential created a fork")
	}
}

func containsValue(values map[string]string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func quote(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func TestCompareRunsBoundsLargeHistories(t *testing.T) {
	payload := map[string]any{
		"before":        map[string]any{"id": "a", "state": "succeeded", "planDigest": "sha256:a", "input": map[string]any{"secret": "before"}, "output": map[string]any{"big": strings.Repeat("x", 4096)}},
		"after":         map[string]any{"id": "b", "state": "succeeded", "planDigest": "sha256:b", "input": map[string]any{"secret": "after"}, "output": map[string]any{"big": strings.Repeat("y", 4096)}},
		"beforePlan":    map[string]any{"large": strings.Repeat("p", 8192)},
		"afterPlan":     map[string]any{"large": strings.Repeat("q", 8192)},
		"inputsChanged": true, "planChanged": true, "resultsChanged": true,
		"beforeAccounting": map[string]any{"observed": 10, "estimated": 0, "unavailable": 1},
		"afterAccounting":  map[string]any{"observed": 4, "estimated": 0, "unavailable": 2},
	}
	rows := make([]map[string]any, 0, forkComparisonLimit+50)
	for i := 0; i < forkComparisonLimit+50; i++ {
		rows = append(rows, map[string]any{
			"scopePath": []string{""}, "nodeId": "work", "changed": true,
			"before": map[string]any{"id": "src-act", "state": "succeeded", "outputs": map[string]any{"leak": true}},
			"after":  nil,
		})
	}
	payload["activations"] = rows
	reused := make([]map[string]any, 0, forkComparisonLimit+1)
	for i := 0; i < forkComparisonLimit+1; i++ {
		reused = append(reused, map[string]any{"subjectId": "act", "payload": map[string]any{"sourceRunId": "a", "sourceActivationId": "src-act", "fingerprint": "sha256:" + strings.Repeat("0", 64)}})
	}
	payload["reusedOutputs"] = reused
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/runs/a/compare" || r.URL.Query().Get("other") != "b" {
			t.Errorf("comparison request: %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_, _ = w.Write(raw)
	}))
	defer coordinator.Close()
	s := &server{api: newAPIClient(coordinator.URL, "token")}
	got := s.dispatchTool("compare_runs", json.RawMessage(`{"runId":"a","otherRunId":"b"}`))
	if got.IsError {
		t.Fatalf("compare_runs: %+v", got)
	}
	text := got.Content[0].Text
	var projection struct {
		ActivationRows      []map[string]any `json:"activationRows"`
		ActivationTotal     int              `json:"activationTotal"`
		ActivationTruncated bool             `json:"activationRowsTruncated"`
		ReusedOutputs       []map[string]any `json:"reusedOutputs"`
		ReuseTruncated      bool             `json:"reusedOutputsTruncated"`
		BeforeAccounting    map[string]any   `json:"beforeAccounting"`
		AfterAccounting     map[string]any   `json:"afterAccounting"`
	}
	if err := json.Unmarshal([]byte(text), &projection); err != nil {
		t.Fatal(err)
	}
	if projection.ActivationTotal != forkComparisonLimit+50 || len(projection.ActivationRows) != forkComparisonLimit || !projection.ActivationTruncated {
		t.Fatalf("activation bounding: total=%d rows=%d truncated=%v", projection.ActivationTotal, len(projection.ActivationRows), projection.ActivationTruncated)
	}
	if len(projection.ReusedOutputs) != forkComparisonLimit || !projection.ReuseTruncated {
		t.Fatalf("reuse bounding: rows=%d truncated=%v", len(projection.ReusedOutputs), projection.ReuseTruncated)
	}
	if projection.BeforeAccounting["observed"] != float64(10) || projection.AfterAccounting["unavailable"] != float64(2) {
		t.Fatalf("accounting summaries dropped: %s", text)
	}
	for _, marker := range []string{"secret", "beforePlan", `"outputs"`, strings.Repeat("x", 64)} {
		if strings.Contains(text, marker) {
			t.Fatalf("comparison leaked %q", marker)
		}
	}
	for _, args := range []string{`{"runId":"a"}`, `{"otherRunId":"b"}`, `{}`} {
		if got := s.dispatchTool("compare_runs", json.RawMessage(args)); !got.IsError {
			t.Fatalf("accepted incomplete comparison arguments %s", args)
		}
	}
}
