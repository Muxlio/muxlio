package subsystemhealth

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTrackerIdleIsOK(t *testing.T) {
	tr := NewTracker()
	readings := tr.All()
	if len(readings) != 0 {
		t.Fatalf("empty tracker returned readings: %v", readings)
	}
}

func TestTrackerSuccessResetsFailures(t *testing.T) {
	tr := NewTracker()
	for i := 0; i < 3; i++ {
		tr.RecordFailure("loop", errors.New("transient"), nil)
	}
	r, ok := tr.Get("loop")
	if !ok || r.ConsecutiveFailures != 3 || r.Status != StatusDegraded {
		t.Fatalf("want degraded/3: %+v", r)
	}

	tr.RecordSuccess("loop", nil)
	r, _ = tr.Get("loop")
	if r.ConsecutiveFailures != 0 || r.Status != StatusOK || r.LatestFailure != "" || r.LastSuccessAt == nil {
		t.Fatalf("success did not reset: %+v", r)
	}
}

func TestTrackerStuckAfterThreshold(t *testing.T) {
	tr := NewTracker()
	for i := 0; i < stuckThreshold+1; i++ {
		tr.RecordFailure("outbox", errors.New("disk full"), nil)
	}
	r, _ := tr.Get("outbox")
	if r.Status != StatusStuck {
		t.Fatalf("want stuck, got %s", r.Status)
	}
	if r.LatestFailure == "" {
		t.Fatal("latest failure must be set")
	}
}

func TestTrackerDegradedBeforeThreshold(t *testing.T) {
	tr := NewTracker()
	for i := 0; i < stuckThreshold-1; i++ {
		tr.RecordFailure("dispatch", errors.New("network"), nil)
	}
	r, _ := tr.Get("dispatch")
	if r.Status != StatusDegraded {
		t.Fatalf("want degraded, got %s", r.Status)
	}
}

func TestTrackerPendingCount(t *testing.T) {
	tr := NewTracker()
	n := 7
	tr.RecordSuccess("outbox", &n)
	r, _ := tr.Get("outbox")
	if r.PendingCount == nil || *r.PendingCount != 7 {
		t.Fatalf("pending count: %v", r.PendingCount)
	}
}

func TestTrackerRedactsSecrets(t *testing.T) {
	tr := NewTracker()
	tr.RecordFailure("env", errors.New("failed with token=supersecret123456789 in body"), nil)
	r, _ := tr.Get("env")
	if r.LatestFailure == "" {
		t.Fatal("latest failure must be set")
	}
	if strings.Contains(r.LatestFailure, "supersecret123456789") || len(r.LatestFailure) > 512 {
		t.Fatalf("unsafe failure text %q", r.LatestFailure)
	}
}

func TestTrackerAllSortedByName(t *testing.T) {
	tr := NewTracker()
	for _, name := range []string{"z_loop", "a_loop", "m_loop"} {
		tr.RecordSuccess(name, nil)
	}
	all := tr.All()
	if len(all) != 3 {
		t.Fatalf("want 3 readings, got %d", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i].Name < all[i-1].Name {
			t.Fatalf("not sorted: %v", all)
		}
	}
}

func TestTrackerStuckAgeTransition(t *testing.T) {
	tr := NewTracker()
	// Simulate a previous success that is now old.
	tr.RecordSuccess("loop", nil)
	r := tr.readings["loop"]
	old := time.Now().Add(-(stuckAge + time.Second))
	r.LastSuccessAt = &old

	// Enough failures to exceed threshold.
	for i := 0; i < stuckThreshold+1; i++ {
		tr.RecordFailure("loop", errors.New("timeout"), nil)
	}
	got, _ := tr.Get("loop")
	if got.Status != StatusStuck {
		t.Fatalf("want stuck due to age, got %s", got.Status)
	}
}

func TestTrackerNilErrorIgnored(t *testing.T) {
	tr := NewTracker()
	tr.RecordFailure("loop", nil, nil)
	_, ok := tr.Get("loop")
	if ok {
		t.Fatal("nil error must not create a reading")
	}
}

func TestTrackerLimitsRepeatedFailureLogs(t *testing.T) {
	tr := NewTracker()
	failures := 0
	tr.OnTransition = func(reading SubsystemReading) {
		if reading.Status != StatusOK {
			failures++
		}
	}
	for i := 0; i < 100; i++ {
		tr.RecordFailure("loop", errors.New("offline"), nil)
		tr.RecordSuccess("loop", nil)
	}
	if failures != 1 {
		t.Fatalf("logged %d failures", failures)
	}
}

func TestOverdueCycleAndIdleRecovery(t *testing.T) {
	tr := NewTracker()
	tr.StartCycle("loop", -time.Second)
	reading, _ := tr.Get("loop")
	if reading.Status != StatusStuck || reading.CycleStartedAt == nil {
		t.Fatalf("reading = %+v", reading)
	}
	zero := 0
	tr.RecordSuccess("loop", &zero)
	reading, _ = tr.Get("loop")
	if reading.Status != StatusOK || reading.CycleStartedAt != nil || reading.PendingCount == nil || *reading.PendingCount != 0 {
		t.Fatalf("recovered = %+v", reading)
	}
}

func TestAdmissionReadinessCodes(t *testing.T) {
	tr := NewTracker()
	if readiness := tr.AdmissionReadiness(); !readiness.Ready || readiness.Code != "" || readiness.Reason != "" {
		t.Fatalf("healthy admission = %+v", readiness)
	}
	for i := 0; i < StuckThreshold+1; i++ {
		tr.RecordFailure("storage", errors.New("database is locked"), nil)
	}
	if readiness := tr.AdmissionReadiness(); readiness.Ready || readiness.Code != AdmissionStorageUnavailable || readiness.Reason == "" {
		t.Fatalf("storage admission = %+v", readiness)
	}
	other := NewTracker()
	other.StartDrain()
	if readiness := other.AdmissionReadiness(); readiness.Ready || readiness.Code != AdmissionDraining || readiness.Reason == "" {
		t.Fatalf("draining admission = %+v", readiness)
	}
}
