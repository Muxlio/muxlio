package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/muxlio/muxlio-adapters/contract"
)

const (
	SessionBindingPending     = "pending"
	SessionBindingActive      = "active"
	SessionBindingUncertain   = "uncertain"
	SessionBindingInvalidated = "invalidated"
	SessionBindingUnsupported = "unsupported"

	EventSessionTurnCommitted = "session.turn.committed"
	EventSessionInvalidated   = "session.invalidated"
	EventSessionReset         = "session.reset"
	EventSessionUncertain     = "session.uncertain"
	EventSessionUnsupported   = "session.unsupported"
)

var ErrSessionBindingNotFound = errors.New("muxlio: session binding not found")
var ErrSessionBindingChanged = errors.New("muxlio: session binding changed before committing turn state")

// SessionInvalidation records explicit provenance whenever a session generation
// is retired due to expiry, incompatibility, runner change, or operator reset.
type SessionInvalidation struct {
	Generation    int       `json:"generation"`
	Reason        string    `json:"reason"`
	OperatorID    string    `json:"operatorId,omitempty"`
	LastAttemptID string    `json:"lastAttemptId,omitempty"`
	InvalidatedAt time.Time `json:"invalidatedAt"`
}

// SessionBinding tracks the durable run-scoped binding for one logical session key.
// It stores only opaque handles and non-secret fingerprints, never transcripts or credentials.
type SessionBinding struct {
	RunID                    string                  `json:"runId"`
	LogicalKey               string                  `json:"logicalKey"`
	AffinityID               string                  `json:"affinityId"`
	Policy                   string                  `json:"policy"`
	Generation               int                     `json:"generation"`
	State                    string                  `json:"state"`
	Reason                   string                  `json:"reason,omitempty"`
	SelectedExecutor         string                  `json:"selectedExecutor,omitempty"`
	OwnerWorker              string                  `json:"ownerWorker,omitempty"`
	OwnerEnvironment         string                  `json:"ownerEnvironment,omitempty"`
	RunnerVersion            string                  `json:"runnerVersion,omitempty"`
	EffectiveModel           string                  `json:"effectiveModel,omitempty"`
	CompatibilityFingerprint string                  `json:"compatibilityFingerprint"`
	Handle                   *contract.SessionHandle `json:"handle,omitempty"`
	LastCommittedTurn        int                     `json:"lastCommittedTurn"`
	LastAttemptID            string                  `json:"lastAttemptId,omitempty"`
	InFlightAttemptID        string                  `json:"inFlightAttemptId,omitempty"`
	InFlightAssignmentID     string                  `json:"inFlightAssignmentId,omitempty"`
	InFlightGeneration       int64                   `json:"inFlightGeneration,omitempty"`
	PriorInputDigests        map[string]string       `json:"priorInputDigests,omitempty"`
	InvalidatedGenerations   []SessionInvalidation   `json:"invalidatedGenerations,omitempty"`
	UpdatedAt                time.Time               `json:"updatedAt"`
}

// SessionTurnReceipt durably records the outcome of one attempt's turn so
// coordinator/worker restarts reconcile receipts without replaying completed turns.
type SessionTurnReceipt struct {
	AttemptID            string                  `json:"attemptId"`
	RunID                string                  `json:"runId"`
	ActivationID         string                  `json:"activationId"`
	LogicalKey           string                  `json:"logicalKey,omitempty"`
	SessionGeneration    int                     `json:"sessionGeneration,omitempty"`
	TurnNumber           int                     `json:"turnNumber,omitempty"`
	Mode                 string                  `json:"mode"` // create | resume | stateless
	AssignmentID         string                  `json:"assignmentId,omitempty"`
	AssignmentGeneration int64                   `json:"assignmentGeneration,omitempty"`
	CoordinatorEpoch     int64                   `json:"coordinatorEpoch,omitempty"`
	WorkerID             string                  `json:"workerId,omitempty"`
	Executor             string                  `json:"executor"`
	Handle               *contract.SessionHandle `json:"handle,omitempty"`
	ProviderCompleted    bool                    `json:"providerCompleted"`
	NotStarted           bool                    `json:"notStarted,omitempty"`
	OutputValidated      bool                    `json:"outputValidated"`
	OutputPortDigests    map[string]string       `json:"outputPortDigests,omitempty"`
	InputDigests         map[string]string       `json:"inputDigests,omitempty"`
	AccountingHash       string                  `json:"accountingHash,omitempty"`
	FirstOutputAt        *time.Time              `json:"firstOutputAt,omitempty"`
	RecordedAt           time.Time               `json:"recordedAt"`
}

type SessionBindingStore interface {
	GetSessionBinding(runID, logicalKey string) (*SessionBinding, error)
	ListSessionBindings(runID string) ([]SessionBinding, error)
	SaveSessionBinding(binding SessionBinding) error
	CompareAndSaveSessionBinding(binding SessionBinding, expected *SessionBinding) error
	ResetSessionBinding(runID, logicalKey, reason, operatorID string) (*SessionBinding, error)
	RecordSessionTurnReceipt(receipt SessionTurnReceipt) error
	GetSessionTurnReceipt(attemptID string) (*SessionTurnReceipt, error)
	ListSessionTurnReceipts(runID string) ([]SessionTurnReceipt, error)
}

func cloneSessionBinding(b SessionBinding) (SessionBinding, error) {
	raw, err := json.Marshal(b)
	if err != nil {
		return SessionBinding{}, err
	}
	var out SessionBinding
	if err := json.Unmarshal(raw, &out); err != nil {
		return SessionBinding{}, err
	}
	return out, nil
}

func cloneSessionTurnReceipt(r SessionTurnReceipt) (SessionTurnReceipt, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return SessionTurnReceipt{}, err
	}
	var out SessionTurnReceipt
	if err := json.Unmarshal(raw, &out); err != nil {
		return SessionTurnReceipt{}, err
	}
	return out, nil
}

func ApplyResolutionToSessionBinding(b *SessionBinding, attemptID string, r AttemptResolution, now time.Time) bool {
	if b == nil || b.InFlightAttemptID != attemptID {
		return false
	}
	b.InFlightAttemptID = ""
	b.InFlightAssignmentID = ""
	b.InFlightGeneration = 0
	b.UpdatedAt = now.UTC()
	switch r.Outcome {
	case "not-applied":
		if b.Handle != nil {
			b.State = SessionBindingActive
		} else {
			b.State = SessionBindingPending
		}
		b.Reason = ""
	case "completed":
		if r.Result != nil && r.Result.Session != nil {
			h := *r.Result.Session
			b.Handle = &h
			b.SelectedExecutor = h.Executor
			b.OwnerWorker = h.OwnerWorker
			b.OwnerEnvironment = h.OwnerEnvironment
			b.RunnerVersion = h.RunnerVersion
			b.LastCommittedTurn++
			b.LastAttemptID = attemptID
			b.State = SessionBindingActive
			b.Reason = ""
			return true
		}
		b.InvalidatedGenerations = append(b.InvalidatedGenerations, SessionInvalidation{
			Generation:    b.Generation,
			Reason:        "resolved_without_session_handle: " + r.Reason,
			LastAttemptID: attemptID,
			InvalidatedAt: now.UTC(),
		})
		b.Generation++
		b.Handle = nil
		b.LastCommittedTurn = 0
		b.PriorInputDigests = nil
		b.State = SessionBindingInvalidated
		b.Reason = "resolved_without_session_handle"
	}
	return true
}

func (s *Memory) GetSessionBinding(runID, logicalKey string) (*SessionBinding, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.sessionBindings[[2]string{runID, logicalKey}]
	if !ok {
		return nil, nil
	}
	cloned, err := cloneSessionBinding(*b)
	if err != nil {
		return nil, err
	}
	return &cloned, nil
}

func (s *Memory) ListSessionBindings(runID string) ([]SessionBinding, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []SessionBinding
	for key, b := range s.sessionBindings {
		if runID != "" && key[0] != runID {
			continue
		}
		cloned, err := cloneSessionBinding(*b)
		if err != nil {
			return nil, err
		}
		out = append(out, cloned)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RunID != out[j].RunID {
			return out[i].RunID < out[j].RunID
		}
		return out[i].LogicalKey < out[j].LogicalKey
	})
	return out, nil
}

func (s *Memory) SaveSessionBinding(binding SessionBinding) error {
	return s.saveSessionBinding(binding, nil, false)
}

func (s *Memory) CompareAndSaveSessionBinding(binding SessionBinding, expected *SessionBinding) error {
	return s.saveSessionBinding(binding, expected, true)
}

func (b *SessionBinding) MatchesVersion(expected *SessionBinding) bool {
	if b == nil || expected == nil {
		return b == expected
	}
	return b.Generation == expected.Generation && b.State == expected.State &&
		b.InFlightAttemptID == expected.InFlightAttemptID && b.LastCommittedTurn == expected.LastCommittedTurn &&
		b.UpdatedAt.Equal(expected.UpdatedAt)
}

func (s *Memory) saveSessionBinding(binding SessionBinding, expected *SessionBinding, compare bool) error {
	if binding.RunID == "" || binding.LogicalKey == "" {
		return fmt.Errorf("session binding requires runId and logicalKey")
	}
	if binding.Generation <= 0 {
		binding.Generation = 1
	}
	if binding.UpdatedAt.IsZero() {
		binding.UpdatedAt = time.Now().UTC()
	}
	cloned, err := cloneSessionBinding(binding)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.runs[binding.RunID]; !exists {
		return fmt.Errorf("run %q not found", binding.RunID)
	}
	if s.sessionBindings == nil {
		s.sessionBindings = make(map[[2]string]*SessionBinding)
	}
	key := [2]string{binding.RunID, binding.LogicalKey}
	if compare && !s.sessionBindings[key].MatchesVersion(expected) {
		return ErrSessionBindingChanged
	}
	s.sessionBindings[key] = &cloned
	return nil
}

func (s *Memory) ResetSessionBinding(runID, logicalKey, reason, operatorID string) (*SessionBinding, error) {
	if reason == "" {
		reason = "operator_reset"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.sessionBindings[[2]string{runID, logicalKey}]
	if !ok {
		return nil, ErrSessionBindingNotFound
	}
	now := time.Now().UTC()
	prevGen := b.Generation
	b.InvalidatedGenerations = append(b.InvalidatedGenerations, SessionInvalidation{
		Generation:    prevGen,
		Reason:        reason,
		OperatorID:    operatorID,
		LastAttemptID: b.LastAttemptID,
		InvalidatedAt: now,
	})
	b.Generation = prevGen + 1
	b.State = SessionBindingPending
	b.Reason = reason
	b.Handle = nil
	b.OwnerWorker = ""
	b.OwnerEnvironment = ""
	b.RunnerVersion = ""
	b.LastCommittedTurn = 0
	b.InFlightAttemptID = ""
	b.InFlightAssignmentID = ""
	b.InFlightGeneration = 0
	b.PriorInputDigests = nil
	b.UpdatedAt = now
	s.appendEventLocked(runID, EventSessionReset, logicalKey, map[string]any{
		"logicalKey":         logicalKey,
		"affinityId":         b.AffinityID,
		"previousGeneration": prevGen,
		"newGeneration":      b.Generation,
		"reason":             reason,
		"operatorId":         operatorID,
	})
	cloned, err := cloneSessionBinding(*b)
	if err != nil {
		return nil, err
	}
	return &cloned, nil
}

func (s *Memory) RecordSessionTurnReceipt(receipt SessionTurnReceipt) error {
	if receipt.AttemptID == "" || receipt.RunID == "" {
		return fmt.Errorf("session turn receipt requires attemptId and runId")
	}
	if receipt.RecordedAt.IsZero() {
		receipt.RecordedAt = time.Now().UTC()
	}
	cloned, err := cloneSessionTurnReceipt(receipt)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionReceipts == nil {
		s.sessionReceipts = make(map[string]*SessionTurnReceipt)
	}
	if existing, ok := s.sessionReceipts[receipt.AttemptID]; ok {
		if cloned.LogicalKey == "" {
			cloned.LogicalKey = existing.LogicalKey
		}
		if cloned.AssignmentGeneration == 0 {
			cloned.AssignmentID = existing.AssignmentID
			cloned.AssignmentGeneration = existing.AssignmentGeneration
			cloned.CoordinatorEpoch = existing.CoordinatorEpoch
		} else if existing.AssignmentGeneration > cloned.AssignmentGeneration {
			return fmt.Errorf("stale session turn receipt generation")
		}
		if existing.ProviderCompleted && !cloned.ProviderCompleted {
			return nil
		}
		if existing.Handle != nil && cloned.Handle != nil && !existing.Handle.Equal(*cloned.Handle) {
			return fmt.Errorf("conflicting session turn handles")
		}
		if cloned.OutputPortDigests == nil {
			cloned.OutputPortDigests = existing.OutputPortDigests
		}
		if cloned.InputDigests == nil {
			cloned.InputDigests = existing.InputDigests
		}
		if cloned.AccountingHash == "" {
			cloned.AccountingHash = existing.AccountingHash
		}
		cloned.OutputValidated = cloned.OutputValidated || existing.OutputValidated
		if cloned.FirstOutputAt == nil {
			cloned.FirstOutputAt = existing.FirstOutputAt
		}
	}
	s.sessionReceipts[receipt.AttemptID] = &cloned
	return nil
}

func (s *Memory) GetSessionTurnReceipt(attemptID string) (*SessionTurnReceipt, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.sessionReceipts[attemptID]
	if !ok {
		return nil, nil
	}
	cloned, err := cloneSessionTurnReceipt(*r)
	if err != nil {
		return nil, err
	}
	return &cloned, nil
}

func (s *Memory) ListSessionTurnReceipts(runID string) ([]SessionTurnReceipt, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []SessionTurnReceipt
	for _, r := range s.sessionReceipts {
		if runID != "" && r.RunID != runID {
			continue
		}
		cloned, err := cloneSessionTurnReceipt(*r)
		if err != nil {
			return nil, err
		}
		out = append(out, cloned)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RecordedAt.Equal(out[j].RecordedAt) {
			return out[i].AttemptID < out[j].AttemptID
		}
		return out[i].RecordedAt.Before(out[j].RecordedAt)
	})
	return out, nil
}

func (s *Memory) reconcileSessionBindingLocked(runID, attemptID string, r AttemptResolution) {
	now := time.Now().UTC()
	for key, b := range s.sessionBindings {
		if key[0] != runID {
			continue
		}
		ApplyResolutionToSessionBinding(b, attemptID, r, now)
	}
}
