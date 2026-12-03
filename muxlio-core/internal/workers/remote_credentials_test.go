package workers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/artifacts"
)

func TestRemoteWorkerCredentialAudience(t *testing.T) {
	newCoordinator := func() (*httptest.Server, <-chan bool) {
		receivedBearer := make(chan bool, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/workers/register" {
				t.Errorf("unexpected worker request: %s", r.URL.Path)
			}
			receivedBearer <- r.Header.Get("Authorization") != ""
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)
		return srv, receivedBearer
	}
	origin, originBearer := newCoordinator()
	other, otherBearer := newCoordinator()
	credentialFile := filepath.Join(t.TempDir(), "credentials.json")
	if err := writeAtomicWorkerJSON(credentialFile, persistedWorkerCredentialState{
		WorkerID: "worker", CoordinatorURL: origin.URL, WorkerToken: "saved-credential",
		ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		server    *httptest.Server
		bearer    <-chan bool
		wantToken bool
	}{
		{name: "matching coordinator", server: origin, bearer: originBearer, wantToken: true},
		{name: "different coordinator", server: other, bearer: otherBearer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := RunRemoteWorker(ctx, RemoteWorkerConfig{
				WorkerID: "worker", CoordinatorURL: tc.server.URL + "/", CredentialStateFile: credentialFile,
			}, NewFake())
			if err == nil {
				t.Fatal("expected the test coordinator to reject registration")
			}
			select {
			case sent := <-tc.bearer:
				if sent != tc.wantToken {
					t.Fatalf("sent bearer = %v, want %v", sent, tc.wantToken)
				}
			default:
				t.Fatalf("worker did not attempt registration: %v", err)
			}
		})
	}
}

func TestRemoteWorkerArtifactUploadUsesRenewedCredential(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, err := json.Marshal(ExecuteRequest{
		Executor: "test/echo",
		Outputs:  map[string]OutputDecl{"file": {Path: "out.txt", Mime: "text/plain"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var assigned atomic.Bool
	var renewed sync.Once
	started := make(chan struct{})
	newCredentialInUse := make(chan struct{})
	completed := make(chan remoteCompletion, 1)
	const base = "http://isolated"
	client := &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch path.Base(req.URL.Path) {
		case "register":
			json.NewEncoder(w).Encode(remoteRegistrationResult{CoordinatorEpoch: 1})
		case "assignments":
			if assigned.Swap(true) {
				w.WriteHeader(http.StatusNoContent)
			} else {
				json.NewEncoder(w).Encode(remoteAssignment{AssignmentID: "slot", RunID: "run", ActivationID: "act", AttemptID: "attempt", CoordinatorEpoch: 1, Generation: 1, Request: raw})
			}
		case "renew":
			select {
			case <-started:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
			json.NewEncoder(w).Encode(map[string]string{"workerToken": "new-credential", "expiresAt": time.Now().Add(time.Hour).Format(time.RFC3339Nano)})
		case "heartbeat":
			if req.Header.Get("Authorization") == "Bearer new-credential" {
				renewed.Do(func() { close(newCredentialInUse) })
			}
			json.NewEncoder(w).Encode(remoteHeartbeatResult{CoordinatorEpoch: 1, LeaseSeconds: 30})
		case "transfer", "upload":
			if req.Header.Get("Authorization") != "Bearer new-credential" || req.Header.Get(artifacts.HeaderAssignmentID) != "slot" {
				w.WriteHeader(http.StatusUnauthorized)
			} else if path.Base(req.URL.Path) == "transfer" {
				digest := strings.TrimPrefix(strings.TrimSuffix(req.URL.Path, "/transfer"), "/v1/artifacts/")
				json.NewEncoder(w).Encode(artifacts.TransferPlan{Digest: digest, Method: http.MethodPut, Mode: "proxy", URL: "/upload"})
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		case "complete":
			var completion remoteCompletion
			if err := json.NewDecoder(req.Body).Decode(&completion); err != nil {
				t.Error(err)
			}
			completed <- completion
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		return w.Result(), nil
	})}
	workBase := t.TempDir()
	stateFile := filepath.Join(workBase, "credentials.json")
	if err := writeAtomicWorkerJSON(stateFile, persistedWorkerCredentialState{
		WorkerID: "worker", CoordinatorURL: base, WorkerToken: "old-credential",
		ExpiresAt: time.Now().Add(time.Second).Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}
	executor := NewFake().WithHandler(func(req ExecuteRequest) (ExecuteResult, error) {
		close(started)
		select {
		case <-newCredentialInUse:
			return ExecuteResult{Outputs: map[string]any{"file": map[string]any{"data": "output"}}}, nil
		case <-req.Context.Done():
			return ExecuteResult{}, req.Context.Err()
		}
	})
	stopped := make(chan error, 1)
	go func() {
		stopped <- RunRemoteWorker(ctx, RemoteWorkerConfig{
			WorkerID: "worker", CoordinatorURL: base, CredentialStateFile: stateFile,
			HTTPClient: client, WorkBase: workBase, HeartbeatInterval: 10 * time.Millisecond,
		}, executor)
	}()
	select {
	case result := <-completed:
		if result.State != "succeeded" || result.Outputs["file"] == nil {
			t.Errorf("completion = %+v, error = %+v", result, result.Error)
		}
	case err := <-stopped:
		t.Fatalf("worker stopped before completion: %v", err)
	case <-ctx.Done():
		t.Error("timed out waiting for completion")
	}
	cancel()
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

func TestRemoteWorkerDoesNotForwardCredentialOnRedirect(t *testing.T) {
	redirected := make(chan struct{}, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirected <- struct{}{}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer target.Close()
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer coordinator.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := RunRemoteWorker(ctx, RemoteWorkerConfig{
		WorkerID: "worker", CoordinatorURL: coordinator.URL, Token: "test-credential",
	}, NewFake())
	if err == nil {
		t.Fatal("expected redirected registration to fail")
	}
	select {
	case <-redirected:
		t.Fatal("worker followed a coordinator redirect")
	default:
	}
}
