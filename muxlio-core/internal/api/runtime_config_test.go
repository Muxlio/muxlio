package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/subsystemhealth"
)

type stubRuntimeConfigRunner struct {
	Runner
	snapshot RuntimeConfigSnapshot
}

func (s *stubRuntimeConfigRunner) InspectRuntimeConfig(_ context.Context) (RuntimeConfigSnapshot, error) {
	return s.snapshot, nil
}

func TestRuntimeConfigAuthorizationAndObservedState(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "runtime-config.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	if err := store.RegisterWorker(state.Worker{
		ID:       "w1",
		Capacity: 4,
		LastSeen: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterWorker(state.Worker{
		ID:       "w2",
		Capacity: 2,
		Draining: true,
		LastSeen: now.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	health := subsystemhealth.NewTracker()
	health.RecordSuccess("storage", nil)

	runner := &stubRuntimeConfigRunner{
		snapshot: RuntimeConfigSnapshot{
			ServiceVersion: "0.2.0-test",
			StartedAt:      now.Add(-5 * time.Minute),
			DeploymentMode: "service",
			Effective: RuntimeConfigEffective{
				Addr:           "127.0.0.1:7600",
				WorkerCapacity: 4,
			},
			Comparison: RuntimeConfigComparison{
				Status: "in_sync",
			},
			Validation: RuntimeConfigValidation{
				Static:  RuntimeConfigValidationGroup{Status: "valid"},
				Runtime: RuntimeConfigValidationGroup{Status: "ready"},
			},
		},
	}

	const adminToken = "admin-secret"
	const workerToken = "worker-secret"
	const scopedToken = "scoped-secret"
	handler := WithAuth(
		NewRouterWithArtifactsAndHealth(store, runner, nil, health),
		adminToken,
		workerToken,
		AccessGrant{
			GrantID:     "reader",
			Token:       scopedToken,
			Permissions: []string{"read", "environments:read", "workflows:read", "automations:read"},
		},
	)

	// Unauthenticated -> 401
	req := httptest.NewRequest(http.MethodGet, "/v1/system/config", nil)
	req.RemoteAddr = "203.0.113.10:1234"
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", resp.Code)
	}

	// Worker token -> 403
	req = httptest.NewRequest(http.MethodGet, "/v1/system/config", nil)
	req.RemoteAddr = "203.0.113.10:1234"
	req.Header.Set("Authorization", "Bearer "+workerToken)
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusForbidden {
		t.Fatalf("worker token status = %d, want 403", resp.Code)
	}

	// Scoped grant -> 403
	req = httptest.NewRequest(http.MethodGet, "/v1/system/config", nil)
	req.RemoteAddr = "203.0.113.10:1234"
	req.Header.Set("Authorization", "Bearer "+scopedToken)
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusForbidden {
		t.Fatalf("scoped grant status = %d, want 403", resp.Code)
	}

	// Method not allowed for POST
	req = httptest.NewRequest(http.MethodPost, "/v1/system/config", nil)
	req.RemoteAddr = "203.0.113.10:1234"
	req.Header.Set("Authorization", "Bearer "+adminToken)
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", resp.Code)
	}

	// Admin token -> 200 with Cache-Control: no-store and observed state
	req = httptest.NewRequest(http.MethodGet, "/v1/system/config", nil)
	req.RemoteAddr = "203.0.113.10:1234"
	req.Header.Set("Authorization", "Bearer "+adminToken)
	resp = httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("admin status = %d: %s", resp.Code, resp.Body.String())
	}
	if cc := resp.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	var got RuntimeConfigSnapshot
	if err := json.Unmarshal(resp.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Observed.RegisteredWorkers != 2 || got.Observed.ConnectedWorkers != 1 || got.Observed.DrainingWorkers != 1 || got.Observed.TotalCapacity != 6 {
		t.Fatalf("unexpected observed workers: %+v", got.Observed)
	}
	if len(got.Observed.Subsystems) != 1 || got.Observed.Subsystems[0].Name != "storage" || got.Observed.Subsystems[0].Status != "ok" {
		t.Fatalf("unexpected observed subsystems: %+v", got.Observed.Subsystems)
	}
}

func TestRuntimeConfigUnavailableWithoutProvider(t *testing.T) {
	handler := WithAuth(NewRouter(state.New(), nil), "admin-secret", "")
	req := httptest.NewRequest(http.MethodGet, "/v1/system/config", nil)
	req.RemoteAddr = "203.0.113.10:1234"
	req.Header.Set("Authorization", "Bearer admin-secret")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.Code)
	}
}
