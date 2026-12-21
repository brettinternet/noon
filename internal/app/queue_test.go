package app

import (
	"strings"
	"testing"
	"time"
)

// Queued due times and job ends are compared, so --at must resolve local wall
// times with the same DST rules as until and schedules.
func TestQueueDueAtMatchesUntilAcrossDST(t *testing.T) {
	location, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, location)
	for _, test := range []struct{ value, want string }{
		{"2026-03-08 02:30", "2026-03-08T03:00:00-06:00"}, // skipped: first instant after the gap
		{"2026-11-01 01:30", "2026-11-01T01:30:00-06:00"}, // repeated: first occurrence
	} {
		due, err := QueueDueAt("at", "", test.value, now, location)
		if err != nil {
			t.Fatalf("--at %q: %v", test.value, err)
		}
		until, err := ResolveEnd("", test.value, now, location)
		if err != nil {
			t.Fatalf("--until %q: %v", test.value, err)
		}
		if got := due.Format(time.RFC3339); got != test.want || !due.Equal(until) {
			t.Fatalf("%q: --at %s, --until %s, want %s", test.value, got, until.Format(time.RFC3339), test.want)
		}
	}
}

func TestResolveQueueExpiry(t *testing.T) {
	cases := []struct {
		name        string
		future      bool
		missed      string
		expireAfter string
		wantNever   bool
		wantAfter   time.Duration
		wantErr     bool
	}{
		{name: "future run_once never expires", future: true, missed: "run_once", wantNever: true},
		{name: "future default missed never expires", future: true, missed: "", wantNever: true},
		{name: "future skip keeps 1h", future: true, missed: "skip", wantAfter: time.Hour},
		{name: "future explicit overrides run_once", future: true, missed: "run_once", expireAfter: "30m", wantAfter: 30 * time.Minute},
		{name: "future explicit overrides skip", future: true, missed: "skip", expireAfter: "2h", wantAfter: 2 * time.Hour},
		{name: "due-now keeps 1h", future: false, missed: "run_once", wantAfter: time.Hour},
		{name: "due-now rejects expire_after", future: false, missed: "run_once", expireAfter: "30m", wantErr: true},
		{name: "under 1m rejected", future: true, missed: "run_once", expireAfter: "30s", wantErr: true},
		{name: "invalid duration rejected", future: true, missed: "run_once", expireAfter: "soon", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			never, after, err := ResolveQueueExpiry(tc.future, tc.missed, tc.expireAfter)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("got (never=%v, after=%v, err=nil), want error", never, after)
				}
				return
			}
			if err != nil || never != tc.wantNever || after != tc.wantAfter {
				t.Fatalf("got (never=%v, after=%v, err=%v), want (never=%v, after=%v, nil)", never, after, err, tc.wantNever, tc.wantAfter)
			}
		})
	}
}

// Day words in pause windows must resolve against actual now, while bare clocks
// still advance from --from, so --from "tomorrow 22:00" --until "tomorrow 23:00"
// is a one-hour window rather than 25 hours.
func TestResolvePauseWindowDayWords(t *testing.T) {
	location, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 21, 8, 22, 0, 0, location)

	sameDay, err := ResolvePauseWindow("tomorrow 22:00", "", "tomorrow 23:00", now, location)
	if err != nil {
		t.Fatalf("tomorrow window: %v", err)
	}
	if gotStart, gotEnd := sameDay.Start.Format(time.RFC3339), sameDay.End.Format(time.RFC3339); gotStart != "2026-12-22T22:00:00-07:00" || gotEnd != "2026-12-22T23:00:00-07:00" {
		t.Fatalf("tomorrow window = %s..%s, want 22:00..23:00 on 2026-12-22", gotStart, gotEnd)
	}

	overnight, err := ResolvePauseWindow("tomorrow 22:00", "", "06:00", now, location)
	if err != nil {
		t.Fatalf("overnight bare clock: %v", err)
	}
	if gotEnd := overnight.End.Format(time.RFC3339); gotEnd != "2026-12-23T06:00:00-07:00" {
		t.Fatalf("overnight end = %s, want 2026-12-23T06:00:00-07:00", gotEnd)
	}

	if _, err := ResolvePauseWindow("tomorrow 22:00", "", "tomorrow 21:00", now, location); err == nil || !strings.Contains(err.Error(), "after from") {
		t.Fatalf("reversed tomorrow window err = %v, want after from", err)
	}
	if _, err := QueueDueAt("at", "", "today 08:00", now, location); err == nil || !strings.Contains(err.Error(), "in the past") {
		t.Fatalf("past today --at err = %v, want in the past", err)
	}
	if _, err := ResolveEnd("", "today 08:00", now, location); err == nil || !strings.Contains(err.Error(), "after now") {
		t.Fatalf("past today --until err = %v, want after now", err)
	}
}
