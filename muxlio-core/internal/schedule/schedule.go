// Package schedule defines clock-based workflow starts independently of executors.
package schedule

import (
	"encoding/json"
	"fmt"
	"time"
	_ "time/tzdata"

	"github.com/muxlio/muxlio-core/internal/state"
)

// Definition is immutable after creation. StartAt is inclusive, in absolute time.
type Definition struct {
	ID                  string                        `json:"id"`
	Revision            int64                         `json:"revision,omitempty"`
	Archived            bool                          `json:"archived,omitempty"`
	ArchivedAt          *time.Time                    `json:"archivedAt,omitempty"`
	ManagedBy           string                        `json:"managedBy,omitempty"`
	WorkflowID          string                        `json:"workflowId,omitempty"`
	WorkflowDigest      string                        `json:"workflowDigest"`
	EffectivePlanDigest string                        `json:"effectivePlanDigest,omitempty"`
	WorkspaceID         string                        `json:"workspaceId,omitempty"`
	EnvironmentProfile  string                        `json:"environmentProfile,omitempty"`
	Backpressure        *state.AutomationBackpressure `json:"backpressure,omitempty"`
	Input               json.RawMessage               `json:"input"`
	Kind                string                        `json:"kind"`
	StartAt             time.Time                     `json:"startAt"`
	IntervalSeconds     int64                         `json:"intervalSeconds,omitempty"`
	Cron                string                        `json:"cron,omitempty"`
	Timezone            string                        `json:"timezone,omitempty"`
	Overlap             string                        `json:"overlap"`
	MaxCatchUp          int                           `json:"maxCatchUp"`
	Authority           *state.ExecutionAuthority     `json:"authority,omitempty"`
}

type Schedule struct {
	Definition
	Paused   bool       `json:"paused"`
	NextFire *time.Time `json:"nextFire"`
}

// Fire records a decision. catch_up_limit covers [DueAt, Through], inclusively.
type Fire struct {
	ScheduleID  string     `json:"scheduleId"`
	Revision    int64      `json:"revision,omitempty"`
	TriggerKind string     `json:"triggerKind,omitempty"`
	DueAt       time.Time  `json:"dueAt"`
	Through     *time.Time `json:"through,omitempty"`
	State       string     `json:"state"`
	Reason      string     `json:"reason,omitempty"`
	RunID       string     `json:"runId,omitempty"`
}

// ManualRunOptions controls an explicit operator RunNow request on a schedule.
type ManualRunOptions struct {
	Input             json.RawMessage
	EffectivePlanJSON []byte
	ExpectedRevision  int64
	Authority         *state.ExecutionAuthority
	BypassOverlap     bool
	Now               time.Time
}

type AdminStore interface {
	Store
	GetSchedule(id string) (Schedule, error)
	UpdateSchedule(d Definition, expectedRevision int64, missedFirePolicy string, effectivePlanJSON []byte, now time.Time) (Schedule, error)
	SetSchedulePaused(id string, paused bool, expectedRevision int64, missedFirePolicy string, now time.Time) (Schedule, error)
	ArchiveSchedule(id string, expectedRevision int64, now time.Time) (Schedule, error)
	RunScheduleNow(id string, opts ManualRunOptions) (Fire, error)
}

type Store interface {
	CreateSchedule(Definition) error
	ListSchedules() ([]Schedule, error)
	ListScheduleFires(string) ([]Fire, error)
	TickSchedules(time.Time) ([]string, error)
}

func (d Definition) Validate() error {
	if d.ID == "" || len(d.ID) > 128 {
		return fmt.Errorf("id must contain 1..128 characters")
	}
	for _, c := range d.ID {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return fmt.Errorf("id must use letters, digits, - or _")
		}
	}
	if d.WorkflowDigest == "" {
		return fmt.Errorf("target must be a registered immutable workflow digest")
	}
	if !json.Valid(d.Input) {
		return fmt.Errorf("input must be a JSON value")
	}
	if d.StartAt.IsZero() || d.StartAt.Year() < 1970 || d.StartAt.Year() > 9990 {
		return fmt.Errorf("startAt must be between 1970 and 9990")
	}
	if d.Overlap != "allow" && d.Overlap != "skip" && d.Overlap != "queue" {
		return fmt.Errorf("overlap must be allow, skip or queue")
	}
	if d.MaxCatchUp < 1 || d.MaxCatchUp > 1000 {
		return fmt.Errorf("maxCatchUp must be between 1 and 1000")
	}
	switch d.Kind {
	case "once":
		if d.IntervalSeconds != 0 || d.Cron != "" || d.Timezone != "" {
			return fmt.Errorf("once only accepts startAt")
		}
	case "interval":
		if d.IntervalSeconds < 1 || d.IntervalSeconds > 315360000 || d.Cron != "" || d.Timezone != "" {
			return fmt.Errorf("interval requires intervalSeconds between 1 and 315360000")
		}
	case "cron":
		if d.IntervalSeconds != 0 || d.Timezone == "" || d.Timezone == "Local" {
			return fmt.Errorf("cron requires an explicit IANA timezone")
		}
		if _, err := time.LoadLocation(d.Timezone); err != nil {
			return err
		}
		if _, err := parseCron(d.Cron); err != nil {
			return err
		}
	default:
		return fmt.Errorf("kind must be once, interval or cron")
	}
	_, err := d.First()
	return err
}

func (d Definition) First() (*time.Time, error) {
	t := d.StartAt.UTC()
	if d.Kind == "cron" {
		return d.Next(t.Add(-time.Nanosecond))
	}
	return &t, nil
}

// Next returns the first occurrence strictly after t. Cron walks UTC minutes:
// nonexistent local times never match; both instances of a repeated time match.
func (d Definition) Next(t time.Time) (*time.Time, error) {
	switch d.Kind {
	case "once":
		return nil, nil
	case "interval":
		step := time.Duration(d.IntervalSeconds) * time.Second
		// Compute relative to the original anchor, without duration overflow for old schedules.
		seconds := t.Unix() - d.StartAt.Unix()
		n := seconds / d.IntervalSeconds
		candidate := time.Unix(d.StartAt.Unix()+n*d.IntervalSeconds, int64(d.StartAt.Nanosecond())).UTC()
		if !candidate.After(t) {
			candidate = candidate.Add(step)
		}
		return &candidate, nil
	case "cron":
		c, err := parseCron(d.Cron)
		if err != nil {
			return nil, err
		}
		loc, err := time.LoadLocation(d.Timezone)
		if err != nil {
			return nil, err
		}
		candidate := t.UTC().Truncate(time.Minute).Add(time.Minute)
		limit := candidate.AddDate(8, 0, 0)
		for candidate.Before(limit) {
			local := candidate.In(loc)
			if c.matches(local) {
				return &candidate, nil
			}
			candidate = candidate.Add(time.Minute)
		}
		return nil, fmt.Errorf("cron has no occurrence within eight years")
	}
	return nil, fmt.Errorf("invalid schedule kind")
}

// NextOccurrences returns up to count upcoming fire timestamps at or after from,
// without mutating state or creating runs (used by F13 dry-run/test).
func (d Definition) NextOccurrences(from time.Time, count int) ([]time.Time, error) {
	if count <= 0 {
		count = 5
	}
	if count > 50 {
		count = 50
	}
	first, err := d.First()
	if err != nil || first == nil {
		return nil, err
	}
	cur := first
	if cur.Before(from) {
		cur, err = d.Next(from.Add(-time.Nanosecond))
		if err != nil || cur == nil {
			return nil, err
		}
	}
	out := make([]time.Time, 0, count)
	for cur != nil && len(out) < count {
		out = append(out, cur.UTC())
		if d.Kind == "once" {
			break
		}
		cur, err = d.Next(*cur)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
