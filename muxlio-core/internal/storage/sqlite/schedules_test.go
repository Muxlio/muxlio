package sqlite

import (
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/identity"
	"github.com/muxlio/muxlio-core/internal/plan"
	"github.com/muxlio/muxlio-core/internal/schedule"
)

func scheduleFixture(t *testing.T, s *Store) schedule.Definition {
	t.Helper()
	p := &plan.Plan{Name: "clock", IRVersion: "1.0", Root: "root", InputSchema: json.RawMessage(`{"type":"integer"}`), Subgraphs: map[string]plan.Subgraph{"root": {Nodes: []plan.Node{{ID: "task", Kind: plan.KindExecute, Executor: "test/echo"}}}}}
	digest, err := p.ComputeDigest()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveWorkflowVersion(digest, raw); err != nil {
		t.Fatal(err)
	}
	return schedule.Definition{ID: "clock", WorkflowDigest: digest, Input: json.RawMessage(`42`), Kind: "interval", StartAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), IntervalSeconds: 60, Overlap: "allow", MaxCatchUp: 3}
}

func TestSparseMonthlyScheduleKeepsOtherSchedulesRunning(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	regular := scheduleFixture(t, s)
	regular.ID = "a-regular"
	regular.Kind = "once"
	regular.IntervalSeconds = 0
	regular.StartAt = time.Date(2044, time.February, 29, 9, 0, 0, 0, time.UTC)
	if err := s.CreateSchedule(regular); err != nil {
		t.Fatal(err)
	}

	sparse := regular
	sparse.ID = "z-sparse"
	sparse.Kind = "cron"
	sparse.Cron = "0 9 * 2 1#5"
	sparse.Timezone = "UTC"
	if err := s.CreateSchedule(sparse); err != nil {
		t.Fatal(err)
	}

	ids, err := s.TickSchedules(regular.StartAt)
	if err != nil || len(ids) != 2 {
		t.Fatalf("created runs=%v err=%v", ids, err)
	}
	got, err := s.GetSchedule(sparse.ID)
	want := time.Date(2072, time.February, 29, 9, 0, 0, 0, time.UTC)
	if err != nil || got.NextFire == nil || !got.NextFire.Equal(want) {
		t.Fatalf("next=%v err=%v want=%v", got.NextFire, err, want)
	}
}

func TestScheduleRestartPolicies(t *testing.T) {
	for _, mode := range []string{"allow", "skip", "queue"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.db")
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			d := scheduleFixture(t, s)
			d.Overlap = mode
			if err := s.CreateSchedule(d); err != nil {
				t.Fatal(err)
			}
			// Restart before any fire: all due occurrences remain eligible.
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = Open(path)
			if err != nil {
				t.Fatal(err)
			}
			now := d.StartAt.Add(5 * time.Minute)
			ids, err := s.TickSchedules(now)
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if mode == "allow" {
				want = 3
			}
			if len(ids) != want {
				t.Fatalf("runs=%v", ids)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			// Restart after commit, before launching: recover the exact same pins.
			engines, err := plan.RecoverRuns(s, nil)
			if err != nil || len(engines) != want {
				t.Fatalf("recover count=%d err=%v", len(engines), err)
			}
			for _, id := range ids {
				if engines[id] == nil {
					t.Fatalf("lost committed run %s", id)
				}
				r, err := s.GetRun(id)
				if err != nil || r.PlanDigest != d.WorkflowDigest || string(r.PlanJSON) == "" || r.Input != json.Number("42") {
					t.Fatalf("pin/input=%+v err=%v", r, err)
				}
			}
			if _, err := s.TickSchedules(now); err != nil {
				t.Fatal(err)
			}
			fires, err := s.ListScheduleFires(d.ID)
			if err != nil || len(fires) != 4 {
				t.Fatalf("fires=%+v err=%v", fires, err)
			}
			for i := 0; i < 3; i++ {
				expected := "started"
				if i > 0 && mode == "skip" {
					expected = "overlap_skipped"
				}
				if i > 0 && mode == "queue" {
					expected = "queued"
				}
				if fires[i].State != expected {
					t.Fatalf("fire %d=%+v", i, fires[i])
				}
			}
			if fires[3].State != "catch_up_limit" || fires[3].Through == nil || !fires[3].Through.Equal(now) {
				t.Fatalf("unrecorded missed fires: %+v", fires[3])
			}
			for _, id := range ids {
				if err := s.SetRunState(id, "succeeded"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.TickSchedules(now); err != nil {
				t.Fatal(err)
			}
			runs, err := s.ListRuns()
			if err != nil {
				t.Fatal(err)
			}
			if mode == "queue" {
				want++
			}
			if len(runs) != want {
				t.Fatalf("duplicate/lost queue: runs=%d want=%d", len(runs), want)
			}
			if mode == "queue" {
				fires, _ = s.ListScheduleFires(d.ID)
				if fires[1].State != "started" || fires[2].State != "queued" {
					t.Fatalf("queue order=%+v", fires)
				}
				if err := s.SetRunState(fires[1].RunID, "cancelled"); err != nil {
					t.Fatal(err)
				}
				if _, err := s.TickSchedules(now); err != nil {
					t.Fatal(err)
				}
				fires, _ = s.ListScheduleFires(d.ID)
				if fires[2].State != "started" {
					t.Fatal("queue lost across restart")
				}
			}
			items, err := s.ListSchedules()
			if err != nil || len(items) != 1 || !items[0].NextFire.Equal(d.StartAt.Add(6*time.Minute)) {
				t.Fatalf("cursor=%+v err=%v", items, err)
			}
		})
	}
}

func TestScheduleTickRollbackAndOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d := scheduleFixture(t, s)
	d.Kind = "once"
	d.IntervalSeconds = 0
	if err := s.CreateSchedule(d); err != nil {
		t.Fatal(err)
	}
	if ids, err := s.TickSchedules(d.StartAt.Add(-time.Nanosecond)); err != nil || len(ids) != 0 {
		t.Fatalf("early fire: %v %v", ids, err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER fail_schedule_run BEFORE INSERT ON runs BEGIN SELECT RAISE(ABORT,'simulated crash'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TickSchedules(d.StartAt); err == nil {
		t.Fatal("expected injected failure")
	}
	fires, err := s.ListScheduleFires(d.ID)
	if err != nil || len(fires) != 0 {
		t.Fatalf("partially committed fires=%v err=%v", fires, err)
	}
	items, err := s.ListSchedules()
	if err != nil || items[0].NextFire == nil || !items[0].NextFire.Equal(d.StartAt) {
		t.Fatalf("lost cursor: %+v %v", items, err)
	}
	if _, err := s.db.Exec(`DROP TRIGGER fail_schedule_run`); err != nil {
		t.Fatal(err)
	}
	ids, err := s.TickSchedules(d.StartAt)
	if err != nil || len(ids) != 1 || !identity.IsCompact(ids[0]) {
		t.Fatalf("retry=%v %v", ids, err)
	}

	// The tick committed, but the coordinator restarted before starting the run.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for range 2 {
		ready, err := s.TickSchedules(d.StartAt)
		if err != nil || len(ready) != 1 || ready[0] != ids[0] {
			t.Fatalf("replayed tick must return the original unstarted run %q, got %v: %v", ids[0], ready, err)
		}
	}
	runs, err := s.ListRuns()
	if err != nil || len(runs) != 1 || runs[0].ID != ids[0] {
		t.Fatalf("replayed tick created an extra run: %v %v", runs, err)
	}
	fires, err = s.ListScheduleFires(d.ID)
	if err != nil || len(fires) != 1 || fires[0].RunID != ids[0] || !fires[0].DueAt.Equal(d.StartAt) {
		t.Fatalf("replayed tick changed the schedule fire: %v %v", fires, err)
	}
	if err := s.SetRunState(ids[0], "succeeded"); err != nil {
		t.Fatal(err)
	}
	if ids, err := s.TickSchedules(d.StartAt.Add(time.Hour)); err != nil || len(ids) != 0 {
		t.Fatalf("once repeated=%v %v", ids, err)
	}
	items, err = s.ListSchedules()
	if err != nil || items[0].NextFire != nil {
		t.Fatalf("once cursor=%v %v", items, err)
	}
}

func TestScheduleConcurrentTicks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	first, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	d := scheduleFixture(t, first)
	if err := first.CreateSchedule(d); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, s := range []*Store{first, second} {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			if _, err := s.TickSchedules(d.StartAt.Add(2 * time.Minute)); err != nil {
				t.Error(err)
			}
		}(s)
	}
	wg.Wait()
	fires, err := first.ListScheduleFires(d.ID)
	if err != nil || len(fires) != 3 {
		t.Fatalf("fires=%v %v", fires, err)
	}
	runs, err := first.ListRuns()
	if err != nil || len(runs) != 3 {
		t.Fatalf("runs=%d %v", len(runs), err)
	}
}

func TestScheduleRequiresImmutableTarget(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d := scheduleFixture(t, s)
	for _, change := range []func(*schedule.Definition){
		func(d *schedule.Definition) { d.WorkflowDigest = "latest" },
		func(d *schedule.Definition) { d.MaxCatchUp = 0 },
		func(d *schedule.Definition) { d.Overlap = "replace" },
		func(d *schedule.Definition) {
			d.Kind = "cron"
			d.IntervalSeconds = 0
			d.Cron = "* * * * *"
			d.Timezone = "Local"
		},
	} {
		bad := d
		change(&bad)
		if err := s.CreateSchedule(bad); err == nil {
			t.Fatalf("accepted invalid schedule %+v", bad)
		}
	}
	if err := s.CreateSchedule(d); err != nil {
		t.Fatal(err)
	}
	changed := d
	changed.Input = json.RawMessage(`43`)
	if err := s.CreateSchedule(changed); err == nil {
		t.Fatal("schedule target/input is mutable")
	}
	raw, err := s.GetWorkflowVersion(d.WorkflowDigest)
	if err != nil {
		t.Fatal(err)
	}
	var p plan.Plan
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	p.Name = "new version"
	digest, err := p.ComputeDigest()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(p)
	if err := s.SaveWorkflowVersion(digest, raw); err != nil {
		t.Fatal(err)
	}
	ids, err := s.TickSchedules(d.StartAt)
	if err != nil || len(ids) != 1 {
		t.Fatalf("tick=%v %v", ids, err)
	}
	run, err := s.GetRun(ids[0])
	if err != nil || run.WorkflowName != "clock" || run.PlanDigest != d.WorkflowDigest {
		t.Fatalf("repinned run=%+v %v", run, err)
	}
}

func TestScheduleCronRepeatAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	d := scheduleFixture(t, s)
	d.Kind = "cron"
	d.IntervalSeconds = 0
	d.Cron = "30 1 * * *"
	d.Timezone = "America/New_York"
	d.StartAt = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if err := s.CreateSchedule(d); err != nil {
		t.Fatal(err)
	}
	first := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)
	ids, err := s.TickSchedules(first)
	if err != nil || len(ids) != 1 {
		t.Fatalf("first=%v %v", ids, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetRunState(ids[0], "succeeded"); err != nil {
		t.Fatal(err)
	}
	secondIDs, err := s.TickSchedules(first.Add(time.Hour))
	if err != nil || len(secondIDs) != 1 || secondIDs[0] == ids[0] {
		t.Fatalf("second=%v %v", secondIDs, err)
	}
	fires, err := s.ListScheduleFires(d.ID)
	if err != nil || len(fires) != 2 || !fires[0].DueAt.Equal(first) || !fires[1].DueAt.Equal(first.Add(time.Hour)) {
		t.Fatalf("history=%v %v", fires, err)
	}
	if _, err := s.TickSchedules(first.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	fires, err = s.ListScheduleFires(d.ID)
	if err != nil || len(fires) != 2 {
		t.Fatalf("duplicated repeat=%v %v", fires, err)
	}
}

func openScheduleDB(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustCount(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestScheduleCatchUpEditDoesNotReplayFires(t *testing.T) {
	s := openScheduleDB(t)
	defer s.Close()
	d := scheduleFixture(t, s)
	if err := s.CreateSchedule(d); err != nil {
		t.Fatal(err)
	}
	firstReady, err := s.TickSchedules(d.StartAt)
	if err != nil || len(firstReady) != 1 {
		t.Fatalf("first tick=%v err=%v", firstReady, err)
	}
	when := d.StartAt.Add(time.Minute)
	updated, err := s.UpdateSchedule(d, 1, "catch_up", nil, when)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Revision != 2 || updated.NextFire == nil || !updated.NextFire.Equal(when) {
		t.Fatalf("catch-up edit rewound the cursor: %+v", updated)
	}
	ready, err := s.TickSchedules(when)
	if err != nil {
		t.Fatal(err)
	}
	seenOriginal := false
	for _, id := range ready {
		if id == firstReady[0] {
			seenOriginal = true
		}
	}
	if !seenOriginal {
		t.Fatalf("ready ids=%v dropped the unlaunched run %s", ready, firstReady[0])
	}
	fires, err := s.ListScheduleFires(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(fires) != 2 || fires[0].TriggerKind != "scheduled" || fires[1].TriggerKind != "scheduled" {
		t.Fatalf("scheduled receipts=%+v", fires)
	}
	if !fires[0].DueAt.Equal(d.StartAt) || !fires[1].DueAt.Equal(when) || fires[0].RunID == "" || fires[0].RunID == fires[1].RunID {
		t.Fatalf("fires=%+v", fires)
	}
	if mustCount(t, s, `SELECT COUNT(*) FROM schedule_fires WHERE schedule_id=? AND trigger_kind='scheduled'`, d.ID) != 2 {
		t.Fatal("persisted scheduled receipts != 2")
	}
	if mustCount(t, s, `SELECT COUNT(DISTINCT run_id) FROM schedule_fires WHERE schedule_id=? AND trigger_kind='scheduled' AND COALESCE(run_id,'')<>''`, d.ID) != 2 {
		t.Fatal("scheduled fires do not have two distinct runs")
	}
	if mustCount(t, s, `SELECT COUNT(*) FROM runs`) != 2 {
		t.Fatal("persisted runs != 2")
	}
	got, err := s.GetSchedule(d.ID)
	if err != nil || got.NextFire == nil || !got.NextFire.Equal(d.StartAt.Add(2*time.Minute)) {
		t.Fatalf("cursor=%v err=%v", got.NextFire, err)
	}
	again, err := s.TickSchedules(when)
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, id := range ready {
		known[id] = true
	}
	for _, id := range again {
		if !known[id] {
			t.Fatalf("repeat tick created %s (ready=%v again=%v)", id, ready, again)
		}
	}
	if mustCount(t, s, `SELECT COUNT(*) FROM schedule_fires WHERE schedule_id=?`, d.ID) != 2 || mustCount(t, s, `SELECT COUNT(*) FROM runs`) != 2 {
		t.Fatal("repeat tick added persisted rows")
	}
	got, err = s.GetSchedule(d.ID)
	if err != nil || got.NextFire == nil || !got.NextFire.Equal(d.StartAt.Add(2*time.Minute)) {
		t.Fatalf("cursor after repeat=%v err=%v", got.NextFire, err)
	}

	t.Run("second due schedule", func(t *testing.T) {
		s := openScheduleDB(t)
		defer s.Close()
		d := scheduleFixture(t, s)
		if err := s.CreateSchedule(d); err != nil {
			t.Fatal(err)
		}
		if _, err := s.TickSchedules(d.StartAt); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE schedules SET next_fire=? WHERE id=?`, scheduleTime(&d.StartAt), d.ID); err != nil {
			t.Fatal(err)
		}
		other := d
		other.ID = "other"
		if err := s.CreateSchedule(other); err != nil {
			t.Fatal(err)
		}
		if _, err := s.TickSchedules(d.StartAt); err != nil {
			t.Fatal(err)
		}
		if mustCount(t, s, `SELECT COUNT(*) FROM schedule_fires WHERE schedule_id=? AND trigger_kind='scheduled'`, d.ID) != 1 {
			t.Fatal("rewound schedule replayed its recorded fire")
		}
		if mustCount(t, s, `SELECT COUNT(*) FROM schedule_fires WHERE schedule_id='other' AND trigger_kind='scheduled'`) != 1 {
			t.Fatal("duplicate fire rolled back the other due schedule")
		}
		if mustCount(t, s, `SELECT COUNT(*) FROM runs`) != 2 {
			t.Fatal("persisted runs != 2")
		}
		got, err := s.GetSchedule(d.ID)
		if err != nil || got.NextFire == nil || !got.NextFire.Equal(d.StartAt.Add(time.Minute)) {
			t.Fatalf("rewound cursor=%v err=%v", got.NextFire, err)
		}
	})

	t.Run("queued fire", func(t *testing.T) {
		s := openScheduleDB(t)
		defer s.Close()
		d := scheduleFixture(t, s)
		d.Overlap = "queue"
		d.MaxCatchUp = 2
		if err := s.CreateSchedule(d); err != nil {
			t.Fatal(err)
		}
		now := d.StartAt.Add(time.Minute)
		if _, err := s.TickSchedules(now); err != nil {
			t.Fatal(err)
		}
		fires, err := s.ListScheduleFires(d.ID)
		if err != nil || len(fires) != 2 || fires[0].State != "started" || fires[1].State != "queued" {
			t.Fatalf("fires=%+v err=%v", fires, err)
		}
		started := fires[0].RunID
		if _, err := s.UpdateSchedule(d, 1, "catch_up", nil, now); err != nil {
			t.Fatal(err)
		}
		fires, err = s.ListScheduleFires(d.ID)
		if err != nil || len(fires) != 2 || fires[0].RunID != started || fires[1].State != "queued" || fires[1].RunID != "" {
			t.Fatalf("edit dropped queued work: %+v err=%v", fires, err)
		}
		if _, err := s.db.Exec(`UPDATE schedules SET next_fire=? WHERE id=?`, scheduleTime(&d.StartAt), d.ID); err != nil {
			t.Fatal(err)
		}
		later := d.StartAt.Add(2 * time.Minute)
		if _, err := s.TickSchedules(later); err != nil {
			t.Fatal(err)
		}
		fires, err = s.ListScheduleFires(d.ID)
		if err != nil || len(fires) != 3 {
			t.Fatalf("fires=%+v err=%v", fires, err)
		}
		if fires[0].State != "started" || fires[0].RunID != started || fires[1].State != "queued" || !fires[1].DueAt.Equal(now) {
			t.Fatalf("queued history=%+v", fires)
		}
		if fires[2].State != "queued" || !fires[2].DueAt.Equal(later) {
			t.Fatalf("recorded dues consumed catch-up allowance: %+v", fires[2])
		}
		if mustCount(t, s, `SELECT COUNT(*) FROM runs`) != 1 {
			t.Fatal("replay started another run")
		}
		got, err := s.GetSchedule(d.ID)
		if err != nil || got.NextFire == nil || !got.NextFire.Equal(d.StartAt.Add(3*time.Minute)) {
			t.Fatalf("cursor=%v err=%v", got.NextFire, err)
		}
	})

	t.Run("exhausted once", func(t *testing.T) {
		s := openScheduleDB(t)
		defer s.Close()
		d := scheduleFixture(t, s)
		d.Kind = "once"
		d.IntervalSeconds = 0
		if err := s.CreateSchedule(d); err != nil {
			t.Fatal(err)
		}
		if _, err := s.TickSchedules(d.StartAt); err != nil {
			t.Fatal(err)
		}
		updated, err := s.UpdateSchedule(d, 1, "catch_up", nil, d.StartAt.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if updated.NextFire != nil || updated.Revision != 2 {
			t.Fatalf("exhausted once revived: %+v", updated)
		}
		if _, err := s.TickSchedules(d.StartAt.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if mustCount(t, s, `SELECT COUNT(*) FROM schedule_fires WHERE schedule_id=?`, d.ID) != 1 {
			t.Fatal("exhausted once replayed")
		}
		if mustCount(t, s, `SELECT COUNT(*) FROM runs`) != 1 {
			t.Fatal("exhausted once created another run")
		}
		got, err := s.GetSchedule(d.ID)
		if err != nil || got.NextFire != nil {
			t.Fatalf("once cursor=%v err=%v", got.NextFire, err)
		}
	})

	t.Run("changed cadence", func(t *testing.T) {
		s := openScheduleDB(t)
		defer s.Close()
		d := scheduleFixture(t, s)
		if err := s.CreateSchedule(d); err != nil {
			t.Fatal(err)
		}
		when := d.StartAt.Add(time.Minute)
		if _, err := s.TickSchedules(when); err != nil {
			t.Fatal(err)
		}
		manualAt := d.StartAt.Add(50 * time.Second)
		manual, err := s.RunScheduleNow(d.ID, schedule.ManualRunOptions{Now: manualAt})
		if err != nil || manual.TriggerKind != "manual" || !manual.DueAt.Equal(manualAt) {
			t.Fatalf("manual=%+v err=%v", manual, err)
		}
		edited := d
		edited.IntervalSeconds = 30
		updated, err := s.UpdateSchedule(edited, 1, "catch_up", nil, when)
		if err != nil {
			t.Fatal(err)
		}
		// +30s precedes both the manual receipt and the scheduled fire at +1m.
		want := d.StartAt.Add(30 * time.Second)
		if updated.NextFire == nil || !updated.NextFire.Equal(want) {
			t.Fatalf("changed cadence cursor=%v want=%v", updated.NextFire, want)
		}
		if _, err := s.TickSchedules(when); err != nil {
			t.Fatal(err)
		}
		fires, err := s.ListScheduleFires(d.ID)
		if err != nil {
			t.Fatal(err)
		}
		var scheduled, manuals []schedule.Fire
		for _, f := range fires {
			if f.TriggerKind == "manual" {
				manuals = append(manuals, f)
				continue
			}
			scheduled = append(scheduled, f)
		}
		if len(manuals) != 1 || manuals[0].RunID != manual.RunID || !manuals[0].DueAt.Equal(manualAt) {
			t.Fatalf("manual receipt=%+v", manuals)
		}
		if len(scheduled) != 3 || !scheduled[0].DueAt.Equal(d.StartAt) || !scheduled[1].DueAt.Equal(want) || !scheduled[2].DueAt.Equal(when) {
			t.Fatalf("scheduled=%+v", scheduled)
		}
		if scheduled[1].RunID == "" || scheduled[1].RunID == scheduled[0].RunID || scheduled[1].RunID == scheduled[2].RunID {
			t.Fatalf("new due time was not started: %+v", scheduled)
		}
		if mustCount(t, s, `SELECT COUNT(*) FROM schedule_fires WHERE schedule_id=? AND trigger_kind='scheduled'`, d.ID) != 3 {
			t.Fatal("persisted scheduled receipts != 3")
		}
		if mustCount(t, s, `SELECT COUNT(*) FROM runs`) != 4 {
			t.Fatal("persisted runs != 4")
		}
		got, err := s.GetSchedule(d.ID)
		if err != nil || got.NextFire == nil || !got.NextFire.Equal(d.StartAt.Add(90*time.Second)) {
			t.Fatalf("cursor=%v err=%v", got.NextFire, err)
		}
		if _, err := s.TickSchedules(when); err != nil {
			t.Fatal(err)
		}
		if mustCount(t, s, `SELECT COUNT(*) FROM schedule_fires WHERE schedule_id=?`, d.ID) != 4 || mustCount(t, s, `SELECT COUNT(*) FROM runs`) != 4 {
			t.Fatal("repeat tick added persisted rows")
		}
	})

	t.Run("discarded range ends on a due time", func(t *testing.T) {
		s := openScheduleDB(t)
		defer s.Close()
		d := scheduleFixture(t, s)
		d.MaxCatchUp = 1
		if err := s.CreateSchedule(d); err != nil {
			t.Fatal(err)
		}
		now := d.StartAt.Add(2 * time.Minute)
		if _, err := s.TickSchedules(now); err != nil {
			t.Fatal(err)
		}
		fires, err := s.ListScheduleFires(d.ID)
		if err != nil || len(fires) != 2 || fires[1].State != "catch_up_limit" || fires[1].Through == nil || !fires[1].Through.Equal(now) {
			t.Fatalf("limit=%+v err=%v", fires, err)
		}
		// The inclusive end is itself a due time and has no fire row of its own.
		if _, err := s.db.Exec(`UPDATE schedules SET next_fire=? WHERE id=?`, scheduleTime(&now), d.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.TickSchedules(now); err != nil {
			t.Fatal(err)
		}
		fires, err = s.ListScheduleFires(d.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(fires) != 2 {
			t.Fatalf("boundary replayed: %+v", fires)
		}
		for _, f := range fires {
			if f.DueAt.Equal(now) {
				t.Fatalf("discarded due time was recorded: %+v", f)
			}
		}
		if fires[1].Through == nil || !fires[1].Through.Equal(now) {
			t.Fatalf("limit=%+v", fires[1])
		}
		if mustCount(t, s, `SELECT COUNT(*) FROM schedule_fires WHERE schedule_id=?`, d.ID) != 2 {
			t.Fatal("persisted fire count changed")
		}
		if mustCount(t, s, `SELECT COUNT(*) FROM runs`) != 1 {
			t.Fatal("boundary started a run")
		}
		got, err := s.GetSchedule(d.ID)
		if err != nil || got.NextFire == nil || !got.NextFire.Equal(d.StartAt.Add(3*time.Minute)) {
			t.Fatalf("cursor=%v err=%v", got.NextFire, err)
		}
	})
}
