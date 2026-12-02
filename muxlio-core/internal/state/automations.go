package state

import (
	"encoding/json"
	"errors"
	"time"
)

var (
	ErrAutomationRevisionConflict = errors.New("muxlio: automation revision conflict")
	ErrAutomationArchived         = errors.New("muxlio: automation is archived")
	ErrAutomationBackpressure     = errors.New("muxlio: automation backpressure limit exceeded")
	ErrCorrelationCapacity        = errors.New("muxlio: correlation namespace capacity exceeded")
	ErrWebhookTargetMissing       = errors.New("muxlio: webhook target run is missing")
	ErrWebhookTargetClosed        = errors.New("muxlio: webhook target run or collection is closed")
	ErrDeploymentOwnership        = errors.New("muxlio: automation resource is owned by another deployment or modified manually")
)

// AutomationBackpressure bounds automated run creation, ingress rate, and
// active/retained managed environments (F14).
type AutomationBackpressure struct {
	MaxOutstandingRuns     int      `json:"maxOutstandingRuns,omitempty"`
	MaxDeliveriesPerMinute int      `json:"maxDeliveriesPerMinute,omitempty"`
	MaxActiveEnvironments  int      `json:"maxActiveEnvironments,omitempty"`
	CountStates            []string `json:"countStates,omitempty"`
}

// EffectiveCountStates returns the run states counted as outstanding for F14
// admission. Defaults to created, queued, running, waiting, and paused.
func (b *AutomationBackpressure) EffectiveCountStates() []string {
	if b == nil || len(b.CountStates) == 0 {
		return []string{"created", "queued", "running", "waiting", "paused"}
	}
	out := make([]string, 0, len(b.CountStates))
	seen := make(map[string]bool, len(b.CountStates))
	for _, st := range b.CountStates {
		switch st {
		case "created", "queued", "running", "waiting", "paused":
			if !seen[st] {
				seen[st] = true
				out = append(out, st)
			}
		}
	}
	if len(out) == 0 {
		return []string{"created", "queued", "running", "waiting", "paused"}
	}
	return out
}

// CorrelationRecord tracks the durable (namespace, externalKey) -> run mapping
// for F16 atomic start-or-route and cross-generation deduplication.
type CorrelationRecord struct {
	Namespace           string     `json:"namespace"`
	ExternalKey         string     `json:"externalKey"`
	Generation          int64      `json:"generation"`
	RunID               string     `json:"runId"`
	TriggerID           string     `json:"triggerId,omitempty"`
	TriggerRevision     int64      `json:"triggerRevision,omitempty"`
	WorkflowDigest      string     `json:"workflowDigest,omitempty"`
	EffectivePlanDigest string     `json:"effectivePlanDigest,omitempty"`
	AuthRevision        string     `json:"authRevision,omitempty"`
	State               string     `json:"state"`
	CreatedAt           time.Time  `json:"createdAt"`
	UpdatedAt           time.Time  `json:"updatedAt"`
	ExpiresAt           *time.Time `json:"expiresAt,omitempty"`
}

// ManagedResourceRef tracks one resource owned by an F17 declarative deployment.
type ManagedResourceRef struct {
	Kind        string `json:"kind"` // "workflow", "schedule", "trigger", "subscription"
	ID          string `json:"id"`
	Revision    int64  `json:"revision"`
	ContentHash string `json:"contentHash,omitempty"`
	Archived    bool   `json:"archived,omitempty"`
}

// DeploymentRecord persists an F17 declarative automation deployment.
type DeploymentRecord struct {
	Name           string               `json:"name"`
	Revision       int64                `json:"revision"`
	ManifestDigest string               `json:"manifestDigest"`
	ManifestJSON   json.RawMessage      `json:"manifest,omitempty"`
	Resources      []ManagedResourceRef `json:"resources"`
	State          string               `json:"state"` // "active", "archived"
	CallerID       string               `json:"callerId,omitempty"`
	AuthRevision   string               `json:"authRevision,omitempty"`
	CreatedAt      time.Time            `json:"createdAt"`
	UpdatedAt      time.Time            `json:"updatedAt"`
}
