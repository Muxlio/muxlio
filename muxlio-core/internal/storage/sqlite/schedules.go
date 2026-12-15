package sqlite

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/muxlio/muxlio-core/internal/schedule"
	"github.com/muxlio/muxlio-core/internal/state"
)

var (
	_ schedule.Store      = (*Store)(nil)
	_ schedule.AdminStore = (*Store)(nil)
)

// CreateSchedule persists a definition whose target/input were checked with
// plan.ValidateSchedule by the submission layer, as with ordinary run creation.
func (s *Store) CreateSchedule(d schedule.Definition) error {
	return s.CreateScheduleWithEffectivePlan(d, nil)
}

// CreateScheduleWithEffectivePlan persists a validated schedule definition along
// with its optional workspace-bound effective plan JSON (F14).
func (s *Store) CreateScheduleWithEffectivePlan(d schedule.Definition, effectivePlanJSON []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw []byte
	if err := tx.QueryRow(`SELECT plan_json FROM workflow_versions WHERE digest=?`, d.WorkflowDigest).Scan(&raw); err != nil {
		return fmt.Errorf("registered workflow version required: %w", err)
	}
	var p struct {
		Digest string `json:"digest"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	if err := d.Validate(); err != nil {
		return err
	}
	if p.Digest != d.WorkflowDigest {
		return fmt.Errorf("workflow pin does not match registered digest")
	}
	next, err := d.First()
	if err != nil {
		return err
	}
	d.Revision = 1
	definition, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO schedules(id,definition_json,plan_json,next_fire,effective_plan_json) VALUES(?,?,?,?,?)`, d.ID, definition, raw, scheduleTime(next), effectivePlanJSON); err != nil {
		return err
	}
	return tx.Commit()
}

func scheduleTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func decodeScheduleRow(raw []byte, next sql.NullString, switchPaused bool) (schedule.Schedule, error) {
	var item schedule.Schedule
	if err := json.Unmarshal(raw, &item.Definition); err != nil {
		return schedule.Schedule{}, err
	}
	if item.Revision <= 0 {
		item.Revision = 1
	}
	item.Paused = switchPaused || item.Archived
	if next.Valid && next.String != "" {
		t, err := time.Parse(time.RFC3339Nano, next.String)
		if err != nil {
			return schedule.Schedule{}, err
		}
		item.NextFire = &t
	}
	return item, nil
}

func getScheduleQuery(q interface {
	QueryRow(string, ...any) *sql.Row
}, id string) (schedule.Schedule, error) {
	var raw []byte
	var next sql.NullString
	var switchPaused bool
	err := q.QueryRow(
		`SELECT definition_json, next_fire, EXISTS(SELECT 1 FROM automation_switches x WHERE x.kind='schedules' AND x.id=schedules.id AND x.enabled=0)
		 FROM schedules WHERE id=?`,
		id,
	).Scan(&raw, &next, &switchPaused)
	if err == sql.ErrNoRows {
		return schedule.Schedule{}, fmt.Errorf("muxlio: schedule %q not found", id)
	}
	if err != nil {
		return schedule.Schedule{}, err
	}
	return decodeScheduleRow(raw, next, switchPaused)
}

func (s *Store) GetSchedule(id string) (schedule.Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return getScheduleQuery(s.db, id)
}

func (s *Store) ListSchedules() ([]schedule.Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT definition_json,next_fire,EXISTS(SELECT 1 FROM automation_switches x WHERE x.kind='schedules' AND x.id=schedules.id AND x.enabled=0) FROM schedules ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []schedule.Schedule{}
	for rows.Next() {
		var raw []byte
		var next sql.NullString
		var paused bool
		if err := rows.Scan(&raw, &next, &paused); err != nil {
			return nil, err
		}
		item, err := decodeScheduleRow(raw, next, paused)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) UpdateSchedule(d schedule.Definition, expectedRevision int64, missedFirePolicy string, effectivePlanJSON []byte, now time.Time) (schedule.Schedule, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return schedule.Schedule{}, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE schedules SET next_fire=next_fire WHERE id=?`, d.ID); err != nil {
		return schedule.Schedule{}, err
	}
	cur, err := getScheduleQuery(tx, d.ID)
	if err != nil {
		return schedule.Schedule{}, err
	}
	if cur.Archived {
		return schedule.Schedule{}, state.ErrAutomationArchived
	}
	if expectedRevision > 0 && cur.Revision != expectedRevision {
		return schedule.Schedule{}, fmt.Errorf("%w: schedule %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, d.ID, cur.Revision, expectedRevision)
	}
	var rawPlan []byte
	if err := tx.QueryRow(`SELECT plan_json FROM workflow_versions WHERE digest=?`, d.WorkflowDigest).Scan(&rawPlan); err != nil {
		return schedule.Schedule{}, fmt.Errorf("registered workflow version required: %w", err)
	}
	if err := d.Validate(); err != nil {
		return schedule.Schedule{}, err
	}
	// An unchanged grid keeps its cursor. Resetting to First replays receipts
	// already recorded for those due times.
	var next *time.Time
	if recurrenceUnchanged(cur.Definition, d) {
		next = cur.NextFire
	} else {
		next, err = d.First()
		if err != nil {
			return schedule.Schedule{}, err
		}
	}
	if missedFirePolicy != "catch_up" && d.Kind != "once" && next != nil && next.Before(now) {
		next, err = d.Next(now.Add(-time.Nanosecond))
		if err != nil {
			return schedule.Schedule{}, err
		}
	}
	next, err = advancePastScheduledCoverage(tx, d, next)
	if err != nil {
		return schedule.Schedule{}, err
	}
	d.Revision = cur.Revision + 1
	defBytes, err := json.Marshal(d)
	if err != nil {
		return schedule.Schedule{}, err
	}
	if _, err := tx.Exec(`UPDATE schedules SET definition_json=?, plan_json=?, next_fire=?, effective_plan_json=? WHERE id=?`,
		defBytes, rawPlan, scheduleTime(next), effectivePlanJSON, d.ID); err != nil {
		return schedule.Schedule{}, err
	}
	if err := tx.Commit(); err != nil {
		return schedule.Schedule{}, err
	}
	return schedule.Schedule{
		Definition: d,
		Paused:     cur.Paused,
		NextFire:   next,
	}, nil
}

func (s *Store) SetSchedulePaused(id string, paused bool, expectedRevision int64, missedFirePolicy string, now time.Time) (schedule.Schedule, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return schedule.Schedule{}, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE schedules SET next_fire=next_fire WHERE id=?`, id); err != nil {
		return schedule.Schedule{}, err
	}
	cur, err := getScheduleQuery(tx, id)
	if err != nil {
		return schedule.Schedule{}, err
	}
	if cur.Archived {
		return schedule.Schedule{}, state.ErrAutomationArchived
	}
	if expectedRevision > 0 && cur.Revision != expectedRevision {
		return schedule.Schedule{}, fmt.Errorf("%w: schedule %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, id, cur.Revision, expectedRevision)
	}
	next := cur.NextFire
	if !paused && missedFirePolicy == "skip" && next != nil && next.Before(now) {
		if cur.Kind == "once" {
			next = nil
		} else {
			next, err = cur.Definition.Next(now.Add(-time.Nanosecond))
			if err != nil {
				return schedule.Schedule{}, err
			}
		}
	}
	cur.Definition.Revision = cur.Revision + 1
	defBytes, err := json.Marshal(cur.Definition)
	if err != nil {
		return schedule.Schedule{}, err
	}
	enabledInt := 1
	if paused {
		enabledInt = 0
	}
	if _, err := tx.Exec(`INSERT INTO automation_switches(kind,id,enabled) VALUES('schedules',?,?) ON CONFLICT(kind,id) DO UPDATE SET enabled=excluded.enabled`, id, enabledInt); err != nil {
		return schedule.Schedule{}, err
	}
	if _, err := tx.Exec(`UPDATE schedules SET definition_json=?, next_fire=? WHERE id=?`, defBytes, scheduleTime(next), id); err != nil {
		return schedule.Schedule{}, err
	}
	if err := tx.Commit(); err != nil {
		return schedule.Schedule{}, err
	}
	cur.Paused = paused
	cur.NextFire = next
	return cur, nil
}

func (s *Store) ArchiveSchedule(id string, expectedRevision int64, now time.Time) (schedule.Schedule, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return schedule.Schedule{}, err
	}
	defer tx.Rollback()
	cur, err := getScheduleQuery(tx, id)
	if err != nil {
		return schedule.Schedule{}, err
	}
	if expectedRevision > 0 && cur.Revision != expectedRevision {
		return schedule.Schedule{}, fmt.Errorf("%w: schedule %q is at revision %d, expected %d", state.ErrAutomationRevisionConflict, id, cur.Revision, expectedRevision)
	}
	if cur.Archived {
		return cur, nil
	}
	cur.Definition.Archived = true
	cur.Definition.ArchivedAt = &now
	cur.Definition.Revision = cur.Revision + 1
	defBytes, err := json.Marshal(cur.Definition)
	if err != nil {
		return schedule.Schedule{}, err
	}
	if _, err := tx.Exec(`INSERT INTO automation_switches(kind,id,enabled) VALUES('schedules',?,0) ON CONFLICT(kind,id) DO UPDATE SET enabled=0`, id); err != nil {
		return schedule.Schedule{}, err
	}
	if _, err := tx.Exec(`UPDATE schedules SET definition_json=?, next_fire=NULL WHERE id=?`, defBytes, id); err != nil {
		return schedule.Schedule{}, err
	}
	if err := tx.Commit(); err != nil {
		return schedule.Schedule{}, err
	}
	cur.Paused = true
	cur.NextFire = nil
	return cur, nil
}

// RunScheduleNow triggers an explicit manual run for schedule id without
// advancing its recurring NextFire cursor.
func (s *Store) RunScheduleNow(id string, opts schedule.ManualRunOptions) (schedule.Fire, error) {
	now := opts.Now.UTC()
	if opts.Now.IsZero() {
		now = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return schedule.Fire{}, err
	}
	defer tx.Rollback()
	var defRaw, planRaw, effPlanRaw []byte
	var next sql.NullString
	var switchPaused bool
	err = tx.QueryRow(
		`SELECT definition_json, plan_json, effective_plan_json, next_fire,
		        EXISTS(SELECT 1 FROM automation_switches x WHERE x.kind='schedules' AND x.id=schedules.id AND x.enabled=0)
		 FROM schedules WHERE id=?`,
		id,
	).Scan(&defRaw, &planRaw, &effPlanRaw, &next, &switchPaused)
	if err == sql.ErrNoRows {
		return schedule.Fire{}, fmt.Errorf("muxlio: schedule %q not found", id)
	}
	if err != nil {
		return schedule.Fire{}, err
	}
	cur, err := decodeScheduleRow(defRaw, next, switchPaused)
	if err != nil {
		return schedule.Fire{}, err
	}
	if cur.Archived {
		return schedule.Fire{}, state.ErrAutomationArchived
	}
	if opts.ExpectedRevision > 0 && cur.Revision != opts.ExpectedRevision {
		return schedule.Fire{}, state.ErrAutomationRevisionConflict
	}
	callerID := "schedule:" + cur.ID
	var revokedCount int
	grantID := ""
	if cur.Authority != nil {
		grantID = cur.Authority.GrantID
	}
	if err := tx.QueryRow(`SELECT count(*) FROM principal_revocations
		WHERE principal_id=? OR (? != '' AND principal_id IN (?,?))`, callerID, grantID, grantID, "grant:"+grantID).Scan(&revokedCount); err != nil {
		return schedule.Fire{}, err
	}
	if revokedCount > 0 {
		return schedule.Fire{}, fmt.Errorf("%w: %s", state.ErrPrincipalRevoked, callerID)
	}
	if !opts.BypassOverlap && cur.Overlap != "allow" {
		var active int
		if err := tx.QueryRow(`SELECT count(*) FROM schedule_fires f JOIN runs r ON r.id=f.run_id WHERE f.schedule_id=? AND r.state NOT IN ('succeeded','failed','cancelled')`, cur.ID).Scan(&active); err != nil {
			return schedule.Fire{}, err
		}
		if active > 0 {
			return schedule.Fire{}, fmt.Errorf("schedule %q has %d active overlapping run(s)", cur.ID, active)
		}
	}
	if err := checkAutomationBackpressureTx(tx, callerID, "", cur.Backpressure, now); err != nil {
		return schedule.Fire{}, err
	}
	chosenPlan := planRaw
	if len(opts.EffectivePlanJSON) > 0 {
		chosenPlan = opts.EffectivePlanJSON
	} else if len(effPlanRaw) > 0 {
		chosenPlan = effPlanRaw
	}
	var p struct {
		Name   string `json:"name"`
		Digest string `json:"digest"`
	}
	if err := json.Unmarshal(chosenPlan, &p); err != nil {
		return schedule.Fire{}, err
	}
	inputBytes := cur.Input
	if len(opts.Input) > 0 {
		inputBytes = opts.Input
	}
	// Ensure manual fire due_at timestamp never collides with an existing fire row.
	dueTime := now
	for {
		var exists int
		_ = tx.QueryRow(`SELECT 1 FROM schedule_fires WHERE schedule_id=? AND due_at=?`, cur.ID, scheduleTime(&dueTime)).Scan(&exists)
		if exists == 0 {
			break
		}
		dueTime = dueTime.Add(time.Nanosecond)
	}
	dueStr := dueTime.UTC().Format(time.RFC3339Nano)
	authority := cur.Authority
	if opts.Authority != nil {
		authority = opts.Authority
	}
	authRev := state.ComputeAuthRevision(callerID, authority == nil, authority)
	authJSON := ""
	if authority != nil {
		if b, mErr := json.Marshal(authority.Normalized()); mErr == nil {
			authJSON = string(b)
		}
	}
	effDigest := cur.EffectivePlanDigest
	if effDigest == "" {
		effDigest = p.Digest
	}
	if effDigest == "" {
		effDigest = cur.WorkflowDigest
	}
	var wsArg any
	if cur.WorkspaceID != "" {
		wsArg = cur.WorkspaceID
	}
	runID, err := allocateRunRow(tx,
		`INSERT INTO runs(id,workflow_name,state,input_json,error,created_at,updated_at,plan_json,plan_digest,workspace_id,environment_profile,origin_label,caller_id,auth_revision,authority_json)
		 VALUES(?,?,'created',?,'',?,?,?,?,?,?,?,?,?,?)`,
		p.Name, string(inputBytes), rfc3339(now), rfc3339(now),
		chosenPlan, effDigest, wsArg, cur.EnvironmentProfile, "schedule:"+cur.ID+":manual", callerID, authRev, authJSON,
	)
	if err != nil {
		return schedule.Fire{}, err
	}
	if err := appendEvent(tx, runID, state.EventRunCreated, runID, map[string]any{
		"scheduleId":          cur.ID,
		"scheduleRevision":    cur.Revision,
		"triggerKind":         "manual",
		"dueAt":               dueStr,
		"workflowDigest":      cur.WorkflowDigest,
		"effectivePlanDigest": effDigest,
	}); err != nil {
		return schedule.Fire{}, err
	}
	if _, err := tx.Exec(
		`INSERT INTO schedule_fires(schedule_id,due_at,state,run_id,revision,trigger_kind) VALUES(?,?,'started',?,?,'manual')`,
		cur.ID, dueStr, runID, cur.Revision,
	); err != nil {
		return schedule.Fire{}, err
	}
	if err := tx.Commit(); err != nil {
		return schedule.Fire{}, err
	}
	return schedule.Fire{
		ScheduleID:  cur.ID,
		Revision:    cur.Revision,
		TriggerKind: "manual",
		DueAt:       dueTime,
		State:       "started",
		RunID:       runID,
	}, nil
}

func (s *Store) ListScheduleFires(id string) ([]schedule.Fire, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT due_at,through_at,state,COALESCE(run_id,''),revision,trigger_kind,reason FROM schedule_fires WHERE schedule_id=? ORDER BY `+runTimestamp("due_at"), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []schedule.Fire{}
	for rows.Next() {
		f := schedule.Fire{ScheduleID: id}
		var due string
		var through sql.NullString
		if err := rows.Scan(&due, &through, &f.State, &f.RunID, &f.Revision, &f.TriggerKind, &f.Reason); err != nil {
			return nil, err
		}
		f.DueAt, err = time.Parse(time.RFC3339Nano, due)
		if err != nil {
			return nil, err
		}
		if through.Valid {
			t, err := time.Parse(time.RFC3339Nano, through.String)
			if err != nil {
				return nil, err
			}
			f.Through = &t
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// TickSchedules atomically advances cursors, records decisions, and creates
// pinned runs. No durable "claimed but not created" gap exists at a crash.
func (s *Store) TickSchedules(now time.Time) ([]string, error) {
	return s.TickSchedulesWithAuthority(now, nil)
}

// TickSchedulesWithAuthority checks operator policy within the same revision
// used to commit each due run. The checker must not call the store.
func (s *Store) TickSchedulesWithAuthority(now time.Time, check func(schedule.Definition, []byte) (*state.ExecutionAuthority, error)) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Acquire the SQLite write lock before reading any cursor, including when
	// different Store handles tick concurrently. A lock failure is retryable.
	if _, err := tx.Exec(`UPDATE schedules SET next_fire=next_fire`); err != nil {
		return nil, err
	}
	rows, err := tx.Query(
		`SELECT definition_json, plan_json, effective_plan_json, next_fire
		 FROM schedules
		 WHERE NOT EXISTS(SELECT 1 FROM automation_switches x WHERE x.kind='schedules' AND x.id=schedules.id AND x.enabled=0)
		   AND COALESCE(json_extract(definition_json,'$.archived'), 0) = 0
		 ORDER BY id`,
	)
	if err != nil {
		return nil, err
	}
	type entry struct {
		d       schedule.Definition
		raw     []byte
		effPlan []byte
		next    *time.Time
	}
	entries := []entry{}
	for rows.Next() {
		var e entry
		var definition []byte
		var next sql.NullString
		if err := rows.Scan(&definition, &e.raw, &e.effPlan, &next); err != nil {
			rows.Close()
			return nil, err
		}
		if err := json.Unmarshal(definition, &e.d); err != nil {
			rows.Close()
			return nil, err
		}
		if e.d.Revision <= 0 {
			e.d.Revision = 1
		}
		if next.Valid && next.String != "" {
			t, err := time.Parse(time.RFC3339Nano, next.String)
			if err != nil {
				rows.Close()
				return nil, err
			}
			e.next = &t
		}
		entries = append(entries, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		chosenPlan := e.raw
		if len(e.effPlan) > 0 {
			chosenPlan = e.effPlan
		}
		var p struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
		}
		if err := json.Unmarshal(chosenPlan, &p); err != nil {
			return nil, err
		}
		// Recorded scheduled decisions and inclusive catch_up_limit ranges are
		// not due again. Skipping them must happen before a fire is inserted
		// or MaxCatchUp is spent, including when an edit rewound the cursor.
		// Manual receipts do not cover earlier due times.
		coverage, err := loadScheduledCoverage(tx, e.d.ID)
		if err != nil {
			return nil, err
		}
		next, err := coverage.advance(e.d, e.next)
		if err != nil {
			return nil, err
		}
		for count := 0; next != nil && !next.After(now) && count < e.d.MaxCatchUp; count++ {
			due := *next
			if _, err := tx.Exec(`INSERT INTO schedule_fires(schedule_id,due_at,state,revision,trigger_kind) VALUES(?,?,'queued',?,'scheduled')`, e.d.ID, scheduleTime(&due), e.d.Revision); err != nil {
				return nil, err
			}
			coverage.note(due)
			next, err = e.d.Next(due)
			if err != nil {
				return nil, err
			}
			next, err = coverage.advance(e.d, next)
			if err != nil {
				return nil, err
			}
		}
		if next != nil && !next.After(now) {
			if _, err := tx.Exec(`INSERT INTO schedule_fires(schedule_id,due_at,through_at,state,revision,trigger_kind) VALUES(?,?,?,'catch_up_limit',?,'scheduled')`, e.d.ID, scheduleTime(next), scheduleTime(&now), e.d.Revision); err != nil {
				return nil, err
			}
			next, err = e.d.Next(now)
			if err != nil {
				return nil, err
			}
			next, err = coverage.advance(e.d, next)
			if err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(`UPDATE schedules SET next_fire=? WHERE id=?`, scheduleTime(next), e.d.ID); err != nil {
			return nil, err
		}
		var active int
		if err := tx.QueryRow(`SELECT count(*) FROM schedule_fires f JOIN runs r ON r.id=f.run_id WHERE f.schedule_id=? AND r.state NOT IN ('succeeded','failed','cancelled')`, e.d.ID).Scan(&active); err != nil {
			return nil, err
		}
		pending, err := tx.Query(`SELECT due_at FROM schedule_fires WHERE schedule_id=? AND state='queued' ORDER BY `+runTimestamp("due_at"), e.d.ID)
		if err != nil {
			return nil, err
		}
		dueTimes := []string{}
		for pending.Next() {
			var due string
			if err := pending.Scan(&due); err != nil {
				pending.Close()
				return nil, err
			}
			dueTimes = append(dueTimes, due)
		}
		err = pending.Err()
		pending.Close()
		if err != nil {
			return nil, err
		}
		callerID := "schedule:" + e.d.ID
		liveAuthority := e.d.Authority
		var authErr error
		if len(dueTimes) != 0 && check != nil {
			liveAuthority, authErr = check(e.d, chosenPlan)
		}
		var revokedCount int
		grantID := ""
		if e.d.Authority != nil {
			grantID = e.d.Authority.GrantID
		}
		if err := tx.QueryRow(`SELECT count(*) FROM principal_revocations
			WHERE principal_id=? OR (? != '' AND principal_id IN (?,?))`, callerID, grantID, grantID, "grant:"+grantID).Scan(&revokedCount); err != nil {
			return nil, err
		}
		for _, due := range dueTimes {
			if revokedCount > 0 || authErr != nil {
				if _, err := tx.Exec(`UPDATE schedule_fires SET state='authority_revoked', reason='active launch authority denied' WHERE schedule_id=? AND due_at=?`, e.d.ID, due); err != nil {
					return nil, err
				}
				continue
			}
			if active > 0 && e.d.Overlap == "queue" {
				break
			}
			if active > 0 && e.d.Overlap == "skip" {
				if _, err := tx.Exec(`UPDATE schedule_fires SET state='overlap_skipped' WHERE schedule_id=? AND due_at=?`, e.d.ID, due); err != nil {
					return nil, err
				}
				continue
			}
			if bpErr := checkAutomationBackpressureTx(tx, callerID, "", e.d.Backpressure, now); bpErr != nil {
				if e.d.Overlap == "queue" {
					break
				}
				if _, err := tx.Exec(`UPDATE schedule_fires SET state='capacity_denied', reason=? WHERE schedule_id=? AND due_at=?`, bpErr.Error(), e.d.ID, due); err != nil {
					return nil, err
				}
				continue
			}
			authRev := state.ComputeAuthRevision(callerID, liveAuthority == nil, liveAuthority)
			authJSON := ""
			if liveAuthority != nil {
				if b, mErr := json.Marshal(liveAuthority.Normalized()); mErr == nil {
					authJSON = string(b)
				}
			}
			effDigest := e.d.EffectivePlanDigest
			if effDigest == "" {
				effDigest = p.Digest
			}
			if effDigest == "" {
				effDigest = e.d.WorkflowDigest
			}
			var wsArg any
			if e.d.WorkspaceID != "" {
				wsArg = e.d.WorkspaceID
			}
			id, err := allocateRunRow(tx,
				`INSERT INTO runs(id,workflow_name,state,input_json,error,created_at,updated_at,plan_json,plan_digest,workspace_id,environment_profile,origin_label,caller_id,auth_revision,authority_json)
				 VALUES(?,?,'created',?,'',?,?,?,?,?,?,?,?,?,?)`,
				p.Name, string(e.d.Input), rfc3339(now), rfc3339(now),
				chosenPlan, effDigest, wsArg, e.d.EnvironmentProfile, "schedule:"+e.d.ID, callerID, authRev, authJSON,
			)
			if err != nil {
				return nil, err
			}
			if err := appendEvent(tx, id, state.EventRunCreated, id, map[string]any{
				"scheduleId":          e.d.ID,
				"scheduleRevision":    e.d.Revision,
				"dueAt":               due,
				"workflowDigest":      e.d.WorkflowDigest,
				"effectivePlanDigest": effDigest,
			}); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(`UPDATE schedule_fires SET state='started',run_id=?,revision=? WHERE schedule_id=? AND due_at=?`, id, e.d.Revision, e.d.ID, due); err != nil {
				return nil, err
			}
			active++
		}
	}
	// Include previously committed but not yet launched runs, so an interrupted
	// launch in this process is retried as well as recovered on restart.
	ready, err := tx.Query(`SELECT r.id FROM schedule_fires f JOIN runs r ON r.id=f.run_id WHERE r.state='created' ORDER BY r.id`)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for ready.Next() {
		var id string
		if err := ready.Scan(&id); err != nil {
			ready.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = ready.Err()
	ready.Close()
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// recurrenceUnchanged reports whether the edit keeps the same occurrence grid.
func recurrenceUnchanged(cur, next schedule.Definition) bool {
	return cur.Kind == next.Kind &&
		cur.StartAt.Equal(next.StartAt) &&
		cur.IntervalSeconds == next.IntervalSeconds &&
		cur.Cron == next.Cron &&
		cur.Timezone == next.Timezone
}

// scheduledCoverage is the set of due times that already have a fire row, plus
// inclusive catch_up_limit spans. Manual rows occupy their exact due time so a
// tick cannot collide with them; they do not cover any earlier occurrence.
type scheduledCoverage struct {
	exact  map[int64]struct{}
	ranges []struct{ from, through time.Time }
}

func loadScheduledCoverage(tx *sql.Tx, id string) (*scheduledCoverage, error) {
	rows, err := tx.Query(`SELECT due_at, through_at, state, trigger_kind FROM schedule_fires WHERE schedule_id=?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	coverage := &scheduledCoverage{exact: map[int64]struct{}{}}
	for rows.Next() {
		var dueText, state, kind string
		var through sql.NullString
		if err := rows.Scan(&dueText, &through, &state, &kind); err != nil {
			return nil, err
		}
		due, err := time.Parse(time.RFC3339Nano, dueText)
		if err != nil {
			return nil, err
		}
		coverage.note(due)
		if kind == "scheduled" && state == "catch_up_limit" && through.Valid && through.String != "" {
			thru, err := time.Parse(time.RFC3339Nano, through.String)
			if err != nil {
				return nil, err
			}
			if !thru.Before(due) {
				coverage.ranges = append(coverage.ranges, struct{ from, through time.Time }{due, thru})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return coverage, nil
}

func (c *scheduledCoverage) note(due time.Time) {
	if c == nil {
		return
	}
	if c.exact == nil {
		c.exact = map[int64]struct{}{}
	}
	c.exact[due.UTC().UnixNano()] = struct{}{}
}

// advance moves next to the first occurrence that is not already recorded and
// not inside a catch_up_limit range. A covered range is jumped in one step.
func (c *scheduledCoverage) advance(d schedule.Definition, next *time.Time) (*time.Time, error) {
	if next == nil || c == nil {
		return next, nil
	}
	for guard := 0; guard < 1000000 && next != nil; guard++ {
		if thru, covered := c.rangeThrough(*next); covered {
			stepped, err := d.Next(thru)
			if err != nil {
				return nil, err
			}
			if stepped != nil && !stepped.After(*next) {
				return nil, fmt.Errorf("schedule %q cursor did not advance past a recorded catch-up range", d.ID)
			}
			next = stepped
			continue
		}
		if _, ok := c.exact[next.UTC().UnixNano()]; !ok {
			return next, nil
		}
		stepped, err := d.Next(*next)
		if err != nil {
			return nil, err
		}
		if stepped != nil && !stepped.After(*next) {
			return nil, fmt.Errorf("schedule %q cursor did not advance past a recorded fire", d.ID)
		}
		next = stepped
	}
	if next != nil {
		return nil, fmt.Errorf("schedule %q has too many recorded fires to advance the cursor", d.ID)
	}
	return nil, nil
}

func (c *scheduledCoverage) rangeThrough(due time.Time) (time.Time, bool) {
	var best time.Time
	found := false
	for _, r := range c.ranges {
		if due.Before(r.from) || due.After(r.through) {
			continue
		}
		if !found || r.through.After(best) {
			best = r.through
			found = true
		}
	}
	return best, found
}

func advancePastScheduledCoverage(tx *sql.Tx, d schedule.Definition, next *time.Time) (*time.Time, error) {
	if next == nil {
		return nil, nil
	}
	coverage, err := loadScheduledCoverage(tx, d.ID)
	if err != nil {
		return nil, err
	}
	return coverage.advance(d, next)
}
