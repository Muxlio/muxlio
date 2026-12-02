package workers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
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
