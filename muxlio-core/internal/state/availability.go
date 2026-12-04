package state

import (
	"errors"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
)

// ErrExecutorUnavailable indicates there is no eligible executor to admit.
var ErrExecutorUnavailable = errors.New("muxlio: executor unavailable")

const (
	DefaultQuotaRetryAfter    = time.Hour
	ExecutorAvailabilityScope = "worker-executor"
	RetrySourceProvider       = "provider-reset"
	RetrySourceCooldown       = "coordinator-cooldown"
	RetrySourceOperator       = "operator-recheck"
)

// ExecutorBinding is the only trustworthy unavailability identity a worker can
// establish: the local worker id plus the executor name. Narrower account or
// model scopes are not claimed without matching request and failure evidence.
type ExecutorBinding struct {
	WorkerID string `json:"workerId"`
	Executor string `json:"executor"`
}

// ExecutorUnavailability persists a confirmed adapter availability signal
// outside a single run so future admission can skip the binding.
type ExecutorUnavailability struct {
	WorkerID         string     `json:"workerId"`
	Executor         string     `json:"executor"`
	Reason           string     `json:"reason"`
	Message          string     `json:"message,omitempty"`
	Scope            string     `json:"scope"`
	ProviderResetAt  *time.Time `json:"providerResetAt,omitempty"`
	RetrySource      string     `json:"retrySource,omitempty"`
	RetryAt          *time.Time `json:"retryAt,omitempty"`
	ObservedAt       time.Time  `json:"observedAt"`
	UpdatedAt        time.Time  `json:"updatedAt"`
	RecheckHeldUntil *time.Time `json:"recheckHeldUntil,omitempty"`
}

// AvailabilityFromReport sets a short retry window when only the worker and
// executable are known. A provider reset can refer to a narrower quota bucket.
func AvailabilityFromReport(binding ExecutorBinding, report contract.Availability, now time.Time) ExecutorUnavailability {
	row := ExecutorUnavailability{WorkerID: binding.WorkerID, Executor: binding.Executor,
		Reason: report.Reason, Message: report.Message, Scope: ExecutorAvailabilityScope,
		RetryAt: report.RetryAt, ObservedAt: now, UpdatedAt: now}
	if report.Reason == contract.AvailabilityQuotaExhausted {
		row.ProviderResetAt = report.RetryAt
		cooldown := now.Add(DefaultQuotaRetryAfter)
		if report.RetryAt == nil || !report.RetryAt.After(now) || report.RetryAt.After(cooldown) {
			row.RetryAt = &cooldown
			row.RetrySource = RetrySourceCooldown
		} else {
			row.RetrySource = RetrySourceProvider
		}
	}
	return row
}

type AvailabilityStore interface {
	MarkExecutorUnavailable(binding ExecutorBinding, report contract.Availability, now time.Time) error
	GetExecutorUnavailability(binding ExecutorBinding) (*ExecutorUnavailability, error)
	ListExecutorUnavailability() ([]ExecutorUnavailability, error)
	ClearExecutorUnavailable(binding ExecutorBinding) error
	RequestExecutorQuotaTrial(binding ExecutorBinding, now time.Time) (bool, error)
	// TryBeginExecutorRecheck fences concurrent rechecks. It returns true when
	// this caller holds the recheck window and should probe.
	TryBeginExecutorRecheck(binding ExecutorBinding, now time.Time, hold time.Duration) (bool, *ExecutorUnavailability, error)
	FinishExecutorRecheck(binding ExecutorBinding, clear bool, report *contract.Availability, now time.Time) error
}

// AvailabilityBlocks reports whether a stored unavailability still blocks
// execution until recovery is recorded.
func AvailabilityBlocks(u *ExecutorUnavailability, now time.Time) bool {
	return u != nil && u.Reason != ""
}

// AvailabilityBlocksAdmission reports whether admission should skip the binding
// entirely. Past RetryAt (with no active recheck hold) is allowed through so a
// coordinator can admit one normal assignment to verify recovery.
func AvailabilityBlocksAdmission(u *ExecutorUnavailability, now time.Time) bool {
	if !AvailabilityBlocks(u, now) {
		return false
	}
	if AvailabilityReadyForRecheck(u, now, false) {
		return false
	}
	return true
}

// AvailabilityReadyForRecheck is true when a known reset has elapsed or the
// caller requested an explicit recheck of an auth failure.
func AvailabilityReadyForRecheck(u *ExecutorUnavailability, now time.Time, explicit bool) bool {
	if u == nil {
		return false
	}
	if u.RecheckHeldUntil != nil && now.Before(*u.RecheckHeldUntil) {
		return false
	}
	if explicit {
		return true
	}
	return u.RetryAt != nil && !now.Before(*u.RetryAt)
}
