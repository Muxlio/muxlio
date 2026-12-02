// Package deployment defines shared types and storage contracts for F17
// declarative automation configuration apply.
package deployment

import (
	"encoding/json"
	"time"

	"github.com/muxlio/muxlio-core/internal/schedule"
	"github.com/muxlio/muxlio-core/internal/state"
	"github.com/muxlio/muxlio-core/internal/subscription"
	"github.com/muxlio/muxlio-core/internal/trigger"
)

type WorkflowOp struct {
	ID               string
	Digest           string
	Name             string
	PlanJSON         []byte
	ExpectedRevision int64
	IsCreate         bool
	Noop             bool
	ContentHash      string
}

type ScheduleOp struct {
	Definition        schedule.Definition
	EffectivePlanJSON []byte
	ExpectedRevision  int64
	MissedFirePolicy  string
	IsCreate          bool
	Noop              bool
	ContentHash       string
}

type TriggerOp struct {
	Trigger           trigger.Trigger
	EffectivePlanJSON []byte
	ExpectedRevision  int64
	IsCreate          bool
	Noop              bool
	RotateSecret      bool
	GraceSeconds      int
	ContentHash       string
}

type SubscriptionOp struct {
	Subscription     subscription.Subscription
	ExpectedRevision int64
	IsCreate         bool
	Noop             bool
	RotateSecret     bool
	CancelPending    bool
	ContentHash      string
}

type ArchiveOp struct {
	ID               string
	ExpectedRevision int64
	CancelPending    bool
}

type AtomicApply struct {
	Name                       string
	ExpectedDeploymentRevision int64
	Force                      bool
	ManifestDigest             string
	SanitizedManifestJSON      json.RawMessage
	CallerID                   string
	AuthRevision               string
	Workflows                  []WorkflowOp
	Schedules                  []ScheduleOp
	Triggers                   []TriggerOp
	Subscriptions              []SubscriptionOp
	ArchiveSchedules           []ArchiveOp
	ArchiveTriggers            []ArchiveOp
	ArchiveSubscriptions       []ArchiveOp
}

// Store provides atomic multi-resource declarative deployment persistence.
type Store interface {
	GetDeployment(name string) (state.DeploymentRecord, error)
	ListDeployments() ([]state.DeploymentRecord, error)
	ApplyDeploymentAtomic(op AtomicApply, now time.Time) (state.DeploymentRecord, error)
	RemoveDeploymentAtomic(name string, expectedRevision int64, force bool, cancelPending bool, now time.Time) (state.DeploymentRecord, error)
}
