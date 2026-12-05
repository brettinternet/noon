package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/runner"
	"github.com/brettinternet/noon/internal/store"
)

func TestSelectLog(t *testing.T) {
	hookLog := []byte("job-one\njob-two\n[noon: on_failure hook exited 0]\nhook-output\n")
	hookOffset := int64(len("job-one\njob-two\n"))
	tests := []struct {
		name          string
		data          []byte
		active        bool
		query         LogQuery
		want          []byte
		wantNext      int64
		wantTruncated bool
		wantMatches   *int
	}{
		{
			name:     "match context windows merge and retain file line numbers after cursor",
			data:     []byte("before\nhit-two\ncontext-three\nhit-four\nhit-five\ncontext-six\nhit-seven\nafter-eight\n"),
			query:    LogQuery{After: int64Pointer(7), Match: stringPointer("hit"), Context: intPointer(1)},
			want:     []byte("2:hit-two\n3-context-three\n4:hit-four\n5:hit-five\n6-context-six\n7:hit-seven\n8-after-eight\n"),
			wantNext: int64(len("before\nhit-two\ncontext-three\nhit-four\nhit-five\ncontext-six\nhit-seven\nafter-eight\n")), wantMatches: intPointer(4),
		},
		{
			name:          "forward byte cap stops before the next whole line",
			data:          []byte("line-1\nline-2\n"),
			query:         LogQuery{After: int64Pointer(0), LimitBytes: intPointer(10)},
			want:          []byte("line-1\n"),
			wantNext:      int64(len("line-1\n")),
			wantTruncated: true,
		},
		{
			name:          "active leaves unterminated line for the next read",
			data:          []byte("complete\npartial"),
			active:        true,
			want:          []byte("complete\n"),
			wantNext:      int64(len("complete\n")),
			wantTruncated: false,
		},
		{
			name:     "terminal includes unterminated line",
			data:     []byte("complete\npartial"),
			want:     []byte("complete\npartial"),
			wantNext: int64(len("complete\npartial")),
		},
		{
			name:     "job section intersects after cursor before hook boundary",
			data:     hookLog,
			query:    LogQuery{Section: "job", HookOffset: &hookOffset, After: int64Pointer(hookOffset - 4)},
			want:     []byte("two\n"),
			wantNext: hookOffset,
		},
		{
			name:     "hook section intersects after cursor within hook range",
			data:     hookLog,
			query:    LogQuery{Section: "hook", HookOffset: &hookOffset, After: int64Pointer(hookOffset + int64(len("[noon: ")))},
			want:     []byte("on_failure hook exited 0]\nhook-output\n"),
			wantNext: int64(len(hookLog)),
		},
		{
			name:     "empty job intersection keeps cursor absolute and nondecreasing",
			data:     hookLog,
			query:    LogQuery{Section: "job", HookOffset: &hookOffset, After: int64Pointer(int64(len(hookLog)) - 1)},
			want:     []byte{},
			wantNext: int64(len(hookLog)) - 1,
		},
		{
			name:     "hook section is empty without a recorded offset",
			data:     hookLog,
			query:    LogQuery{Section: "hook", After: int64Pointer(4)},
			want:     []byte{},
			wantNext: 4,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SelectLog(tt.data, tt.active, tt.query)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Bytes, tt.want) || got.Next != tt.wantNext || got.Size != int64(len(tt.data)) || got.Truncated != tt.wantTruncated {
				t.Fatalf("selection = bytes %q, next %d, size %d, truncated %v; want %q, %d, %d, %v", got.Bytes, got.Next, got.Size, got.Truncated, tt.want, tt.wantNext, len(tt.data), tt.wantTruncated)
			}
			if !sameIntPointer(got.MatchedLines, tt.wantMatches) {
				t.Fatalf("matched_lines = %v, want %v", intPointerValue(got.MatchedLines), intPointerValue(tt.wantMatches))
			}
		})
	}

	t.Run("forward limits that cannot consume a source rune are usage errors", func(t *testing.T) {
		for _, test := range []struct {
			name  string
			data  []byte
			limit int
			match *string
		}{
			{name: "formatted prefix only", data: []byte("abc\n"), limit: 2, match: stringPointer(".*")},
			{name: "multibyte rune does not fit", data: []byte("α\n"), limit: 1},
		} {
			t.Run(test.name, func(t *testing.T) {
				selected, err := SelectLog(test.data, false, LogQuery{
					After: int64Pointer(0), Match: test.match, LimitBytes: intPointer(test.limit),
				})
				if failure, ok := err.(*Error); !ok || !failure.Usage {
					t.Fatalf("selection = %+v, err=%v; want usage error", selected, err)
				}
			})
		}
	})

	t.Run("repaired text byte limits preserve raw cursor offsets", func(t *testing.T) {
		input := []byte{0xff, '\n'}
		after, limit := int64(0), 2
		_, err := SelectLog(input, false, LogQuery{After: &after, LimitBytes: &limit, RepairUTF8: true})
		if failure, ok := err.(*Error); !ok || !failure.Usage {
			t.Fatalf("two-byte page err=%v; want usage error because the replacement rune needs three bytes", err)
		}

		limit = 3
		first, err := SelectLog(input, false, LogQuery{After: &after, LimitBytes: &limit, RepairUTF8: true})
		if err != nil || string(first.Bytes) != "�" || first.Next != 1 || len(first.Bytes) > limit || !first.Truncated {
			t.Fatalf("first repaired page = %+v, err=%v; want replacement text, raw next 1, and truncation", first, err)
		}
		after = first.Next
		second, err := SelectLog(input, false, LogQuery{After: &after, LimitBytes: &limit, RepairUTF8: true})
		if err != nil || string(second.Bytes) != "\n" || second.Next != 2 || len(second.Bytes) > limit || second.Truncated {
			t.Fatalf("second repaired page = %+v, err=%v; want newline and raw next 2", second, err)
		}
	})

	t.Run("explicitly included active partial line", func(t *testing.T) {
		selected, err := SelectLog([]byte("complete\npartial"), true, LogQuery{IncludeActivePartial: true})
		if err != nil || string(selected.Bytes) != "complete\npartial" || selected.Next != int64(len("complete\npartial")) {
			t.Fatalf("active partial selection = %+v, err=%v", selected, err)
		}
	})

	t.Run("forward pages preserve multibyte bytes and advance through long lines", func(t *testing.T) {
		input := []byte("α\n非常に長い行とUTF-8の続き\n終\n")
		limit := 7
		cursor := int64(0)
		var combined []byte
		for page := 0; cursor < int64(len(input)); page++ {
			if page > len(input) {
				t.Fatal("paging did not advance")
			}
			after := cursor
			selected, err := SelectLog(input, false, LogQuery{After: &after, LimitBytes: &limit})
			if err != nil {
				t.Fatal(err)
			}
			if selected.Next <= cursor && cursor < int64(len(input)) {
				t.Fatalf("page did not advance: cursor=%d next=%d output=%q", cursor, selected.Next, selected.Bytes)
			}
			combined = append(combined, selected.Bytes...)
			cursor = selected.Next
		}
		if !bytes.Equal(combined, input) {
			t.Fatalf("concatenated pages = %q, want exact input %q", combined, input)
		}
		if cursor != int64(len(input)) {
			t.Fatalf("final next = %d, want size %d", cursor, len(input))
		}
	})

	t.Run("tail limit keeps newest whole lines and rune-safe suffix for one long line", func(t *testing.T) {
		limit := 7
		selected, err := SelectLog([]byte("first\nsecond\nthird\n"), false, LogQuery{LimitBytes: &limit})
		if err != nil {
			t.Fatal(err)
		}
		if string(selected.Bytes) != "third\n" || !selected.Truncated {
			t.Fatalf("whole-line tail = %q, truncated=%v; want %q, true", selected.Bytes, selected.Truncated, "third\n")
		}

		limit = 6
		selected, err = SelectLog([]byte("αβγδε\n"), false, LogQuery{LimitBytes: &limit})
		if err != nil {
			t.Fatal(err)
		}
		if string(selected.Bytes) != "δε\n" || !selected.Truncated {
			t.Fatalf("long-line tail = %q, truncated=%v; want rune-safe %q, true", selected.Bytes, selected.Truncated, "δε\n")
		}
	})
}

func TestSelectLogTimingOffsetsAndUnavailableMetadata(t *testing.T) {
	data := []byte("alpha\nmissing\nomega\n")
	firstTime := time.Date(2026, 10, 19, 12, 0, 0, 123_000_000, time.UTC)
	lastTime := firstTime.Add(2 * time.Second)
	middleOffset := int64(len("alpha\n"))
	lastOffset := int64(len("alpha\nmissing\n"))
	records := []store.TimingRecord{
		{Start: 0, End: middleOffset, UnixMilli: firstTime.UnixMilli()},
		{Start: lastOffset, End: int64(len(data)), UnixMilli: lastTime.UnixMilli()},
	}
	plain, err := SelectLog(data, false, LogQuery{})
	if err != nil {
		t.Fatal(err)
	}
	selected, err := SelectLogWithTiming(data, records, false, LogQuery{Timestamps: true})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(selected.Bytes, plain.Bytes) || selected.Next != plain.Next || selected.Size != plain.Size {
		t.Fatalf("timestamp metadata changed raw bytes/cursor: timed=%+v plain=%+v", selected, plain)
	}
	if len(selected.LineTimes) != 3 || selected.LineTimes[0].Offset != 0 || selected.LineTimes[1].Offset != middleOffset || selected.LineTimes[2].Offset != lastOffset {
		t.Fatalf("line timing offsets = %+v", selected.LineTimes)
	}
	if selected.LineTimes[0].Time == nil || *selected.LineTimes[0].Time != store.FormatTime(firstTime) || selected.LineTimes[1].Time != nil || selected.LineTimes[2].Time == nil || *selected.LineTimes[2].Time != store.FormatTime(lastTime) {
		t.Fatalf("missing metadata borrowed a neighboring time: %+v", selected.LineTimes)
	}

	pattern, contextLines := "missing", 1
	matched, err := SelectLogWithTiming(data, records, false, LogQuery{Match: &pattern, Context: &contextLines, Timestamps: true})
	if err != nil || len(matched.LineTimes) != 3 || matched.LineTimes[0].Offset != 0 || matched.LineTimes[1].Offset != middleOffset || matched.LineTimes[2].Offset != lastOffset {
		t.Fatalf("matched context line times = %+v err=%v", matched.LineTimes, err)
	}
	if matched.LineTimes[1].Time != nil {
		t.Fatalf("unavailable matched line inherited a time: %+v", matched.LineTimes[1])
	}

	limit, after := 2, int64(0)
	firstPage, err := SelectLogWithTiming(data, records, false, LogQuery{After: &after, LimitBytes: &limit, Timestamps: true})
	if err != nil || string(firstPage.Bytes) != "al" || firstPage.Next != 2 || len(firstPage.LineTimes) != 1 || firstPage.LineTimes[0].Offset != 0 {
		t.Fatalf("bounded first page = %+v err=%v", firstPage, err)
	}
	after = firstPage.Next
	resumed, err := SelectLogWithTiming(data, records, false, LogQuery{After: &after, Timestamps: true})
	if err != nil || string(resumed.Bytes) != "pha\nmissing\nomega\n" || !resumed.TimestampContinuation || len(resumed.LineTimes) != 3 || resumed.LineTimes[0].Offset != 0 {
		t.Fatalf("resumed partial line = %+v err=%v", resumed, err)
	}
}

func TestHookCaptureTimingUsesFirstCapturedByte(t *testing.T) {
	capture := &hookCapture{}
	first := time.Date(2026, 10, 19, 14, 0, 0, 0, time.UTC)
	second := first.Add(time.Second)
	calls := 0
	capture.now = func() time.Time {
		calls++
		if calls == 1 {
			return first
		}
		return second
	}
	for _, chunk := range [][]byte{[]byte("hook partial"), []byte(" rest\nnext")} {
		if _, err := capture.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	want := []byte("hook partial rest\nnext")
	if !bytes.Equal(capture.Bytes(), want) {
		t.Fatalf("hook capture changed bytes: %q want %q", capture.Bytes(), want)
	}
	timing := capture.Timing()
	for _, tc := range []struct {
		offset int64
		want   time.Time
	}{{0, first}, {int64(len("hook partial rest\n")), second}} {
		got, ok := store.TimingAt(timing, tc.offset)
		if !ok || got != tc.want.UnixMilli() {
			t.Fatalf("hook offset %d time=%d covered=%t; want %d", tc.offset, got, ok, tc.want.UnixMilli())
		}
	}
}

// A hook append can be visible before its offset transaction commits; job-only
// reads must not mistake those bytes for the job's final error output.
func TestReadRunLogSelectionUncommittedHook(t *testing.T) {
	stateDir := t.TempDir()
	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	project, err := state.RegisterProject(t.TempDir(), now)
	if err != nil {
		t.Fatal(err)
	}
	run, err := state.CreateRun(store.NewRun{ProjectID: project, Job: "hook", Trigger: "manual", Digest: "test", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	log, err := state.RunLog(project, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Write([]byte("job-error")); err != nil {
		t.Fatal(err)
	}
	logBytes, truncated, err := log.Close()
	if err != nil {
		t.Fatal(err)
	}
	exit := 3
	if err := state.FinishRun(run.ID, project, "hook", store.Outcome{Status: "failed", FinishedAt: now, ExitCode: &exit, LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated, HookEvent: "on_failure"}); err != nil {
		t.Fatal(err)
	}
	// Model the exact disk/row snapshot between CompleteHook's append and commit.
	file, err := os.OpenFile(filepath.Join(stateDir, log.Path()), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("\n[noon: on_failure hook exited 0]\nhook-output\n"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	_, selected, err := ReadRunLogSelection(stateDir, run.ID, LogQuery{Section: "job"})
	if err != nil || string(selected.Bytes) != "job-error" || selected.Next != logBytes {
		t.Fatalf("uncommitted hook selection = %+v, err=%v", selected, err)
	}
}

func TestRunsReportOrphansWithoutChangingStoredStatus(t *testing.T) {
	stateDir := t.TempDir()
	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	projectPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	projectID, err := state.RegisterProject(projectPath, now)
	if err != nil {
		t.Fatal(err)
	}
	liveIdentity, err := runner.ProcessStartIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	stale, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "stale", Trigger: "manual", Digest: "test", Now: now, OwnerPID: os.Getpid(), OwnerStart: "stale-owner-identity"})
	if err != nil {
		t.Fatal(err)
	}
	live, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "live", Trigger: "manual", Digest: "test", Now: now.Add(time.Second), OwnerPID: os.Getpid(), OwnerStart: liveIdentity})
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "terminal", Trigger: "manual", Digest: "test", Now: now.Add(2 * time.Second), OwnerPID: os.Getpid(), OwnerStart: liveIdentity})
	if err != nil {
		t.Fatal(err)
	}
	if err := state.FinishRun(terminal.ID, projectID, terminal.Job, store.Outcome{Status: "succeeded", FinishedAt: now.Add(3 * time.Second)}); err != nil {
		t.Fatal(err)
	}

	runs, err := RunsWithStatuses(stateDir, projectPath, "", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	byID := make(map[int64]Run, len(runs))
	for _, run := range runs {
		byID[run.ID] = run
	}
	if run := byID[stale.ID]; run.Status != "running" || !run.Orphaned {
		t.Fatalf("stale owner mapping = %+v; want running and orphaned", run)
	}
	if run := byID[live.ID]; run.Status != "running" || run.Orphaned {
		t.Fatalf("live owner mapping = %+v; want running and not orphaned", run)
	}
	if run := byID[terminal.ID]; run.Status != "succeeded" || run.Orphaned {
		t.Fatalf("terminal mapping = %+v; want succeeded and not orphaned", run)
	}
	stored, err := state.RunByID(stale.ID)
	if err != nil || stored.Status != "running" {
		t.Fatalf("inspection mutated stale run: %+v err=%v", stored, err)
	}
}

func TestFinishedRunsExcludesUnstartedAndUnfinishedAndKeepsNewest(t *testing.T) {
	stateDir := t.TempDir()
	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	projectPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	projectID, err := state.RegisterProject(projectPath, now)
	if err != nil {
		t.Fatal(err)
	}
	finish := func(job, status string) int64 {
		t.Helper()
		now = now.Add(time.Minute)
		run, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: job, Trigger: "manual", Digest: "test", Now: now, OwnerPID: os.Getpid(), OwnerStart: "test"})
		if err != nil {
			t.Fatal(err)
		}
		if err := state.FinishRun(run.ID, projectID, job, store.Outcome{Status: status, FinishedAt: now.Add(time.Second)}); err != nil {
			t.Fatal(err)
		}
		return run.ID
	}
	var want []int64
	for i := range 52 {
		want = append(want, finish("build", []string{"succeeded", "failed", "timed_out", "interrupted", "noop", "cancelled"}[i%6]))
	}
	finish("other", "succeeded")
	finish("build", "skipped")
	if err := state.EnableProject(projectPath, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	queued, err := state.QueueRun(store.QueueRunInput{ProjectID: projectID, Job: "build", Digest: "test", RequestedBy: "test", DueAt: now, Now: now, JobExists: true, JobEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.RequestCancelRun(queued.Run.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "build", Trigger: "manual", Digest: "test", Now: now.Add(time.Minute), OwnerPID: os.Getpid(), OwnerStart: "test"}); err != nil {
		t.Fatal(err)
	}

	runs, err := FinishedRuns(stateDir, projectPath, "build", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 50 {
		t.Fatalf("got %d runs; want 50", len(runs))
	}
	for i, run := range runs {
		if run.ID != want[len(want)-1-i] || run.DurationMS == nil {
			t.Fatalf("runs[%d] = #%d %s duration=%v; want #%d with a duration", i, run.ID, run.Status, run.DurationMS, want[len(want)-1-i])
		}
	}
}

func int64Pointer(value int64) *int64    { return &value }
func intPointer(value int) *int          { return &value }
func stringPointer(value string) *string { return &value }

func sameIntPointer(left, right *int) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func intPointerValue(value *int) any {
	if value == nil {
		return nil
	}
	return *value
}

func TestRunFromStoreStructuredResultStates(t *testing.T) {
	state, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	project := t.TempDir()
	projectID, err := state.RegisterProject(project, now)
	if err != nil {
		t.Fatal(err)
	}
	exit0 := 0

	// Absent result omits all result fields in JSON.
	rAbsent, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "a", Trigger: "manual", Digest: "d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := state.FinishRun(rAbsent.ID, projectID, "a", store.Outcome{Status: "succeeded", FinishedAt: now, ExitCode: &exit0}); err != nil {
		t.Fatal(err)
	}
	storedAbsent, err := state.RunByID(rAbsent.ID)
	if err != nil {
		t.Fatal(err)
	}
	rawAbsent, err := json.Marshal(RunFromStore(state, storedAbsent))
	if err != nil {
		t.Fatal(err)
	}
	var absentMap map[string]any
	if err := json.Unmarshal(rawAbsent, &absentMap); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"result", "result_status", "result_error"} {
		if _, ok := absentMap[key]; ok {
			t.Fatalf("absent run JSON included %q: %s", key, rawAbsent)
		}
	}

	// Valid result whose file is later deleted on disk degrades honestly to invalid.
	rMissing, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "b", Trigger: "manual", Digest: "d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	resPath, err := state.PrepareResultPath(rMissing.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resPath, []byte(`{"schema_version":1,"summary":"ok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rel, status, errMsg := state.FinalizeResult(rMissing.ID)
	if err := state.FinishRun(rMissing.ID, projectID, "b", store.Outcome{Status: "succeeded", FinishedAt: now, ExitCode: &exit0, ResultPath: rel, ResultStatus: status, ResultError: errMsg}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(resPath); err != nil {
		t.Fatal(err)
	}
	storedMissing, err := state.RunByID(rMissing.ID)
	if err != nil {
		t.Fatal(err)
	}
	mappedMissing := RunFromStore(state, storedMissing)
	if mappedMissing.Result != nil || mappedMissing.ResultStatus != "invalid" || mappedMissing.ResultError == "" {
		t.Fatalf("missing result file mapped to %+v", mappedMissing)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestFollowLogIncremental(t *testing.T) {
	newActiveRun := func(t *testing.T, job string) (string, *store.Store, int64, store.Run, *store.RunLog, time.Time) {
		t.Helper()
		stateDir := t.TempDir()
		state, err := store.Open(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = state.Close() })
		now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
		projectID, err := state.RegisterProject(t.TempDir(), now)
		if err != nil {
			t.Fatal(err)
		}
		identity, err := runner.ProcessStartIdentity(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		run, err := state.CreateRun(store.NewRun{
			ProjectID: projectID, Job: job, Trigger: "manual", Digest: "test",
			Now: now, OwnerPID: os.Getpid(), OwnerStart: identity,
		})
		if err != nil {
			t.Fatal(err)
		}
		log, err := state.RunLog(projectID, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := state.SetRunLog(run.ID, log.Path()); err != nil {
			t.Fatal(err)
		}
		return stateDir, state, projectID, run, log, now
	}

	t.Run("multi-chunk live output", func(t *testing.T) {
		stateDir, state, projectID, run, log, now := newActiveRun(t, "stream")
		out := &syncBuffer{}
		markers := &syncBuffer{}
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- FollowLog(ctx, stateDir, run.ID, nil, nil, out, markers, io.Discard, false)
		}()

		for _, chunk := range []string{"first\n", "second\n", "third\n"} {
			if _, err := log.Write([]byte(chunk)); err != nil {
				t.Fatal(err)
			}
			want := chunk
			waitForCondition(t, 3*time.Second, "chunk "+want, func() bool {
				return strings.Contains(out.String(), want)
			})
		}
		logBytes, truncated, err := log.Close()
		if err != nil || truncated {
			t.Fatalf("close log: bytes=%d truncated=%t err=%v", logBytes, truncated, err)
		}
		exit := 0
		if err := state.FinishRun(run.ID, projectID, run.Job, store.Outcome{
			Status: "succeeded", FinishedAt: now.Add(time.Second), ExitCode: &exit,
			LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated,
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("FollowLog error: %v", err)
		}
		if got := out.String(); got != "first\nsecond\nthird\n" {
			t.Fatalf("FollowLog output = %q, want %q", got, "first\nsecond\nthird\n")
		}
		if markers.String() != "" {
			t.Fatalf("unexpected markers: %q", markers.String())
		}
	})

	t.Run("1 MiB overflow marker, post-completion tail, and hook output parity", func(t *testing.T) {
		stateDir, state, projectID, run, log, now := newActiveRun(t, "overflow")
		out := &syncBuffer{}
		markers := &syncBuffer{}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- FollowLog(ctx, stateDir, run.ID, nil, nil, out, markers, io.Discard, false)
		}()

		// Write 1 MiB without trailing newline at the 1 MiB boundary, then overflow into tail.
		head := bytes.Repeat([]byte("a"), maxFollowLogBytes)
		if _, err := log.Write(head); err != nil {
			t.Fatal(err)
		}
		overflow := append(bytes.Repeat([]byte("b"), maxFollowLogBytes+64), []byte("TAIL-END\n")...)
		if _, err := log.Write(overflow); err != nil {
			t.Fatal(err)
		}

		wantMarker := "\n[noon: output past 1 MiB is shown when the run ends]\n"
		waitForCondition(t, 4*time.Second, "overflow marker", func() bool {
			return markers.String() == wantMarker
		})
		if got := len(out.Bytes()); got != maxFollowLogBytes {
			t.Fatalf("live bytes emitted past 1 MiB cap: got=%d want=%d", got, maxFollowLogBytes)
		}

		logBytes, truncated, err := log.Close()
		if err != nil || !truncated {
			t.Fatalf("close overflow log: bytes=%d truncated=%t err=%v", logBytes, truncated, err)
		}
		exit := 1
		if err := state.FinishRun(run.ID, projectID, run.Job, store.Outcome{
			Status: "failed", FinishedAt: now.Add(time.Second), ExitCode: &exit,
			LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated,
			HookEvent: "on_failure",
		}); err != nil {
			t.Fatal(err)
		}
		hookExit := 0
		if err := state.CompleteHook(run.ID, "on_failure", "ok", &hookExit, []byte("hook-notified\n")); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("FollowLog error: %v", err)
		}

		completed, err := state.RunByID(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		persisted, err := state.ReadRunLog(completed)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(out.Bytes(), persisted) {
			t.Fatalf("followed bytes differ from persisted log: got len=%d want len=%d", len(out.Bytes()), len(persisted))
		}
		if !bytes.Contains(out.Bytes(), []byte("bytes omitted]")) || !bytes.Contains(out.Bytes(), []byte("TAIL-END\n")) || !bytes.Contains(out.Bytes(), []byte("hook-notified\n")) {
			t.Fatalf("followed output missing omission marker, tail, or hook output")
		}
	})

	t.Run("timestamp alignment across incremental chunks", func(t *testing.T) {
		stateDir, state, projectID, run, log, now := newActiveRun(t, "timed")
		out := &syncBuffer{}
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- FollowLog(ctx, stateDir, run.ID, nil, nil, out, io.Discard, io.Discard, true)
		}()

		if _, err := log.Write([]byte("alpha\nbeta")); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, 3*time.Second, "first timed chunk", func() bool {
			return strings.Contains(out.String(), "beta")
		})
		if _, err := log.Write([]byte(" cont\ngamma\n")); err != nil {
			t.Fatal(err)
		}
		logBytes, truncated, err := log.Close()
		if err != nil || truncated {
			t.Fatalf("close timed log: bytes=%d truncated=%t err=%v", logBytes, truncated, err)
		}
		exit := 0
		if err := state.FinishRun(run.ID, projectID, run.Job, store.Outcome{
			Status: "succeeded", FinishedAt: now.Add(time.Second), ExitCode: &exit,
			LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated,
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("FollowLog error: %v", err)
		}

		completed, err := state.RunByID(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, timing, err := state.ReadRunLogWithTiming(completed)
		if err != nil {
			t.Fatal(err)
		}
		labelAt := func(off int64) string {
			millis, ok := store.TimingAt(timing, off)
			if !ok {
				t.Fatalf("missing timing at offset %d: %+v", off, timing)
			}
			formatted := store.FormatTime(time.UnixMilli(millis))
			return LogTimestampLabel(&formatted)
		}
		want := labelAt(0) + " alpha\n" + labelAt(6) + " beta cont\n" + labelAt(16) + " gamma\n"
		if got := out.String(); got != want {
			t.Fatalf("timestamped follow = %q, want %q", got, want)
		}
	})
}

func TestFollowLogs(t *testing.T) {
	openState := func(t *testing.T) (string, *store.Store, int64, time.Time) {
		t.Helper()
		stateDir := filepath.Join(t.TempDir(), "state")
		state, err := store.Open(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = state.Close() })
		now := time.Now().UTC().Truncate(time.Millisecond)
		projectID, err := state.RegisterProject(t.TempDir(), now)
		if err != nil {
			t.Fatal(err)
		}
		return stateDir, state, projectID, now
	}

	startActiveRun := func(t *testing.T, state *store.Store, projectID int64, job string, ownerPID int, ownerStart string, now time.Time) (store.Run, *store.RunLog) {
		t.Helper()
		run, err := state.CreateRun(store.NewRun{
			ProjectID: projectID, Job: job, Trigger: "manual", Digest: "sha256:test",
			Now: now, OwnerPID: ownerPID, OwnerStart: ownerStart,
		})
		if err != nil {
			t.Fatal(err)
		}
		log, err := state.RunLog(projectID, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := state.SetRunLog(run.ID, log.Path()); err != nil {
			t.Fatal(err)
		}
		return run, log
	}

	t.Run("whole-line interleaving, partial buffering, timestamps after prefix, and hook completion", func(t *testing.T) {
		stateDir, state, projectID, now := openState(t)
		ownerStart, err := runner.ProcessStartIdentity(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		runA, logA := startActiveRun(t, state, projectID, "a", os.Getpid(), ownerStart, now)
		runB, logB := startActiveRun(t, state, projectID, "worker", os.Getpid(), ownerStart, now)

		out := &syncBuffer{}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- FollowLogs(ctx, stateDir, []FollowTarget{
				{RunID: runA.ID, Prefix: "a      | "},
				{RunID: runB.ID, Prefix: "worker | "},
			}, nil, out, out, io.Discard, true)
		}()

		// Write partial line to A; must be held until newline.
		if _, err := logA.Write([]byte("hel")); err != nil {
			t.Fatal(err)
		}
		// Write one complete line and one partial line to B; only complete line emits.
		if _, err := logB.Write([]byte("w1\npart")); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, 3*time.Second, "worker w1 emitted", func() bool {
			return strings.Contains(out.String(), "worker | ") && strings.Contains(out.String(), " w1\n")
		})
		if got := out.String(); strings.Contains(got, "hel") || strings.Contains(got, "part") {
			t.Fatalf("partial lines leaked before newline/EOF: %q", got)
		}

		// Complete A's line.
		if _, err := logA.Write([]byte("lo\n")); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, 3*time.Second, "a hello emitted", func() bool {
			return strings.Contains(out.String(), "a      | ") && strings.Contains(out.String(), " hello\n")
		})

		// Finish A with a running hook; FollowLogs must wait for the hook to finish.
		logABytes, truncA, err := logA.Close()
		if err != nil || truncA {
			t.Fatalf("close logA: %d %v %v", logABytes, truncA, err)
		}
		exitFail := 1
		if err := state.FinishRun(runA.ID, projectID, runA.Job, store.Outcome{
			Status: "failed", FinishedAt: now.Add(time.Second), ExitCode: &exitFail,
			LogPath: logA.Path(), LogBytes: logABytes, LogTruncated: truncA,
			HookEvent: "on_failure",
		}); err != nil {
			t.Fatal(err)
		}

		// Finish B without a trailing newline after "part"; EOF must flush it cleanly.
		logBBytes, truncB, err := logB.Close()
		if err != nil || truncB {
			t.Fatalf("close logB: %d %v %v", logBBytes, truncB, err)
		}
		exitOK := 0
		if err := state.FinishRun(runB.ID, projectID, runB.Job, store.Outcome{
			Status: "succeeded", FinishedAt: now.Add(time.Second), ExitCode: &exitOK,
			LogPath: logB.Path(), LogBytes: logBBytes, LogTruncated: truncB,
		}); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, 3*time.Second, "worker partial flushed on EOF", func() bool {
			return strings.Contains(out.String(), " part\n")
		})
		select {
		case err := <-done:
			t.Fatalf("FollowLogs returned while hook was still running: err=%v", err)
		default:
		}

		// Complete A's hook; now FollowLogs must emit hook output and exit nil.
		hookExit := 0
		if err := state.CompleteHook(runA.ID, "on_failure", "ok", &hookExit, []byte("hook-done\n")); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("FollowLogs error: %v", err)
		}

		lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
		for _, line := range lines {
			if !strings.HasPrefix(line, "a      | ") && !strings.HasPrefix(line, "worker | ") {
				t.Fatalf("line missing padded prefix: %q", line)
			}
			// Timestamp (or 29-dash unavailable label for untimed hook output) immediately follows "| ".
			afterPipe := line[len("worker | "):]
			if len(afterPipe) < 30 || afterPipe[29] != ' ' {
				t.Fatalf("timestamp not placed immediately after prefix: %q", line)
			}
			ts := afterPipe[:29]
			if ts != strings.Repeat("-", 29) && (ts[4] != '-' || ts[10] != 'T') {
				t.Fatalf("unexpected timestamp token after prefix: %q", line)
			}
		}
		if !strings.Contains(out.String(), " hello\n") || !strings.Contains(out.String(), " hook-done\n") || !strings.Contains(out.String(), " part\n") {
			t.Fatalf("missing expected lines in output: %q", out.String())
		}
	})

	t.Run("per-run tail", func(t *testing.T) {
		stateDir, state, projectID, now := openState(t)
		ownerStart, err := runner.ProcessStartIdentity(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		runA, logA := startActiveRun(t, state, projectID, "a", os.Getpid(), ownerStart, now)
		runB, logB := startActiveRun(t, state, projectID, "b", os.Getpid(), ownerStart, now)
		_, _ = logA.Write([]byte("a1\na2\na3\n"))
		_, _ = logB.Write([]byte("b1\nb2\nb3\n"))
		bytesA, _, _ := logA.Close()
		bytesB, _, _ := logB.Close()
		exitOK := 0
		_ = state.FinishRun(runA.ID, projectID, "a", store.Outcome{Status: "succeeded", FinishedAt: now.Add(time.Second), ExitCode: &exitOK, LogPath: logA.Path(), LogBytes: bytesA})
		_ = state.FinishRun(runB.ID, projectID, "b", store.Outcome{Status: "succeeded", FinishedAt: now.Add(time.Second), ExitCode: &exitOK, LogPath: logB.Path(), LogBytes: bytesB})

		var out bytes.Buffer
		tail := 1
		if err := FollowLogs(context.Background(), stateDir, []FollowTarget{
			{RunID: runA.ID, Prefix: "a | "},
			{RunID: runB.ID, Prefix: "b | "},
		}, &tail, &out, &out, io.Discard, false); err != nil {
			t.Fatalf("FollowLogs tail error: %v", err)
		}
		if got, want := out.String(), "a | a3\nb | b3\n"; got != want {
			t.Fatalf("tail output = %q, want %q", got, want)
		}
	})

	t.Run("orphaned runs return error naming each run", func(t *testing.T) {
		stateDir, state, projectID, now := openState(t)
		// Use a non-existent owner identity so inspectStoredRun marks both runs orphaned.
		runA, logA := startActiveRun(t, state, projectID, "a", 999999999, "dead-owner", now)
		runB, logB := startActiveRun(t, state, projectID, "b", 999999998, "dead-owner", now)
		_, _ = logA.Write([]byte("last-a\n"))
		_, _ = logB.Write([]byte("last-b"))
		_, _, _ = logA.Close()
		_, _, _ = logB.Close()

		var out bytes.Buffer
		err := FollowLogs(context.Background(), stateDir, []FollowTarget{
			{RunID: runA.ID, Prefix: "a | "},
			{RunID: runB.ID, Prefix: "b | "},
		}, nil, &out, &out, io.Discard, false)
		failure, ok := err.(*Error)
		if !ok || failure.Code != "orphaned" {
			t.Fatalf("err = %#v, want orphaned *Error", err)
		}
		if !strings.Contains(failure.Message, "1") || !strings.Contains(failure.Message, "2") || !strings.Contains(failure.Hint, "noon cancel 1 2") {
			t.Fatalf("orphaned error did not name both runs: message=%q hint=%q", failure.Message, failure.Hint)
		}
		if got, want := out.String(), "a | last-a\nb | last-b\n"; got != want {
			t.Fatalf("orphaned output = %q, want %q", got, want)
		}
	})
}
