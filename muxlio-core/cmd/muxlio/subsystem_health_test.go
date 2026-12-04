package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muxlio/muxlio-core/internal/api"
	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/environments"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/subsystemhealth"
	"github.com/muxlio/muxlio-core/internal/workers"
)

func TestRuntimeHealthStorageAndMaintenance(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	failedPath := filepath.Join(root, "unavailable.db")
	failing, err := sqlite.Open(failedPath)
	if err != nil {
		t.Fatal(err)
	}
	defer failing.Close()
	injection, err := sql.Open("sqlite", failedPath)
	if err != nil {
		t.Fatal(err)
	}
	defer injection.Close()
	if _, err := injection.Exec("DROP TABLE managed_environments; DROP TABLE coordinator_meta"); err != nil {
		t.Fatal(err)
	}
	working, err := sqlite.Open(filepath.Join(root, "available.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer working.Close()
	driver, err := artifacts.NewLocal(filepath.Join(root, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	tracker := subsystemhealth.NewTracker()
	runner := &serverRunner{
		health: tracker, store: working, ctx: ctx, exec: workers.NewFake(),
		engines: make(map[string]*plan.Engine), workers: make(map[string]chan struct{}),
	}
	workflow := &plan.Plan{IRVersion: "1.0", Name: "independent", Root: "root", Subgraphs: map[string]plan.Subgraph{"root": {}}}
	if _, err := workflow.ComputeDigest(); err != nil {
		t.Fatal(err)
	}

	for _, store := range []*sqlite.Store{failing, working} {
		env := &environments.Manager{Store: store}
		tracker.RecordCycle(ctx, "environment_reconcile", env.ReconcileAll(ctx))
		tracker.RecordCycle(ctx, "artifact_reconcile", api.ReconcileArtifactTransfers(ctx, store, driver))
		// Optional maintenance failures leave admission alone.
		if !tracker.StorageAvailable() {
			t.Fatal("maintenance fenced admission")
		}
		available := store == working
		if !available {
			id, err := runner.CreatePlanRun(workflow, json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			if err := runner.Run(id); err != nil {
				t.Fatal(err)
			}
			run, err := working.GetRun(id)
			if err != nil || run.State != plan.RunSucceeded {
				t.Fatalf("unrelated run = %+v, %v", run, err)
			}
		}
		tracker.RecordCycle(ctx, "storage", probeStorage(ctx, store))
		if got := tracker.AdmissionReadiness().Ready; got != available {
			t.Fatalf("ready = %v, want %v", got, available)
		}
		for _, reading := range tracker.All() {
			if (reading.Status == subsystemhealth.StatusOK) != available {
				t.Fatalf("unexpected reading %+v", reading)
			}
		}
		if (runner.admissionError() == nil) != available {
			t.Fatal("runner admission disagrees with storage")
		}
		if !available {
			tracker.RecordSuccess("storage", nil)
		}
	}
	runner.startDrain()
	if tracker.AdmissionReadiness().Ready {
		t.Fatal("admission ready during drain")
	}
}

func TestDoctorReportsCoordinatorAdmissionAndProgress(t *testing.T) {
	t.Setenv("MUXLIO_TOKEN", "operator")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer operator" || r.URL.Query().Get("kind") != "subsystems" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"admission":  map[string]any{"ready": false, "reason": "Coordinator is draining"},
			"subsystems": []map[string]any{{"name": "artifact_reconcile", "status": "degraded", "consecutiveFailures": 2, "latestFailure": "storage unavailable", "pendingCount": 0, "lastSuccessAt": "2026-01-02T03:04:05Z"}},
		})
	}))
	defer server.Close()
	checks := doctorSubsystemChecks(server.URL, t.TempDir())
	if len(checks) != 2 || checks[0].Passed || !strings.Contains(checks[0].Message, "draining") ||
		!strings.Contains(checks[1].Message, "storage unavailable") || !strings.Contains(checks[1].Message, "0 pending") ||
		!strings.Contains(checks[1].Message, "2026-01-02T03:04:05Z") {
		t.Fatalf("unexpected checks %+v", checks)
	}
}

func TestStatusSubsystemsUsesAuthenticatedOperationsEndpoint(t *testing.T) {
	called := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called <- r.URL.RequestURI()
		if r.Header.Get("Authorization") != "Bearer operator" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"admission":{"ready":true},"subsystems":[]}`))
	}))
	defer server.Close()
	if code := cmdRemote("status", []string{"--subsystems", "--server", server.URL, "--token", "operator"}, t.TempDir()); code != 0 {
		t.Fatalf("status returned %d", code)
	}
	if path := <-called; path != "/v1/operations?kind=subsystems" {
		t.Fatalf("status queried %s", path)
	}
}
