package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
)

func shaDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func setupScopedArtifactHarness(t *testing.T, driver artifacts.Driver, quota state.AssignmentArtifactQuota, grants *[]AccessGrant) (*sqlite.Store, *Coordinator, *httptest.Server) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "f06.db")
	st, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	c := NewCoordinator(st)
	c.Artifacts = driver
	router := NewRouterWithArtifactsAndQuota(st, nil, driver, quota, NewWorkerProtocolHandler(c))
	handler := WithReloadingAuth(router, "admin-secret", func() (string, []AccessGrant, error) {
		return "legacy-cluster-worker", append([]AccessGrant(nil), (*grants)...), nil
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return st, c, srv
}

func registerAndClaimScopedAssignment(t *testing.T, srvURL, workerID, token string, c *Coordinator, st *sqlite.Store, runID, actID, attemptID string, reqInputs map[string]any, timeoutSeconds ...float64) WorkerAssignment {
	t.Helper()
	if r, _ := st.GetRun(runID); r == nil {
		if err := st.CreateRun(&state.Run{ID: runID, WorkflowName: "wf", Input: reqInputs}); err != nil {
			t.Fatal(err)
		}
	}
	regBody := fmt.Sprintf(`{"protocolVersion":"v1","workerId":%q,"instanceId":"inst-1","capacity":2,"capabilities":[{"name":"test","version":"1.0.0","contract":{"contractVersion":"1","executorVersion":"1.0.0","capabilities":{"artifacts":true}}}]}`, workerID)
	regReq, _ := http.NewRequest(http.MethodPost, srvURL+"/v1/workers/register", strings.NewReader(regBody))
	regReq.Header.Set("Authorization", "Bearer "+token)
	regResp, err := http.DefaultClient.Do(regReq)
	if err != nil {
		t.Fatal(err)
	}
	regResp.Body.Close()
	if regResp.StatusCode != http.StatusOK {
		t.Fatalf("register status = %d", regResp.StatusCode)
	}

	request := map[string]any{
		"executor": "test",
		"inputs":   reqInputs,
		"outputs":  map[string]any{"out": map[string]any{"path": "out.txt", "mime": "text/plain"}},
	}
	if len(timeoutSeconds) > 0 {
		request["timeoutSeconds"] = timeoutSeconds[0]
	}
	reqRaw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.EnqueueDispatch(state.Dispatch{
		AssignmentID: attemptID,
		RunID:        runID,
		ActivationID: actID,
		AttemptID:    attemptID,
		Executor:     "test",
		Request:      reqRaw,
	}); err != nil {
		t.Fatal(err)
	}

	pollReq, _ := http.NewRequest(http.MethodGet, srvURL+"/v1/workers/"+workerID+"/assignments?instanceId=inst-1", nil)
	pollReq.Header.Set("Authorization", "Bearer "+token)
	pollResp, err := http.DefaultClient.Do(pollReq)
	if err != nil {
		t.Fatal(err)
	}
	defer pollResp.Body.Close()
	if pollResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(pollResp.Body)
		t.Fatalf("poll assignment status = %d: %s", pollResp.StatusCode, string(body))
	}
	var assignment WorkerAssignment
	if err := json.NewDecoder(pollResp.Body).Decode(&assignment); err != nil {
		t.Fatal(err)
	}
	return assignment
}

func TestF06ScopedWorkerReadsInputsUploadsUnknownOutputsAndDeniesUnrelatedDigests(t *testing.T) {
	driver, err := artifacts.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	inputPayload := []byte("authorized-primary-input")
	depPayload := []byte("authorized-nested-dependency")
	secretPayload := []byte("other-run-private-artifact")

	inRef, err := driver.PutStream(ctx, bytes.NewReader(inputPayload), "text/plain", "")
	if err != nil {
		t.Fatal(err)
	}
	depRef, err := driver.PutStream(ctx, bytes.NewReader(depPayload), "text/plain", "")
	if err != nil {
		t.Fatal(err)
	}
	secretRef, err := driver.PutStream(ctx, bytes.NewReader(secretPayload), "text/plain", "")
	if err != nil {
		t.Fatal(err)
	}

	grants := []AccessGrant{
		{Token: "scoped-w1-token", WorkerID: "w1", Permissions: []string{"worker"}},
	}
	st, c, srv := setupScopedArtifactHarness(t, driver, state.AssignmentArtifactQuota{}, &grants)

	inputs := map[string]any{
		"primary":   map[string]any{"digest": inRef.Digest, "mime": "text/plain", "size": inRef.Size},
		"bundle":    []any{map[string]any{"nested": map[string]any{"digest": depRef.Digest, "size": depRef.Size}}},
		"ungranted": map[string]any{"digest": secretRef.Digest, "size": secretRef.Size},
	}
	if err := st.CreateRun(&state.Run{ID: "run-1", WorkflowName: "wf", Input: inputs, SubmissionMetadata: state.SubmissionMetadata{
		CallerID: "scoped", Authority: &state.ExecutionAuthority{AllowedArtifactDigests: []string{inRef.Digest, depRef.Digest}},
	}}); err != nil {
		t.Fatal(err)
	}
	assignment := registerAndClaimScopedAssignment(t, srv.URL, "w1", "scoped-w1-token", c, st, "run-1", "act-1", "attempt-1", inputs)

	client := artifacts.Client{
		BaseURL: srv.URL,
		Token:   "scoped-w1-token",
		Assignment: &artifacts.AssignmentAuth{
			AssignmentID:     assignment.AssignmentID,
			RunID:            assignment.RunID,
			ActivationID:     assignment.ActivationID,
			AttemptID:        assignment.AttemptID,
			CoordinatorEpoch: assignment.CoordinatorEpoch,
			Generation:       assignment.Generation,
		},
	}

	// 1. Authorized direct and nested dependency inputs succeed.
	var gotIn, gotDep bytes.Buffer
	if err := client.Download(ctx, inRef.Digest, inRef.Size, &gotIn); err != nil {
		t.Fatalf("download authorized input: %v", err)
	}
	if !bytes.Equal(gotIn.Bytes(), inputPayload) {
		t.Fatalf("input payload = %q", gotIn.String())
	}
	if err := client.Download(ctx, depRef.Digest, depRef.Size, &gotDep); err != nil {
		t.Fatalf("download authorized dependency input: %v", err)
	}
	if !bytes.Equal(gotDep.Bytes(), depPayload) {
		t.Fatalf("dep payload = %q", gotDep.String())
	}

	// 2. Unrelated digest access fails with 403 for both existing and nonexistent digests (no existence leak).
	nonexistentDigest := shaDigest([]byte("never-stored-anywhere"))
	for _, unauthorized := range []string{secretRef.Digest, nonexistentDigest} {
		if err := client.Download(ctx, unauthorized, int64(len(secretPayload)), io.Discard); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
			t.Fatalf("expected HTTP 403 for unauthorized digest %s, got: %v", unauthorized, err)
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req, _ := http.NewRequest(method, srv.URL+"/v1/artifacts/"+unauthorized, nil)
			req.Header.Set("Authorization", "Bearer scoped-w1-token")
			req.Header.Set(artifacts.HeaderAssignmentID, assignment.AssignmentID)
			req.Header.Set(artifacts.HeaderAttemptID, assignment.AttemptID)
			req.Header.Set(artifacts.HeaderGeneration, strconv.FormatInt(assignment.Generation, 10))
			req.Header.Set(artifacts.HeaderCoordinatorEpoch, strconv.FormatInt(assignment.CoordinatorEpoch, 10))
			resp, reqErr := http.DefaultClient.Do(req)
			if reqErr != nil {
				t.Fatal(reqErr)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s %s status = %d, want 403", method, unauthorized, resp.StatusCode)
			}
		}
	}

	// 3. Attempting to complete with an existing unuploaded CAS digest is rejected!
	forgedComplete, _ := json.Marshal(map[string]any{
		"assignmentId":     assignment.AssignmentID,
		"runId":            assignment.RunID,
		"activationId":     assignment.ActivationID,
		"attemptId":        assignment.AttemptID,
		"coordinatorEpoch": assignment.CoordinatorEpoch,
		"generation":       assignment.Generation,
		"state":            "succeeded",
		"outputs": map[string]any{
			"out": map[string]any{"digest": secretRef.Digest, "mime": "text/plain", "size": secretRef.Size},
		},
	})
	compReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/workers/w1/assignments/complete", bytes.NewReader(forgedComplete))
	compReq.Header.Set("Authorization", "Bearer scoped-w1-token")
	compResp, err := http.DefaultClient.Do(compReq)
	if err != nil {
		t.Fatal(err)
	}
	compResp.Body.Close()
	if compResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("forged unuploaded output digest status = %d, want 400", compResp.StatusCode)
	}

	// 4. Digest mismatch on upload is rejected!
	unknownOut := []byte("brand-new-dynamic-output-from-scoped-worker")
	unknownDigest := shaDigest(unknownOut)
	if _, err := client.Upload(ctx, unknownDigest, "text/plain", int64(len(unknownOut)), strings.NewReader(strings.Repeat("x", len(unknownOut)))); err == nil {
		t.Fatal("expected digest mismatch to fail")
	}

	// 5. Upload previously unknown output content and complete assignment cleanly!
	uploadedRef, err := client.Upload(ctx, unknownDigest, "text/plain", int64(len(unknownOut)), bytes.NewReader(unknownOut))
	if err != nil {
		t.Fatalf("upload unknown output: %v", err)
	}
	if !driver.Has(uploadedRef.Digest) {
		t.Fatal("promoted artifact missing from canonical CAS")
	}

	validComplete, _ := json.Marshal(map[string]any{
		"assignmentId":     assignment.AssignmentID,
		"runId":            assignment.RunID,
		"activationId":     assignment.ActivationID,
		"attemptId":        assignment.AttemptID,
		"coordinatorEpoch": assignment.CoordinatorEpoch,
		"generation":       assignment.Generation,
		"state":            "succeeded",
		"outputs": map[string]any{
			"out": map[string]any{"digest": uploadedRef.Digest, "mime": "text/plain", "size": uploadedRef.Size},
		},
	})
	okReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/workers/w1/assignments/complete", bytes.NewReader(validComplete))
	okReq.Header.Set("Authorization", "Bearer scoped-w1-token")
	okResp, err := http.DefaultClient.Do(okReq)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(okResp.Body)
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusAccepted {
		t.Fatalf("valid completion status = %d: %s", okResp.StatusCode, string(body))
	}

	// 6. Historical trusted cluster workerToken still works without assignment headers,
	// while scoped worker without assignment headers is denied (no silent downgrade).
	legacyPayload := []byte("legacy-trusted-install-artifact")
	legacyDigest := shaDigest(legacyPayload)
	legacyClient := artifacts.Client{BaseURL: srv.URL, Token: "legacy-cluster-worker"}
	if _, err := legacyClient.Upload(ctx, legacyDigest, "text/plain", int64(len(legacyPayload)), bytes.NewReader(legacyPayload)); err != nil {
		t.Fatalf("legacy cluster worker upload failed: %v", err)
	}
	unscopedWorkerClient := artifacts.Client{BaseURL: srv.URL, Token: "scoped-w1-token"}
	if err := unscopedWorkerClient.Download(ctx, legacyDigest, int64(len(legacyPayload)), io.Discard); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("scoped worker without assignment headers must fail with 403, got: %v", err)
	}
}

func TestF06StaleGenerationFinalizationAndParallelQuotaBounds(t *testing.T) {
	driver, err := artifacts.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	grants := []AccessGrant{
		{Token: "scoped-w1", WorkerID: "w1", Permissions: []string{"worker"}},
	}
	quota := state.AssignmentArtifactQuota{MaxBytes: 1000, MaxObjects: 2, GrantTTL: 2 * time.Minute}
	st, c, srv := setupScopedArtifactHarness(t, driver, quota, &grants)

	assignment := registerAndClaimScopedAssignment(t, srv.URL, "w1", "scoped-w1", c, st, "run-quota", "act-q", "attempt-q", nil)

	requestPlan := func(digest string, size int64) (int, artifacts.TransferPlan) {
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/v1/artifacts/%s/transfer?method=PUT&size=%d", srv.URL, digest, size), nil)
		req.Header.Set("Authorization", "Bearer scoped-w1")
		req.Header.Set(artifacts.HeaderAssignmentID, assignment.AssignmentID)
		req.Header.Set(artifacts.HeaderAttemptID, assignment.AttemptID)
		req.Header.Set(artifacts.HeaderGeneration, strconv.FormatInt(assignment.Generation, 10))
		req.Header.Set(artifacts.HeaderCoordinatorEpoch, strconv.FormatInt(assignment.CoordinatorEpoch, 10))
		resp, reqErr := http.DefaultClient.Do(req)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		defer resp.Body.Close()
		var plan artifacts.TransferPlan
		if resp.StatusCode == http.StatusOK {
			_ = json.NewDecoder(resp.Body).Decode(&plan)
		}
		return resp.StatusCode, plan
	}

	// 1. Parallel quota race: 10 distinct 400-byte declarations against MaxBytes=1000, MaxObjects=2 -> exact 2 succeed!
	var wg sync.WaitGroup
	var succeeded, quotaExceeded atomic.Int32
	var reservedDigest string
	var reservedMu sync.Mutex
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload := bytes.Repeat([]byte{byte('a' + idx)}, 400)
			d := shaDigest(payload)
			code, _ := requestPlan(d, 400)
			switch code {
			case http.StatusOK:
				succeeded.Add(1)
				reservedMu.Lock()
				if reservedDigest == "" {
					reservedDigest = d
				}
				reservedMu.Unlock()
			case http.StatusTooManyRequests:
				quotaExceeded.Add(1)
			default:
				t.Errorf("unexpected status %d in parallel quota race", code)
			}
		}(i)
	}
	wg.Wait()
	if succeeded.Load() != 2 || quotaExceeded.Load() != 8 {
		t.Fatalf("parallel quota race: succeeded=%d quotaExceeded=%d, want 2 and 8", succeeded.Load(), quotaExceeded.Load())
	}

	// 2. Idempotent replay of an already reserved (digest, size) does NOT double count or fail quota!
	for replay := 0; replay < 5; replay++ {
		code, _ := requestPlan(reservedDigest, 400)
		if code != http.StatusOK {
			t.Fatalf("replay %d of existing reservation failed with %d", replay, code)
		}
	}
	// Size conflict on same digest is rejected with 422.
	if code, _ := requestPlan(reservedDigest, 401); code != http.StatusUnprocessableEntity {
		t.Fatalf("size conflict status = %d, want 422", code)
	}

	// 3. Stale generation finalization: stage upload on generation 1, fence assignment, then finalize -> 409 and uncommitted!
	assignment2 := registerAndClaimScopedAssignment(t, srv.URL, "w1", "scoped-w1", c, st, "run-stale", "act-stale", "attempt-stale", nil)
	stalePayload := []byte("staged-before-lease-fenced")
	staleDigest := shaDigest(stalePayload)

	planReq, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/v1/artifacts/%s/transfer?method=PUT&size=%d", srv.URL, staleDigest, len(stalePayload)), nil)
	planReq.Header.Set("Authorization", "Bearer scoped-w1")
	planReq.Header.Set(artifacts.HeaderAssignmentID, assignment2.AssignmentID)
	planReq.Header.Set(artifacts.HeaderAttemptID, assignment2.AttemptID)
	planReq.Header.Set(artifacts.HeaderGeneration, strconv.FormatInt(assignment2.Generation, 10))
	planReq.Header.Set(artifacts.HeaderCoordinatorEpoch, strconv.FormatInt(assignment2.CoordinatorEpoch, 10))
	planResp, err := http.DefaultClient.Do(planReq)
	if err != nil {
		t.Fatal(err)
	}
	var plan artifacts.TransferPlan
	_ = json.NewDecoder(planResp.Body).Decode(&plan)
	planResp.Body.Close()

	// Stage bytes via proxy PUT; must NOT be in canonical CAS yet!
	putReq, _ := http.NewRequest(http.MethodPut, srv.URL+plan.URL, bytes.NewReader(stalePayload))
	putReq.Header.Set("Authorization", "Bearer scoped-w1")
	putReq.Header.Set(artifacts.HeaderAssignmentID, assignment2.AssignmentID)
	putReq.Header.Set(artifacts.HeaderAttemptID, assignment2.AttemptID)
	putReq.Header.Set(artifacts.HeaderGeneration, strconv.FormatInt(assignment2.Generation, 10))
	putReq.Header.Set(artifacts.HeaderCoordinatorEpoch, strconv.FormatInt(assignment2.CoordinatorEpoch, 10))
	putReq.Header.Set(artifacts.HeaderUploadGrant, plan.UploadGrant)
	putReq.Header.Set("X-Artifact-SHA256", staleDigest)
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	putResp.Body.Close()
	if putResp.StatusCode != http.StatusCreated {
		t.Fatalf("staged PUT status = %d", putResp.StatusCode)
	}
	if driver.Has(staleDigest) {
		t.Fatal("staged upload leaked into canonical CAS before finalization")
	}

	// Cancel/fence attempt work so generation advances before finalize!
	if err := st.CancelAttemptWork(assignment2.AttemptID); err != nil {
		t.Fatal(err)
	}

	finReq, _ := http.NewRequest(http.MethodPost, srv.URL+plan.FinalizeURL, http.NoBody)
	finReq.Header.Set("Authorization", "Bearer scoped-w1")
	finReq.Header.Set(artifacts.HeaderAssignmentID, assignment2.AssignmentID)
	finReq.Header.Set(artifacts.HeaderAttemptID, assignment2.AttemptID)
	finReq.Header.Set(artifacts.HeaderGeneration, strconv.FormatInt(assignment2.Generation, 10))
	finReq.Header.Set(artifacts.HeaderCoordinatorEpoch, strconv.FormatInt(assignment2.CoordinatorEpoch, 10))
	finReq.Header.Set(artifacts.HeaderUploadGrant, plan.UploadGrant)
	finResp, err := http.DefaultClient.Do(finReq)
	if err != nil {
		t.Fatal(err)
	}
	finResp.Body.Close()
	if finResp.StatusCode != http.StatusConflict {
		t.Fatalf("stale generation finalize status = %d, want 409", finResp.StatusCode)
	}
	if driver.Has(staleDigest) {
		t.Fatal("stale generation finalization published object to canonical CAS")
	}
}

func TestF06DirectS3PresignedTransferRevocationAndRestartReconciliation(t *testing.T) {
	var s3Mu sync.Mutex
	s3Objects := map[string][]byte{}
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/bucket/")
		s3Mu.Lock()
		defer s3Mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			data, _ := io.ReadAll(r.Body)
			s3Objects[key] = data
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			data, ok := s3Objects[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(data)
		case http.MethodDelete:
			delete(s3Objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer s3Srv.Close()

	local, err := artifacts.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s3Driver, err := artifacts.NewS3(artifacts.S3Config{
		Endpoint:  s3Srv.URL,
		Bucket:    "bucket",
		Region:    "us-east-1",
		AccessKey: "ak",
		SecretKey: "sk",
	})
	if err != nil {
		t.Fatal(err)
	}
	tiered := artifacts.Tiered{S3: s3Driver, Local: local, Threshold: 64}

	grants := []AccessGrant{
		{Token: "worker-direct", WorkerID: "w1", Permissions: []string{"worker"}},
	}
	st, c, srv := setupScopedArtifactHarness(t, tiered, state.AssignmentArtifactQuota{}, &grants)

	assignment := registerAndClaimScopedAssignment(t, srv.URL, "w1", "worker-direct", c, st, "run-s3", "act-s3", "attempt-s3", nil)
	ctx := context.Background()

	// 1. Direct S3 upload happy path via artifacts.Client.
	goodPayload := bytes.Repeat([]byte("direct-s3-payload-"), 16) // > 64-byte threshold
	goodDigest := shaDigest(goodPayload)
	client := artifacts.Client{
		BaseURL: srv.URL,
		Token:   "worker-direct",
		Assignment: &artifacts.AssignmentAuth{
			AssignmentID:     assignment.AssignmentID,
			RunID:            assignment.RunID,
			ActivationID:     assignment.ActivationID,
			AttemptID:        assignment.AttemptID,
			CoordinatorEpoch: assignment.CoordinatorEpoch,
			Generation:       assignment.Generation,
		},
	}
	if _, err := client.Upload(ctx, goodDigest, "application/octet-stream", int64(len(goodPayload)), bytes.NewReader(goodPayload)); err != nil {
		t.Fatalf("direct S3 upload failed: %v", err)
	}
	if !tiered.Has(goodDigest) {
		t.Fatal("promoted direct S3 upload missing from CAS")
	}

	// 2. Revoked token during residual presigned URL window: direct S3 PUT lands only in .staging/,
	// finalize fails 403, canonical CAS stays clean, and restart reconciliation cleans .staging/!
	residualPayload := bytes.Repeat([]byte("residual-window-uncommitted-"), 12)
	residualDigest := shaDigest(residualPayload)

	planReq, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/v1/artifacts/%s/transfer?method=PUT&size=%d", srv.URL, residualDigest, len(residualPayload)), nil)
	planReq.Header.Set("Authorization", "Bearer worker-direct")
	planReq.Header.Set(artifacts.HeaderAssignmentID, assignment.AssignmentID)
	planReq.Header.Set(artifacts.HeaderAttemptID, assignment.AttemptID)
	planReq.Header.Set(artifacts.HeaderGeneration, strconv.FormatInt(assignment.Generation, 10))
	planReq.Header.Set(artifacts.HeaderCoordinatorEpoch, strconv.FormatInt(assignment.CoordinatorEpoch, 10))
	planResp, err := http.DefaultClient.Do(planReq)
	if err != nil {
		t.Fatal(err)
	}
	var directPlan artifacts.TransferPlan
	_ = json.NewDecoder(planResp.Body).Decode(&directPlan)
	planResp.Body.Close()

	if directPlan.Mode != "direct" || directPlan.FinalizeURL == "" {
		t.Fatalf("expected direct plan with FinalizeURL, got: %+v", directPlan)
	}
	parsedDirect, err := url.Parse(directPlan.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(parsedDirect.Path, "/.staging/") {
		t.Fatalf("presigned PUT URL must target isolated .staging/ prefix, got %s", parsedDirect.Path)
	}
	expSecs, _ := strconv.Atoi(parsedDirect.Query().Get("X-Amz-Expires"))
	if expSecs <= 0 || expSecs > int(artifacts.ScopedTransferTTL/time.Second) {
		t.Fatalf("presigned TTL = %ds exceeds ScopedTransferTTL", expSecs)
	}

	// Revoke worker credential BEFORE upload/finalize!
	grants[0].Revoked = true

	// Simulate worker still using the already-issued presigned URL during residual window:
	s3Put, _ := http.NewRequest(http.MethodPut, directPlan.URL, bytes.NewReader(residualPayload))
	for k, v := range directPlan.Headers {
		s3Put.Header.Set(k, v)
	}
	s3Resp, err := http.DefaultClient.Do(s3Put)
	if err != nil {
		t.Fatal(err)
	}
	s3Resp.Body.Close()

	// Canonical CAS MUST NOT see the uncommitted staged upload!
	if tiered.Has(residualDigest) {
		t.Fatal("residual presigned S3 upload leaked into canonical CAS without finalize")
	}

	// Finalize with revoked worker credential MUST fail with 403!
	finReq, _ := http.NewRequest(http.MethodPost, srv.URL+directPlan.FinalizeURL, http.NoBody)
	finReq.Header.Set("Authorization", "Bearer worker-direct")
	finReq.Header.Set(artifacts.HeaderAssignmentID, assignment.AssignmentID)
	finReq.Header.Set(artifacts.HeaderAttemptID, assignment.AttemptID)
	finReq.Header.Set(artifacts.HeaderGeneration, strconv.FormatInt(assignment.Generation, 10))
	finReq.Header.Set(artifacts.HeaderCoordinatorEpoch, strconv.FormatInt(assignment.CoordinatorEpoch, 10))
	finReq.Header.Set(artifacts.HeaderUploadGrant, directPlan.UploadGrant)
	finResp, err := http.DefaultClient.Do(finReq)
	if err != nil {
		t.Fatal(err)
	}
	finResp.Body.Close()
	if finResp.StatusCode != http.StatusForbidden {
		t.Fatalf("revoked worker finalize status = %d, want 403", finResp.StatusCode)
	}

	// 3. Simulate coordinator restart: StartCoordinator advances epoch & aborts incomplete transfers,
	// and ReconcileArtifactTransfers removes the orphaned .staging/ object from S3!
	_ = NewCoordinator(st)
	if err := ReconcileArtifactTransfers(ctx, st, tiered); err != nil {
		t.Fatalf("ReconcileArtifactTransfers: %v", err)
	}
	s3Mu.Lock()
	for k := range s3Objects {
		if strings.HasPrefix(k, ".staging/") {
			s3Mu.Unlock()
			t.Fatalf("restart reconciliation left staged S3 object %q behind", k)
		}
	}
	s3Mu.Unlock()
}

func TestF11ManagedCleanupDrainsExistingArtifactGrants(t *testing.T) {
	for _, trigger := range []string{"cancellation", "execution timeout", "late completion"} {
		t.Run(trigger, func(t *testing.T) { testManagedArtifactFence(t, trigger) })
	}
}

func testManagedArtifactFence(t *testing.T, trigger string) {
	t.Helper()
	driver, err := artifacts.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	grants := []AccessGrant{{Token: "scoped-token", WorkerID: "worker", Permissions: []string{"worker"}}}
	st, c, srv := setupScopedArtifactHarness(t, driver, state.AssignmentArtifactQuota{}, &grants)
	a := registerAndClaimScopedAssignment(t, srv.URL, "worker", "scoped-token", c, st, "run", "activation", "attempt", nil, 2)
	now := time.Now()
	if _, _, err := st.ReserveEnvironment(state.ManagedEnvironment{
		ID: "env", RunID: a.RunID, Generation: 1, ProfileName: "sandbox", WorkerID: "worker",
		State: state.EnvStateReady, ExpiresAt: now.Add(time.Hour), ArtifactTransferGraceSeconds: 30,
	}, 1); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, digest, grant string, body []byte, want int) []byte {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer scoped-token")
		req.Header.Set(artifacts.HeaderAssignmentID, a.AssignmentID)
		req.Header.Set(artifacts.HeaderAttemptID, a.AttemptID)
		req.Header.Set(artifacts.HeaderGeneration, strconv.FormatInt(a.Generation, 10))
		req.Header.Set(artifacts.HeaderCoordinatorEpoch, strconv.FormatInt(a.CoordinatorEpoch, 10))
		req.Header.Set(artifacts.HeaderUploadGrant, grant)
		req.Header.Set("X-Artifact-SHA256", digest)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want {
			t.Fatalf("%s %s: got %d %s, want %d (%v)", method, path, res.StatusCode, raw, want, err)
		}
		return raw
	}
	reserve := func(body []byte) artifacts.TransferPlan {
		t.Helper()
		var p artifacts.TransferPlan
		if err := json.Unmarshal(request(http.MethodGet,
			fmt.Sprintf("/v1/artifacts/%s/transfer?method=PUT&size=%d", shaDigest(body), len(body)),
			"", "", nil, http.StatusOK), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	payload := []byte("output already granted")
	digest := shaDigest(payload)
	p := reserve(payload)
	abandoned := []byte("second granted output")
	abandonedPlan := reserve(abandoned)

	committed := []byte("verified output committed before publication")
	committedPlan := reserve(committed)
	committedDigest := shaDigest(committed)
	request(http.MethodPut, committedPlan.URL, committedDigest, committedPlan.UploadGrant, committed, http.StatusCreated)
	request(http.MethodPost, committedPlan.FinalizeURL, committedDigest, committedPlan.UploadGrant, nil, http.StatusOK)
	if err := st.VerifyAssignmentCommittedArtifacts("worker", a.AssignmentID, a.Generation, []string{committedDigest}); err != nil {
		t.Fatalf("committed upload is unavailable before fencing: %v", err)
	}

	var assignment struct {
		ExecutionDeadline time.Time `json:"executionDeadline"`
	}
	if err := json.Unmarshal(a.Request, &assignment); err != nil || assignment.ExecutionDeadline.IsZero() {
		t.Fatalf("assignment is missing its execution deadline: %v", err)
	}
	switch trigger {
	case "cancellation":
		if err := st.CancelRunWork(a.RunID); err != nil {
			t.Fatal(err)
		}
	case "execution timeout":
		if expired, err := st.ExpireExecutingAttempt(a.AttemptID, assignment.ExecutionDeadline); !expired || err != nil {
			t.Fatalf("execution timeout failed to fence the assignment: %t %v", expired, err)
		}
	case "late completion":
		if accepted, err := st.CompleteWorkerAssignment(state.Assignment{
			RunID: a.RunID, ActivationID: a.ActivationID, WorkerID: "worker", AssignmentID: a.AssignmentID,
			AttemptID: a.AttemptID, CoordinatorEpoch: a.CoordinatorEpoch, Generation: a.Generation,
		}, "succeeded", assignment.ExecutionDeadline); accepted || err != nil {
			t.Fatalf("late completion was not fenced: %t %v", accepted, err)
		}
	}

	until, lost, err := st.ArtifactDrainStatus(a.RunID, "worker", time.Now(), false)
	if err != nil || until.IsZero() || lost {
		t.Fatalf("drain status = %v, %v, %v", until, lost, err)
	}
	if err := st.CancelRunWork(a.RunID); err != nil {
		t.Fatal(err)
	}
	if second, _, _ := st.ArtifactDrainStatus(a.RunID, "worker", time.Now(), false); !until.Equal(second) {
		t.Fatalf("repeated cancellation extended the drain: %v to %v", until, second)
	}
	if _, err := st.ReconcileIncompleteArtifactTransfers(time.Now()); err != nil {
		t.Fatal(err)
	}
	request(http.MethodGet, "/v1/artifacts/"+digest+fmt.Sprintf("/transfer?method=PUT&size=%d", len(payload)), "", "", nil, http.StatusConflict)
	request(http.MethodGet, "/v1/artifacts/"+digest+"/transfer?method=GET", "", "", nil, http.StatusConflict)
	request(http.MethodPut, p.URL, digest, p.UploadGrant, payload, http.StatusCreated)
	if _, err := st.StartCoordinator(); err != nil {
		t.Fatal(err)
	}
	request(http.MethodPost, p.FinalizeURL, digest, p.UploadGrant, nil, http.StatusOK)
	request(http.MethodPost, p.FinalizeURL, digest, p.UploadGrant, nil, http.StatusOK)
	if !driver.Has(digest) {
		t.Fatal("granted bytes were not retained")
	}
	if err := st.VerifyAssignmentCommittedArtifacts("worker", a.AssignmentID, a.Generation, []string{digest}); err == nil {
		t.Fatal("cleanup artifact was authorized as an assignment result")
	}
	events, err := st.GetEvents(a.RunID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, event := range events {
		if event.Type == state.EventArtifactSnapshot {
			snapshot, _ := event.Payload["snapshot"].(map[string]any)
			digest, _ := snapshot["digest"].(string)
			seen[digest]++
		}
	}
	if len(seen) != 2 || seen[digest] != 1 || seen[committedDigest] != 1 {
		t.Fatalf("expected one retained snapshot for each completed upload: %v", seen)
	}
	if err := st.VerifyAssignmentCommittedArtifacts("worker", a.AssignmentID, a.Generation, []string{committedDigest}); err == nil {
		t.Fatal("retained pre-fence upload was authorized as an assignment result")
	}

	until, lost, err = st.ArtifactDrainStatus(a.RunID, "worker", time.Now(), true)
	if err != nil || !until.IsZero() || !lost {
		t.Fatalf("forced cleanup status = %v, %v, %v", until, lost, err)
	}
	request(http.MethodPut, abandonedPlan.URL, shaDigest(abandoned), abandonedPlan.UploadGrant, abandoned, http.StatusForbidden)
}
