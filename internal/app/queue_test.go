package app

import (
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
