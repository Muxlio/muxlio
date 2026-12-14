package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/muxlio/muxlio-core/internal/artifacts"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/storage/sqlite"
	"github.com/muxlio/muxlio-core/internal/subsystemhealth"
)

func withMaintenanceGate(next http.Handler, gate *sync.RWMutex) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gate.RLock(); defer gate.RUnlock(); next.ServeHTTP(w, r) })
}

// retentionCleanupInterval is how often automatic retention cleanup checks
// for expired data. A check proceeds only when the runtime is idle (see
// cleanupIdleRuntimeAt and Store.CollectIdleGarbage): active and
// uncertain-state work blocks the check entirely, and pinned work is never
// selected for removal.
const retentionCleanupInterval = 15 * time.Minute

// Runtime cleanup is allowed only with no active HTTP request, engine, or
// unfinished worker assignment. Each apply rechecks idleness and reachability.
func cleanupIdleRuntime(store *sqlite.Store, driver artifacts.Driver, dataDir string, gate *sync.RWMutex) (*sqlite.GCReport, error) {
	return cleanupIdleRuntimeAt(store, driver, dataDir, gate, time.Now())
}
func cleanupIdleRuntimeAt(store *sqlite.Store, driver artifacts.Driver, dataDir string, gate *sync.RWMutex, now time.Time) (*sqlite.GCReport, error) {
	local, ok := artifacts.LocalTier(driver)
	if !ok || !gate.TryLock() {
		return nil, nil
	}
	defer gate.Unlock()
	root := filepath.Join(dataDir, "runs")
	policy := state.DefaultRetention()
	report, err := store.CollectIdleGarbage(local, policy, now, "", root)
	if err != nil || report == nil {
		return report, err
	}
	if len(report.Artifacts)+len(report.Workspaces)+len(report.Events)+len(report.Logs)+len(report.Plans)+len(report.IdempotencyKeys) == 0 {
		return report, nil
	}
	return store.CollectIdleGarbage(local, policy, now, report.Token, root)
}
func runRetentionMaintenance(ctx context.Context, store *sqlite.Store, driver artifacts.Driver, dataDir string, gate *sync.RWMutex, health *subsystemhealth.Tracker) {
	cleanup := func() {
		report, err := cleanupIdleRuntime(store, driver, dataDir, gate)
		if err != nil || report != nil {
			health.RecordCycle(ctx, "retention", err)
		}
		if err != nil {
			return
		}
		if report != nil && report.Applied {
			var bytes int64
			for _, w := range report.Workspaces {
				bytes += w.Bytes
			}
			for _, a := range report.Artifacts {
				bytes += a.Size
			}
			fmt.Fprintf(os.Stderr, "retention cleanup: %d workspaces, %d artifacts, %d bytes removed\n", len(report.Workspaces), len(report.Artifacts), bytes)
		}
	}
	runRetentionCleanupLoop(ctx, retentionCleanupInterval, cleanup)
}

// runRetentionCleanupLoop runs cleanup on every tick of interval until ctx
// is done. The first check happens one interval after startup, matching the
// documented automatic cleanup cadence.
func runRetentionCleanupLoop(ctx context.Context, interval time.Duration, cleanup func()) {
	if interval <= 0 {
		interval = retentionCleanupInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cleanup()
		}
	}
}
