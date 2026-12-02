package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func doJSONReq(t *testing.T, url, method, path, token string, body any) (int, map[string]any, string) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(resp.Body)
	var parsed map[string]any
	_ = json.Unmarshal(rawResp, &parsed)
	return resp.StatusCode, parsed, string(rawResp)
}

func TestF07SingleUseBootstrapRecoveryImpersonationAndRestartDurableRevocation(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "f07.db")
	store, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	coord := api.NewCoordinator(store)
	adminToken := "admin-f07-secret"
	clusterWorkerToken := "legacy-cluster-worker-secret"

	srv := httptest.NewServer(api.WithAuth(
		api.NewRouter(store, nil, api.NewWorkerProtocolHandler(coord)),
		adminToken,
		clusterWorkerToken,
	))
	defer srv.Close()

	// 1. Issue single-use bootstrap token for worker "w-scoped-1".
	status, issued, rawIssued := doJSONReq(t, srv.URL, http.MethodPost, "/v1/workers/enroll", adminToken, map[string]any{
		"workerId":            "w-scoped-1",
		"bootstrapTtlSeconds": 300,
		"authority": map[string]any{
			"maxCapacity":          2,
			"allowedCapabilities":  []string{"echo"},
			"approvedLabels":       map[string]string{"tier": "standard"},
			"allowedWorkspaces":    []string{"project-a"},
			"allowedSecretHandles": []string{"allowed-handle"},
			"supervisorIsolation":  "trusted-sandbox-only",
		},
	})
	if status != http.StatusCreated {
		t.Fatalf("expected 201 on enroll issue, got %d: %s", status, rawIssued)
	}
	bootstrapToken, _ := issued["bootstrapToken"].(string)
	if !strings.HasPrefix(bootstrapToken, "muxlio_wboot_") {
		t.Fatalf("unexpected bootstrap token format: %q", bootstrapToken)
	}

	// Duplicate enrollment without replaceExisting fails with 409.
	dupStatus, dupBody, _ := doJSONReq(t, srv.URL, http.MethodPost, "/v1/workers/enroll", adminToken, map[string]any{
		"workerId":  "w-scoped-1",
		"authority": map[string]any{"maxCapacity": 1, "allowedCapabilities": []string{"echo"}},
	})
	if dupStatus != http.StatusConflict || dupBody["code"] != api.CodeEnrollmentConflict {
		t.Fatalf("expected 409 %s on duplicate enrollment, got %d %+v", api.CodeEnrollmentConflict, dupStatus, dupBody)
	}

	// Wrong workerId during redeem is denied.
	badRedeemStatus, _, _ := doJSONReq(t, srv.URL, http.MethodPost, "/v1/workers/enroll/redeem", bootstrapToken, map[string]any{
		"workerId":      "w-impersonator",
		"recoveryNonce": "nonce-1",
	})
	if badRedeemStatus != http.StatusUnauthorized {
		t.Fatalf("expected 401 when redeeming for wrong workerId, got %d", badRedeemStatus)
	}

	// 2. Redeem with recoveryNonce (simulating client saving nonce before HTTP call).
	status, redeemed1, rawRedeem1 := doJSONReq(t, srv.URL, http.MethodPost, "/v1/workers/enroll/redeem", bootstrapToken, map[string]any{
		"workerId":             "w-scoped-1",
		"recoveryNonce":        "lost-resp-nonce-abc",
		"credentialTtlSeconds": 3600,
	})
	if status != http.StatusOK {
		t.Fatalf("expected 200 on first redeem, got %d: %s", status, rawRedeem1)
	}
	firstCred, _ := redeemed1["workerToken"].(string)
	if !strings.HasPrefix(firstCred, "muxlio_wcred_") {
		t.Fatalf("unexpected worker credential format: %q", firstCred)
	}

	// Replay WITH wrong or missing recoveryNonce is rejected (409)!
	replayBadStatus, replayBadBody, _ := doJSONReq(t, srv.URL, http.MethodPost, "/v1/workers/enroll/redeem", bootstrapToken, map[string]any{
		"workerId":      "w-scoped-1",
		"recoveryNonce": "different-nonce",
	})
	if replayBadStatus != http.StatusConflict || replayBadBody["code"] != api.CodeEnrollmentConflict {
		t.Fatalf("expected 409 on replay with mismatched nonce, got %d %+v", replayBadStatus, replayBadBody)
	}

	// Safe recovery WITH identical recoveryNonce BEFORE registration rotates credential without creating duplicate worker!
	recStatus, redeemed2, rawRedeem2 := doJSONReq(t, srv.URL, http.MethodPost, "/v1/workers/enroll/redeem", bootstrapToken, map[string]any{
		"workerId":             "w-scoped-1",
		"recoveryNonce":        "lost-resp-nonce-abc",
		"credentialTtlSeconds": 3600,
	})
	if recStatus != http.StatusOK || redeemed2["recovered"] != true {
		t.Fatalf("expected safe recovery before registration, got %d: %s", recStatus, rawRedeem2)
	}
	activeCred, _ := redeemed2["workerToken"].(string)
	if activeCred == "" || activeCred == firstCred {
		t.Fatalf("expected rotated worker credential on recovery")
	}

	// 3. Impersonation & control-plane checks with enrolled worker credential:
	// - Registering body with another workerId -> 403
	impRegStatus, _, _ := doJSONReq(t, srv.URL, http.MethodPost, "/v1/workers/register", activeCred, map[string]any{
		"protocolVersion": "v1",
		"workerId":        "other-worker",
		"instanceId":      "inst-1",
		"capacity":        1,
		"capabilities":    []map[string]any{{"name": "echo"}},
	})
	if impRegStatus != http.StatusForbidden {
		t.Fatalf("expected 403 on register body impersonation, got %d", impRegStatus)
	}
	// - Polling another worker's assignments -> 403
	impPollStatus, _, _ := doJSONReq(t, srv.URL, http.MethodGet, "/v1/workers/other-worker/assignments", activeCred, nil)
	if impPollStatus != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-worker poll, got %d", impPollStatus)
	}
	// - Accessing control plane -> 403
	ctrlStatus, _, _ := doJSONReq(t, srv.URL, http.MethodGet, "/v1/runs", activeCred, nil)
	if ctrlStatus != http.StatusForbidden {
		t.Fatalf("expected 403 when enrolled worker calls control API, got %d", ctrlStatus)
	}

	// 4. Register advertising inflated capacity, unapproved capability, spoofed label, and unapproved workspace!
	regStatus, _, rawReg := doJSONReq(t, srv.URL, http.MethodPost, "/v1/workers/register", activeCred, map[string]any{
		"protocolVersion": "v1",
		"workerId":        "w-scoped-1",
		"instanceId":      "inst-1",
		"capacity":        16, // ceiling is 2
		"capabilities": []map[string]any{
			{"name": "echo"},
			{"name": "privileged-deploy"}, // unapproved!
		},
		"labels": map[string]string{
			"tier":                                "gpu-spoofed", // operator approved "standard"
			"unapproved-label":                    "true",
			"muxlio.dev/workspace-id/project-a":   "true",
			"muxlio.dev/workspace-id/secret-repo": "true", // unapproved workspace!
			"muxlio.dev/supervisor-isolation":     "enforced",
		},
	})
	if regStatus != http.StatusOK {
		t.Fatalf("expected 200 on worker register, got %d: %s", regStatus, rawReg)
	}

	// Once registered, bootstrap recovery with the same recoveryNonce MUST now fail!
	postRegRedeem, _, _ := doJSONReq(t, srv.URL, http.MethodPost, "/v1/workers/enroll/redeem", bootstrapToken, map[string]any{
		"workerId":      "w-scoped-1",
		"recoveryNonce": "lost-resp-nonce-abc",
	})
	if postRegRedeem == http.StatusOK {
		t.Fatalf("expected bootstrap recovery to be permanently disabled after first worker registration")
	}

	// Verify effective stored worker state is strictly clamped to operator authority!
	liveWorkers, err := store.ListWorkers(time.Now().Add(-time.Minute))
	if err != nil || len(liveWorkers) != 1 {
		t.Fatalf("expected 1 registered worker, got %d (err=%v)", len(liveWorkers), err)
	}
	gotW := liveWorkers[0]
	if gotW.Capacity != 2 {
		t.Fatalf("expected capacity clamped to 2, got %d", gotW.Capacity)
	}
	if len(gotW.Capabilities) != 1 || gotW.Capabilities[0].Name != "echo" {
		t.Fatalf("expected capabilities clamped to [echo], got %+v", gotW.Capabilities)
	}
	if gotW.Labels["tier"] != "standard" || gotW.Labels["unapproved-label"] != "" {
		t.Fatalf("expected labels clamped to operator approved labels, got %+v", gotW.Labels)
	}
	if gotW.Labels["muxlio.dev/workspace-id/project-a"] != "true" || gotW.Labels["muxlio.dev/workspace-id/secret-repo"] != "" {
		t.Fatalf("expected workspace labels restricted to project-a, got %+v", gotW.Labels)
	}
	if gotW.Labels[state.SupervisorIsolationLabel] != state.SupervisorIsolationTrustedSandboxOnly {
		t.Fatalf("expected authoritative supervisor-isolation label trusted-sandbox-only, got %q", gotW.Labels[state.SupervisorIsolationLabel])
	}

	// Heartbeat attempting to escalate capacity to 99 stays clamped at 2!
	hbStatus, _, rawHB := doJSONReq(t, srv.URL, http.MethodPost, "/v1/workers/w-scoped-1/heartbeat", activeCred, map[string]any{
		"protocolVersion": "v1",
		"instanceId":      "inst-1",
		"capacity":        99,
	})
	if hbStatus != http.StatusOK {
		t.Fatalf("expected 200 on heartbeat, got %d: %s", hbStatus, rawHB)
	}
	liveWorkers, _ = store.ListWorkers(time.Now().Add(-time.Minute))
	if liveWorkers[0].Capacity != 2 {
		t.Fatalf("heartbeat bypassed maxCapacity ceiling: got %d", liveWorkers[0].Capacity)
	}

	// 5. Authority ceiling enforcement on dispatch claiming:
	// Enqueue 3 dispatches:
	// - att_bad_secret: requires unapproved secret handle "forbidden-secret" -> must NOT be claimed
	// - att_need_iso: requires enforced isolation -> must NOT be claimed by trusted-sandbox-only worker
	// - att_ok: uses allowed capability "echo", allowed workspace "project-a", allowed secret "allowed-handle" -> MUST be claimed!
	if err := store.CreateRun(&state.Run{ID: "run_f07", WorkflowName: "wf", State: "running", CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	enqueue := func(actID, attemptID string, req workers.ExecuteRequest) {
		raw, _ := json.Marshal(req)
		if err := coord.EnqueueDispatch(state.Dispatch{
			AssignmentID: "asg_" + attemptID,
			RunID:        "run_f07",
			ActivationID: actID,
			AttemptID:    attemptID,
			Executor:     req.Executor,
			Request:      raw,
		}); err != nil {
			t.Fatal(err)
		}
	}
	enqueue("act_bad_secret", "att_bad_secret", workers.ExecuteRequest{
		Executor:   "echo",
		SecretRefs: map[string]string{"API_KEY": "forbidden-secret"},
	})
	enqueue("act_bad_ws", "att_bad_ws", workers.ExecuteRequest{
		Executor:          "echo",
		WorkspaceID:       "secret-repo",
		WorkspaceWorkerID: "w-scoped-1",
		WorkspaceMode:     "snapshot",
	})
	enqueue("act_need_iso", "att_need_iso", workers.ExecuteRequest{
		Executor: "echo",
		Policy:   &workers.ExecutionPolicy{Trust: "restricted", Network: "none"},
		Params:   json.RawMessage(`{"isolation":{"mode":"required"}}`),
	})
	enqueue("act_ok", "att_ok", workers.ExecuteRequest{
		Executor:          "echo",
		WorkspaceID:       "project-a",
		WorkspaceWorkerID: "w-scoped-1",
		WorkspaceMode:     "snapshot",
		SecretRefs:        map[string]string{"API_KEY": "allowed-handle"},
	})

	pollStatus, claimed, rawClaim := doJSONReq(t, srv.URL, http.MethodGet, "/v1/workers/w-scoped-1/assignments?instanceId=inst-1", activeCred, nil)
	if pollStatus != http.StatusOK || claimed["attemptId"] != "att_ok" {
		t.Fatalf("expected worker to skip unauthorized dispatches and claim only att_ok, got status=%d body=%s", pollStatus, rawClaim)
	}

	// Next poll must return 204 No Content (neither att_bad_secret nor att_need_iso may be claimed!).
	poll2Status, _, _ := doJSONReq(t, srv.URL, http.MethodGet, "/v1/workers/w-scoped-1/assignments?instanceId=inst-1", activeCred, nil)
	if poll2Status != http.StatusNoContent {
		t.Fatalf("expected 204 for remaining unauthorized dispatches, got %d", poll2Status)
	}

	// 6. Renew credential, then simulate coordinator restart (close & reopen SQLite!).
	renewStatus, renewed, rawRenew := doJSONReq(t, srv.URL, http.MethodPost, "/v1/workers/w-scoped-1/credentials/renew", activeCred, map[string]any{
		"credentialTtlSeconds": 7200,
	})
	if renewStatus != http.StatusOK {
		t.Fatalf("expected 200 on credential renew, got %d: %s", renewStatus, rawRenew)
	}
	renewedCred, _ := renewed["workerToken"].(string)
	if !strings.HasPrefix(renewedCred, "muxlio_wcred_") || renewedCred == activeCred {
		t.Fatalf("expected fresh renewed credential")
	}

	srv.Close()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen SQLite and start a new Coordinator epoch!
	store2, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	coord2 := api.NewCoordinator(store2)
	srv2 := httptest.NewServer(api.WithAuth(
		api.NewRouter(store2, nil, api.NewWorkerProtocolHandler(coord2)),
		adminToken,
		clusterWorkerToken,
	))
	defer srv2.Close()

	// Renewed credential works immediately after coordinator restart!
	authProbeStatus, _, _ := doJSONReq(t, srv2.URL, http.MethodGet, "/v1/auth", renewedCred, nil)
	if authProbeStatus != http.StatusNoContent {
		t.Fatalf("expected renewed credential to survive coordinator restart, got %d", authProbeStatus)
	}

	// 7. Revoke worker identity: active work is fenced and future requests fail with 401 MUXLIO_WORKER_REVOKED!
	revStatus, revBody, rawRev := doJSONReq(t, srv2.URL, http.MethodPost, "/v1/workers/w-scoped-1/revoke", adminToken, map[string]any{
		"reason": "compromised sandbox",
	})
	if revStatus != http.StatusOK || revBody["revoked"] != true {
		t.Fatalf("expected 200 on worker revoke, got %d: %s", revStatus, rawRev)
	}

	afterRevStatus, afterRevBody, _ := doJSONReq(t, srv2.URL, http.MethodGet, "/v1/workers/w-scoped-1/assignments", renewedCred, nil)
	if afterRevStatus != http.StatusUnauthorized || afterRevBody["code"] != api.CodeWorkerRevoked {
		t.Fatalf("expected 401 %s after revocation, got %d %+v", api.CodeWorkerRevoked, afterRevStatus, afterRevBody)
	}

	// Verify audit trail contains issuance, redemption, recovery, renewal, and revocation, and NEVER leaks secret tokens!
	_, auditResp, rawAudit := doJSONReq(t, srv2.URL, http.MethodGet, "/v1/workers/audit?workerId=w-scoped-1", adminToken, nil)
	if strings.Contains(rawAudit, bootstrapToken) || strings.Contains(rawAudit, firstCred) || strings.Contains(rawAudit, activeCred) || strings.Contains(rawAudit, renewedCred) {
		t.Fatalf("audit response leaked raw token value: %s", rawAudit)
	}
	_, enrollListResp, rawEnrollList := doJSONReq(t, srv2.URL, http.MethodGet, "/v1/workers/enrollments", adminToken, nil)
	if strings.Contains(rawEnrollList, bootstrapToken) || strings.Contains(rawEnrollList, renewedCred) {
		t.Fatalf("enrollments list leaked raw token value: %s", rawEnrollList)
	}
	events, _ := auditResp["events"].([]any)
	if len(events) < 5 {
		t.Fatalf("expected >=5 audit events (issued, redeemed, recovered, renewed, revoked), got %d: %+v", len(events), enrollListResp)
	}
}

func TestF07SupervisorCredentialIsolationAndFailClosed(t *testing.T) {
	dir := t.TempDir()
	adaptersDir := filepath.Join(dir, "adapters")
	workBase := filepath.Join(dir, "work")
	workspace := filepath.Join(dir, "workspace")
	credDir := filepath.Join(dir, "credentials")
	for _, d := range []string{adaptersDir, workBase, workspace, credDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	credFile := filepath.Join(credDir, "worker.json")
	if err := os.WriteFile(credFile, []byte(`{"workerToken":"muxlio_wcred_super_secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(adaptersDir, "echo")
	scriptBody := "#!/bin/sh\ncat >/dev/null\nprintf '{\"outputs\":{\"result\":{\"envHasToken\":false}}}'\n"
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	manifestBody := `{"contractVersion":"1","executor":"echo","executorVersion":"1.0.0","capabilities":{"artifacts":true}}`
	if err := os.WriteFile(scriptPath+".json", []byte(manifestBody), 0o644); err != nil {
		t.Fatal(err)
	}

	allowTrue := true
	exec := workers.NewScriptExecutor(adaptersDir, workBase)
	exec.WorkerID = "w-local"
	exec.Workspace = workspace
	exec.Executors = map[string]workers.ExecutorConfig{
		"echo": {Allow: &allowTrue},
	}
	exec.ProtectedStatePaths = []string{credFile}
	exec.SupervisorIsolation = state.SupervisorIsolationTrustedSandboxOnly

	// 1. Trusted-sandbox-only worker fails closed when step requires supervisor isolation!
	resIso, err := exec.Execute(workers.ExecuteRequest{
		RunID:        "run_iso",
		ActivationID: "act_iso",
		AttemptID:    "att_iso",
		Executor:     "echo",
		Params:       json.RawMessage(`{"requireSupervisorIsolation":true}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resIso.Error, "trusted-sandbox-only") {
		t.Fatalf("expected trusted-sandbox-only fail-closed error, got %q", resIso.Error)
	}

	// 2. Overlapping protected credential path inside workspace fails closed!
	badExec := exec.NewAttempt().(*workers.ScriptExecutor)
	badExec.ProtectedStatePaths = []string{filepath.Join(workspace, ".muxlio-cred.json")}
	resOverlap, err := badExec.Execute(workers.ExecuteRequest{
		RunID:         "run_ov",
		ActivationID:  "act_ov",
		AttemptID:     "att_ov",
		Executor:      "echo",
		Workspace:     workspace,
		WorkspaceMode: "snapshot",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resOverlap.Error, "supervisor credential boundary violation") {
		t.Fatalf("expected credential boundary violation error, got %q", resOverlap.Error)
	}

	// 3. Passing MUXLIO_WORKER_TOKEN in WorkerEnv is rejected before launch!
	envExec := exec.NewAttempt().(*workers.ScriptExecutor)
	envExec.WorkerEnv = map[string]string{"MUXLIO_WORKER_TOKEN": "leak"}
	_, envErr := envExec.Execute(workers.ExecuteRequest{
		RunID:        "run_env",
		ActivationID: "act_env",
		AttemptID:    "att_env",
		Executor:     "echo",
	})
	if envErr == nil || !strings.Contains(envErr.Error(), "MUXLIO_WORKER_TOKEN") {
		t.Fatalf("expected MUXLIO_WORKER_TOKEN in WorkerEnv to be rejected, got err=%v", envErr)
	}
}

type f07ArtifactTestExecutor struct{}

func (f07ArtifactTestExecutor) Execute(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
	inObj, _ := req.Inputs["doc"].(map[string]any)
	inPath, _ := inObj["path"].(string)
	data, err := os.ReadFile(inPath)
	if err != nil {
		return workers.ExecuteResult{Error: "read input artifact: " + err.Error()}, nil
	}
	return workers.ExecuteResult{
		Outputs: map[string]any{
			"report": map[string]any{
				"mime": "text/plain",
				"data": "processed:" + string(data),
			},
		},
	}, nil
}

func TestF07EndToEndBootstrappedWorkerWithAssignmentScopedArtifacts(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(dir, "e2e.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	artStore, err := artifacts.NewLocal(filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	seedRef, err := artStore.PutStream(context.Background(), bytes.NewReader([]byte("input-payload-v2")), "text/plain", "")
	if err != nil {
		t.Fatal(err)
	}

	coord := api.NewCoordinator(store)
	coord.Artifacts = artStore

	adminToken := "admin-only-token"
	// Note: workerToken is empty! No shared cluster worker token exists!
	srv := httptest.NewServer(api.WithAuth(
		api.NewRouterWithArtifacts(store, nil, artStore, api.NewWorkerProtocolHandler(coord)),
		adminToken,
		"",
	))
	defer srv.Close()

	// Enroll worker "w-boot-e2e" with bootstrap token.
	enroll := func(replace bool) string {
		t.Helper()
		status, issued, rawIssued := doJSONReq(t, srv.URL, http.MethodPost, "/v1/workers/enroll", adminToken, map[string]any{
			"workerId":        "w-boot-e2e",
			"replaceExisting": replace,
			"authority": map[string]any{
				"maxCapacity":         1,
				"allowedCapabilities": []string{"doc-proc"},
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("enroll failed (%d): %s", status, rawIssued)
		}
		bootToken, _ := issued["bootstrapToken"].(string)
		return bootToken
	}

	credStatePath := filepath.Join(dir, "credentials", "w-boot-e2e.json")
	cfg := workers.RemoteWorkerConfig{
		CoordinatorURL:      srv.URL,
		WorkerID:            "w-boot-e2e",
		CredentialStateFile: credStatePath,
		Capacity:            1,
		Capabilities: []workers.RemoteCapability{{
			Name:    "doc-proc",
			Version: "1.0.0",
			Contract: &contract.AdapterManifest{
				ContractVersion: "1",
				Executor:        "doc-proc",
				ExecutorVersion: "1.0.0",
				Capabilities:    map[string]bool{"artifacts": true},
			},
		}},
		PollInterval:      25 * time.Millisecond,
		HeartbeatInterval: 200 * time.Millisecond,
		WorkBase:          filepath.Join(dir, "work"),
	}
	start := func(bootstrap string) (context.CancelFunc, <-chan error) {
		workerCtx, stop := context.WithCancel(context.Background())
		done := make(chan error, 1)
		workerConfig := cfg
		workerConfig.BootstrapToken = bootstrap
		go func() { done <- workers.RunRemoteWorker(workerCtx, workerConfig, f07ArtifactTestExecutor{}) }()
		return stop, done
	}
	stopWorker, workerDone := start(enroll(false))
	defer func() {
		stopWorker()
		if workerDone != nil {
			<-workerDone
		}
	}()

	// Execute a real step via Coordinator.Execute: the bootstrapped worker reads
	// the authorized input artifact and uploads a previously unknown output artifact!
	if err := store.CreateRun(&state.Run{
		ID:           "run_e2e_1",
		WorkflowName: "f06-f07-e2e",
		State:        "running",
		CreatedAt:    time.Now().UTC(),
		Input:        map[string]any{"doc": seedRef},
		UpdatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateActivation(&state.Activation{
		ID:     "run_e2e_1:step1",
		RunID:  "run_e2e_1",
		NodeID: "step1",
		State:  "running",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordExecutionAttempt(state.ExecutionAttempt{
		ID:           "run_e2e_1:step1-attempt-1",
		RunID:        "run_e2e_1",
		ActivationID: "run_e2e_1:step1",
		Executor:     "doc-proc",
		State:        "queued",
		StartedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	execCtx, cancelExec := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelExec()
	res, err := coord.Execute(workers.ExecuteRequest{
		Context:      execCtx,
		RunID:        "run_e2e_1",
		ActivationID: "run_e2e_1:step1",
		AttemptID:    "run_e2e_1:step1-attempt-1",
		Executor:     "doc-proc",
		Inputs: map[string]any{
			"doc": map[string]any{
				"digest": seedRef.Digest,
				"mime":   seedRef.Mime,
				"size":   seedRef.Size,
			},
		},
		Outputs: map[string]workers.OutputDecl{
			"report": {Path: "report.txt", Mime: "text/plain"},
		},
	})
	if err != nil || res.Error != "" {
		t.Fatalf("expected Coordinator.Execute via bootstrapped scoped worker to succeed, got err=%v res.Error=%q", err, res.Error)
	}

	// Verify persisted credential state file has 0600 permissions and holds a renewable workerToken!
	info, err := os.Stat(credStatePath)
	if err != nil {
		t.Fatalf("expected credential state file to be written: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on credential state file, got %o", info.Mode().Perm())
	}

	// Verify uploaded output artifact content in artifact store!
	rawOut, _ := json.Marshal(res.Outputs["report"])
	var outRef artifacts.Ref
	if err := json.Unmarshal(rawOut, &outRef); err != nil {
		t.Fatalf("decode output ref: %v (%s)", err, string(rawOut))
	}
	rc, _, err := artStore.GetStream(context.Background(), outRef.Digest)
	if err != nil {
		t.Fatalf("expected finalized output artifact in store: %v", err)
	}
	gotBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(gotBytes) != "processed:input-payload-v2" {
		t.Fatalf("unexpected output artifact bytes: %q", string(gotBytes))
	}
	readCredential := func() string {
		raw, err := os.ReadFile(credStatePath)
		if err != nil {
			t.Fatal(err)
		}
		var credential struct {
			WorkerToken string `json:"workerToken"`
		}
		if err := json.Unmarshal(raw, &credential); err != nil || credential.WorkerToken == "" {
			t.Fatal("expected a persisted worker bearer")
		}
		return credential.WorkerToken
	}
	oldCredential := readCredential()
	stopWorker()
	<-workerDone
	workerDone = nil

	replacement := enroll(true)
	if status, _, _ := doJSONReq(t, srv.URL, http.MethodGet, "/v1/auth", oldCredential, nil); status != http.StatusUnauthorized {
		t.Fatalf("re-enrollment left old bearer active: %d", status)
	}
	stopWorker, workerDone = start(replacement)
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-workerDone:
			workerDone = nil
			t.Fatalf("worker stopped before recovering with new bootstrap: %v", err)
		case <-deadline:
			t.Fatal("worker did not replace its saved credential")
		case <-ticker.C:
			raw, readErr := os.ReadFile(credStatePath)
			var credential struct {
				WorkerToken string `json:"workerToken"`
			}
			if readErr != nil || json.Unmarshal(raw, &credential) != nil || credential.WorkerToken == "" || credential.WorkerToken == oldCredential {
				continue
			}
			if status, _, _ := doJSONReq(t, srv.URL, http.MethodGet, "/v1/auth", credential.WorkerToken, nil); status == http.StatusNoContent {
				return
			}
		}
	}

}
