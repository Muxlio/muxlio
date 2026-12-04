package recovery_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/testaccounting"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestLifecyclePendingReceiptSurvivesKilledWorker(t *testing.T) {
	dir := t.TempDir()
	store := lifecycleOpen(t, filepath.Join(dir, "state.db"))
	c := api.NewCoordinator(store)
	blobs, err := artifacts.NewLocal(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	c.Artifacts = blobs
	handler := api.NewRouterWithArtifacts(store, nil, blobs, api.NewWorkerProtocolHandler(c))
	reached := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	var deliveries atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/complete") && deliveries.Add(1) == 1 {
			// The worker has synced its outbox by the time the request arrives.
			// Hold delivery outside the coordinator until the worker is killed.
			var payload json.RawMessage
			_ = json.NewDecoder(r.Body).Decode(&payload)
			close(reached)
			<-release
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	adapters, ledger := lifecycleScript(t)
	work := t.TempDir()
	kill := lifecycleStartProcess(t, lifecycleProcessConfig{Kind: "worker", URL: server.URL, Adapters: adapters, Work: work})
	attempt := outboxDispatch(t, c, store, workers.ExecuteRequest{Executor: "test/lifecycle", Outputs: map[string]workers.OutputDecl{"file": {Path: "result.txt", Mime: "text/plain"}}})
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("worker never reached completion delivery")
	}
	kill()
	pending := filepath.Join(work, "pending-completions")
	entries, err := os.ReadDir(pending)
	if err != nil || len(entries) != 1 {
		t.Fatalf("pending receipts = %v, %v", entries, err)
	}
	raw, err := os.ReadFile(filepath.Join(pending, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}

	stop := lifecycleWorker(t, lifecycleWorkerConfig(server.URL, work), workers.NewScriptExecutor(adapters, work))
	lifecycleWait(t, "durable diagnostic acknowledgement and receipt cleanup", func() bool {
		diagnostic, _ := store.WorkerDiagnostic(attempt)
		entries, _ := os.ReadDir(pending)
		return len(entries) == 0 && bytes.Contains(diagnostic, []byte(state.CompletionDigest(raw)))
	})
	stop()
	if saved, err := store.WorkerResult(attempt); err != nil || len(saved) != 0 {
		t.Fatalf("replacement adopted a fenced result: %s (%v)", saved, err)
	}
	if deliveries.Load() != 2 {
		t.Fatalf("completion deliveries = %d", deliveries.Load())
	}
	diagnostic, err := store.WorkerDiagnostic(attempt)
	if err != nil {
		t.Fatal(err)
	}
	var evidence workers.ExecuteResult
	if err := json.Unmarshal(diagnostic, &evidence); err != nil {
		t.Fatal(err)
	}
	lifecycleArtifact(t, blobs, evidence.Outputs)
	lifecycleEffects(t, ledger, 1)
}

func outboxDispatch(t *testing.T, c *api.Coordinator, store *sqlite.Store, req workers.ExecuteRequest) string {
	t.Helper()
	const id = "outbox-attempt"
	if err := store.CreateRun(&state.Run{ID: "outbox-run", WorkflowName: "outbox"}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.EnqueueDispatch(state.Dispatch{AssignmentID: id, AttemptID: id, RunID: "outbox-run", ActivationID: "step", Executor: req.Executor, Request: raw}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestLifecycleCompletionDispositionsAcrossCoordinatorRestart(t *testing.T) {
	for _, committed := range []bool{false, true} {
		name := "diagnostic-only"
		if committed {
			name = "already-committed"
		}
		t.Run(name, func(t *testing.T) {
			db := filepath.Join(t.TempDir(), "state.db")
			store := lifecycleOpen(t, db)
			c := api.NewCoordinator(store)
			attempt := outboxDispatch(t, c, store, workers.ExecuteRequest{Executor: "test/lifecycle"})
			if err := store.RecordExecutionAttempt(state.ExecutionAttempt{ID: attempt, RunID: "outbox-run", ActivationID: "step", State: "running"}); err != nil {
				t.Fatal(err)
			}
			const worker = "fault-worker"
			if _, err := c.Register(api.WorkerRegistration{WorkerID: worker, InstanceID: "worker-1", Capacity: 1, Capabilities: []api.WorkerCapability{lifecycleCapability()}}); err != nil {
				t.Fatal(err)
			}
			a, err := c.NextAssignmentForInstance(worker, "worker-1")
			if err != nil || a == nil {
				t.Fatalf("assignment = %v, %v", a, err)
			}
			req := api.WorkerCompletion{AssignmentID: a.AssignmentID, AttemptID: a.AttemptID, RunID: a.RunID, ActivationID: a.ActivationID, Generation: a.Generation, CoordinatorEpoch: a.CoordinatorEpoch, State: "succeeded", Accounting: testaccounting.Tokens(9, 0, 0)}
			post := func(c *api.Coordinator, wantStatus int, wantDisposition string) []byte {
				t.Helper()
				raw, err := json.Marshal(req)
				if err != nil {
					t.Fatal(err)
				}
				w := httptest.NewRecorder()
				api.NewWorkerProtocolHandler(c).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/workers/"+worker+"/assignments/complete", bytes.NewReader(raw)))
				var ack state.CompletionAcknowledgement
				if err := json.Unmarshal(w.Body.Bytes(), &ack); err != nil || ack.Disposition != wantDisposition || ack.ReceiptDigest != state.CompletionDigest(raw) || w.Code != wantStatus {
					t.Fatalf("completion response = %d %s (%v), want %d %s", w.Code, w.Body, err, wantStatus, wantDisposition)
				}
				return raw
			}
			if committed {
				post(c, http.StatusAccepted, state.CompletionCommitted)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store = lifecycleOpen(t, db)
			c = api.NewCoordinator(store)
			if committed {
				post(c, http.StatusAccepted, state.CompletionDuplicate)
			} else {
				post(c, http.StatusAccepted, state.CompletionDiagnostic)
			}

			// Change the receipt under the same assignment identity. Its evidence is
			// retained independently of the canonical result.
			req.Accounting = testaccounting.Tokens(10, 0, 0)
			changed := post(c, http.StatusAccepted, state.CompletionDiagnostic)
			if committed {
				diagnostic, err := store.WorkerDiagnostic(attempt)
				if err != nil || !bytes.Contains(diagnostic, []byte(state.CompletionDigest(changed))) {
					t.Fatalf("conflicting receipt lost: %s (%v)", diagnostic, err)
				}
			}
			saved, err := store.WorkerResult(attempt)
			if err != nil || (len(saved) != 0) != committed {
				t.Fatalf("worker result = %s (%v)", saved, err)
			}
			entries, err := store.ListExecutionAttempts(req.RunID, "")
			if err != nil {
				t.Fatal(err)
			}
			if committed {
				if len(entries) != 1 || !testaccounting.Equal(entries[0].Accounting, testaccounting.Tokens(9, 0, 0)) {
					t.Fatalf("committed accounting = %+v", entries)
				}
			} else if len(entries) != 1 || entries[0].Accounting != nil {
				t.Fatalf("diagnostic created accounting: %+v", entries)
			}
			events, err := store.GetEvents(req.RunID, 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			updates := 0
			for _, event := range events {
				if event.Type == state.EventAccountingUpdated {
					updates++
				}
			}
			if (committed && updates != 1) || (!committed && updates != 0) {
				t.Fatalf("accounting updates = %d", updates)
			}
			req.CoordinatorEpoch++
			post(c, http.StatusConflict, state.CompletionRejected)
		})
	}
}

func TestLifecyclePersistenceFailureStopsAdmission(t *testing.T) {
	dir := t.TempDir()
	store := lifecycleOpen(t, filepath.Join(dir, "state.db"))
	c := api.NewCoordinator(store)
	server := httptest.NewServer(api.NewWorkerProtocolHandler(c))
	t.Cleanup(server.Close)
	cfg := lifecycleWorkerConfig(server.URL, t.TempDir())
	cfg.Capacity = 1
	blocked := filepath.Join(cfg.WorkBase, "pending-completions")
	degraded := make(chan struct{}, 1)
	settled := make(chan struct{}, 1)
	var polls atomic.Int32
	cfg.HTTPClient = &http.Client{Transport: lifecycleTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/assignments") {
			polls.Add(1)
		}
		if strings.HasSuffix(req.URL.Path, "/heartbeat") {
			body, err := io.ReadAll(req.Body)
			req.Body.Close()
			if err != nil {
				return nil, err
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			var heartbeat struct {
				Draining       bool     `json:"draining"`
				Active         []string `json:"activeAssignments"`
				AvailableSlots int      `json:"availableSlots"`
			}
			if err := json.Unmarshal(body, &heartbeat); err != nil {
				return nil, err
			}
			if heartbeat.Draining && heartbeat.AvailableSlots == 0 {
				select {
				case degraded <- struct{}{}:
				default:
				}
				if len(heartbeat.Active) == 0 {
					select {
					case settled <- struct{}{}:
					default:
					}
				}
			}
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	executor := lifecycleExecutor(func(req workers.ExecuteRequest) (workers.ExecuteResult, error) {
		if err := os.WriteFile(blocked, []byte("blocks directory creation"), 0600); err != nil {
			return workers.ExecuteResult{}, err
		}
		return workers.ExecuteResult{Outputs: map[string]any{"value": "held in memory"}}, nil
	})
	attempt := outboxDispatch(t, c, store, workers.ExecuteRequest{Executor: "test/lifecycle"})
	stop := lifecycleWorker(t, cfg, executor)
	select {
	case <-degraded:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not report degraded admission")
	}
	lifecycleWait(t, "in-memory completion delivery", func() bool {
		raw, _ := store.WorkerResult(attempt)
		return bytes.Contains(raw, []byte("held in memory"))
	})
	select {
	case <-settled:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not settle the in-memory receipt")
	}
	stop()
	if polls.Load() != 1 {
		t.Fatalf("worker polled after persistence failure: %d polls", polls.Load())
	}
}

func TestLifecyclePendingCompletionContainsRedactedErrors(t *testing.T) {
	store := lifecycleOpen(t, filepath.Join(t.TempDir(), "state.db"))
	c := api.NewCoordinator(store)
	coordinator := api.NewWorkerProtocolHandler(c)
	received := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/complete") {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			received <- raw
			w.WriteHeader(http.StatusConflict)
			return
		}
		coordinator.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	adapters, _ := lifecycleScript(t)
	script := filepath.Join(adapters, "test-lifecycle")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
printf '{"error":"failed with %s","outputErrors":{"value":"invalid %s"},"logs":"%s"}' "$SERVICE_TOKEN" "$SERVICE_TOKEN" "$SERVICE_TOKEN"
`), 0700); err != nil {
		t.Fatal(err)
	}
	const secret = "operator-secret-sentinel"
	work := t.TempDir()
	executor := workers.NewScriptExecutor(adapters, work)
	executor.WorkerEnv = map[string]string{"SERVICE_TOKEN": secret}
	outboxDispatch(t, c, store, workers.ExecuteRequest{Executor: "test/lifecycle"})
	stop := lifecycleWorker(t, lifecycleWorkerConfig(server.URL, work), executor)
	var wire []byte
	select {
	case wire = <-received:
	case <-time.After(10 * time.Second):
		t.Fatal("no completion received")
	}
	var files []string
	lifecycleWait(t, "quarantined completion", func() bool {
		files, _ = filepath.Glob(filepath.Join(work, "pending-completions", "quarantine", "*", "*.json"))
		return len(files) == 1
	})
	stop()
	disk, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(wire, disk) || bytes.Contains(disk, []byte(secret)) || !bytes.Contains(disk, []byte("[REDACTED]")) {
		t.Fatal("receipt differs from delivery or redaction failed")
	}
}
