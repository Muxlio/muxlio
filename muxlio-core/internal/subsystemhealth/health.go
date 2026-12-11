// Package subsystemhealth records current in-process background loop diagnostics.
package subsystemhealth

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/muxlio/muxlio-core/internal/diagnostic"
	"github.com/muxlio/muxlio-core/internal/telemetry"
)

// SubsystemStatus is the operational state of one background subsystem.
type SubsystemStatus string

const (
	// StatusOK means no consecutive failures within the threshold.
	StatusOK SubsystemStatus = "ok"
	// StatusDegraded means recent cycles failed.
	StatusDegraded SubsystemStatus = "degraded"
	// StatusStuck means the subsystem has never succeeded or the last success
	// was too long ago and consecutive failures still accumulate.
	StatusStuck SubsystemStatus = "stuck"
)

// stuckThreshold is the consecutive-failure count after which a subsystem
// transitions from degraded to stuck.
const stuckThreshold = 5

// StuckThreshold is the exported value of stuckThreshold for use in tests.
const StuckThreshold = stuckThreshold

// stuckAge is the duration after which an absence of any success tips a
// previously degraded subsystem to stuck.
const stuckAge = 10 * time.Minute

// SubsystemReading holds the current snapshot for one background subsystem.
type SubsystemReading struct {
	// Name is the subsystem identifier (e.g. "env_reconcile", "subscription_dispatch").
	Name string `json:"name"`
	// Status is "ok", "degraded", or "stuck".
	Status SubsystemStatus `json:"status"`
	// ConsecutiveFailures is the number of failures since the last success.
	ConsecutiveFailures int `json:"consecutiveFailures"`
	// LastSuccessAt is the time of the most recent successful cycle, or nil
	// if the subsystem has not yet completed a successful cycle since startup.
	LastSuccessAt *time.Time `json:"lastSuccessAt,omitempty"`
	// LatestFailure is the redacted error message from the most recent failure,
	// or empty if there have been no failures since startup.
	LatestFailure string `json:"latestFailure,omitempty"`
	// PendingCount is an optional count of pending work items (e.g. outbox
	// entries). Nil means the count is not available for this subsystem.
	PendingCount *int `json:"pendingCount,omitempty"`
	// UpdatedAt is when this reading was last updated.
	UpdatedAt      time.Time  `json:"updatedAt"`
	CycleStartedAt *time.Time `json:"cycleStartedAt,omitempty"`
	cycleDeadline  time.Time
	lastFailureLog time.Time
	failureLogged  bool
}

// Tracker holds live readings for a named set of subsystems.
type Tracker struct {
	mu           sync.RWMutex
	readings     map[string]*SubsystemReading
	draining     bool
	OnTransition func(SubsystemReading)
}

// NewTracker creates a Tracker with no initial readings.
func NewTracker() *Tracker {
	return &Tracker{readings: make(map[string]*SubsystemReading)}
}

// RecordSuccess marks a successful cycle for the named subsystem and
// optionally updates the pending-work count.
func (t *Tracker) RecordSuccess(name string, pending *int) {
	now := time.Now().UTC()
	t.mu.Lock()
	r := t.ensure(name, now)
	previous := r.Status
	r.ConsecutiveFailures = 0
	r.LatestFailure = ""
	r.LastSuccessAt = &now
	r.PendingCount = clone(pending)
	r.Status = StatusOK
	r.UpdatedAt = now
	r.CycleStartedAt = nil
	t.publish(r, previous)
}

// RecordFailure records a failed cycle. The error message is redacted before
// storage. The pending count is updated when non-nil.
func (t *Tracker) RecordFailure(name string, err error, pending *int) {
	if err == nil {
		return
	}
	now := time.Now().UTC()
	t.mu.Lock()
	r := t.ensure(name, now)
	previous := r.Status
	r.ConsecutiveFailures++
	r.PendingCount = clone(pending)
	r.LatestFailure = BoundedFailure(err.Error())
	r.Status = t.computeStatus(r, now)
	r.UpdatedAt = now
	r.CycleStartedAt = nil
	t.publish(r, previous)
}

// All returns a snapshot of all subsystem readings sorted by name.
func (t *Tracker) All() []SubsystemReading {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]SubsystemReading, 0, len(t.readings))
	for _, r := range t.readings {
		cp := snapshot(r)
		out = append(out, cp)
	}
	// Sort by name for deterministic output.
	slices.SortFunc(out, func(a, b SubsystemReading) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// Get returns the current reading for one named subsystem, or the zero value
// and false if no reading exists.
func (t *Tracker) Get(name string) (SubsystemReading, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	r, ok := t.readings[name]
	if !ok {
		return SubsystemReading{}, false
	}
	return snapshot(r), true
}

func (t *Tracker) ensure(name string, now time.Time) *SubsystemReading {
	r, ok := t.readings[name]
	if !ok {
		r = &SubsystemReading{Name: name, Status: StatusOK, UpdatedAt: now}
		t.readings[name] = r
	}
	return r
}

func (t *Tracker) computeStatus(r *SubsystemReading, now time.Time) SubsystemStatus {
	if r.ConsecutiveFailures == 0 {
		return StatusOK
	}
	if r.ConsecutiveFailures < stuckThreshold {
		return StatusDegraded
	}
	// If we have never succeeded, or the last success was too long ago, it's stuck.
	if r.LastSuccessAt == nil || now.Sub(*r.LastSuccessAt) > stuckAge {
		return StatusStuck
	}
	return StatusDegraded
}

var urlQuery = regexp.MustCompile(`(https?://[^\s?"']+)\?[^\s"']+`)

// BoundedFailure redacts credentials and bounds text for operations and logs.
func BoundedFailure(message string) string {
	message = diagnostic.Redact(urlQuery.ReplaceAllString(message, "${1}?[REDACTED]"))
	if len(message) > 512 {
		return message[:509] + "…"
	}
	return message
}

func clone[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func snapshot(r *SubsystemReading) SubsystemReading {
	out := *r
	out.PendingCount = clone(r.PendingCount)
	out.LastSuccessAt = clone(r.LastSuccessAt)
	out.CycleStartedAt = clone(r.CycleStartedAt)
	if r.CycleStartedAt != nil && time.Now().After(r.cycleDeadline) {
		out.Status = StatusStuck
	}
	return out
}

func (t *Tracker) publish(r *SubsystemReading, previous SubsystemStatus) {
	current := snapshot(r)
	logTransition := previous != current.Status
	if current.Status != StatusOK && logTransition {
		logTransition = current.UpdatedAt.Sub(r.lastFailureLog) >= time.Minute
		if logTransition {
			r.lastFailureLog = current.UpdatedAt
			r.failureLogged = true
		}
	} else if current.Status == StatusOK {
		logTransition = logTransition && r.failureLogged
		r.failureLogged = false
	}
	t.mu.Unlock()
	telemetry.SubsystemCycle(context.Background(), current.Name, current.ConsecutiveFailures)
	if logTransition && t.OnTransition != nil {
		t.OnTransition(current)
	}
}

func (t *Tracker) RecordCycle(ctx context.Context, name string, err error) {
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		t.RecordFailure(name, err, nil)
	} else {
		t.RecordSuccess(name, nil)
	}
}

func (t *Tracker) StartDrain() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.draining = true
}

func (t *Tracker) StorageAvailable() bool {
	r, ok := t.Get("storage")
	return !ok || r.Status == StatusOK
}

// Admission cause codes are stable identifiers for diagnostics consumers; the
// human-readable Reason text may change without notice.
const (
	AdmissionDraining           = "draining"
	AdmissionStorageUnavailable = "storage_unavailable"
)

type AdmissionReadiness struct {
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
	Code   string `json:"code,omitempty"`
}

func (t *Tracker) AdmissionReadiness() AdmissionReadiness {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.draining {
		return AdmissionReadiness{Reason: "Coordinator is draining", Code: AdmissionDraining}
	}
	if r := t.readings["storage"]; r != nil && snapshot(r).Status != StatusOK {
		return AdmissionReadiness{Reason: "Coordinator storage is unavailable", Code: AdmissionStorageUnavailable}
	}
	return AdmissionReadiness{Ready: true}
}

// StartCycle distinguishes an overdue in-flight cycle from an idle subsystem.
func (t *Tracker) StartCycle(name string, budget time.Duration) {
	now := time.Now().UTC()
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.ensure(name, now)
	r.CycleStartedAt = &now
	r.cycleDeadline = now.Add(budget)
}
