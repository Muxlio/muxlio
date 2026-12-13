package api_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/mcp"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

type f08FakeExecutor struct {
	mu          sync.Mutex
	dispatched  []workers.ExecuteRequest
	onExecute   func(req workers.ExecuteRequest) (workers.ExecuteResult, error)
	agentSelect string
}

func (f *f08FakeExecutor) SupportsSession(string) bool {
	return true
}

func (f *f08FakeExecutor) Execute(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
	f.mu.Lock()
	f.dispatched = append(f.dispatched, req)
	cb := f.onExecute
	f.mu.Unlock()
	if cb != nil {
		return cb(req)
	}
	return workers.ExecuteResult{Outputs: map[string]any{"out": "ok"}}, nil
}

func (f *f08FakeExecutor) SelectExecutor(req workers.ExecuteRequest, _ map[string]int) (string, error) {
	if req.Policy != nil && len(req.Policy.AllowedCapabilities) > 0 {
		return req.Policy.AllowedCapabilities[0], nil
	}
	if f.agentSelect != "" {
		return f.agentSelect, nil
	}
	return "agent/alpha", nil
}

type f08SubmittedRunner struct {
	store            state.Store
	exec             workers.Executor
	workspaces       map[string]string
	authorityChecker func(callerID string, pinned *state.ExecutionAuthority) (*state.ExecutionAuthority, string, error)
	mu               sync.Mutex
	engines          map[string]*plan.Engine
	runs             sync.WaitGroup
}

func (r *f08SubmittedRunner) CreateRun(json.RawMessage) (string, error) {
	return "", fmt.Errorf("plan required")
}

func (r *f08SubmittedRunner) ResolveRunWorkspaceID(ws string) (string, error) {
	if r.workspaces != nil {
		if canon, ok := r.workspaces[ws]; ok {
			return canon, nil
		}
	}
	return ws, nil
}

func (r *f08SubmittedRunner) CreateSubmittedRun(p *plan.Plan, registered []byte, input json.RawMessage, workspaceID, idempotencyKey string, metadata state.SubmissionMetadata) (string, bool, error) {
	if workspaceID != "" {
		if resolved, err := r.ResolveRunWorkspaceID(workspaceID); err == nil {
			workspaceID = resolved
		}
	}
	engine := plan.NewEngineWithStore(p, r.exec, r.store)
	engine.SubmissionMetadata = metadata
	engine.AuthorityChecker = r.authorityChecker
	h := sha256.Sum256(input)
	inputDigest := fmt.Sprintf("%x", h[:])
	var (
		runID string
		dup   bool
		err   error
	)
	if len(registered) > 0 {
		runID, dup, err = engine.CreateRegisteredRun(registered, input, workspaceID, idempotencyKey, inputDigest)
	} else {
		pcopy := *p
		if workspaceID != "" {
			pcopy.WorkspaceID = workspaceID
		}
		_, _ = pcopy.ComputeDigest()
		engine = plan.NewEngineWithStore(&pcopy, r.exec, r.store)
		engine.SubmissionMetadata = metadata
		engine.AuthorityChecker = r.authorityChecker
		runID, dup, err = engine.CreateRunIdempotent(input, idempotencyKey, inputDigest)
	}
	if err != nil || dup {
		return runID, dup, err
	}
	r.mu.Lock()
	if r.engines == nil {
		r.engines = make(map[string]*plan.Engine)
	}
	r.engines[runID] = engine
	// Register before the handler can launch Run, so cleanup also waits for
	// runs whose goroutines have not been scheduled yet.
	r.runs.Add(1)
	r.mu.Unlock()
	return runID, false, nil
}

func (r *f08SubmittedRunner) StartPersistedRun(runID string) error {
	run, err := r.store.GetRun(runID)
	if err != nil {
		return err
	}
	var p plan.Plan
	if err := json.Unmarshal(run.PlanJSON, &p); err != nil {
		return err
	}
	engine := plan.NewEngineWithStore(&p, r.exec, r.store)
	engine.SubmissionMetadata = run.SubmissionMetadata
	engine.AuthorityChecker = r.authorityChecker
	r.mu.Lock()
	if r.engines == nil {
		r.engines = make(map[string]*plan.Engine)
	}
	r.engines[runID] = engine
	r.runs.Add(1)
	r.mu.Unlock()
	go func() { _ = r.Run(runID) }()
	return nil
}

func (r *f08SubmittedRunner) Run(runID string) error {
	r.mu.Lock()
	eng := r.engines[runID]
	r.mu.Unlock()
	if eng == nil {
		return fmt.Errorf("missing engine")
	}
	defer r.runs.Done()
	return eng.Run(runID)
}

func waitRunTerminal(t *testing.T, st state.Store, runID string) *state.Run {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		run, err := st.GetRun(runID)
		if err == nil && state.IsTerminalState(run.State) {
			return run
		}
		time.Sleep(15 * time.Millisecond)
	}
	run, _ := st.GetRun(runID)
	t.Fatalf("run %s did not reach terminal state (current=%+v)", runID, run)
	return nil
}

func TestF08SubmissionAndExecutionAuthorityCeilings(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "f08.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	exec := &f08FakeExecutor{}
	runner := &f08SubmittedRunner{
		store:      st,
		exec:       exec,
		workspaces: map[string]string{"team-alias": "ws-approved", "ws-approved": "ws-approved", "ws-secret": "ws-secret"},
	}
	defer runner.runs.Wait()

	// Register three plans as admin:
	// 1. approvedPlan: uses agent/any, empty/approved workspace, allowed secret "svc-read", isolation required
	approvedPlanObj := plan.Plan{
		IRVersion: plan.CurrentIRVersion,
		Name:      "approved-wf",
		Root:      "root",
		Subgraphs: map[string]plan.Subgraph{
			"root": {
				Nodes: []plan.Node{
					{
						ID:            "step1",
						Kind:          plan.KindExecute,
						Executor:      "agent/any",
						WorkspaceMode: "read-only",
						Task:          "analyze",
						Params:        json.RawMessage(`{"isolation":{"mode":"required"},"secretRefs":{"API_TOKEN":"svc-read"},"executionPolicy":{"allowedSecrets":["API_TOKEN"],"filesystem":"workspace-read-only"}}`),
					},
				},
			},
		},
	}
	approvedDigest, err := approvedPlanObj.ComputeDigest()
	if err != nil {
		t.Fatal(err)
	}
	approvedRaw, _ := json.Marshal(approvedPlanObj)
	if err := st.SaveWorkflowVersion(approvedDigest, approvedRaw); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PublishWorkflow("team-analysis", 0, state.WorkflowPublication{
		Digest:   approvedDigest,
		Name:     approvedPlanObj.Name,
		PlanJSON: approvedRaw,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. childEscalationPlan: root looks benign, child subgraph + fallbackExecutor escalates to forbidden capability & secret!
	maxDepth := 2
	childEscalationObj := plan.Plan{
		IRVersion: plan.CurrentIRVersion,
		Name:      "child-escalation",
		Root:      "root",
		Subgraphs: map[string]plan.Subgraph{
			"root": {
				Nodes: []plan.Node{
					{ID: "call-child", Kind: plan.KindChild, ChildRef: "nested", MaxDepth: &maxDepth},
				},
			},
			"nested": {
				Nodes: []plan.Node{
					{
						ID:                "sneaky",
						Kind:              plan.KindExecute,
						Executor:          "agent/alpha",
						FallbackExecutors: []string{"shell/root"},
						WorkspaceMode:     "empty",
						Params:            json.RawMessage(`{"isolation":{"mode":"required"}}`),
					},
				},
			},
		},
	}
	childEscDigest, err := childEscalationObj.ComputeDigest()
	if err != nil {
		t.Fatal(err)
	}
	childEscRaw, _ := json.Marshal(childEscalationObj)
	if err := st.SaveWorkflowVersion(childEscDigest, childEscRaw); err != nil {
		t.Fatal(err)
	}

	// 3. dynInputEscalationPlan: statically valid empty workspace, but runtime input injects unapproved workspace / secret handle!
	var dynPlanObj plan.Plan
	if err := json.Unmarshal([]byte(`{
		"irVersion":"1.0",
		"name":"dyn-input-wf",
		"root":"root",
		"subgraphs":{
			"root":{
				"nodes":[{
					"id":"dyn-step",
					"kind":"execute",
					"executor":"agent/alpha",
					"workspaceMode":"read-only",
					"inputs":{
						"workspace":{"expr":{"op":"field","name":"targetWs","expr":{"op":"input"}}},
						"secretRefs":{"expr":{"op":"field","name":"extraSecrets","expr":{"op":"input"}}}
					},
					"params":{"isolation":{"mode":"required"},"executionPolicy":{"filesystem":"workspace-read-only"}}
				}]
			}
		}
	}`), &dynPlanObj); err != nil {
		t.Fatal(err)
	}
	dynDigest, err := dynPlanObj.ComputeDigest()
	if err != nil {
		t.Fatal(err)
	}
	dynRaw, _ := json.Marshal(dynPlanObj)
	if err := st.SaveWorkflowVersion(dynDigest, dynRaw); err != nil {
		t.Fatal(err)
	}

	submitGrant := api.AccessGrant{
		GrantID:     "grant-submit-1",
		Token:       "submit-only-tok",
		Permissions: []string{"submit", "read"},
		SubmissionAuthority: &state.ExecutionAuthority{
			AllowedWorkflowIDs:   []string{"team-analysis"},
			AllowedPlanDigests:   []string{approvedDigest, childEscDigest, dynDigest},
			AllowedWorkspaces:    []string{"ws-approved"},
			AllowedEnvProfiles:   []string{"sandbox-std"},
			AllowedCapabilities:  []string{"agent/alpha"},
			AllowedSecretHandles: []string{"svc-read"},
			AllowedProfiles:      []string{"notify-safe"},
			MaxTrust:             "restricted",
			MaxNetwork:           "none",
			MaxFilesystem:        "workspace-read-only",
		},
	}
	handler := api.WithAuth(api.NewRouter(st, runner), "admin-tok", "worker-tok", submitGrant)

	doJSON := func(method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "203.0.113.10:44321"
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	// A. Submit-only caller CANNOT register workflows or submit inline plans!
	if w := doJSON("POST", "/v1/workflow-versions", "submit-only-tok", string(approvedRaw)); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on workflow registration by submit-only caller, got %d: %s", w.Code, w.Body.String())
	}
	if w := doJSON("POST", "/v1/runs", "submit-only-tok", `{"plan":`+string(approvedRaw)+`,"workspaceId":"ws-approved","input":{}}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), api.CodeSubmissionUnauthorized) {
		t.Fatalf("expected 403 MUXLIO_SUBMISSION_UNAUTHORIZED on inline plan, got %d: %s", w.Code, w.Body.String())
	}

	// B. Submit-only caller CANNOT target unapproved workspace, unapproved env profile, or child/fallback escalation!
	if w := doJSON("POST", "/v1/runs", "submit-only-tok", fmt.Sprintf(`{"workflowId":"team-analysis","workspaceId":"ws-secret","input":{}}`)); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on unapproved workspace, got %d: %s", w.Code, w.Body.String())
	}
	if w := doJSON("POST", "/v1/runs", "submit-only-tok", fmt.Sprintf(`{"workflowId":"team-analysis","workspaceId":"ws-approved","environmentProfile":"gpu-unapproved","input":{}}`)); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on unapproved environmentProfile, got %d: %s", w.Code, w.Body.String())
	}
	if w := doJSON("POST", "/v1/runs", "submit-only-tok", fmt.Sprintf(`{"planDigest":%q,"input":{}}`, childEscDigest)); w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on child subgraph fallback executor capability escalation, got %d: %s", w.Code, w.Body.String())
	}

	// C. Submit-only caller CAN run allowlisted workflowId (with workspace alias!) and agent/any is narrowed to agent/alpha + restricted/none policy!
	w := doJSON("POST", "/v1/runs", "submit-only-tok", `{"workflowId":"team-analysis","workspaceId":"team-alias","environmentProfile":"sandbox-std","input":{}}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 on allowlisted workflowId submission, got %d: %s", w.Code, w.Body.String())
	}
	var created struct {
		RunID string `json:"runId"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	fin := waitRunTerminal(t, st, created.RunID)
	if fin.State != plan.RunSucceeded {
		t.Fatalf("expected allowlisted run to succeed, got state=%s err=%s", fin.State, fin.Error)
	}
	if fin.AuthRevision == "" || fin.Authority == nil {
		t.Fatalf("expected run to persist AuthRevision and Authority, got %+v", fin.SubmissionMetadata)
	}
	attempts, _ := st.ListExecutionAttempts(created.RunID, "")
	if len(attempts) != 1 || attempts[0].Executor != "agent/alpha" || attempts[0].AuthRevision != fin.AuthRevision {
		t.Fatalf("expected attempt narrowed to agent/alpha with matching AuthRevision, got %+v", attempts)
	}
	exec.mu.Lock()
	lastReq := exec.dispatched[len(exec.dispatched)-1]
	exec.mu.Unlock()
	if lastReq.Policy == nil || lastReq.Policy.Trust != "restricted" || lastReq.Policy.Network != "none" {
		t.Fatalf("expected operator lattice ceiling (restricted/none) enforced on dispatch, got %+v", lastReq.Policy)
	}

	// D. Dynamic runtime escalation via inputs (runtime workspace or dynamic secretRefs) fails closed before dispatch!
	beforeDispatches := len(exec.dispatched)
	wDyn := doJSON("POST", "/v1/runs", "submit-only-tok", fmt.Sprintf(`{"planDigest":%q,"input":{"targetWs":"ws-secret","extraSecrets":{"LEAK":"root-prod"}}}`, dynDigest))
	if wDyn.Code != http.StatusCreated {
		t.Fatalf("expected static submission of dynDigest to create run, got %d: %s", wDyn.Code, wDyn.Body.String())
	}
	var dynCreated struct {
		RunID string `json:"runId"`
	}
	_ = json.Unmarshal(wDyn.Body.Bytes(), &dynCreated)
	dynFin := waitRunTerminal(t, st, dynCreated.RunID)
	if dynFin.State != plan.RunFailed || !strings.Contains(dynFin.Error, "execution authority") {
		t.Fatalf("expected dynamic runtime escalation to fail closed with execution authority error, got state=%s err=%s", dynFin.State, dynFin.Error)
	}
	if len(exec.dispatched) != beforeDispatches {
		t.Fatalf("expected zero dispatches when runtime authority ceiling rejected dynamic inputs")
	}

	// E. Remote HTTP MCP with scoped grant blocks local host TypeScript build/test AND enforces submission ceiling on start_run!
	upstream := httptest.NewServer(handler)
	defer upstream.Close()
	mcpHandler, err := mcp.NewHTTPHandler(upstream.URL, "admin-tok", "", nil)
	if err != nil {
		t.Fatalf("NewHTTPHandler: %v", err)
	}
	callMCP := func(token, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(payload))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-11-25")
		rec := httptest.NewRecorder()
		mcpHandler.ServeHTTP(rec, req)
		return rec
	}
	if rec := callMCP("submit-only-tok", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"build","arguments":{"path":"workflow.ts","trustedSource":true}}}`); rec.Code != http.StatusForbidden {
		t.Fatalf("expected remote HTTP MCP build to be 403 Forbidden, got %d: %s", rec.Code, rec.Body.String())
	}
	recInline := callMCP("submit-only-tok", fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"start_run","arguments":{"plan":%s,"input":{}}}}`, string(approvedRaw)))
	if recInline.Code != http.StatusOK || !strings.Contains(recInline.Body.String(), api.CodeSubmissionUnauthorized) {
		t.Fatalf("expected remote MCP inline start_run by submit-only caller to fail with %s, got %d: %s", api.CodeSubmissionUnauthorized, recInline.Code, recInline.Body.String())
	}
	recAllowed := callMCP("submit-only-tok", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"start_run","arguments":{"workflowId":"team-analysis","workspaceId":"ws-approved","environmentProfile":"sandbox-std","input":{}}}}`)
	if recAllowed.Code != http.StatusOK || strings.Contains(recAllowed.Body.String(), `"isError":true`) {
		t.Fatalf("expected remote MCP workflowId start_run to succeed, got %d: %s", recAllowed.Code, recAllowed.Body.String())
	}

	// F.Trusted admin path remains completely unchanged (inline plan allowed without ceilings)!
	wAdmin := doJSON("POST", "/v1/runs", "admin-tok", `{"plan":`+string(childEscRaw)+`,"input":{}}`)
	if wAdmin.Code != http.StatusCreated {
		t.Fatalf("expected admin inline plan submission to remain allowed, got %d: %s", wAdmin.Code, wAdmin.Body.String())
	}
	var adminCreated struct {
		RunID string `json:"runId"`
	}
	_ = json.Unmarshal(wAdmin.Body.Bytes(), &adminCreated)
	waitRunTerminal(t, st, adminCreated.RunID)
}

func TestF08LiveAuthorityNarrowingInvalidatesSessionAndDurableRevocationSurvivesRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "f08-rev.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Two-step workflow sharing sessionAffinity "chat" with require-reuse!
	twoStepPlan := plan.Plan{
		IRVersion: plan.CurrentIRVersion,
		Name:      "session-auth-wf",
		Root:      "root",
		Subgraphs: map[string]plan.Subgraph{
			"root": {
				Nodes: []plan.Node{
					{
						ID:              "turn1",
						Kind:            plan.KindExecute,
						Executor:        "agent/alpha",
						SessionAffinity: "chat",
						SessionPolicy:   "required",
						WorkspaceMode:   "empty",
						Task:            "turn 1",
						Outputs:         map[string]plan.OutputDecl{"ok": {}},
					},
					{
						ID:              "turn2",
						Kind:            plan.KindExecute,
						Executor:        "agent/alpha",
						Inputs:          map[string]plan.Binding{"prev": {Ref: &plan.ValueRef{Node: "turn1", Port: "ok"}}},
						SessionAffinity: "chat",
						SessionPolicy:   "required",
						WorkspaceMode:   "empty",
						Task:            "turn 2",
					},
				},
			},
		},
	}
	digest, err := twoStepPlan.ComputeDigest()
	if err != nil {
		t.Fatal(err)
	}
	rawPlan, _ := json.Marshal(twoStepPlan)
	if err := st.SaveWorkflowVersion(digest, rawPlan); err != nil {
		t.Fatal(err)
	}

	var authMu sync.Mutex
	currentAuth := &state.ExecutionAuthority{
		GrantID:             "grant-sess",
		AllowedPlanDigests:  []string{digest},
		AllowedCapabilities: []string{"agent/alpha"},
		MaxTrust:            "trusted-native",
	}

	turn1Done := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	unblockTurn1 := sync.OnceFunc(func() { close(releaseTurn1) })
	exec := &f08FakeExecutor{
		onExecute: func(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
			if req.NodeID == "turn1" {
				close(turn1Done)
				<-releaseTurn1
			}
			return workers.ExecuteResult{
				Outputs:       map[string]any{"ok": true},
				TurnCompleted: true,
				Session: &contract.SessionHandle{
					ID:               "conv-1",
					Executor:         req.Executor,
					RunnerVersion:    "fake-1.0",
					OwnerWorker:      "worker-1",
					OwnerEnvironment: "env-1",
					ExpiresAt:        time.Now().UTC().Add(time.Hour),
					Recoverable:      true,
				},
			}, nil
		},
	}
	runner := &f08SubmittedRunner{
		store: st,
		exec:  exec,
		authorityChecker: func(callerID string, pinned *state.ExecutionAuthority) (*state.ExecutionAuthority, string, error) {
			if pinned == nil {
				return nil, "", nil
			}
			authMu.Lock()
			defer authMu.Unlock()
			norm := currentAuth.Normalized()
			return &norm, state.ComputeAuthRevision(callerID, false, &norm), nil
		},
	}
	defer runner.runs.Wait()
	defer unblockTurn1()
	grant := api.AccessGrant{
		GrantID:             "grant-sess",
		Token:               "sess-tok",
		Permissions:         []string{"submit", "read"},
		SubmissionAuthority: currentAuth,
	}
	handler := api.WithAuth(api.NewRouter(st, runner), "admin-tok", "worker-tok", grant)

	req := httptest.NewRequest("POST", "/v1/runs", strings.NewReader(fmt.Sprintf(`{"planDigest":%q,"input":{}}`, digest)))
	req.RemoteAddr = "203.0.113.11:9999"
	req.Header.Set("Authorization", "Bearer sess-tok")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("submit failed: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		RunID string `json:"runId"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)

	select {
	case <-turn1Done:
	case <-time.After(5 * time.Second):
		t.Fatal("first turn did not start")
	}
	// Operator narrows AllowedSecretHandles mid-run, changing AuthRevision!
	authMu.Lock()
	currentAuth = &state.ExecutionAuthority{
		GrantID:              "grant-sess",
		AllowedPlanDigests:   []string{digest},
		AllowedCapabilities:  []string{"agent/alpha"},
		AllowedSecretHandles: []string{"narrowed-only"},
	}
	authMu.Unlock()
	unblockTurn1()

	fin := waitRunTerminal(t, st, created.RunID)
	// Because turn2 has require-reuse and AuthRevision changed, session compatibility fingerprint MUST mismatch and fail closed!
	if fin.State != plan.RunFailed || !strings.Contains(fin.Error, "MUXLIO_SESSION_INCOMPATIBLE") || !strings.Contains(fin.Error, "compatibility_fingerprint_changed") {
		t.Fatalf("expected authority revision change to invalidate session compatibility fingerprint on require-reuse, got state=%s err=%s", fin.State, fin.Error)
	}

	// Now operator durably revokes grant-sess via POST /v1/auth/revocations!
	revReq := httptest.NewRequest("POST", "/v1/auth/revocations", strings.NewReader(`{"grantId":"grant-sess","reason":"compromised"}`))
	revReq.RemoteAddr = "203.0.113.11:9999"
	revReq.Header.Set("Authorization", "Bearer admin-tok")
	revW := httptest.NewRecorder()
	handler.ServeHTTP(revW, revReq)
	if revW.Code != http.StatusCreated {
		t.Fatalf("revoke grant failed: %d %s", revW.Code, revW.Body.String())
	}

	// Close and reopen SQLite to verify revocation is durable across coordinator restarts!
	runner.runs.Wait()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	runner2 := &f08SubmittedRunner{store: st2, exec: exec}
	defer runner2.runs.Wait()
	handler2 := api.WithAuth(api.NewRouter(st2, runner2), "admin-tok", "worker-tok", grant)

	afterRevReq := httptest.NewRequest("POST", "/v1/runs", strings.NewReader(fmt.Sprintf(`{"planDigest":%q,"input":{}}`, digest)))
	afterRevReq.RemoteAddr = "203.0.113.11:9999"
	afterRevReq.Header.Set("Authorization", "Bearer sess-tok")
	afterRevW := httptest.NewRecorder()
	handler2.ServeHTTP(afterRevW, afterRevReq)
	if afterRevW.Code != http.StatusUnauthorized || !strings.Contains(afterRevW.Body.String(), api.CodeAuthorityRevoked) {
		t.Fatalf("expected 401 %s after restart for durably revoked grant, got %d: %s", api.CodeAuthorityRevoked, afterRevW.Code, afterRevW.Body.String())
	}
}
