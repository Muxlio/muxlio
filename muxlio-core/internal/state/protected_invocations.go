package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

const (
	ProtectedEffectPendingApproval = "pending_approval"
	ProtectedEffectReserved        = "reserved"
	ProtectedEffectUncertain       = "uncertain"
	ProtectedEffectSucceeded       = "succeeded"
	ProtectedEffectNotApplied      = "not_applied"
	ProtectedEffectFailed          = "failed"
)

var (
	ErrProtectedQuotaExceeded   = errors.New("protected invocation quota exceeded")
	ErrProtectedEffectUncertain = errors.New("protected effect outcome is uncertain; explicit reconciliation required before retry")
)

// ProtectedQuotaSpec bounds invocations and optional numeric value units for a
// protected executor profile across a run and submitting principal.
type ProtectedQuotaSpec struct {
	MaxPerRun       int   `json:"maxPerRun,omitempty"`
	MaxPerPrincipal int   `json:"maxPerPrincipal,omitempty"`
	MaxValuePerRun  int64 `json:"maxValuePerRun,omitempty"`
}

// ProtectedEffectRecord links proposal digest, authorization revision,
// optional exact-input approval, transactional quota reservation, and receipt.
// No raw secret values are ever stored here.
type ProtectedEffectRecord struct {
	EffectKey         string          `json:"effectKey"`
	RunID             string          `json:"runId"`
	ActivationID      string          `json:"activationId"`
	AttemptID         string          `json:"attemptId"`
	ProfileName       string          `json:"profileName"`
	ProfileRevision   string          `json:"profileRevision"`
	CallerID          string          `json:"callerId,omitempty"`
	PlanDigest        string          `json:"planDigest,omitempty"`
	AuthRevision      string          `json:"authRevision,omitempty"`
	PayloadDigest     string          `json:"payloadDigest"`
	ValueUnits        int64           `json:"valueUnits,omitempty"`
	ApprovalRequestID string          `json:"approvalRequestId,omitempty"`
	ApproverID        string          `json:"approverId,omitempty"`
	ApprovedAt        *time.Time      `json:"approvedAt,omitempty"`
	State             string          `json:"state"`
	Receipt           json.RawMessage `json:"receipt,omitempty"`
	LastError         string          `json:"lastError,omitempty"`
	CreatedAt         time.Time       `json:"createdAt"`
	UpdatedAt         time.Time       `json:"updatedAt"`
}

// MatchesAuthorization reports whether two records bind the same approved operation.
func (r ProtectedEffectRecord) MatchesAuthorization(other ProtectedEffectRecord) bool {
	return r.EffectKey == other.EffectKey && r.RunID == other.RunID && r.ActivationID == other.ActivationID &&
		r.ProfileName == other.ProfileName && r.ProfileRevision == other.ProfileRevision &&
		r.CallerID == other.CallerID && r.PlanDigest == other.PlanDigest && r.AuthRevision == other.AuthRevision &&
		r.PayloadDigest == other.PayloadDigest && r.ValueUnits == other.ValueUnits && r.ApprovalRequestID == other.ApprovalRequestID
}

// ConsumesQuota reports whether this record holds a quota slot/value reservation.
// Reserved, uncertain, and succeeded effects hold quota; not_applied, failed
// (confirmed not applied), and pending_approval do not consume dispatch quota.
func (r ProtectedEffectRecord) ConsumesQuota() bool {
	switch r.State {
	case ProtectedEffectReserved, ProtectedEffectUncertain, ProtectedEffectSucceeded:
		return true
	default:
		return false
	}
}

// ProtectedInvocationStore persists transactional reservations, approvals,
// and receipts for F12 protected executor invocations.
type ProtectedInvocationStore interface {
	SaveProtectedEffect(rec ProtectedEffectRecord) error
	ReserveProtectedEffect(rec ProtectedEffectRecord, quota ProtectedQuotaSpec, replayOf string) (ProtectedEffectRecord, error)
	FinalizeProtectedEffect(effectKey, attemptID, nextState string, receipt json.RawMessage, errMsg string, now time.Time) error
	GetProtectedEffect(effectKey string) (*ProtectedEffectRecord, error)
	ListProtectedEffects(runID string) ([]ProtectedEffectRecord, error)
}

func cloneProtectedEffect(rec ProtectedEffectRecord) ProtectedEffectRecord {
	cp := rec
	if rec.ApprovedAt != nil {
		t := *rec.ApprovedAt
		cp.ApprovedAt = &t
	}
	if len(rec.Receipt) > 0 {
		cp.Receipt = append(json.RawMessage(nil), rec.Receipt...)
	}
	return cp
}

func (s *Memory) SaveProtectedEffect(rec ProtectedEffectRecord) error {
	if rec.EffectKey == "" || rec.RunID == "" || rec.ProfileName == "" {
		return errors.New("protected effect requires effectKey, runId, and profileName")
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	if rec.UpdatedAt.IsZero() {
		rec.UpdatedAt = now
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.protectedEffects == nil {
		s.protectedEffects = make(map[string]ProtectedEffectRecord)
	}
	if existing, ok := s.protectedEffects[rec.EffectKey]; ok {
		switch existing.State {
		case ProtectedEffectReserved, ProtectedEffectUncertain, ProtectedEffectSucceeded:
			return nil
		}
		rec.CreatedAt = existing.CreatedAt
	}
	s.protectedEffects[rec.EffectKey] = cloneProtectedEffect(rec)
	return nil
}

func (s *Memory) ReserveProtectedEffect(rec ProtectedEffectRecord, quota ProtectedQuotaSpec, replayOf string) (ProtectedEffectRecord, error) {
	if rec.EffectKey == "" || rec.RunID == "" || rec.ProfileName == "" || rec.AttemptID == "" {
		return ProtectedEffectRecord{}, errors.New("protected reservation requires effectKey, runId, profileName, and attemptId")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.protectedEffects == nil {
		s.protectedEffects = make(map[string]ProtectedEffectRecord)
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now

	if existing, ok := s.protectedEffects[rec.EffectKey]; ok {
		switch existing.State {
		case ProtectedEffectSucceeded:
			return cloneProtectedEffect(existing), nil
		case ProtectedEffectUncertain:
			return cloneProtectedEffect(existing), fmt.Errorf("%w: effect %q (attempt %s)", ErrProtectedEffectUncertain, existing.EffectKey, existing.AttemptID)
		case ProtectedEffectReserved:
			if !existing.MatchesAuthorization(rec) || (existing.AttemptID != rec.AttemptID && (replayOf == "" || existing.AttemptID != replayOf)) {
				return cloneProtectedEffect(existing), fmt.Errorf("%w: effect %q (attempt %s)", ErrProtectedEffectUncertain, existing.EffectKey, existing.AttemptID)
			}
			if existing.AttemptID != rec.AttemptID {
				existing.AttemptID, existing.UpdatedAt = rec.AttemptID, now
				s.protectedEffects[rec.EffectKey] = cloneProtectedEffect(existing)
			}
			return cloneProtectedEffect(existing), nil
		}
		rec.CreatedAt = existing.CreatedAt
	}

	var runCount, principalCount int
	var runValue int64
	for key, other := range s.protectedEffects {
		if key == rec.EffectKey || other.ProfileName != rec.ProfileName || !other.ConsumesQuota() {
			continue
		}
		if other.RunID == rec.RunID {
			runCount++
			runValue += other.ValueUnits
		}
		if rec.CallerID != "" && other.CallerID == rec.CallerID {
			principalCount++
		}
	}

	if quota.MaxPerRun > 0 && runCount >= quota.MaxPerRun {
		return ProtectedEffectRecord{}, fmt.Errorf("%w: profile %q run limit (%d) reached", ErrProtectedQuotaExceeded, rec.ProfileName, quota.MaxPerRun)
	}
	if quota.MaxPerPrincipal > 0 && rec.CallerID != "" && principalCount >= quota.MaxPerPrincipal {
		return ProtectedEffectRecord{}, fmt.Errorf("%w: profile %q principal limit (%d) reached for %q", ErrProtectedQuotaExceeded, rec.ProfileName, quota.MaxPerPrincipal, rec.CallerID)
	}
	if quota.MaxValuePerRun > 0 && runValue+rec.ValueUnits > quota.MaxValuePerRun {
		return ProtectedEffectRecord{}, fmt.Errorf("%w: profile %q run value limit (%d) exceeded (%d + %d)", ErrProtectedQuotaExceeded, rec.ProfileName, quota.MaxValuePerRun, runValue, rec.ValueUnits)
	}

	rec.State = ProtectedEffectReserved
	s.protectedEffects[rec.EffectKey] = cloneProtectedEffect(rec)
	return cloneProtectedEffect(rec), nil
}

func (s *Memory) FinalizeProtectedEffect(effectKey, attemptID, nextState string, receipt json.RawMessage, errMsg string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.protectedEffects == nil {
		return nil
	}
	existing, ok := s.protectedEffects[effectKey]
	if !ok {
		return nil
	}
	if attemptID == "" {
		if existing.State != ProtectedEffectPendingApproval {
			return nil
		}
	} else if existing.AttemptID != attemptID || (existing.State != ProtectedEffectReserved && existing.State != ProtectedEffectUncertain) {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	existing.State = nextState
	if len(receipt) > 0 {
		existing.Receipt = append(json.RawMessage(nil), receipt...)
	}
	existing.LastError = errMsg
	existing.UpdatedAt = now
	s.protectedEffects[effectKey] = cloneProtectedEffect(existing)
	return nil
}

func (s *Memory) GetProtectedEffect(effectKey string) (*ProtectedEffectRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.protectedEffects[effectKey]
	if !ok {
		return nil, nil
	}
	cp := cloneProtectedEffect(rec)
	return &cp, nil
}

func (s *Memory) ListProtectedEffects(runID string) ([]ProtectedEffectRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []ProtectedEffectRecord
	for _, rec := range s.protectedEffects {
		if runID != "" && rec.RunID != runID {
			continue
		}
		out = append(out, cloneProtectedEffect(rec))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].EffectKey < out[j].EffectKey
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func (s *Memory) reconcileProtectedEffectLocked(runID, attemptID string, r AttemptResolution) {
	now := time.Now().UTC()
	for key, rec := range s.protectedEffects {
		if rec.RunID != runID || rec.AttemptID != attemptID || (rec.State != ProtectedEffectReserved && rec.State != ProtectedEffectUncertain) {
			continue
		}
		if r.Outcome == "completed" {
			rec.State = ProtectedEffectSucceeded
			if r.Result != nil && len(r.Result.Outputs) > 0 {
				if raw, err := json.Marshal(r.Result.Outputs); err == nil {
					rec.Receipt = raw
				}
			}
			rec.LastError = ""
		} else if r.Outcome == "not-applied" {
			rec.State = ProtectedEffectNotApplied
			rec.LastError = r.Reason
		}
		rec.UpdatedAt = now
		s.protectedEffects[key] = cloneProtectedEffect(rec)
	}
}
