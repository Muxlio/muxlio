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
		first, err := d.Next(t.Add(-time.Nanosecond))
		if err == nil && first == nil {
			return nil, fmt.Errorf("cron has no representable occurrence within a 400-year calendar cycle")
		}
		return first, err
	}
	return &t, nil
}

// Next returns the first occurrence strictly after t, or nil if exhausted.
// Nonexistent cron minutes never match; both instances of a repeated minute match.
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
		if candidate.UTC().Year() > 9999 {
			return nil, nil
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
		// Weekdays and leap days repeat over a 400-year Gregorian cycle.
		limit := candidate.AddDate(400, 0, 0)
		jsonLimit := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
		if jsonLimit.Before(limit) {
			limit = jsonLimit
		}
		for candidate.Before(limit) {
			local := candidate.In(loc)
			if c.dateMatches(local) {
				if c.timeMatches(local) {
					return &candidate, nil
				}
				candidate = candidate.Add(time.Minute)
				continue
			}
			// Skip this local date without jumping over an offset change.
			minutesLeft := 24*60 - 60*local.Hour() - local.Minute()
			next := candidate.Add(time.Duration(minutesLeft) * time.Minute)
			if _, zoneEnd := local.ZoneBounds(); zoneEnd.After(candidate) && zoneEnd.Before(next) {
				next = zoneEnd.UTC().Truncate(time.Minute)
				if next.Before(zoneEnd) {
					next = next.Add(time.Minute)
				}
			}
			candidate = next
		}
		return nil, nil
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
