package schedule

import (
	"encoding/json"
	"testing"
	"time"
)

func instant(t *testing.T, value string) time.Time {
	t.Helper()
	out, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCronDSTAndTimezone(t *testing.T) {
	for _, tc := range []struct{ name, expression, zone, start, want, following string }{
		{"spring gap", "30 2 * * *", "America/New_York", "2026-03-08T00:00:00Z", "2026-03-09T06:30:00Z", "2026-03-10T06:30:00Z"},
		{"fall repeat", "30 1 * * *", "America/New_York", "2026-11-01T00:00:00Z", "2026-11-01T05:30:00Z", "2026-11-01T06:30:00Z"},
		{"quarter hour zone", "0 0 * * *", "Asia/Kathmandu", "2026-01-01T00:00:00Z", "2026-01-01T18:15:00Z", "2026-01-02T18:15:00Z"},
		{"inclusive start", "*/15 9-10 * * 1-5", "UTC", "2026-11-06T09:00:00Z", "2026-11-06T09:00:00Z", "2026-11-06T09:15:00Z"},
		{"day OR weekday", "0 0 1 * 0", "UTC", "2026-11-02T00:00:00Z", "2026-11-08T00:00:00Z", "2026-11-15T00:00:00Z"},
		{"Tuesday and Thursday", "15 9 * * 2,4", "Europe/Dublin", "2026-03-26T09:15:00Z", "2026-03-26T09:15:00Z", "2026-03-31T08:15:00Z"},
		{"last Friday", "0 9 * * 5L", "Europe/Dublin", "2026-02-01T00:00:00Z", "2026-02-27T09:00:00Z", "2026-03-27T09:00:00Z"},
		{"last weekday is local", "30 23 * * 5L", "America/New_York", "2026-03-27T00:00:00Z", "2026-03-28T03:30:00Z", "2026-04-25T03:30:00Z"},
		{"last Sunday and leap day", "0 0 * * 7L", "UTC", "2032-02-01T00:00:00Z", "2032-02-29T00:00:00Z", "2032-03-28T00:00:00Z"},
		{"last weekday in a list", "0 0 * * 2,5L", "UTC", "2026-02-24T00:00:00Z", "2026-02-24T00:00:00Z", "2026-02-27T00:00:00Z"},
		{"first Friday", "0 9 * * 5#1", "UTC", "2026-02-01T00:00:00Z", "2026-02-06T09:00:00Z", "2026-03-06T09:00:00Z"},
		{"first and last Friday", "0 9 * * 5#1,5L", "UTC", "2026-02-01T00:00:00Z", "2026-02-06T09:00:00Z", "2026-02-27T09:00:00Z"},
		{"skip months without a fifth Friday", "0 9 * * 5#5", "UTC", "2026-01-01T00:00:00Z", "2026-01-30T09:00:00Z", "2026-05-29T09:00:00Z"},
		{"day step resets each month", "0 0 3/3 * *", "UTC", "2026-02-26T00:00:00Z", "2026-02-27T00:00:00Z", "2026-03-03T00:00:00Z"},
		{"skip months without day 31", "0 0 31 * *", "UTC", "2026-01-01T00:00:00Z", "2026-01-31T00:00:00Z", "2026-03-31T00:00:00Z"},
		{"last calendar day", "0 0 L * *", "UTC", "2032-02-01T00:00:00Z", "2032-02-29T00:00:00Z", "2032-03-31T00:00:00Z"},
		{"last calendar day OR first Friday", "0 0 L * 5#1", "UTC", "2026-04-01T00:00:00Z", "2026-04-03T00:00:00Z", "2026-04-30T00:00:00Z"},
		{"fall repeat crosses back into previous month", "30 23 L 10 *", "America/Goose_Bay", "2009-11-01T02:00:00Z", "2009-11-01T02:30:00Z", "2009-11-01T03:30:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Definition{Kind: "cron", Cron: tc.expression, Timezone: tc.zone, StartAt: instant(t, tc.start)}
			first, err := d.First()
			if err != nil || first == nil || !first.Equal(instant(t, tc.want)) {
				t.Fatalf("first=%v err=%v", first, err)
			}
			next, err := d.Next(*first)
			if err != nil || next == nil || !next.Equal(instant(t, tc.following)) {
				t.Fatalf("next=%v err=%v", next, err)
			}
		})
	}
}

func TestCronStopsAtTimestampLimit(t *testing.T) {
	d := Definition{Kind: "cron", Cron: "0 9 L 12 *", Timezone: "UTC", StartAt: instant(t, "9990-01-01T00:00:00Z")}
	last := instant(t, "9999-12-31T09:00:00Z")
	occurrences, err := d.NextOccurrences(last, 5)
	if err != nil || len(occurrences) != 1 || !occurrences[0].Equal(last) {
		t.Fatalf("occurrences=%v err=%v", occurrences, err)
	}
	next, err := d.Next(last)
	if err != nil || next != nil {
		t.Fatalf("next=%v err=%v", next, err)
	}
}

func TestInvalidCron(t *testing.T) {
	for _, expr := range []string{
		"", "@daily", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *",
		"* * * * 8", "*/0 * * * *", "1-0 * * * *", "1,,2 * * * *", "a * * * *", "* * * * -1",
		"* * * * L", "* * * * 8L", "* * * * 2-5L", "* * * * 5L/2", "* * 5L * *", "* * L/2 * *",
		"* * * * 5#0", "* * * * 5#6", "* * * * 9#1", "* * * * 5#1/2", "* * 5#1 * *",
	} {
		if _, err := parseCron(expr); err == nil {
			t.Errorf("accepted %q", expr)
		}
	}
	d := Definition{Kind: "cron", Cron: "0 0 31 2 *", Timezone: "UTC", StartAt: instant(t, "2026-01-01T00:00:00Z")}
	if _, err := d.First(); err == nil {
		t.Fatal("accepted impossible date")
	}
}

func TestCronDomStepCombinesWithWeekdayOR(t *testing.T) {
	// Only a bare * is an unconstrained day field; */n is still specified and ORs with dow.
	start := instant(t, "2026-02-01T12:00:00Z")
	d := Definition{Kind: "cron", Cron: "0 0 */5 * 0", Timezone: "UTC", StartAt: start}
	first, err := d.First()
	if err != nil || first == nil {
		t.Fatalf("first=%v err=%v", first, err)
	}
	want := instant(t, "2026-02-06T00:00:00Z") // day 6 matches */5; treating */5 as * wrongly ANDed with Sunday until mid-February.
	if !first.Equal(want) {
		t.Fatalf("first=%v want=%v", first, want)
	}
	next, err := d.Next(*first)
	if err != nil || next == nil {
		t.Fatalf("next=%v err=%v", next, err)
	}
	wantNext := instant(t, "2026-02-08T00:00:00Z") // Sunday matches the restricted weekday field.
	if !next.Equal(wantNext) {
		t.Fatalf("next=%v want=%v", next, wantNext)
	}
}

func TestIntervalUsesAbsoluteAnchor(t *testing.T) {
	d := Definition{Kind: "interval", StartAt: instant(t, "2026-03-08T01:30:00.5-05:00"), IntervalSeconds: 3600}
	for _, tc := range []struct{ after, want string }{
		{"2026-03-08T06:30:00.5Z", "2026-03-08T07:30:00.5Z"},
		{"2026-03-08T07:30:00Z", "2026-03-08T07:30:00.5Z"},
		{"2026-03-08T09:40:00Z", "2026-03-08T10:30:00.5Z"},
	} {
		next, err := d.Next(instant(t, tc.after))
		if err != nil || next == nil || !next.Equal(instant(t, tc.want)) {
			t.Fatalf("next=%v err=%v want=%s", next, err, tc.want)
		}
	}
}

func TestIntervalStopsBeforeYear10000(t *testing.T) {
	assertOccurrences := func(t *testing.T, got []time.Time, want []string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("occurrences=%v want=%v", got, want)
		}
		for i, w := range want {
			if !got[i].Equal(instant(t, w)) || got[i].UTC().Format(time.RFC3339Nano) != w {
				t.Fatalf("occurrences[%d]=%v want=%s", i, got[i], w)
			}
		}
		if _, err := json.Marshal(got); err != nil {
			t.Fatalf("marshal occurrences: %v", err)
		}
	}

	t.Run("example preview stops before year 10000", func(t *testing.T) {
		d := Definition{Kind: "interval", StartAt: instant(t, "9990-01-01T00:00:00Z"), IntervalSeconds: 315360000}
		occurrences, err := d.NextOccurrences(d.StartAt, 3)
		if err != nil {
			t.Fatalf("occurrences err=%v", err)
		}
		assertOccurrences(t, occurrences, []string{"9990-01-01T00:00:00Z", "9999-12-30T00:00:00Z"})
		next, err := d.Next(instant(t, "9999-12-30T00:00:00Z"))
		if err != nil || next != nil {
			t.Fatalf("next=%v err=%v", next, err)
		}
	})

	t.Run("candidate exactly at year 10000 is exhausted", func(t *testing.T) {
		// 157766400s is 1826 days, so the second step from 9990-01-01 lands
		// exactly on 10000-01-01T00:00:00Z and must not be returned.
		d := Definition{Kind: "interval", StartAt: instant(t, "9990-01-01T00:00:00Z"), IntervalSeconds: 157766400}
		occurrences, err := d.NextOccurrences(d.StartAt, 3)
		if err != nil {
			t.Fatalf("occurrences err=%v", err)
		}
		assertOccurrences(t, occurrences, []string{"9990-01-01T00:00:00Z", "9995-01-01T00:00:00Z"})
		next, err := d.Next(instant(t, "9995-01-01T00:00:00Z"))
		if err != nil || next != nil {
			t.Fatalf("next=%v err=%v", next, err)
		}
	})

	t.Run("final representable instant is returned", func(t *testing.T) {
		final := instant(t, "9999-12-31T23:59:59.999999999Z")
		d := Definition{Kind: "interval", StartAt: instant(t, "9990-01-01T00:00:00.999999999Z"), IntervalSeconds: 1}
		next, err := d.Next(instant(t, "9999-12-31T23:59:58.999999999Z"))
		if err != nil || next == nil || !next.Equal(final) || next.UTC().Format(time.RFC3339Nano) != "9999-12-31T23:59:59.999999999Z" {
			t.Fatalf("next=%v err=%v want=%v", next, err, final)
		}
		if _, err := json.Marshal(next); err != nil {
			t.Fatalf("marshal final: %v", err)
		}
		if next, err := d.Next(final); err != nil || next != nil {
			t.Fatalf("next after final=%v err=%v", next, err)
		}
		occurrences, err := d.NextOccurrences(final, 3)
		if err != nil {
			t.Fatalf("occurrences err=%v", err)
		}
		assertOccurrences(t, occurrences, []string{"9999-12-31T23:59:59.999999999Z"})
	})

	t.Run("preview starting after last occurrence is empty", func(t *testing.T) {
		d := Definition{Kind: "interval", StartAt: instant(t, "9990-01-01T00:00:00Z"), IntervalSeconds: 315360000}
		for _, from := range []string{"9999-12-30T00:00:01Z", "9999-12-31T00:00:00Z"} {
			occurrences, err := d.NextOccurrences(instant(t, from), 3)
			if err != nil || len(occurrences) != 0 {
				t.Fatalf("from=%s occurrences=%v err=%v", from, occurrences, err)
			}
			if _, err := json.Marshal(occurrences); err != nil {
				t.Fatalf("marshal occurrences from %s: %v", from, err)
			}
		}
	})

	t.Run("fractional-second anchor is preserved", func(t *testing.T) {
		d := Definition{Kind: "interval", StartAt: instant(t, "9990-01-01T00:00:00.5Z"), IntervalSeconds: 315360000}
		occurrences, err := d.NextOccurrences(d.StartAt, 3)
		if err != nil {
			t.Fatalf("occurrences err=%v", err)
		}
		assertOccurrences(t, occurrences, []string{"9990-01-01T00:00:00.5Z", "9999-12-30T00:00:00.5Z"})
		next, err := d.Next(instant(t, "9999-12-30T00:00:00.5Z"))
		if err != nil || next != nil {
			t.Fatalf("next=%v err=%v", next, err)
		}
	})
}
