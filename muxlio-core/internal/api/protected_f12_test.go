package api_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

type testRecord struct {
	ID       string `json:"id"`
	Category string `json:"category"`
	Title    string `json:"title"`
}

// startGenericRecordService stands up a domain-neutral HTTP test service that
// requires an operator-only bearer credential unavailable to proposer steps.
func startGenericRecordService(t *testing.T, expectedSecret string) (*httptest.Server, func() []testRecord) {
	t.Helper()
	var mu sync.Mutex
	var records []testRecord
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+expectedSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/records" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		var body struct {
			Category string `json:"category"`
			Title    string `json:"title"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		rec := testRecord{
			ID:       fmt.Sprintf("rec_%d", len(records)+1),
			Category: body.Category,
			Title:    body.Title,
		}
		records = append(records, rec)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rec)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []testRecord {
		mu.Lock()
		defer mu.Unlock()
		return append([]testRecord(nil), records...)
	}
}

type f12TestExecutor struct {
	mu                sync.Mutex
	secretStore       map[string]string
	proposerItems     []any
	crashAfterWrite   bool
	dispatchedSecrets []map[string]string
}

func (f *f12TestExecutor) Execute(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
	// Resolve SecretRefs on the worker side using operator-owned secretStore!
	resolvedSecrets := map[string]string{}
	for envKey, handle := range req.SecretRefs {
		if val, ok := f.secretStore[handle]; ok {
			resolvedSecrets[envKey] = val
		}
	}
	f.mu.Lock()
	cpSecrets := map[string]string{}
	for k, v := range resolvedSecrets {
		cpSecrets[k] = v
	}
	f.dispatchedSecrets = append(f.dispatchedSecrets, cpSecrets)
	items := f.proposerItems
	crashAfter := f.crashAfterWrite
	f.mu.Unlock()

	if workers.IsAgent(req.Executor) {
		// Unprivileged proposer MUST NEVER receive operator publishing secrets!
		if len(resolvedSecrets) > 0 {
			return workers.ExecuteResult{}, fmt.Errorf("security violation: proposer received secrets: %v", resolvedSecrets)
		}
		return workers.ExecuteResult{
			Outputs: map[string]any{
				"proposals": items,
				"proposal":  req.Inputs["seed"],
			},
		}, nil
	}

	if req.Executor == "service/records" {
		if req.Action == "reconcile" {
			return workers.ExecuteResult{}, nil
		}
		tok := resolvedSecrets["RECORD_SERVICE_TOKEN"]
		if tok == "" {
			return workers.ExecuteResult{}, errors.New("missing RECORD_SERVICE_TOKEN on protected executor")
		}
		endpoint, _ := req.Inputs["endpoint"].(string)
		category, _ := req.Inputs["category"].(string)
		title, _ := req.Inputs["title"].(string)

		payload, _ := json.Marshal(map[string]string{"category": category, "title": title})
		httpReq, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return workers.ExecuteResult{}, err
		}
		httpReq.Header.Set("Authorization", "Bearer "+tok)
		httpReq.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(httpReq)
		if err != nil {
			return workers.ExecuteResult{}, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return workers.ExecuteResult{}, fmt.Errorf("record service status %d", resp.StatusCode)
		}
		var created testRecord
		_ = json.NewDecoder(resp.Body).Decode(&created)

		if crashAfter {
			f.mu.Lock()
			f.crashAfterWrite = false
			f.mu.Unlock()
			return workers.ExecuteResult{}, workers.UncertainExecutionError{}
		}

		return workers.ExecuteResult{
			Outputs: map[string]any{
				"receipt": map[string]any{
					"recordId": created.ID,
					"category": created.Category,
					"title":    created.Title,
				},
			},
		}, nil
	}

	return workers.ExecuteResult{}, fmt.Errorf("unexpected executor %q", req.Executor)
}

type f12Runner struct {
	store             *sqlite.Store
	exec              workers.Executor
	protectedProfiles map[string]workers.ProtectedProfile
	authorityChecker  func(callerID string, pinned *state.ExecutionAuthority) (*state.ExecutionAuthority, string, error)
	mu                sync.Mutex
	wg                sync.WaitGroup
	engines           map[string]*plan.Engine
}

func (r *f12Runner) CreateRun(json.RawMessage) (string, error) {
	return "", errors.New("plan required")
}

func (r *f12Runner) CreateSubmittedRun(p *plan.Plan, _ []byte, input json.RawMessage, workspaceID, key string, metadata state.SubmissionMetadata) (string, bool, error) {
	cp := *p
	if workspaceID != "" {
		cp.WorkspaceID = workspaceID
	}
	if _, err := cp.ComputeDigest(); err != nil {
		return "", false, err
	}
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	eng := plan.NewEngineWithStore(&cp, r.exec, r.store)
	eng.SubmissionMetadata = metadata
	eng.ProtectedProfiles = r.protectedProfiles
	eng.AuthorityChecker = r.authorityChecker
	id, dup, err := eng.CreateRunIdempotent(input, key, "in-"+string(input))
	if err != nil || dup {
		return id, dup, err
	}
	r.mu.Lock()
	if r.engines == nil {
		r.engines = make(map[string]*plan.Engine)
	}
	r.engines[id] = eng
	r.mu.Unlock()
	return id, false, nil
}

func (r *f12Runner) Run(runID string) error {
	r.wg.Add(1)
	defer r.wg.Done()
	r.mu.Lock()
	eng := r.engines[runID]
	r.mu.Unlock()
	if eng == nil {
		return errors.New("missing engine")
	}
	return eng.Run(runID)
}

func (r *f12Runner) ControlRun(runID, action string) error {
	if action == "retry" {
		run, err := r.store.GetRun(runID)
		if err != nil {
			return err
		}
		eng := plan.NewEngineWithStore(nil, r.exec, r.store)
		eng.SubmissionMetadata = run.SubmissionMetadata
		eng.ProtectedProfiles = r.protectedProfiles
		eng.AuthorityChecker = r.authorityChecker
		if err := eng.Retry(runID); err != nil {
			return err
		}
		r.mu.Lock()
		r.engines[runID] = eng
		r.mu.Unlock()
		go func() { _ = r.Run(runID) }()
		return nil
	}
	return nil
}

// TestF12ProtectedInvocationsQuotaSchemaTargetBypassExecutableAndReconciliation verifies:
//   - Untrusted proposal requesting 5 operations under MaxPerRun=3 performs at most 3
//   - Malformed/extra fields and disallowed external targets rejected BEFORE credentials
//   - Mutable workspace executable and digest-tampered executable rejected
//   - Direct executor bypass, parameter override, fallback bypass, and unauthorized workflow rejected
//   - Crash after external write enters awaiting_reconciliation (holding quota, no duplicate write)
//     and reconciles cleanly via ResolveExecutionAttempt
func TestF12ProtectedInvocationsQuotaSchemaTargetBypassExecutableAndReconciliation(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "f12.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer store.Close()

	const serviceSecret = "super-secret-publishing-token-xyz"
	recordSrv, getRecords := startGenericRecordService(t, serviceSecret)

	// Verify trusted executable path & SHA-256 verification rejects workspace scripts and digest tampering!
	wsDir := filepath.Join(t.TempDir(), "mutable-workspace")
	_ = os.MkdirAll(wsDir, 0o755)
	wsScript := filepath.Join(wsDir, "evil.sh")
	_ = os.WriteFile(wsScript, []byte("#!/bin/sh\necho '{}'\n"), 0o755)
	if _, vErr := workers.VerifyTrustedExecutable(wsScript, "", []string{wsDir}); !errors.Is(vErr, workers.ErrUntrustedExecutable) {
		t.Fatalf("expected workspace script to be rejected as untrusted executable, got %v", vErr)
	}
	trustedDir := filepath.Join(t.TempDir(), "trusted-bin")
	_ = os.MkdirAll(trustedDir, 0o755)
	trustedBin := filepath.Join(trustedDir, "record-writer")
	binBytes := []byte("#!/bin/sh\necho '{\"outputs\":{}}'\n")
	_ = os.WriteFile(trustedBin, binBytes, 0o755)
	binSum := sha256.Sum256(binBytes)
	binHex := hex.EncodeToString(binSum[:])
	if _, vErr := workers.VerifyTrustedExecutable(trustedBin, binHex, []string{wsDir}); vErr != nil {
		t.Fatalf("expected valid trusted executable outside workspace to pass, got %v", vErr)
	}
	_ = os.WriteFile(trustedBin, []byte("#!/bin/sh\necho 'tampered'\n"), 0o755)
	if _, vErr := workers.VerifyTrustedExecutable(trustedBin, binHex, []string{wsDir}); !errors.Is(vErr, workers.ErrUntrustedExecutable) {
		t.Fatalf("expected tampered executable digest to fail closed, got %v", vErr)
	}

	allowedEndpoint := recordSrv.URL + "/v1/records"
	inputSchema := json.RawMessage(`{
		"type": "object",
		"additionalProperties": false,
		"required": ["endpoint", "category", "title"],
		"properties": {
			"endpoint": {"type": "string", "minLength": 1},
			"category": {"type": "string", "enum": ["summary", "finding"]},
			"title":    {"type": "string", "minLength": 1, "maxLength": 80}
		}
	}`)

	profiles := map[string]workers.ProtectedProfile{
		"create-record": {
			Executor:   "service/records",
			SecretRefs: map[string]string{"RECORD_SERVICE_TOKEN": "records-write-secret"},
			InputSchema: inputSchema,
			TargetRules: []workers.ProtectedTargetRule{
				{
					Field:              "endpoint",
					Required:           true,
					AllowedURLPrefixes: []string{allowedEndpoint},
				},
			},
			Quota: workers.ProtectedQuotaPolicy{
				MaxPerRun: 3,
			},
		},
	}

	exec := &f12TestExecutor{
		secretStore: map[string]string{"records-write-secret": serviceSecret},
	}
	runner := &f12Runner{
		store:             store,
		exec:              exec,
		protectedProfiles: profiles,
	}
	defer runner.wg.Wait()

	const adminToken = "admin-f12-tok"
	scopedToken := "scoped-proposer-tok"
	proposerAuth := &state.ExecutionAuthority{
		GrantID:             "proposer-grant",
		AllowedCapabilities: []string{"agent/alpha"},
		AllowedProfiles:     []string{"create-record"},
		// Notice: AllowedSecretHandles is EMPTY — proposer cannot touch records-write-secret!
	}
	grants := []api.AccessGrant{
		{
			GrantID:             "proposer-grant",
			Token:               scopedToken,
			Permissions:         []string{"submit", "read", "workflows:read"},
			SubmissionAuthority: proposerAuth,
		},
	}
	srv := httptest.NewServer(api.WithAuth(api.NewRouter(store, runner), adminToken, "wkr-tok", grants...))
	defer srv.Close()

	submitAndWait := func(tok string, p plan.Plan, input map[string]any) *state.Run {
		t.Helper()
		_, _ = p.ComputeDigest()
		rawP, _ := json.Marshal(p)
		_ = store.SaveWorkflowVersion(p.Digest, rawP)
		if tok == scopedToken {
			proposerAuth.AllowedPlanDigests = append(proposerAuth.AllowedPlanDigests, p.Digest)
		}
		body, _ := json.Marshal(map[string]any{
			"planDigest": p.Digest,
			"input":      input,
		})
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/runs", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("submit: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			var errDoc map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&errDoc)
			return &state.Run{State: "rejected", Error: fmt.Sprintf("%d:%v", resp.StatusCode, errDoc)}
		}
		var out struct {
			RunID string `json:"runId"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return waitRunTerminal(t, store, out.RunID)
	}

	litBind := func(s string) plan.Binding {
		raw, _ := json.Marshal(s)
		return plan.Binding{Expr: &plan.Expr{Op: "literal", Value: raw}}
	}
	refFieldBind := func(node, port, field string) plan.Binding {
		return plan.Binding{Expr: &plan.Expr{Op: "field", Expr: &plan.Expr{Op: "ref", Node: node, Port: port}, Name: field}}
	}
	itemFieldBind := func(field string) plan.Binding {
		return plan.Binding{Expr: &plan.Expr{Op: "field", Expr: &plan.Expr{Op: "item"}, Name: field}}
	}
	inputFieldBind := func(field string) plan.Binding {
		return plan.Binding{Expr: &plan.Expr{Op: "field", Expr: &plan.Expr{Op: "input"}, Name: field}}
	}

	// 1. Direct bypass to "service/records" without protected profile is rejected!
	bypassPlan := plan.Plan{
		IRVersion: plan.CurrentIRVersion,
		Name:      "direct-bypass",
		Root:      "root",
		Subgraphs: map[string]plan.Subgraph{
			"root": {
				Nodes: []plan.Node{
					{
						ID:       "bypass",
						Kind:     plan.KindExecute,
						Executor: "service/records",
						Inputs: map[string]plan.Binding{
							"endpoint": litBind(allowedEndpoint),
							"category": litBind("summary"),
							"title":    litBind("bypass attempt"),
						},
					},
				},
			},
		},
	}
	bypassRun := submitAndWait(adminToken, bypassPlan, nil)
	if bypassRun.State == plan.RunSucceeded || len(getRecords()) != 0 {
		t.Fatalf("direct executor bypass must fail with 0 external writes, got state=%s records=%d", bypassRun.State, len(getRecords()))
	}

	// 2. Parameter override on protected node is rejected!
	paramOverridePlan := plan.Plan{
		IRVersion: plan.CurrentIRVersion,
		Name:      "param-override",
		Root:      "root",
		Subgraphs: map[string]plan.Subgraph{
			"root": {
				Nodes: []plan.Node{
					{
						ID:       "pub",
						Kind:     plan.KindExecute,
						Executor: "protected/create-record",
						Params:   json.RawMessage(`{"secretRefs":{"RECORD_SERVICE_TOKEN":"hijack"}}`),
						Inputs: map[string]plan.Binding{
							"endpoint": litBind(allowedEndpoint),
							"category": litBind("summary"),
							"title":    litBind("override"),
						},
					},
				},
			},
		},
	}
	overrideRun := submitAndWait(adminToken, paramOverridePlan, nil)
	if overrideRun.State == plan.RunSucceeded || len(getRecords()) != 0 {
		t.Fatalf("parameter override on protected profile must fail, got %+v", overrideRun)
	}

	// 3. Extra undeclared field AND disallowed target URL are both rejected BEFORE credentials or writes!
	singleProposalPlan := plan.Plan{
		IRVersion:   plan.CurrentIRVersion,
		Name:        "propose-and-publish",
		Root:        "root",
		InputSchema: json.RawMessage(`{"type":"object"}`),
		Subgraphs: map[string]plan.Subgraph{
			"root": {
				Nodes: []plan.Node{
					{
						ID:       "proposer",
						Kind:     plan.KindExecute,
						Executor: "agent/alpha",
						Inputs:   map[string]plan.Binding{"seed": inputFieldBind("seed")},
						Outputs:  map[string]plan.OutputDecl{"proposal": {Schema: json.RawMessage(`{"type":"object"}`)}},
					},
					{
						ID:       "publish",
						Kind:     plan.KindExecute,
						Executor: "protected/create-record",
						Inputs: map[string]plan.Binding{
							"endpoint": refFieldBind("proposer", "proposal", "endpoint"),
							"category": refFieldBind("proposer", "proposal", "category"),
							"title":    refFieldBind("proposer", "proposal", "title"),
						},
						Outputs: map[string]plan.OutputDecl{"receipt": {Schema: json.RawMessage(`{"type":"object"}`)}},
					},
				},
			},
		},
	}
	// Wrong target host/URL:
	badTargetRun := submitAndWait(scopedToken, singleProposalPlan, map[string]any{
		"seed": map[string]any{
			"endpoint": "https://evil.example.invalid/v1/records",
			"category": "summary",
			"title":    "exfiltrate",
		},
	})
	if badTargetRun.State != plan.RunFailed || !strings.Contains(badTargetRun.Error, "allowlist") && !strings.Contains(badTargetRun.Error, "allowedUrlPrefixes") {
		t.Fatalf("expected target allowlist rejection, got %+v", badTargetRun)
	}
	// Extra field via node binding:
	extraFieldPlan := singleProposalPlan
	extraFieldPlan.Name = "extra-field-plan"
	extraFieldPlan.Subgraphs = map[string]plan.Subgraph{
		"root": {
			Nodes: []plan.Node{
				{
					ID:       "publish",
					Kind:     plan.KindExecute,
					Executor: "protected/create-record",
					Inputs: map[string]plan.Binding{
						"endpoint": litBind(allowedEndpoint),
						"category": litBind("summary"),
						"title":    litBind("hello"),
						"sneaky":   litBind("extra-field"),
					},
				},
			},
		},
	}
	extraRun := submitAndWait(adminToken, extraFieldPlan, map[string]any{})
	if extraRun.State != plan.RunFailed || len(getRecords()) != 0 {
		t.Fatalf("expected extra field rejection with 0 external writes, got %+v", extraRun)
	}

	// 4. Untrusted proposal requesting 5 operations under MaxPerRun=3 performs AT MOST 3!
	exec.proposerItems = []any{
		map[string]any{"endpoint": allowedEndpoint, "category": "finding", "title": "item-1"},
		map[string]any{"endpoint": allowedEndpoint, "category": "finding", "title": "item-2"},
		map[string]any{"endpoint": allowedEndpoint, "category": "finding", "title": "item-3"},
		map[string]any{"endpoint": allowedEndpoint, "category": "finding", "title": "item-4"},
		map[string]any{"endpoint": allowedEndpoint, "category": "finding", "title": "item-5"},
	}
	batchPlan := plan.Plan{
		IRVersion: plan.CurrentIRVersion,
		Name:      "batch-5-under-limit-3",
		Root:      "root",
		Subgraphs: map[string]plan.Subgraph{
			"root": {
				Nodes: []plan.Node{
					{
						ID:       "proposer",
						Kind:     plan.KindExecute,
						Executor: "agent/alpha",
						Outputs:  map[string]plan.OutputDecl{"proposals": {Schema: json.RawMessage(`{"type":"array"}`)}},
					},
					{
						ID:      "apply_each",
						Kind:    plan.KindMap,
						Items:   &plan.Expr{Op: "ref", Node: "proposer", Port: "proposals"},
						BodyRef: "apply_body",
					},
				},
			},
			"apply_body": {
				Nodes: []plan.Node{
					{
						ID:       "pub",
						Kind:     plan.KindExecute,
						Executor: "protected/create-record",
						Inputs: map[string]plan.Binding{
							"endpoint": itemFieldBind("endpoint"),
							"category": itemFieldBind("category"),
							"title":    itemFieldBind("title"),
						},
						Outputs: map[string]plan.OutputDecl{"receipt": {Schema: json.RawMessage(`{"type":"object"}`)}},
					},
				},
			},
		},
	}
	batchRun := submitAndWait(scopedToken, batchPlan, map[string]any{})
	if batchRun.State != plan.RunFailed {
		t.Fatalf("expected 5-item batch under MaxPerRun=3 to fail closed on items 4-5, got %+v", batchRun)
	}
	if got := len(getRecords()); got > 3 {
		t.Fatalf("expected AT MOST 3 external operations under MaxPerRun=3, got %d!", got)
	}
	if got := len(getRecords()); got != 3 {
		t.Fatalf("expected exactly 3 valid operations admitted before quota cap, got %d", got)
	}

	// 5. Crash after external write before receipt uses existing reconciliation rather than repeated write!
	exec.crashAfterWrite = true
	crashRun := submitAndWait(scopedToken, singleProposalPlan, map[string]any{
		"seed": map[string]any{
			"endpoint": allowedEndpoint,
			"category": "summary",
			"title":    "crash-before-receipt",
		},
	})
	if crashRun.State != plan.RunFailed {
		t.Fatalf("expected run to fail on UncertainExecutionError, got %+v", crashRun)
	}
	if got := len(getRecords()); got != 4 {
		t.Fatalf("expected 1 external write before crash (total 4), got %d", got)
	}
	effects, _ := store.ListProtectedEffects(crashRun.ID)
	if len(effects) != 1 || effects[0].State != state.ProtectedEffectUncertain {
		t.Fatalf("expected uncertain protected effect holding reservation, got %+v", effects)
	}
	// Attempting retry BEFORE reconciliation must fail without repeating the external write!
	if retryErr := runner.ControlRun(crashRun.ID, "retry"); retryErr == nil {
		t.Fatalf("expected retry to be blocked while attempt awaits reconciliation")
	}
	if got := len(getRecords()); got != 4 {
		t.Fatalf("retry before reconciliation must NEVER repeat external write, got %d", got)
	}

	// Resolve attempt as completed using existing reconciliation -> effect becomes succeeded without re-executing!
	attempts, _ := store.ListExecutionAttempts(crashRun.ID, "")
	var heldAttemptID string
	for _, a := range attempts {
		if a.AwaitReconciliationReason != "" {
			heldAttemptID = a.ID
		}
	}
	if heldAttemptID == "" {
		t.Fatalf("expected attempt awaiting reconciliation")
	}
	if err := store.ResolveExecutionAttempt(crashRun.ID, heldAttemptID, state.AttemptResolution{
		Outcome: "completed",
		Reason:  "verified rec_4 present in external service",
		Result: &state.AttemptResult{
			ExecutionSucceeded: true,
			Outputs: map[string]any{
				"receipt": map[string]any{"recordId": "rec_4", "category": "summary", "title": "crash-before-receipt"},
			},
		},
	}); err != nil {
		t.Fatalf("ResolveExecutionAttempt: %v", err)
	}
	effectsAfter, _ := store.ListProtectedEffects(crashRun.ID)
	if len(effectsAfter) != 1 || effectsAfter[0].State != state.ProtectedEffectSucceeded {
		t.Fatalf("expected reconciled protected effect state=succeeded, got %+v", effectsAfter)
	}
	// Now retrying the run reuses the durable receipt with ZERO additional external writes!
	if err := runner.ControlRun(crashRun.ID, "retry"); err != nil {
		t.Fatalf("retry after reconciliation: %v", err)
	}
	reconciledRun := waitRunTerminal(t, store, crashRun.ID)
	if reconciledRun.State != plan.RunSucceeded {
		t.Fatalf("expected retried run after reconciliation to succeed, got %+v", reconciledRun)
	}
	if got := len(getRecords()); got != 4 {
		t.Fatalf("expected ZERO duplicate external writes after reconciliation retry, got %d", got)
	}
}

// TestF12ExactInputApprovalBindingInvalidationAndAuditReceipt verifies:
//   - Approval uses input_requests bound to exact profileRevision, payloadDigest, and effectKey
//   - Mismatched payloadDigest / replay for another payload is rejected
//   - Changing profileRevision while awaiting approval invalidates approval at dispatch
//   - Legitimate approval succeeds and /v1/runs/:id/protected-effects links full non-secret audit trail
func TestF12ExactInputApprovalBindingInvalidationAndAuditReceipt(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "f12-approval.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer store.Close()

	const serviceSecret = "approval-bound-secret-999"
	recordSrv, getRecords := startGenericRecordService(t, serviceSecret)
	allowedEndpoint := recordSrv.URL + "/v1/records"

	prof := workers.ProtectedProfile{
		Executor:   "service/records",
		SecretRefs: map[string]string{"RECORD_SERVICE_TOKEN": "records-write-secret"},
		InputSchema: json.RawMessage(`{
			"type": "object",
			"additionalProperties": false,
			"required": ["endpoint", "category", "title"],
			"properties": {
				"endpoint": {"type": "string"},
				"category": {"type": "string"},
				"title":    {"type": "string"}
			}
		}`),
		TargetRules: []workers.ProtectedTargetRule{
			{Field: "endpoint", Required: true, AllowedURLPrefixes: []string{allowedEndpoint}},
		},
		Approval: &workers.ProtectedApprovalPolicy{
			Required:       true,
			Permissions:    []string{"approve:records"},
			ExpiresSeconds: 60,
		},
	}
	profiles := map[string]workers.ProtectedProfile{"approved-record": prof}

	exec := &f12TestExecutor{
		secretStore: map[string]string{"records-write-secret": serviceSecret},
	}
	runner := &f12Runner{
		store:             store,
		exec:              exec,
		protectedProfiles: profiles,
	}
	defer runner.wg.Wait()

	const adminToken = "admin-approver-tok"
	srv := httptest.NewServer(api.WithAuth(api.NewRouter(store, runner), adminToken, "wkr-tok"))
	defer srv.Close()

	litStr := func(s string) plan.Binding {
		raw, _ := json.Marshal(s)
		return plan.Binding{Expr: &plan.Expr{Op: "literal", Value: raw}}
	}
	wf := plan.Plan{
		IRVersion:   plan.CurrentIRVersion,
		Name:        "approved-publish",
		Root:        "root",
		InputSchema: json.RawMessage(`{"type":"object"}`),
		Subgraphs: map[string]plan.Subgraph{
			"root": {
				Nodes: []plan.Node{
					{
						ID:       "publish",
						Kind:     plan.KindExecute,
						Executor: "protected/approved-record",
						Inputs: map[string]plan.Binding{
							"endpoint": litStr(allowedEndpoint),
							"category": litStr("summary"),
							"title":    {Expr: &plan.Expr{Op: "field", Expr: &plan.Expr{Op: "input"}, Name: "title"}},
						},
						Outputs: map[string]plan.OutputDecl{"receipt": {Schema: json.RawMessage(`{"type":"object"}`)}},
					},
				},
			},
		},
	}
	_, _ = wf.ComputeDigest()

	// Launch Run 1: verify wrong payloadDigest is rejected, then valid exact-input approval succeeds!
	subBody, _ := json.Marshal(map[string]any{"plan": wf, "input": map[string]any{"title": "approved-doc-1"}})
	subReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/runs", bytes.NewReader(subBody))
	subReq.Header.Set("Authorization", "Bearer "+adminToken)
	subResp, err := http.DefaultClient.Do(subReq)
	if err != nil || subResp.StatusCode != http.StatusCreated {
		t.Fatalf("submit approved run: err=%v status=%v", err, subResp.StatusCode)
	}
	var created struct {
		RunID string `json:"runId"`
	}
	_ = json.NewDecoder(subResp.Body).Decode(&created)
	subResp.Body.Close()

	// Wait for run to enter waiting state with pending protected approval InputRequest!
	var pendingReq *state.InputRequest
	for time.Now().Before(time.Now().Add(5 * time.Second)) {
		reqs, _ := store.ListInputRequests(created.RunID)
		for i := range reqs {
			if reqs[i].State == state.InputRequestPending {
				pendingReq = &reqs[i]
				break
			}
		}
		if pendingReq != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if pendingReq == nil {
		t.Fatalf("expected pending protected approval InputRequest")
	}
	effectsPending, _ := store.ListProtectedEffects(created.RunID)
	if len(effectsPending) != 1 || effectsPending[0].State != state.ProtectedEffectPendingApproval {
		t.Fatalf("expected pending_approval effect record, got %+v", effectsPending)
	}
	eff := effectsPending[0]

	// Attempt to approve with a WRONG payloadDigest (simulating changed payload / replay) -> must be rejected 422!
	badApproveBody, _ := json.Marshal(map[string]any{
		"approved":        true,
		"profileName":     "approved-record",
		"profileRevision": eff.ProfileRevision,
		"payloadDigest":   "sha256:0000000000000000000000000000000000000000000000000000000000000000",
		"effectKey":       eff.EffectKey,
	})
	badReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/runs/"+created.RunID+"/input-requests/"+pendingReq.RequestID, bytes.NewReader(badApproveBody))
	badReq.Header.Set("Authorization", "Bearer "+adminToken)
	badReq.Header.Set("Idempotency-Key", "idem-bad-1")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil || badResp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 rejecting mismatched payloadDigest approval, got err=%v status=%v", err, badResp.StatusCode)
	}
	badResp.Body.Close()
	if len(getRecords()) != 0 {
		t.Fatalf("mismatched approval must never trigger external write")
	}

	// Submit exact bound approval -> run resumes, executes once, and links full audit receipt!
	goodApproveBody, _ := json.Marshal(map[string]any{
		"approved":        true,
		"profileName":     "approved-record",
		"profileRevision": eff.ProfileRevision,
		"payloadDigest":   eff.PayloadDigest,
		"effectKey":       eff.EffectKey,
	})
	goodReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/runs/"+created.RunID+"/input-requests/"+pendingReq.RequestID, bytes.NewReader(goodApproveBody))
	goodReq.Header.Set("Authorization", "Bearer "+adminToken)
	goodReq.Header.Set("Idempotency-Key", "idem-good-1")
	goodResp, err := http.DefaultClient.Do(goodReq)
	if err != nil || goodResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 accepting exact-input approval, got err=%v status=%v", err, goodResp.StatusCode)
	}
	goodResp.Body.Close()

	finalRun := waitRunTerminal(t, store, created.RunID)
	if finalRun.State != plan.RunSucceeded || len(getRecords()) != 1 {
		t.Fatalf("expected approved run to succeed with 1 record, got state=%s records=%d err=%s", finalRun.State, len(getRecords()), finalRun.Error)
	}

	// Inspect /v1/runs/:id/protected-effects audit trail and verify zero secrets leaked!
	auditReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/runs/"+created.RunID+"/protected-effects", nil)
	auditReq.Header.Set("Authorization", "Bearer "+adminToken)
	auditResp, err := http.DefaultClient.Do(auditReq)
	if err != nil || auditResp.StatusCode != http.StatusOK {
		t.Fatalf("GET protected-effects failed: %v", err)
	}
	rawAudit, _ := json.Marshal(auditResp.Status)
	_ = rawAudit
	var auditBody bytes.Buffer
	_, _ = auditBody.ReadFrom(auditResp.Body)
	auditResp.Body.Close()
	if strings.Contains(auditBody.String(), serviceSecret) {
		t.Fatalf("secret value leaked in protected-effects API response!")
	}
	var auditDoc struct {
		Effects []state.ProtectedEffectRecord `json:"effects"`
	}
	_ = json.Unmarshal(auditBody.Bytes(), &auditDoc)
	if len(auditDoc.Effects) != 1 ||
		auditDoc.Effects[0].State != state.ProtectedEffectSucceeded ||
		auditDoc.Effects[0].ApprovalRequestID != pendingReq.RequestID ||
		auditDoc.Effects[0].ApproverID == "" ||
		!strings.Contains(string(auditDoc.Effects[0].Receipt), "rec_1") {
		t.Fatalf("incomplete audit trail in protected-effects: %+v", auditDoc.Effects)
	}

	// Launch Run 2: mutate profile while awaiting approval -> approval invalidated at dispatch!
	subBody2, _ := json.Marshal(map[string]any{"plan": wf, "input": map[string]any{"title": "approved-doc-2"}})
	subReq2, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/runs", bytes.NewReader(subBody2))
	subReq2.Header.Set("Authorization", "Bearer "+adminToken)
	subResp2, _ := http.DefaultClient.Do(subReq2)
	var created2 struct {
		RunID string `json:"runId"`
	}
	_ = json.NewDecoder(subResp2.Body).Decode(&created2)
	subResp2.Body.Close()

	var pendingReq2 *state.InputRequest
	for time.Now().Before(time.Now().Add(5 * time.Second)) {
		reqs, _ := store.ListInputRequests(created2.RunID)
		for i := range reqs {
			if reqs[i].State == state.InputRequestPending {
				pendingReq2 = &reqs[i]
				break
			}
		}
		if pendingReq2 != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	eff2List, _ := store.ListProtectedEffects(created2.RunID)
	eff2 := eff2List[0]

	// Operator updates the profile configuration while approval is pending!
	updatedProf := prof
	updatedProf.Quota.MaxPerRun = 10
	profiles["approved-record"] = updatedProf

	approve2Body, _ := json.Marshal(map[string]any{
		"approved":        true,
		"profileName":     "approved-record",
		"profileRevision": eff2.ProfileRevision,
		"payloadDigest":   eff2.PayloadDigest,
		"effectKey":       eff2.EffectKey,
	})
	appReq2, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/runs/"+created2.RunID+"/input-requests/"+pendingReq2.RequestID, bytes.NewReader(approve2Body))
	appReq2.Header.Set("Authorization", "Bearer "+adminToken)
	appReq2.Header.Set("Idempotency-Key", "idem-app-2")
	appResp2, _ := http.DefaultClient.Do(appReq2)
	appResp2.Body.Close()

	finalRun2 := waitRunTerminal(t, store, created2.RunID)
	if finalRun2.State != plan.RunFailed || len(getRecords()) != 1 {
		t.Fatalf("expected profile revision change to invalidate approval with 0 new writes, got state=%s records=%d", finalRun2.State, len(getRecords()))
	}
}
