package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
)

func TestIdleMaintenanceWaitsForRequestsAndProtectsRunningEngines(t *testing.T) {
	root := t.TempDir()
	store, err := sqlite.Open(filepath.Join(root, "data", "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	local, err := artifacts.NewLocal(filepath.Join(root, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	if err = store.CreateRun(&state.Run{ID: "expired"}); err != nil {
		t.Fatal(err)
	}
	if err = store.SetRunState("expired", "succeeded"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "runs", "expired", "scratch")
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("temporary"), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(48 * time.Hour)
	var gate sync.RWMutex
	gate.RLock()
	report, err := cleanupIdleRuntimeAt(store, local, root, &gate, now)
	gate.RUnlock()
	if err != nil || report != nil {
		t.Fatal("maintenance ran during HTTP request", err)
	}
	if err = store.CreateRun(&state.Run{ID: "active"}); err != nil {
		t.Fatal(err)
	}
	if err = store.SetRunState("active", "running"); err != nil {
		t.Fatal(err)
	}
	if report, err = cleanupIdleRuntimeAt(store, local, root, &gate, now); err != nil || report != nil {
		t.Fatal("maintenance ran during active engine", err)
	}
	if _, err = os.Stat(path); err != nil {
		t.Fatal("busy cleanup removed workspace")
	}
	if err = store.SetRunState("active", "succeeded"); err != nil {
		t.Fatal(err)
	}
	// An explicitly pinned run is expired by age but must survive the same
	// automatic cleanup that removes the expired run's workspace.
	if err = store.CreateRun(&state.Run{ID: "pinned"}); err != nil {
		t.Fatal(err)
	}
	if err = store.SetRunState("pinned", "succeeded"); err != nil {
		t.Fatal(err)
	}
	if err = store.PinRetention("run", "pinned", true); err != nil {
		t.Fatal(err)
	}
	pinnedPath := filepath.Join(root, "runs", "pinned", "scratch")
	if err = os.MkdirAll(filepath.Dir(pinnedPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(pinnedPath, []byte("pinned"), 0600); err != nil {
		t.Fatal(err)
	}
	tiered := artifacts.Tiered{S3: artifacts.Fallback{Primary: local, Local: local}, Local: local}
	if report, err = cleanupIdleRuntimeAt(store, tiered, root, &gate, now); err != nil || report == nil || !report.Applied {
		t.Fatal("idle cleanup with tiered storage did not apply", err)
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("expired scratch remains")
	}
	if _, err = os.Stat(pinnedPath); err != nil {
		t.Fatal("automatic cleanup removed pinned workspace", err)
	}
}

func TestIdleMaintenanceWaitsForNonTerminalRuns(t *testing.T) {
	for _, blockerState := range []string{"created", "running", "waiting", "paused"} {
		t.Run(blockerState, func(t *testing.T) {
			root := t.TempDir()
			store, err := sqlite.Open(filepath.Join(root, "data", "coordinator.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			local, err := artifacts.NewLocal(filepath.Join(root, "artifacts"))
			if err != nil {
				t.Fatal(err)
			}
			if err = store.CreateRun(&state.Run{ID: "expired"}); err != nil {
				t.Fatal(err)
			}
			if err = store.SetRunState("expired", "succeeded"); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "runs", "expired", "scratch")
			if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(path, []byte("temporary"), 0600); err != nil {
				t.Fatal(err)
			}
			if err = store.CreateRun(&state.Run{ID: "blocker"}); err != nil {
				t.Fatal(err)
			}
			if err = store.SetRunState("blocker", blockerState); err != nil {
				t.Fatal(err)
			}
			now := time.Now().Add(48 * time.Hour)
			var gate sync.RWMutex
			report, err := cleanupIdleRuntimeAt(store, local, root, &gate, now)
			if err != nil || report != nil {
				t.Fatalf("automatic cleanup ran while a run was %s: %+v %v", blockerState, report, err)
			}
			if _, err = os.Stat(path); err != nil {
				t.Fatal("busy cleanup removed expired workspace", err)
			}
			if err = store.SetRunState("blocker", "succeeded"); err != nil {
				t.Fatal(err)
			}
			if report, err = cleanupIdleRuntimeAt(store, local, root, &gate, now); err != nil || report == nil || !report.Applied {
				t.Fatalf("idle cleanup after blocker finished did not apply: %+v %v", report, err)
			}
			if _, err = os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("expired scratch remains after runtime became idle")
			}
		})
	}
}

func TestRetentionCleanupLoopRunsOnIntervalAndStopsWithContext(t *testing.T) {
	if retentionCleanupInterval != 15*time.Minute {
		t.Fatalf("automatic cleanup interval = %v, want 15m", retentionCleanupInterval)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ticks := make(chan struct{}, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runRetentionCleanupLoop(ctx, 50*time.Millisecond, func() {
			select {
			case ticks <- struct{}{}:
			default:
			}
		})
	}()
	// The first automatic check happens one interval after startup, not
	// immediately.
	select {
	case <-ticks:
		t.Fatal("cleanup ran before the first interval elapsed")
	case <-time.After(10 * time.Millisecond):
	}
	for i := 0; i < 2; i++ {
		select {
		case <-ticks:
		case <-time.After(2 * time.Second):
			t.Fatalf("cleanup tick %d did not run on the interval", i+1)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup loop did not stop with its context")
	}
	// Drain any tick already queued before cancellation, then confirm the
	// stopped loop stays silent for several more intervals.
drain:
	for {
		select {
		case <-ticks:
			continue
		default:
			break drain
		}
	}
	select {
	case <-ticks:
		t.Fatal("cleanup ran after the loop stopped")
	case <-time.After(120 * time.Millisecond):
	}
}
