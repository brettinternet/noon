package store

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/runner"
)

func testStore(t *testing.T) (*Store, int64) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	project, err := s.RegisterProject(t.TempDir(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return s, project
}

// Never-started scheduled records must remain readable and bounded without a
// successful process completion to trigger retention.
func TestScheduledHistoryRetention(t *testing.T) {
	s, projectID := testStore(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.SetScheduler(SchedulerRecord{PID: 1, StartIdentity: "test", StartedAt: FormatTime(now), HeartbeatAt: FormatTime(now)}); err != nil {
		t.Fatal(err)
	}
	_, err := s.ScheduleTick(now, 1, "test", func(SchedulerSnapshot) (SchedulerPlan, error) {
		plan := SchedulerPlan{}
		for i := 0; i < 51; i++ {
			plan.Create = append(plan.Create, ScheduledRunInput{ProjectID: projectID, Job: "job", Status: "missed", Trigger: "schedule", ScheduledAt: now, DueAt: now})
		}
		plan.Create = append(plan.Create, ScheduledRunInput{ProjectID: projectID, Job: "job", Status: "queued", Trigger: "schedule", ScheduledAt: now, DueAt: now})
		return plan, nil
	}, func(SchedulerSnapshot) (DispatchPlan, error) { return DispatchPlan{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	// Owed on_incomplete hooks protect runs from premature retention until cleared or completed.
	if run, err := s.RunByID(1); err != nil || run.HookStatus.String != "pending" {
		t.Fatalf("pending missed run was not protected: %+v err=%v", run, err)
	}
	for id := int64(1); id <= 51; id++ {
		if err := s.ClearPendingHook(id, projectID, "job"); err != nil {
			t.Fatalf("clear pending hook %d: %v", id, err)
		}
	}
	if _, err := s.RunByID(1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old missed run retained: %v", err)
	}
	queued, err := s.RunByID(52)
	if err != nil || queued.Status != "queued" || queued.StartedAt != "" {
		t.Fatalf("queued record: %+v %v", queued, err)
	}
	var project string
	if err := s.db.QueryRow(`SELECT path FROM projects WHERE id=?`, projectID).Scan(&project); err != nil {
		t.Fatal(err)
	}
	if runs, err := s.RunsForProject(project, "", 50); err != nil || len(runs) != 50 {
		t.Fatalf("history length=%d error=%v", len(runs), err)
	}
	if runs, err := s.LatestRunsForProject(project); err != nil || len(runs) != 1 || runs[0].ID != 51 {
		t.Fatalf("latest before expiry=%+v error=%v", runs, err)
	}
	_, err = s.ScheduleTick(now, 1, "test", func(SchedulerSnapshot) (SchedulerPlan, error) {
		return SchedulerPlan{}, nil
	}, func(SchedulerSnapshot) (DispatchPlan, error) { return DispatchPlan{Expire: []int64{52}}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if runs, err := s.LatestRunsForProject(project); err != nil || len(runs) != 1 || runs[0].ID != 52 || runs[0].Status != "expired" {
		t.Fatalf("latest after expiry=%+v error=%v", runs, err)
	}
	if run, err := s.RunByID(52); err != nil || run.Status != "expired" || run.StartedAt != "" || run.HookStatus.String != "pending" {
		t.Fatalf("expired record: %+v %v", run, err)
	}
	if err := s.ClearPendingHook(52, projectID, "job"); err != nil {
		t.Fatalf("clear pending hook 52: %v", err)
	}
	if _, err := s.RunByID(2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expiry did not prune oldest terminal: %v", err)
	}
	if run, err := s.RunByID(52); err != nil || run.Status != "expired" || run.StartedAt != "" || run.HookStatus.Valid {
		t.Fatalf("expired record after clear: %+v %v", run, err)
	}
}

// LatestRunsForProject must ignore queued runs so pending one-time jobs have no
// LastRun and recurring jobs with a future --at queued run keep their latest
// started or finished run.
func TestLatestRunsForProjectIgnoresQueued(t *testing.T) {
	s, projectID := testStore(t)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	var project string
	if err := s.db.QueryRow(`SELECT path FROM projects WHERE id=?`, projectID).Scan(&project); err != nil {
		t.Fatal(err)
	}
	if err := s.EnableProject(project, nil, nil, now); err != nil {
		t.Fatal(err)
	}

	// Pending one-time job: only a future queued run.
	if _, err := s.QueueRun(QueueRunInput{
		ProjectID:   projectID,
		Job:         "once-job",
		Digest:      "once-digest",
		RequestedBy: "cli",
		Trigger:     "queued",
		DueAt:       now.Add(48 * time.Hour),
		Now:         now,
		JobExists:   true,
		JobEnabled:  true,
	}); err != nil {
		t.Fatal(err)
	}

	// Recurring job: finished succeeded run followed by a future --at queued run.
	finished := createTestRun(t, s, projectID, "daily")
	exitZero := 0
	if err := s.FinishRun(finished.ID, projectID, "daily", Outcome{
		Status:     "succeeded",
		FinishedAt: now.Add(-time.Hour),
		ExitCode:   &exitZero,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.QueueRun(QueueRunInput{
		ProjectID:   projectID,
		Job:         "daily",
		Digest:      "daily-digest",
		RequestedBy: "cli",
		Trigger:     "queued",
		DueAt:       now.Add(24 * time.Hour),
		Now:         now,
		JobExists:   true,
		JobEnabled:  true,
	}); err != nil {
		t.Fatal(err)
	}

	latest, err := s.LatestRunsForProject(project)
	if err != nil {
		t.Fatal(err)
	}
	if len(latest) != 1 {
		t.Fatalf("expected 1 latest run (daily only), got %+v", latest)
	}
	if latest[0].Job != "daily" || latest[0].ID != finished.ID || latest[0].Status != "succeeded" {
		t.Fatalf("expected daily finished run %d (succeeded), got %+v", finished.ID, latest[0])
	}
}

func TestNoopRetentionPreservesResultsAndState(t *testing.T) {
	state, projectID := testStore(t)
	finishedAt := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	finishLogged := func(status string, exitCode int) Run {
		t.Helper()
		run := createTestRun(t, state, projectID, "poll")
		log, err := state.RunLog(projectID, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := state.SetRunLog(run.ID, log.Path()); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Write([]byte(status + " output\n")); err != nil {
			t.Fatal(err)
		}
		logBytes, truncated, err := log.Close()
		if err != nil {
			t.Fatal(err)
		}
		if err := state.FinishRun(run.ID, projectID, run.Job, Outcome{
			Status: status, FinishedAt: finishedAt.Add(time.Duration(run.ID) * time.Millisecond),
			ExitCode: &exitCode, LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated,
		}); err != nil {
			t.Fatal(err)
		}
		stored, err := state.RunByID(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	succeeded := finishLogged("succeeded", 0)
	failed := finishLogged("failed", 3)
	noopIDs := make([]int64, 60)
	for i := range noopIDs {
		noopIDs[i] = finishLogged("noop", 78).ID
	}

	runs, err := state.RunsForJob(projectID, "poll")
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 12 {
		t.Fatalf("retained %d runs; want two results and ten noops", len(runs))
	}
	var retainedNoops []Run
	for _, run := range runs {
		if run.Status == "noop" {
			retainedNoops = append(retainedNoops, run)
		}
	}
	if len(retainedNoops) != 10 {
		t.Fatalf("retained %d noops, want 10", len(retainedNoops))
	}
	for i, run := range retainedNoops {
		wantID := noopIDs[len(noopIDs)-1-i]
		if run.ID != wantID || !run.LogPath.Valid {
			t.Fatalf("retained noop %d = %+v, want newest ID %d with log", i, run, wantID)
		}
		log, err := state.ReadRunLog(run)
		if err != nil || string(log) != "noop output\n" {
			t.Fatalf("retained noop log %d = %q, err=%v", run.ID, log, err)
		}
	}
	for _, result := range []struct {
		run  Run
		want string
	}{{succeeded, "succeeded output\n"}, {failed, "failed output\n"}} {
		stored, err := state.RunByID(result.run.ID)
		if err != nil || stored.Status != result.run.Status || !stored.LogPath.Valid {
			t.Fatalf("real result %d not retained: %+v err=%v", result.run.ID, stored, err)
		}
		log, err := state.ReadRunLog(stored)
		if err != nil || string(log) != result.want {
			t.Fatalf("real result log %d = %q err=%v", stored.ID, log, err)
		}
	}
	if _, err := state.RunByID(noopIDs[49]); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("older noop run %d was retained: %v", noopIDs[49], err)
	}
	lastSuccess, found, err := state.LastSuccess(projectID, "poll")
	if err != nil || !found || lastSuccess != succeeded.StartedAt {
		t.Fatalf("last success = %q found=%t err=%v, want %q", lastSuccess, found, err, succeeded.StartedAt)
	}
	if previous, err := state.PreviousStatus(projectID, "poll", noopIDs[59]); err != nil || previous != "failed" {
		t.Fatalf("previous result after noops = %q err=%v, want failed", previous, err)
	}
	var projectPath string
	if err := state.db.QueryRow(`SELECT path FROM projects WHERE id=?`, projectID).Scan(&projectPath); err != nil {
		t.Fatal(err)
	}
	latest, err := state.LatestRunsForProject(projectPath)
	if err != nil || len(latest) != 1 || latest[0].ID != failed.ID || latest[0].Status != "failed" {
		t.Fatalf("latest result = %+v err=%v, want last real failure", latest, err)
	}
}

func TestSkippedRetentionPreservesResultsAndState(t *testing.T) {
	state, projectID := testStore(t)
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	var results []Run
	for i, status := range []string{"succeeded", "failed"} {
		run, err := state.CreateRun(NewRun{ProjectID: projectID, Job: "poll", Trigger: "manual", Now: now.Add(time.Duration(i) * time.Second)})
		if err != nil {
			t.Fatal(err)
		}
		log, err := state.RunLog(projectID, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := log.Write([]byte(status + " output\n")); err != nil {
			t.Fatal(err)
		}
		logBytes, truncated, err := log.Close()
		if err != nil {
			t.Fatal(err)
		}
		if err := state.FinishRun(run.ID, projectID, run.Job, Outcome{
			Status: status, FinishedAt: now.Add(time.Duration(i+1) * time.Second),
			ExitCode: &i, LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated,
		}); err != nil {
			t.Fatal(err)
		}
		run.Status = status
		results = append(results, run)
	}
	if err := state.SetScheduler(SchedulerRecord{PID: 1, StartIdentity: "test", StartedAt: FormatTime(now), HeartbeatAt: FormatTime(now)}); err != nil {
		t.Fatal(err)
	}
	for i := range 60 {
		tick := now.Add(time.Duration(i+1) * time.Minute)
		_, err := state.ScheduleTick(tick, 1, "test", func(SchedulerSnapshot) (SchedulerPlan, error) {
			return SchedulerPlan{Create: []ScheduledRunInput{{
				ProjectID: projectID, Job: "poll", Status: "skipped", Trigger: "schedule", ScheduledAt: tick, DueAt: tick,
			}}}, nil
		}, func(SchedulerSnapshot) (DispatchPlan, error) { return DispatchPlan{}, nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	runs, err := state.RunsForJob(projectID, "poll")
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 12 {
		t.Fatalf("retained %d runs; want two results and ten skips", len(runs))
	}
	for i, run := range runs[:10] {
		want := FormatTime(now.Add(time.Duration(60-i) * time.Minute))
		if run.Status != "skipped" || run.ScheduledAt.String != want {
			t.Fatalf("retained skip %d = %+v, want occurrence %s", i, run, want)
		}
	}
	for _, result := range results {
		stored, err := state.RunByID(result.ID)
		if err != nil || stored.Status != result.Status || !stored.LogPath.Valid {
			t.Fatalf("real result %d not retained: %+v err=%v", result.ID, stored, err)
		}
		log, err := state.ReadRunLog(stored)
		if err != nil || string(log) != result.Status+" output\n" {
			t.Fatalf("real result log %d = %q err=%v", result.ID, log, err)
		}
	}
	if previous, err := state.PreviousStatus(projectID, "poll", runs[0].ID); err != nil || previous != "failed" {
		t.Fatalf("previous result after skips = %q err=%v, want failed", previous, err)
	}
	lastSuccess, found, err := state.LastSuccess(projectID, "poll")
	if err != nil || !found || lastSuccess != results[0].StartedAt {
		t.Fatalf("last success = %q found=%t err=%v, want %q", lastSuccess, found, err, results[0].StartedAt)
	}
}

func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	return pid
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("file %q was not created", path)
}

func TestQueueRunEachRequestsAndCap(t *testing.T) {
	s, projectID := testStore(t)
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	var projectPath string
	if err := s.db.QueryRow(`SELECT path FROM projects WHERE id=?`, projectID).Scan(&projectPath); err != nil {
		t.Fatal(err)
	}
	if err := s.EnableProject(projectPath, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	queue := func(job string, requestEach, coalesce bool, key string, dueAt time.Time, n int) (QueueRunResult, error) {
		t.Helper()
		data := []byte(fmt.Sprintf(`{"n":%d}`, n))
		return s.QueueRun(QueueRunInput{
			ProjectID: projectID, Job: job, Digest: "test", IdempotencyKey: key,
			RequestedBy: "test", DueAt: dueAt, Now: now, JobExists: true, JobEnabled: true,
			Coalesce: coalesce, RequestsEach: requestEach, EventData: data, EventSource: "cli",
		})
	}
	readEventValue := func(run Run) float64 {
		t.Helper()
		path, ok := s.EventFilePath(run)
		if !ok {
			t.Fatalf("run %d has no event file", run.ID)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var event struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			t.Fatal(err)
		}
		value, ok := event.Data["n"].(float64)
		if !ok {
			t.Fatalf("event data = %+v", event.Data)
		}
		return value
	}

	mergedFirst, err := queue("merge", false, true, "", now, 1)
	if err != nil || !mergedFirst.Created {
		t.Fatalf("first merge request: %+v err=%v", mergedFirst, err)
	}
	mergedSecond, err := queue("merge", false, true, "", now, 2)
	if err != nil || mergedSecond.Created || mergedSecond.Reason != "queued" || mergedSecond.Run.ID != mergedFirst.Run.ID || readEventValue(mergedFirst.Run) != 1 {
		t.Fatalf("merge behavior: first=%+v second=%+v err=%v", mergedFirst, mergedSecond, err)
	}

	eachFirst, err := queue("each", true, true, "", now, 1)
	if err != nil || !eachFirst.Created {
		t.Fatalf("first each request: %+v err=%v", eachFirst, err)
	}
	eachSecond, err := queue("each", true, true, "", now, 2)
	if err != nil || !eachSecond.Created || eachSecond.Run.ID == eachFirst.Run.ID || readEventValue(eachFirst.Run) != 1 || readEventValue(eachSecond.Run) != 2 {
		t.Fatalf("each requests did not retain separate payloads: first=%+v second=%+v err=%v", eachFirst, eachSecond, err)
	}
	keyed, err := queue("each", true, true, "delivery-1", now, 3)
	if err != nil || !keyed.Created {
		t.Fatalf("keyed each request: %+v err=%v", keyed, err)
	}
	entriesBeforeDuplicate, err := os.ReadDir(filepath.Join(s.dir, "events"))
	if err != nil {
		t.Fatal(err)
	}
	duplicate, err := queue("each", true, true, "delivery-1", now, 4)
	entriesAfterDuplicate, readErr := os.ReadDir(filepath.Join(s.dir, "events"))
	if err != nil || readErr != nil || duplicate.Created || duplicate.Reason != "duplicate" || duplicate.Run.ID != keyed.Run.ID || len(entriesAfterDuplicate) != len(entriesBeforeDuplicate) {
		t.Fatalf("duplicate each request: result=%+v err=%v readErr=%v event counts=%d/%d", duplicate, err, readErr, len(entriesBeforeDuplicate), len(entriesAfterDuplicate))
	}

	future := now.Add(time.Hour)
	for i := 1; i <= 20; i++ {
		result, err := queue("full", true, false, "", future, i)
		if err != nil || !result.Created {
			t.Fatalf("seed future queued run %d: %+v err=%v", i, result, err)
		}
	}
	beforeFull, err := os.ReadDir(filepath.Join(s.dir, "events"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := queue("full", true, true, "", now, 99); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("due-now request at cap error = %v, want ErrQueueFull", err)
	}
	afterFull, err := os.ReadDir(filepath.Join(s.dir, "events"))
	if err != nil || len(afterFull) != len(beforeFull) {
		t.Fatalf("full queue created an event file: before=%d after=%d err=%v", len(beforeFull), len(afterFull), err)
	}
	fullRuns, err := s.RunsForJob(projectID, "full")
	if err != nil || len(fullRuns) != 20 {
		t.Fatalf("full queue runs=%d err=%v, want 20", len(fullRuns), err)
	}
	for _, run := range fullRuns {
		if run.Status != "queued" || !run.DueAt.Valid || run.DueAt.String != FormatTime(future) {
			t.Fatalf("future queued run not counted at cap: %+v", run)
		}
	}

	for i := 1; i <= 19; i++ {
		if result, err := queue("race", true, false, "", future, i); err != nil || !result.Created {
			t.Fatalf("seed concurrent queue request %d: %+v err=%v", i, result, err)
		}
	}
	beforeRace, err := os.ReadDir(filepath.Join(s.dir, "events"))
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		result QueueRunResult
		err    error
	}
	start := make(chan struct{})
	results := make(chan outcome, 2)
	var workers sync.WaitGroup
	for i := 20; i <= 21; i++ {
		workers.Add(1)
		go func(n int) {
			defer workers.Done()
			<-start
			result, err := queue("race", true, true, "", now, n)
			results <- outcome{result: result, err: err}
		}(i)
	}
	close(start)
	workers.Wait()
	close(results)
	created, full := 0, 0
	for result := range results {
		switch {
		case result.err == nil && result.result.Created:
			created++
		case errors.Is(result.err, ErrQueueFull):
			full++
		default:
			t.Fatalf("concurrent queue result = %+v err=%v", result.result, result.err)
		}
	}
	if created != 1 || full != 1 {
		t.Fatalf("concurrent cap outcomes: created=%d full=%d", created, full)
	}
	afterRace, err := os.ReadDir(filepath.Join(s.dir, "events"))
	racedRuns, runsErr := s.RunsForJob(projectID, "race")
	if err != nil || runsErr != nil || len(afterRace) != len(beforeRace)+1 || len(racedRuns) != 20 {
		t.Fatalf("concurrent cap state: event files=%d->%d queued runs=%d errors=%v/%v", len(beforeRace), len(afterRace), len(racedRuns), err, runsErr)
	}
}

func createTestRun(t *testing.T, s *Store, project int64, job string) Run {
	t.Helper()
	identity, err := runner.ProcessStartIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRun(NewRun{ProjectID: project, Job: job, Trigger: "manual", Digest: "test", Now: time.Now(), OwnerPID: os.Getpid(), OwnerStart: identity})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func TestRunLogTimingCaptureAndTruncation(t *testing.T) {
	t.Run("first-byte time survives split writes and interleaved streams", func(t *testing.T) {
		state, project := testStore(t)
		run := createTestRun(t, state, project, "timed")
		log, err := state.RunLog(project, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		clock := []time.Time{
			time.Date(2026, 10, 19, 12, 0, 0, 123_000_000, time.UTC),
			time.Date(2026, 10, 19, 12, 0, 1, 456_000_000, time.UTC),
			time.Date(2026, 10, 19, 12, 0, 2, 789_000_000, time.UTC),
			time.Date(2026, 10, 19, 12, 0, 3, 987_000_000, time.UTC),
		}
		calls := 0
		log.now = func() time.Time {
			value := clock[calls]
			calls++
			return value
		}
		// These sequential writes model stdout/stderr writes through RunLog's shared
		// serialized writer; the first line is split across writes.
		for _, chunk := range [][]byte{[]byte("partial"), []byte("-stdout\n"), []byte("stderr:\nsecond"), []byte("-tail\n")} {
			if _, err := log.Write(chunk); err != nil {
				t.Fatal(err)
			}
		}
		logBytes, truncated, err := log.Close()
		if err != nil || truncated {
			t.Fatalf("close timed log: bytes=%d truncated=%t err=%v", logBytes, truncated, err)
		}
		if err := state.SetRunLog(run.ID, log.Path()); err != nil {
			t.Fatal(err)
		}
		run.LogPath = sql.NullString{String: log.Path(), Valid: true}
		data, records, err := state.ReadRunLogWithTiming(run)
		if err != nil {
			t.Fatal(err)
		}
		want := []byte("partial-stdout\nstderr:\nsecond-tail\n")
		if !bytes.Equal(data, want) {
			t.Fatalf("raw bytes changed: got %q want %q", data, want)
		}
		for _, tc := range []struct {
			offset int64
			want   time.Time
		}{{0, clock[0]}, {int64(len("partial-stdout\n")), clock[2]}, {int64(len("partial-stdout\nstderr:\n")), clock[2]}} {
			got, ok := TimingAt(records, tc.offset)
			if !ok || got != tc.want.UnixMilli() {
				t.Fatalf("line offset %d timing=%d covered=%t; want %d", tc.offset, got, ok, tc.want.UnixMilli())
			}
		}
		if _, ok := TimingAt(records, int64(len(data))); ok {
			t.Fatal("coverage extended beyond the raw log size")
		}
		timingInfo, err := os.Stat(filepath.Join(state.dir, log.Path()) + ".timing")
		if err != nil || timingInfo.Mode().Perm() != 0o600 {
			t.Fatalf("timing sidecar mode=%v err=%v; want 0600", timingInfo, err)
		}
	})

	t.Run("tail timing is rebased after an unavailable omission marker", func(t *testing.T) {
		state, project := testStore(t)
		run := createTestRun(t, state, project, "truncated")
		log, err := state.RunLog(project, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		headAt := time.Date(2026, 10, 19, 13, 0, 0, 0, time.UTC)
		tailAt := headAt.Add(time.Second)
		calls := 0
		log.now = func() time.Time {
			calls++
			if calls == 1 {
				return headAt
			}
			return tailAt
		}
		head := bytes.Repeat([]byte{'h'}, maxRunLogBytes)
		tail := bytes.Repeat([]byte{'x'}, maxRunLogBytes+3)
		if _, err := log.Write(head); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Write(tail); err != nil {
			t.Fatal(err)
		}
		logBytes, truncated, err := log.Close()
		if err != nil || !truncated {
			t.Fatalf("close truncated log: bytes=%d truncated=%t err=%v", logBytes, truncated, err)
		}
		if err := state.SetRunLog(run.ID, log.Path()); err != nil {
			t.Fatal(err)
		}
		run.LogPath = sql.NullString{String: log.Path(), Valid: true}
		data, records, err := state.ReadRunLogWithTiming(run)
		if err != nil {
			t.Fatal(err)
		}
		marker := []byte("\n[noon: 3 bytes omitted]\n")
		want := append(append(bytes.Clone(head), marker...), tail[len(tail)-maxRunLogBytes:]...)
		if !bytes.Equal(data, want) {
			t.Fatalf("truncated raw log changed: bytes=%d want=%d", len(data), len(want))
		}
		markerStart := int64(maxRunLogBytes + 1)
		tailStart := int64(maxRunLogBytes + len(marker))
		if _, ok := TimingAt(records, markerStart); ok {
			t.Fatal("synthetic omission marker acquired a timestamp")
		}
		if got, ok := TimingAt(records, tailStart); !ok || got != tailAt.UnixMilli() {
			t.Fatalf("rebased retained tail time=%d covered=%t; want %d", got, ok, tailAt.UnixMilli())
		}
	})
}

func TestRunLogTimingFailureDoesNotFailRawWrites(t *testing.T) {
	state, project := testStore(t)
	run := createTestRun(t, state, project, "timing-failure")
	log, err := state.RunLog(project, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if err := log.timing.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := log.Write([]byte("second\n")); err != nil || n != len("second\n") {
		t.Fatalf("sidecar failure stopped raw log write: n=%d err=%v", n, err)
	}
	logBytes, truncated, err := log.Close()
	if err != nil || truncated {
		t.Fatalf("sidecar failure affected run close: bytes=%d truncated=%t err=%v", logBytes, truncated, err)
	}
	if err := state.SetRunLog(run.ID, log.Path()); err != nil {
		t.Fatal(err)
	}
	run.LogPath = sql.NullString{String: log.Path(), Valid: true}
	data, records, err := state.ReadRunLogWithTiming(run)
	if err != nil || string(data) != "first\nsecond\n" {
		t.Fatalf("sidecar failure changed raw output: data=%q err=%v", data, err)
	}
	if _, ok := TimingAt(records, 0); !ok {
		t.Fatal("sidecar failure discarded timing captured before it")
	}
	if _, ok := TimingAt(records, int64(len("first\n"))); ok {
		t.Fatal("line written after sidecar failure acquired a timestamp")
	}
}

func TestRunLogReplacesStaleTimingSidecar(t *testing.T) {
	state, project := testStore(t)
	run := createTestRun(t, state, project, "stale")
	dir := filepath.Join(state.dir, "logs", fmt.Sprint(project))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// An orphaned sidecar from an earlier run with the same ID must not time the new log.
	stale := make([]byte, timingRecordSize)
	binary.LittleEndian.PutUint64(stale[8:16], 100)
	binary.LittleEndian.PutUint64(stale[16:24], 1)
	if err := os.WriteFile(timingPath(filepath.Join(dir, fmt.Sprintf("%d.log", run.ID))), stale, 0o600); err != nil {
		t.Fatal(err)
	}
	log, err := state.RunLog(project, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	log.now = func() time.Time { return time.UnixMilli(5000) }
	if _, err := log.Write([]byte("fresh\n")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := log.Close(); err != nil {
		t.Fatal(err)
	}
	run.LogPath = sql.NullString{String: log.Path(), Valid: true}
	_, records, err := state.ReadRunLogWithTiming(run)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := TimingAt(records, 0); !ok || got != 5000 {
		t.Fatalf("new log timing=%d covered=%t; want fresh capture 5000", got, ok)
	}
}

func TestRunLogTimingMissingOrIncompleteSidecar(t *testing.T) {
	state, project := testStore(t)
	run := createTestRun(t, state, project, "incomplete")
	log, err := state.RunLog(project, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	log.now = func() time.Time { return time.UnixMilli(1000) }
	_, _ = log.Write([]byte("known\n"))
	log.now = func() time.Time { return time.UnixMilli(2000) }
	_, _ = log.Write([]byte("unavailable\n"))
	if _, _, err := log.Close(); err != nil {
		t.Fatal(err)
	}
	if err := state.SetRunLog(run.ID, log.Path()); err != nil {
		t.Fatal(err)
	}
	run.LogPath = sql.NullString{String: log.Path(), Valid: true}
	logPath := filepath.Join(state.dir, log.Path())
	sidecar := timingPath(logPath)
	want := []byte("known\nunavailable\n")
	if err := os.Remove(sidecar); err != nil {
		t.Fatal(err)
	}
	data, records, err := state.ReadRunLogWithTiming(run)
	if err != nil || !bytes.Equal(data, want) || len(records) != 0 {
		t.Fatalf("missing sidecar affected raw log: data=%q records=%+v err=%v", data, records, err)
	}
	first := TimingRecord{Start: 0, End: int64(len("known\n")), UnixMilli: 1000}
	encoded := make([]byte, timingRecordSize+5)
	binary.LittleEndian.PutUint64(encoded[0:8], uint64(first.Start))
	binary.LittleEndian.PutUint64(encoded[8:16], uint64(first.End))
	binary.LittleEndian.PutUint64(encoded[16:24], uint64(first.UnixMilli))
	copy(encoded[timingRecordSize:], []byte{1, 2, 3, 4, 5})
	if err := os.WriteFile(sidecar, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	data, records, err = state.ReadRunLogWithTiming(run)
	if err != nil || !bytes.Equal(data, want) || len(records) != 1 {
		t.Fatalf("torn sidecar affected raw log: data=%q records=%+v err=%v", data, records, err)
	}
	if got, ok := TimingAt(records, 0); !ok || got != 1000 {
		t.Fatalf("valid prefix timing=%d covered=%t", got, ok)
	}
	if _, ok := TimingAt(records, int64(len("known\n"))); ok {
		t.Fatal("torn record borrowed the previous line's timestamp")
	}
}

func TestCompleteHookRebasesTimingPastSyntheticMarker(t *testing.T) {
	state, project := testStore(t)
	run := createTestRun(t, state, project, "hook-timing")
	log, err := state.RunLog(project, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Write([]byte("job output\n")); err != nil {
		t.Fatal(err)
	}
	logBytes, truncated, err := log.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SetRunLog(run.ID, log.Path()); err != nil {
		t.Fatal(err)
	}
	exit := 0
	if err := state.FinishRun(run.ID, project, run.Job, Outcome{Status: "succeeded", FinishedAt: time.Now(), ExitCode: &exit, LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated, HookEvent: "on_success"}); err != nil {
		t.Fatal(err)
	}
	receipt := time.Date(2026, 10, 19, 15, 0, 0, 123_000_000, time.UTC)
	output := []byte("hook output\n")
	if err := state.CompleteHookWithTiming(run.ID, "on_success", "ok", &exit, output, []TimingRecord{{Start: 0, End: int64(len(output)), UnixMilli: receipt.UnixMilli()}}); err != nil {
		t.Fatal(err)
	}
	stored, err := state.RunByID(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, records, err := state.ReadRunLogWithTiming(stored)
	if err != nil {
		t.Fatal(err)
	}
	marker := []byte("[noon: on_success hook exited 0]\n")
	markerStart := int64(len("job output\n"))
	hookStart := markerStart + int64(len(marker))
	if !bytes.Contains(data, append(marker, output...)) {
		t.Fatalf("hook bytes missing from log: %q", data)
	}
	if _, ok := TimingAt(records, markerStart); ok {
		t.Fatal("synthetic hook marker acquired a timestamp")
	}
	if got, ok := TimingAt(records, hookStart); !ok || got != receipt.UnixMilli() {
		t.Fatalf("hook timing=%d covered=%t; want %d", got, ok, receipt.UnixMilli())
	}
}

// Offline temporary-job terminal transitions must keep the normal 50-run
// history and 10-payload limits, including replacement and natural expiry.
func TestTemporaryJobCancellationRetention(t *testing.T) {
	for _, mode := range []string{"remove", "replace", "expire"} {
		t.Run(mode, func(t *testing.T) {
			state, projectID := testStore(t)
			var project string
			if err := state.db.QueryRow("SELECT path FROM projects WHERE id=?", projectID).Scan(&project); err != nil {
				t.Fatal(err)
			}
			start := time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)
			create := func(now time.Time) TemporaryJob {
				t.Helper()
				value, added, err := state.CreateTemporaryJob(TemporaryJob{ProjectID: projectID, Name: "watch", Definition: []byte("jobs:\n  watch: {run: ['true']}\n"), Digest: "creation", CreatedAt: now, Until: now.Add(time.Minute), RequestedBy: "cli"}, now)
				if err != nil || !added {
					t.Fatalf("create: %+v %t %v", value, added, err)
				}
				return value
			}
			var paths []string
			for i := range 51 {
				now := start.Add(time.Duration(i) * 2 * time.Minute)
				value := create(now)
				queued, err := state.QueueRun(QueueRunInput{ProjectID: projectID, Job: "watch", Digest: "effective", TemporaryJob: true, TemporaryDigest: value.Digest, TemporaryCreatedAt: value.CreatedAt, JobExists: true, JobEnabled: true, Now: now, DueAt: now.Add(30 * time.Second), EventData: []byte(`{"probe":true}`), EventSource: "cli"})
				if err != nil {
					t.Fatal(err)
				}
				paths = append(paths, queued.Run.EventPath.String)
				switch mode {
				case "remove":
					if err := state.DeleteTemporaryJob(project, "watch", now); err != nil {
						t.Fatal(err)
					}
				case "expire":
					if err := state.PurgeTemporaryJobs(value.Until); err != nil {
						t.Fatal(err)
					}
				}
			}
			if mode == "replace" {
				create(start.Add(102 * time.Minute))
			}
			var count int
			if err := state.db.QueryRow("SELECT count(*) FROM runs WHERE project_id=? AND job='watch' AND status='cancelled'", projectID).Scan(&count); err != nil || count != 50 {
				t.Fatalf("terminal retention count=%d err=%v", count, err)
			}
			if err := state.db.QueryRow("SELECT count(*) FROM runs WHERE project_id=? AND job='watch' AND event_path IS NOT NULL", projectID).Scan(&count); err != nil || count != 10 {
				t.Fatalf("payload retention count=%d err=%v", count, err)
			}
			for i, path := range paths {
				_, err := os.Stat(filepath.Join(state.dir, path))
				if i < len(paths)-10 && !os.IsNotExist(err) {
					t.Fatalf("old payload retained: %s %v", path, err)
				}
				if i >= len(paths)-10 && err != nil {
					t.Fatalf("recent payload lost: %s %v", path, err)
				}
			}
		})
	}
}

// A schema-13 database must retain history while concurrent temporary-job
// creators serialize name ownership; offline reads must honor the grace limit.
func TestTemporaryJobs(t *testing.T) {
	dir := t.TempDir()
	legacy, err := sql.Open("sqlite", filepath.Join(dir, databaseName))
	if err != nil {
		t.Fatal(err)
	}
	for i, migration := range migrations[:13] {
		if _, err := legacy.Exec(migration); err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Exec(fmt.Sprintf("PRAGMA user_version=%d", i+1)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := legacy.Exec("INSERT INTO projects(path,created_at,enabled) VALUES('/temporary','2026-10-16T00:00:00.000Z',1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec("INSERT INTO runs(project_id,job,status,trigger,digest,created_at) VALUES(1,'probe','succeeded','manual','old','2026-10-16T00:00:00.000Z')"); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	state, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if run, err := state.RunByID(1); err != nil || run.Status != "succeeded" {
		t.Fatalf("migration lost history: %+v %v", run, err)
	}
	now := time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)
	type outcome struct {
		created bool
		err     error
	}
	results := make(chan outcome, 10)
	for i := range 10 {
		go func() {
			peer, err := Open(dir)
			if err != nil {
				results <- outcome{err: err}
				return
			}
			defer peer.Close()
			_, created, err := peer.CreateTemporaryJob(TemporaryJob{ProjectID: 1, Name: "probe", Definition: []byte("jobs:\n  probe: {run: ['true']}\n"), Digest: "d", Until: now.Add(time.Hour), CreatedAt: now, RequestedBy: "cli", Key: fmt.Sprint(i)}, now)
			results <- outcome{created, err}
		}()
	}
	created := 0
	for range 10 {
		result := <-results
		if result.created {
			created++
		} else if !errors.Is(result.err, ErrJobExists) {
			t.Fatalf("competing creation: %+v", result)
		}
	}
	values, err := state.TemporaryJobs("/temporary", now)
	if err != nil || created != 1 || len(values) != 1 {
		t.Fatalf("created=%d values=%+v err=%v", created, values, err)
	}
	value := values[0]
	got, added, err := state.CreateTemporaryJob(value, now)
	if err != nil || added || got.Key != value.Key {
		t.Fatalf("keyed duplicate: %+v %v %v", got, added, err)
	}
	input := QueueRunInput{ProjectID: 1, Job: "probe", Digest: "d", TemporaryJob: true, TemporaryDigest: "d", TemporaryCreatedAt: now, JobExists: true, JobEnabled: true, Now: now, DueAt: now.Add(30 * time.Minute)}
	if _, err := state.QueueRun(input); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := state.RequestCancelJob("/temporary", "probe", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := state.QueueRun(input); !errors.Is(err, ErrJobEnded) {
		t.Fatalf("stale snapshot queued cancelled job: %v", err)
	}
	ended := now.Add(time.Minute)
	reader, err := OpenExisting(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	values, err = reader.TemporaryJobs("/temporary", ended.Add(TemporaryJobGrace-time.Millisecond))
	if err != nil || len(values) != 1 || values[0].EndedAt == nil || !values[0].EndedAt.Equal(ended) {
		t.Fatalf("grace: %+v %v", values, err)
	}
	values, err = reader.TemporaryJobs("/temporary", ended.Add(TemporaryJobGrace))
	if err != nil || len(values) != 0 {
		t.Fatalf("offline expired read: %+v %v", values, err)
	}
	if err := state.PurgeTemporaryJobs(ended.Add(TemporaryJobGrace)); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := state.db.QueryRow("SELECT count(*) FROM temporary_jobs").Scan(&count); err != nil || count != 0 {
		t.Fatalf("purge rows: %d %v", count, err)
	}
	if known, err := state.WasTemporaryJob("/temporary", "probe"); err != nil || !known {
		t.Fatalf("name history lost: %v %v", known, err)
	}
	if run, err := state.RunByID(1); err != nil || run.Status != "succeeded" {
		t.Fatalf("purge lost history: %+v %v", run, err)
	}
	// Even an identical-definition replacement must reject an older row identity.
	replacement := value
	replacement.CreatedAt = ended.Add(TemporaryJobGrace)
	replacement.Until = replacement.CreatedAt.Add(time.Hour)
	if _, err := state.db.Exec("UPDATE projects SET enabled=0, enabled_at=?, config_file='/old-explicit.yaml' WHERE id=1", FormatTime(now)); err != nil {
		t.Fatal(err)
	}
	if _, err := state.db.Exec("INSERT INTO job_state(project_id, job, schedule_key, next_at) VALUES(1,'other','every 1h|UTC',?)", FormatTime(now)); err != nil {
		t.Fatal(err)
	}
	if _, added, err := state.CreateTemporaryJob(replacement, replacement.CreatedAt); err != nil || !added {
		t.Fatalf("replacement: %v %v", added, err)
	}
	if states, err := state.ScheduleStatesForProject("/temporary"); err != nil || len(states) != 0 {
		t.Fatalf("reactivation retained disabled phase: %+v %v", states, err)
	}
	if approval, err := state.ApprovalForProject("/temporary"); err != nil || !approval.Enabled || approval.EnabledAt.String != FormatTime(replacement.CreatedAt) || approval.ConfigFile.Valid {
		t.Fatalf("temporary add activation: %+v %v", approval, err)
	}
	input.Now, input.DueAt = replacement.CreatedAt, replacement.CreatedAt
	if _, err := state.QueueRun(input); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("stale identity queued replacement: %v", err)
	}
	// CreateTemporaryJob preserves an enabled project's config_file and records
	// ConfigFile when activating a disabled project.
	explicit := "/ci/noon.yaml"
	if _, err := state.db.Exec("UPDATE projects SET enabled=1, config_file=? WHERE id=1", explicit); err != nil {
		t.Fatal(err)
	}
	nextJob := replacement
	nextJob.Name = "preserved"
	nextJob.CreatedAt = replacement.CreatedAt.Add(time.Minute)
	nextJob.Until = nextJob.CreatedAt.Add(time.Hour)
	if _, added, err := state.CreateTemporaryJob(nextJob, nextJob.CreatedAt); err != nil || !added {
		t.Fatalf("preserve config_file: %v %v", added, err)
	}
	if approval, err := state.ApprovalForProject("/temporary"); err != nil || !approval.Enabled || !approval.ConfigFile.Valid || approval.ConfigFile.String != explicit {
		t.Fatalf("enabled config_file clobbered: %+v %v", approval, err)
	}
	if err := state.DisableProject("/temporary", nextJob.CreatedAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	explicitReactivate := nextJob
	explicitReactivate.Name = "explicit-reactivate"
	explicitReactivate.ConfigFile = &explicit
	explicitReactivate.CreatedAt = nextJob.CreatedAt.Add(2 * time.Minute)
	explicitReactivate.Until = explicitReactivate.CreatedAt.Add(time.Hour)
	if _, added, err := state.CreateTemporaryJob(explicitReactivate, explicitReactivate.CreatedAt); err != nil || !added {
		t.Fatalf("explicit reactivate: %v %v", added, err)
	}
	if approval, err := state.ApprovalForProject("/temporary"); err != nil || !approval.Enabled || !approval.ConfigFile.Valid || approval.ConfigFile.String != explicit {
		t.Fatalf("explicit config_file not recorded on reactivation: %+v %v", approval, err)
	}
}

// Competing clients must not create two schedules; schema upgrades preserve history.
func TestTemporarySchedules(t *testing.T) {
	dir := t.TempDir()
	legacy, err := sql.Open("sqlite", filepath.Join(dir, databaseName))
	if err != nil {
		t.Fatal(err)
	}
	for i, migration := range migrations[:12] {
		if _, err := legacy.Exec(migration); err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.Exec(fmt.Sprintf("PRAGMA user_version=%d", i+1)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := legacy.Exec("INSERT INTO projects(path,created_at,enabled) VALUES('/temporary','2026-10-16T00:00:00.000Z',1)"); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	state, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	now := time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)
	type outcome struct {
		created bool
		err     error
	}
	results := make(chan outcome, 10)
	for i := range 10 {
		go func() {
			peer, err := Open(dir)
			if err != nil {
				results <- outcome{err: err}
				return
			}
			defer peer.Close()
			_, created, _, err := peer.CreateTemporarySchedule(TemporarySchedule{ProjectID: 1, Job: "probe", Schedule: "every 1m", Until: now.Add(time.Hour), NextAt: now.Add(time.Minute), CreatedAt: now, Key: fmt.Sprint(i), Digest: "d", RequestedBy: "cli", EventSource: "cli"}, QueueRunInput{ProjectID: 1, Job: "probe", JobExists: true, JobEnabled: true, Now: now})
			results <- outcome{created, err}
		}()
	}
	created := 0
	for range 10 {
		result := <-results
		if result.created {
			created++
		} else if !errors.Is(result.err, ErrAlreadyScheduled) {
			t.Fatalf("competing creation: %+v", result)
		}
	}
	values, err := state.TemporarySchedules("/temporary")
	if err != nil || created != 1 || len(values) != 1 {
		t.Fatalf("created=%d values=%+v err=%v", created, values, err)
	}
	value := values[0]
	got, newValue, _, err := state.CreateTemporarySchedule(value, QueueRunInput{ProjectID: 1, Job: "probe", JobExists: true, JobEnabled: true, Now: now})
	if err != nil || newValue || got.Key != value.Key || !got.NextAt.Equal(value.NextAt) {
		t.Fatalf("duplicate: %+v %v %v", got, newValue, err)
	}
}

func TestStore(t *testing.T) {
	t.Run("previous result follows completion order and retained eligible identity", func(t *testing.T) {
		s, project := testStore(t)
		now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
		other, err := s.RegisterProject(t.TempDir(), now)
		if err != nil {
			t.Fatal(err)
		}
		// Seed a delayed queued ID before the manual runs that complete ahead of it.
		insert := func(projectID int64, job, status string, finished time.Time) int64 {
			t.Helper()
			result, err := s.db.Exec(`INSERT INTO runs(project_id, job, status, trigger, digest, created_at, finished_at)
VALUES(?, ?, ?, 'manual', 'old-definition', ?, ?)`, projectID, job, status, FormatTime(now), FormatTime(finished))
			if err != nil {
				t.Fatal(err)
			}
			id, err := result.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		current := insert(project, "flip", "queued", now)
		check := func(want string) {
			t.Helper()
			if got, err := s.PreviousStatus(project, "flip", current); err != nil || got != want {
				t.Fatalf("previous=%q err=%v, want %q", got, err, want)
			}
			wantCount := map[string]int{"": 0, "failed": 1, "timed_out": 2, "succeeded": 0}[want]
			if got, count, err := s.PreviousResults(project, "flip", current); err != nil || got != want || count != wantCount {
				t.Fatalf("results=%q/%d err=%v, want %q/%d", got, count, err, want, wantCount)
			}
		}
		check("")
		insert(project, "flip", "failed", now.Add(time.Second))
		check("failed")
		insert(project, "flip", "succeeded", now) // higher ID, earlier completion
		check("failed")
		insert(project, "flip", "timed_out", now.Add(time.Second)) // timestamp tie
		check("timed_out")
		insert(other, "flip", "succeeded", now.Add(time.Hour))
		insert(project, "other", "succeeded", now.Add(time.Hour))
		for _, status := range []string{"cancelled", "interrupted", "skipped", "missed", "expired", "noop", "queued", "running"} {
			insert(project, "flip", status, now.Add(time.Hour))
			check("timed_out")
		}
		// Exclude only the current ID, even if queried after its completion.
		if _, err := s.db.Exec("UPDATE runs SET status='succeeded', finished_at=? WHERE id=?", FormatTime(now.Add(time.Hour)), current); err != nil {
			t.Fatal(err)
		}
		check("timed_out")
		insert(project, "flip", "succeeded", now.Add(2*time.Second))
		check("succeeded")
		insert(project, "flip", "failed", now.Add(3*time.Second))
		check("failed") // the latest success stops the streak
		if _, err := s.db.Exec("DELETE FROM runs WHERE project_id=? AND job=? AND id!=?", project, "flip", current); err != nil {
			t.Fatal(err)
		}
		check("") // pruned eligible history is unknown, not another identity
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PreviousStatus(project, "flip", current); err == nil {
			t.Fatal("lookup error reported as missing history")
		}
	})

	t.Run("failure streaks count back to the last success in completion order", func(t *testing.T) {
		s, project := testStore(t)
		var path string
		if err := s.db.QueryRow("SELECT path FROM projects WHERE id=?", project).Scan(&path); err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
		insert := func(job, status string, minute int) int64 {
			t.Helper()
			res, err := s.db.Exec(`INSERT INTO runs(project_id, job, status, trigger, digest, created_at, finished_at)
VALUES(?, ?, ?, 'manual', 'd', ?, ?)`, project, job, status, FormatTime(now), FormatTime(now.Add(time.Duration(minute)*time.Minute)))
			if err != nil {
				t.Fatal(err)
			}
			id, err := res.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		check := func(want map[string]FailureStreak) {
			t.Helper()
			got, err := s.FailureStreaksForProject(path)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("streaks=%v err=%v, want %v", got, err, want)
			}
		}
		check(map[string]FailureStreak{})
		insert("flip", "failed", 1)
		insert("flip", "succeeded", 2)
		latestFailID := insert("flip", "timed_out", 4) // higher ID, later completion than the next failure
		insert("flip", "failed", 3)
		for _, status := range []string{"noop", "cancelled", "interrupted", "skipped", "running", "queued"} {
			insert("flip", status, 5)
		}
		insert("ok", "failed", 1)
		insert("ok", "succeeded", 2)
		check(map[string]FailureStreak{"flip": {Count: 2, Since: FormatTime(now.Add(3 * time.Minute)), LatestRunID: latestFailID}})
		insert("flip", "succeeded", 6)
		check(map[string]FailureStreak{})
	})

	t.Run("migrate and reopen; secure WAL store; absent open is read-only", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		if _, err := OpenExisting(dir); !errors.Is(err, ErrNoDatabase) {
			t.Fatalf("OpenExisting = %v, want ErrNoDatabase", err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("OpenExisting created state: %v", err)
		}
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		var version int
		if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != len(migrations) {
			t.Fatalf("user_version=%d err=%v", version, err)
		}
		for _, statement := range []string{
			`SELECT project_id, job, schedule_key, next_at FROM job_state`,
			`SELECT id, pid, start_identity, version, started_at, heartbeat_at FROM scheduler`,
			`SELECT due_at FROM runs`,
			`SELECT config_error FROM projects`,
			`SELECT idempotency_key, cancel_requested_at FROM runs`,
			`SELECT hook_status, hook_exit_code FROM runs`,
			`SELECT event_path, depth FROM runs`,
			`SELECT hook_log_offset FROM runs`,
			`SELECT agent_session_id FROM runs`,
		} {
			rows, err := s.db.Query(statement)
			if err != nil {
				t.Fatalf("migration schema %q: %v", statement, err)
			}
			_ = rows.Close()
		}
		var journal string
		if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil || journal != "wal" {
			t.Fatalf("journal_mode=%q err=%v", journal, err)
		}
		var foreignKeys int
		if err := s.db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
			t.Fatalf("foreign_keys=%d err=%v", foreignKeys, err)
		}
		var busyTimeout int
		if err := s.db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err != nil || busyTimeout != 5000 {
			t.Fatalf("busy_timeout=%d err=%v", busyTimeout, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, databaseName): 0o600} {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != want {
				t.Fatalf("%s mode %o, want %o", path, info.Mode().Perm(), want)
			}
		}
		reopened, err := OpenExisting(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := reopened.Close(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("read-only v1 inspection preserves and reads the legacy schema", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, databaseName)
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(migrations[0]); err != nil {
			t.Fatal(err)
		}
		created := FormatTime(time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC))
		if _, err := db.Exec(`INSERT INTO projects(path, created_at) VALUES(?, ?)`, "/legacy-project", created); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO runs(project_id, job, status, trigger, digest, created_at, started_at, log_path, log_bytes, log_truncated)
VALUES(1, 'legacy', 'succeeded', 'manual', 'digest', ?, ?, 'logs/1/1.log', 3, 0)`, created, created); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("PRAGMA user_version=1"); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "logs", "1"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "logs", "1", "1.log"), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}

		state, err := OpenExisting(dir)
		if err != nil {
			t.Fatal(err)
		}
		approval, err := state.ApprovalForProject("/legacy-project")
		if err != nil || approval.Enabled || len(approval.Approvals) != 0 {
			t.Fatalf("legacy approval: %+v %v", approval, err)
		}
		legacy, err := state.RunByID(1)
		if err != nil || legacy.LogOverflow || legacy.AgentSessionID.Valid {
			t.Fatalf("legacy run = %+v err=%v, want false overflow and null session ID", legacy, err)
		}
		runs, err := state.RunsForProject("/legacy-project", "", 10)
		if err != nil || len(runs) != 1 || runs[0].ID != 1 || runs[0].LogOverflow {
			t.Fatalf("legacy history = %+v err=%v", runs, err)
		}
		latest, err := state.LatestRunsForProject("/legacy-project")
		if err != nil || len(latest) != 1 || latest[0].Job != "legacy" {
			t.Fatalf("legacy latest runs = %+v err=%v", latest, err)
		}
		log, err := state.ReadRunLog(legacy)
		if err != nil || string(log) != "old" {
			t.Fatalf("legacy log = %q err=%v", log, err)
		}
		if _, err := state.db.Exec(`UPDATE projects SET path=path WHERE id=1`); err == nil {
			t.Fatal("OpenExisting allowed a database write")
		}
		var version int
		if err := state.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 1 {
			t.Fatalf("read-only user_version=%d err=%v, want 1", version, err)
		}
		if err := state.Close(); err != nil {
			t.Fatal(err)
		}

		writer, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		if err := writer.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != len(migrations) {
			t.Fatalf("writer user_version=%d err=%v, want latest schema", version, err)
		}
		migrated, err := writer.RunByID(1)
		if err != nil || migrated.LogOverflow || migrated.AgentSessionID.Valid {
			t.Fatalf("migrated legacy run = %+v err=%v, want null session ID", migrated, err)
		}
	})

	t.Run("read-only previous-schema inspection exposes no hook offset", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, databaseName)
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		for i, migration := range migrations[:8] {
			if _, err := db.Exec(migration); err != nil {
				t.Fatalf("apply previous migration %d: %v", i+1, err)
			}
			if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", i+1)); err != nil {
				t.Fatal(err)
			}
		}
		created := FormatTime(time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC))
		if _, err := db.Exec(`INSERT INTO projects(path, created_at) VALUES(?, ?)`, "/previous-project", created); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO runs(project_id, job, status, trigger, digest, created_at, started_at, log_path, log_bytes, log_truncated)
VALUES(1, 'previous', 'succeeded', 'manual', 'digest', ?, ?, 'logs/1/1.log', 3, 0)`, created, created); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}

		state, err := OpenExisting(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		previous, err := state.RunByID(1)
		if err != nil || previous.Job != "previous" {
			t.Fatalf("previous-schema run = %+v err=%v", previous, err)
		}
		if previous.HookLogOffset.Valid {
			t.Fatalf("previous-schema hook offset = %+v; want null", previous.HookLogOffset)
		}
	})

	t.Run("read-only v10 and migrated history have null session IDs", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, databaseName)
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		for i, migration := range migrations[:10] {
			if _, err := db.Exec(migration); err != nil {
				t.Fatalf("apply previous migration %d: %v", i+1, err)
			}
			if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", i+1)); err != nil {
				t.Fatal(err)
			}
		}
		created := FormatTime(time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC))
		if _, err := db.Exec(`INSERT INTO projects(path, created_at) VALUES(?, ?)`, "/v10-project", created); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO runs(project_id, job, status, trigger, digest, created_at, started_at)
VALUES(1, 'legacy', 'succeeded', 'manual', 'digest', ?, ?)`, created, created); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO scheduler VALUES(1, 123, 'legacy-start', '1.0.0', ?, ?)", created, created); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}

		reader, err := OpenExisting(dir)
		if err != nil {
			t.Fatal(err)
		}
		record, exists, err := reader.SchedulerInfo()
		if err != nil || !exists || record.Version != "1.0.0" || record.Commit != "" {
			t.Fatalf("legacy scheduler=%+v exists=%v err=%v", record, exists, err)
		}
		legacy, err := reader.RunByID(1)
		if err != nil || legacy.AgentSessionID.Valid {
			t.Fatalf("read-only v10 run = %+v err=%v, want null session ID", legacy, err)
		}
		var version int
		if err := reader.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 10 {
			t.Fatalf("read-only user_version=%d err=%v, want 10", version, err)
		}
		if err := reader.Close(); err != nil {
			t.Fatal(err)
		}

		writer, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		record.Commit = "newcommit"
		if err := writer.SetScheduler(record); err != nil {
			t.Fatal(err)
		}
		saved, exists, err := writer.SchedulerInfo()
		if err != nil || !exists || saved != record {
			t.Fatalf("migrated scheduler=%+v exists=%v err=%v", saved, exists, err)
		}
		migrated, err := writer.RunByID(1)
		if err != nil || migrated.AgentSessionID.Valid {
			t.Fatalf("migrated v10 run = %+v err=%v, want null session ID", migrated, err)
		}
		if err := writer.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != len(migrations) {
			t.Fatalf("migrated user_version=%d err=%v, want latest schema", version, err)
		}
	})

	t.Run("newer database is refused without modifying it", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, databaseName)
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", len(migrations)+1)); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = Open(dir)
		var newer *StateTooNewError
		if !errors.As(err, &newer) || newer.Version != len(migrations)+1 {
			t.Fatalf("Open error = %v, want StateTooNewError for next schema", err)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Fatal("newer database file changed")
		}
	})

	t.Run("one running run per project and job", func(t *testing.T) {
		s, project := testStore(t)
		_ = createTestRun(t, s, project, "tests")
		_, err := s.CreateRun(NewRun{ProjectID: project, Job: "tests", Trigger: "manual", Digest: "test", Now: time.Now(), OwnerPID: 1, OwnerStart: "old"})
		var running *AlreadyRunningError
		if !errors.As(err, &running) || running.RunID == 0 || running.StartedAt == "" {
			t.Fatalf("second run error = %v", err)
		}
	})

	t.Run("retains 50 terminal rows and 10 logs", func(t *testing.T) {
		s, project := testStore(t)
		identity, err := runner.ProcessStartIdentity(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		for i := range 55 {
			now := time.Now().Add(time.Duration(i) * time.Millisecond)
			run, err := s.CreateRun(NewRun{ProjectID: project, Job: "tests", Trigger: "manual", Digest: "test", Now: now, OwnerPID: os.Getpid(), OwnerStart: identity})
			if err != nil {
				t.Fatal(err)
			}
			log, err := s.RunLog(project, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := log.Write([]byte(fmt.Sprintf("run %d", i))); err != nil {
				t.Fatal(err)
			}
			logBytes, truncated, err := log.Close()
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SetRunLog(run.ID, log.Path()); err != nil {
				t.Fatal(err)
			}
			exit := 0
			if err := s.FinishRun(run.ID, project, "tests", Outcome{Status: "succeeded", FinishedAt: now, ExitCode: &exit, LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated}); err != nil {
				t.Fatal(err)
			}
		}
		runs, err := s.RunsForJob(project, "tests")
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) != 50 {
			t.Fatalf("kept %d runs, want 50", len(runs))
		}
		logs := 0
		for _, run := range runs {
			if run.LogPath.Valid {
				logs++
				if _, err := os.Stat(filepath.Join(s.dir, run.LogPath.String)); err != nil {
					t.Fatalf("retained log %s: %v", run.LogPath.String, err)
				}
			}
		}
		if logs != 10 {
			t.Fatalf("kept %d logs, want 10", logs)
		}
		oldTiming := filepath.Join(s.dir, "logs", fmt.Sprint(project), "1.log.timing")
		if _, err := os.Stat(oldTiming); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("pruned run timing sidecar still exists: %v", err)
		}
	})

	t.Run("failed log cleanup preserves references and terminal outcome for retry", func(t *testing.T) {
		s, project := testStore(t)
		var oldest Run
		for i := range 50 {
			run := createTestRun(t, s, project, "cleanup")
			if i == 0 {
				oldest = run
			}
			exit := 0
			if err := s.FinishRun(run.ID, project, "cleanup", Outcome{Status: "succeeded", FinishedAt: time.Now(), ExitCode: &exit}); err != nil {
				t.Fatal(err)
			}
		}
		blockedPath := filepath.Join(s.dir, "logs", fmt.Sprint(project), "blocked.log")
		if err := os.MkdirAll(filepath.Dir(blockedPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(blockedPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(blockedPath, "child"), []byte("blocks removal"), 0o600); err != nil {
			t.Fatal(err)
		}
		relativePath := filepath.ToSlash(filepath.Join("logs", fmt.Sprint(project), "blocked.log"))
		if _, err := s.db.Exec(`UPDATE runs SET log_path=? WHERE id=?`, relativePath, oldest.ID); err != nil {
			t.Fatal(err)
		}

		finished := createTestRun(t, s, project, "cleanup")
		exit := 0
		if err := s.FinishRun(finished.ID, project, "cleanup", Outcome{Status: "succeeded", FinishedAt: time.Now(), ExitCode: &exit}); err == nil {
			t.Fatal("FinishRun succeeded despite an unremovable old log")
		}
		persisted, err := s.RunByID(finished.ID)
		if err != nil || persisted.Status != "succeeded" || !persisted.ExitCode.Valid || persisted.ExitCode.Int64 != 0 {
			t.Fatalf("terminal outcome was not durable after cleanup failure: run=%+v err=%v", persisted, err)
		}
		retained, err := s.RunByID(oldest.ID)
		if err != nil || !retained.LogPath.Valid || retained.LogPath.String != relativePath {
			t.Fatalf("failed cleanup lost its reference: run=%+v err=%v", retained, err)
		}

		// Cleanup failure must not strand a newly committed hook before execution.
		hooked := createTestRun(t, s, project, "cleanup")
		if err := s.FinishRun(hooked.ID, project, "cleanup", Outcome{Status: "succeeded", FinishedAt: time.Now(), ExitCode: &exit, HookEvent: "on_success"}); err != nil {
			t.Fatalf("retention prevented hook execution: %v", err)
		}
		if err := s.CompleteHook(hooked.ID, "on_success", "ok", &exit, nil); err == nil {
			t.Fatal("hook completion did not report failed retention")
		}
		persisted, err = s.RunByID(hooked.ID)
		if err != nil || persisted.HookStatus.String != "ok" {
			t.Fatalf("retention stranded completed hook: run=%+v err=%v", persisted, err)
		}

		if err := os.Remove(filepath.Join(blockedPath, "child")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(blockedPath); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(blockedPath, []byte("old log"), 0o600); err != nil {
			t.Fatal(err)
		}
		retry := createTestRun(t, s, project, "cleanup")
		if err := s.FinishRun(retry.ID, project, "cleanup", Outcome{Status: "succeeded", FinishedAt: time.Now(), ExitCode: &exit}); err != nil {
			t.Fatalf("retry retention after fixing unlink failure: %v", err)
		}
		if _, err := s.RunByID(oldest.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("old row survived successful cleanup retry: err=%v", err)
		}
		if _, err := os.Stat(blockedPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("old log survived successful cleanup retry: %v", err)
		}
	})

	t.Run("running record and log are exempt from retention", func(t *testing.T) {
		s, project := testStore(t)
		active := createTestRun(t, s, project, "tests")
		log, err := s.RunLog(project, active.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := log.Write([]byte("still running")); err != nil {
			t.Fatal(err)
		}
		if err := s.SetRunLog(active.ID, log.Path()); err != nil {
			t.Fatal(err)
		}
		for i := range 55 {
			path := filepath.Join(s.dir, "logs", fmt.Sprint(project), fmt.Sprintf("terminal-%d.log", i))
			if err := os.WriteFile(path, []byte("terminal"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := s.db.Exec(`INSERT INTO runs(project_id,job,status,trigger,digest,created_at,started_at,finished_at,log_path,log_bytes) VALUES(?,?,'succeeded','manual','test',?,?,?, ?,8)`, project, "tests", FormatTime(time.Now().Add(time.Duration(i)*time.Millisecond)), FormatTime(time.Now()), FormatTime(time.Now()), fmt.Sprintf("logs/%d/terminal-%d.log", project, i))
			if err != nil {
				t.Fatal(err)
			}
		}
		tx, err := s.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := pruneRuns(tx, s.dir, project, "tests"); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		got, err := s.RunByID(active.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "running" || !got.LogPath.Valid {
			t.Fatalf("active run pruned: %+v", got)
		}
		if _, err := os.Stat(filepath.Join(s.dir, got.LogPath.String)); err != nil {
			t.Fatalf("active log removed: %v", err)
		}
		_, _, _ = log.Close()
	})

	t.Run("bounded output preserves first and last MiB", func(t *testing.T) {
		s, project := testStore(t)
		run := createTestRun(t, s, project, "output")
		log, err := s.RunLog(project, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		const mib = 1 << 20
		input := bytes.Join([][]byte{bytes.Repeat([]byte{'A'}, mib), bytes.Repeat([]byte{'B'}, mib), bytes.Repeat([]byte{'C'}, mib)}, nil)
		if _, err := log.Write(input); err != nil {
			t.Fatal(err)
		}
		active, err := s.RunByID(run.ID)
		if err != nil || !active.LogOverflow {
			t.Fatalf("live overflow was not recorded: run=%+v err=%v", active, err)
		}
		logBytes, truncated, err := log.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !truncated {
			t.Fatal("large output was not marked truncated")
		}
		if err := s.SetRunLog(run.ID, log.Path()); err != nil {
			t.Fatal(err)
		}
		exit := 0
		if err := s.FinishRun(run.ID, project, "output", Outcome{Status: "succeeded", FinishedAt: time.Now(), ExitCode: &exit, LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated}); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(s.dir, log.Path()))
		if err != nil {
			t.Fatal(err)
		}
		want := bytes.Join([][]byte{input[:mib], []byte(fmt.Sprintf("\n[noon: %d bytes omitted]\n", mib)), input[2*mib:]}, nil)
		if !bytes.Equal(got, want) {
			t.Fatalf("bounded log differs: got %d bytes, want %d", len(got), len(want))
		}
		if logBytes != int64(len(want)) {
			t.Fatalf("stored byte count=%d want=%d", logBytes, len(want))
		}
	})
}

func TestHookRecoveryAndRetention(t *testing.T) {
	t.Run("orphaned lifecycle hook is marked interrupted without changing run status", func(t *testing.T) {
		state, project := testStore(t)
		ownerPID := deadPID(t)
		run, err := state.CreateRun(NewRun{ProjectID: project, Job: "hook", Trigger: "manual", Digest: "test", Now: time.Now(), OwnerPID: ownerPID, OwnerStart: "dead-owner"})
		if err != nil {
			t.Fatal(err)
		}
		exit := 0
		if err := state.FinishRun(run.ID, project, "hook", Outcome{Status: "succeeded", FinishedAt: time.Now(), ExitCode: &exit, HookEvent: "on_success"}); err != nil {
			t.Fatal(err)
		}
		if err := state.Recover(time.Now(), time.Second); err != nil {
			t.Fatal(err)
		}
		run, err = state.RunByID(run.ID)
		if err != nil || run.Status != "succeeded" || run.HookStatus.String != "interrupted" || run.HookExitCode.Valid {
			t.Fatalf("recovered hook run = %+v err=%v", run, err)
		}
	})

	t.Run("hook logs are protected from retention until the hook completes", func(t *testing.T) {
		state, project := testStore(t)
		active := createTestRun(t, state, project, "retention")
		log, err := state.RunLog(project, active.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := state.SetRunLog(active.ID, log.Path()); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Write([]byte("job output\n")); err != nil {
			t.Fatal(err)
		}
		logBytes, truncated, err := log.Close()
		if err != nil {
			t.Fatal(err)
		}
		exit := 0
		if err := state.FinishRun(active.ID, project, "retention", Outcome{Status: "succeeded", FinishedAt: time.Now(), ExitCode: &exit, LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated, HookEvent: "on_success"}); err != nil {
			t.Fatal(err)
		}
		active, err = state.RunByID(active.ID)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 10; i++ {
			run := createTestRun(t, state, project, "retention")
			if err := state.FinishRun(run.ID, project, "retention", Outcome{Status: "succeeded", FinishedAt: time.Now().Add(time.Duration(i+1) * time.Second), ExitCode: &exit}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := os.Stat(filepath.Join(state.dir, active.LogPath.String)); err != nil {
			t.Fatalf("running hook log was pruned early: %v", err)
		}
		if err := state.CompleteHook(active.ID, "on_success", "ok", &exit, []byte("hook output\n")); err != nil {
			t.Fatal(err)
		}
		stored, err := state.RunByID(active.ID)
		if err != nil || stored.HookStatus.String != "ok" || stored.LogPath.Valid {
			t.Fatalf("completed old hook was not safely pruned: %+v err=%v", stored, err)
		}
	})
}

func TestRecovery(t *testing.T) {
	t.Run("dead owner is interrupted and never restarted", func(t *testing.T) {
		s, project := testStore(t)
		ownerPID := deadPID(t)
		run, err := s.CreateRun(NewRun{ProjectID: project, Job: "dead", Trigger: "manual", Digest: "test", Now: time.Now(), OwnerPID: ownerPID, OwnerStart: "dead-start"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Recover(time.Now(), 20*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		got, err := s.RunsForJob(project, "dead")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].ID != run.ID || got[0].Status != "interrupted" {
			t.Fatalf("recovery rows = %+v", got)
		}
	})

	t.Run("zombie owner is interrupted while its start identity remains available", func(t *testing.T) {
		s, project := testStore(t)
		cmd := exec.Command("sleep", "0.05")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer cmd.Wait()
		ownerPID := cmd.Process.Pid
		ownerStart, err := runner.ProcessStartIdentity(ownerPID)
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.NewTimer(3 * time.Second)
		defer deadline.Stop()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			identity, err := runner.ProcessStartIdentity(ownerPID)
			if err != nil {
				t.Fatalf("zombie owner lost its start identity: %v", err)
			}
			if identity != ownerStart {
				t.Fatalf("owner identity changed from %q to %q", ownerStart, identity)
			}
			alive, err := runner.ProcessOwnerAlive(ownerPID, ownerStart)
			if err != nil {
				t.Fatal(err)
			}
			if !alive {
				break
			}
			select {
			case <-deadline.C:
				t.Fatal("exited child did not become an owner zombie")
			case <-ticker.C:
			}
		}
		run, err := s.CreateRun(NewRun{ProjectID: project, Job: "zombie", Trigger: "manual", Digest: "test", Now: time.Now(), OwnerPID: ownerPID, OwnerStart: ownerStart})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Recover(time.Now(), 20*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		got, err := s.RunByID(run.ID)
		if err != nil || got.Status != "interrupted" {
			t.Fatalf("zombie owner recovery = run %+v, err=%v", got, err)
		}
		identity, err := runner.ProcessStartIdentity(ownerPID)
		if err != nil || identity != ownerStart {
			t.Fatalf("zombie leader identity unavailable for safe group checks: %q err=%v", identity, err)
		}
	})

	t.Run("matching leader identity terminates an orphan group", func(t *testing.T) {
		s, project := testStore(t)
		cmd := exec.Command("/bin/sh", "-c", `trap '' TERM; exec sleep 30`)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		leaderStart, err := runner.ProcessStartIdentity(pid)
		if err != nil {
			t.Fatal(err)
		}
		run, err := s.CreateRun(NewRun{ProjectID: project, Job: "orphan", Trigger: "manual", Digest: "test", Now: time.Now(), OwnerPID: deadPID(t), OwnerStart: "dead-owner"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetProcessIdentity(run.ID, pid, leaderStart); err != nil {
			t.Fatal(err)
		}
		if err := s.Recover(time.Now(), 20*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err == nil {
			t.Fatal("orphaned process group survived recovery")
		}
		got, err := s.RunByID(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "interrupted" {
			t.Fatalf("stale row status=%q, want interrupted", got.Status)
		}
	})

	t.Run("wrong leader identity is never signalled", func(t *testing.T) {
		s, project := testStore(t)
		cmd := exec.Command("sleep", "30")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		actual, err := runner.ProcessStartIdentity(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if actual == "wrong-start-identity" {
			t.Fatal("impossible identity collision")
		}
		ownerPID := deadPID(t)
		run, err := s.CreateRun(NewRun{ProjectID: project, Job: "wrong", Trigger: "manual", Digest: "test", Now: time.Now(), OwnerPID: ownerPID, OwnerStart: "dead-owner"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetProcessIdentity(run.ID, cmd.Process.Pid, "wrong-start-identity"); err != nil {
			t.Fatal(err)
		}
		if err := s.Recover(time.Now(), 20*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
			t.Fatalf("process was signalled or exited despite wrong identity %q: %v", actual, err)
		}
		got, err := s.RunByID(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "interrupted" {
			t.Fatalf("stale row status=%q, want interrupted", got.Status)
		}
	})
}

// Two cancellation callers can snapshot the same orphan before either records its terminal state.
func TestConcurrentRecoveryOfSameCancelledOrphan(t *testing.T) {
	s, project := testStore(t)
	other, err := Open(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command("/bin/sh", "-c", fmt.Sprintf(`trap '' TERM; printf ready > %s; while :; do :; done`, ready))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	waitForFile(t, ready)
	leaderStart, err := runner.ProcessStartIdentity(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRun(NewRun{ProjectID: project, Job: "concurrent-cancel", Trigger: "manual", Digest: "test", Now: time.Now(), OwnerPID: os.Getpid(), OwnerStart: "stale-owner"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetProcessIdentity(run.ID, cmd.Process.Pid, leaderStart); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestCancelRun(run.ID, time.Now()); err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	results := make(chan error, 2)
	for _, state := range []*Store{s, other} {
		go func(state *Store) {
			<-start
			results <- state.RecoverRuns([]int64{run.ID}, time.Now(), 200*time.Millisecond)
		}(state)
	}
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Errorf("concurrent recovery failed: %v", err)
		}
	}
	finished, err := s.RunByID(run.ID)
	if err != nil || finished.Status != "cancelled" {
		t.Fatalf("recovered cancellation = %+v, err=%v", finished, err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("orphaned process group survived concurrent recovery")
	}
}

// Recovery for a cancellation is limited to its selected runs, and a single grace budget covers all selected groups.
func TestRecoverRunsScopesAndSharesCancellationBudget(t *testing.T) {
	s, project := testStore(t)
	type orphan struct {
		run Run
		cmd *exec.Cmd
	}
	startOrphan := func(job string) orphan {
		t.Helper()
		ready := filepath.Join(t.TempDir(), "ready")
		cmd := exec.Command("/bin/sh", "-c", fmt.Sprintf(`trap '' TERM; printf ready > %s; while :; do :; done`, ready))
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		waitForFile(t, ready)
		leaderStart, err := runner.ProcessStartIdentity(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		run, err := s.CreateRun(NewRun{ProjectID: project, Job: job, Trigger: "manual", Digest: "test", Now: time.Now(), OwnerPID: os.Getpid(), OwnerStart: "stale-owner"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetProcessIdentity(run.ID, cmd.Process.Pid, leaderStart); err != nil {
			t.Fatal(err)
		}
		return orphan{run: run, cmd: cmd}
	}
	first := startOrphan("selected-one")
	second := startOrphan("selected-two")
	unrelated := startOrphan("unrelated")
	for _, selected := range []orphan{first, second} {
		if _, err := s.RequestCancelRun(selected.run.ID, time.Now()); err != nil {
			t.Fatal(err)
		}
	}

	started := time.Now()
	if err := s.RecoverRuns([]int64{first.run.ID, second.run.ID}, time.Now(), 300*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("selected recovery exceeded shared budget: %s", elapsed)
	}
	for _, selected := range []orphan{first, second} {
		finished, err := s.RunByID(selected.run.ID)
		if err != nil || finished.Status != "cancelled" {
			t.Fatalf("selected orphan recovery = %+v, err=%v", finished, err)
		}
		if err := selected.cmd.Wait(); err == nil {
			t.Fatalf("selected process group for run %d survived recovery", selected.run.ID)
		}
	}
	if err := unrelated.cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("recovery signalled unrelated process group: %v", err)
	}
	unrelatedRun, err := s.RunByID(unrelated.run.ID)
	if err != nil || unrelatedRun.Status != "running" {
		t.Fatalf("unrelated orphan changed: %+v, err=%v", unrelatedRun, err)
	}
}

func TestDatabaseTimeFormat(t *testing.T) {
	got := FormatTime(time.Date(2026, 2, 3, 4, 5, 6, 789123000, time.FixedZone("offset", 3600)))
	if got != "2026-02-03T03:05:06.789Z" || strings.Contains(got, "+") {
		t.Fatalf("FormatTime = %q", got)
	}
}

func TestHeartbeatAlive(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		heartbeat time.Time
		want      bool
	}{
		{name: "exact now", heartbeat: now, want: true},
		{name: "slight negative skew 1s ahead", heartbeat: now.Add(time.Second), want: true},
		{name: "at future skew boundary 2s ahead", heartbeat: now.Add(HeartbeatFutureSkew), want: true},
		{name: "far future over 2s ahead", heartbeat: now.Add(HeartbeatFutureSkew + time.Millisecond), want: false},
		{name: "just inside stale window", heartbeat: now.Add(-HeartbeatWindow + time.Millisecond), want: true},
		{name: "stale at window boundary", heartbeat: now.Add(-HeartbeatWindow), want: false},
	} {
		if got := HeartbeatAlive(tc.heartbeat, now); got != tc.want {
			t.Errorf("%s: HeartbeatAlive = %v, want %v", tc.name, got, tc.want)
		}
	}

	// Verify store/queue.go's schedulerStatus uses HeartbeatAlive.
	s, project := testStore(t)
	if err := s.EnableProject(filepath.Join(t.TempDir(), "p"), nil, map[string]string{}, now); err != nil {
		t.Fatal(err)
	}
	projects, err := s.ProjectRecords()
	if err != nil {
		t.Fatal(err)
	}
	enabledID := projects[len(projects)-1].ID
	_ = project
	for i, tc := range []struct {
		name      string
		heartbeat time.Time
		want      string
	}{
		{name: "slight negative skew", heartbeat: now.Add(time.Second), want: "running"},
		{name: "far future", heartbeat: now.Add(3 * time.Second), want: "offline"},
		{name: "stale", heartbeat: now.Add(-HeartbeatWindow), want: "offline"},
	} {
		if err := s.SetScheduler(SchedulerRecord{
			PID: 1, StartIdentity: "test", StartedAt: FormatTime(now), HeartbeatAt: FormatTime(tc.heartbeat),
		}); err != nil {
			t.Fatal(err)
		}
		res, err := s.QueueRun(QueueRunInput{
			ProjectID: enabledID, Job: fmt.Sprintf("job-%d", i), Digest: "d",
			Now: now, DueAt: now, JobExists: true, JobEnabled: true,
		})
		if err != nil {
			t.Fatalf("%s: QueueRun: %v", tc.name, err)
		}
		if res.Scheduler != tc.want {
			t.Errorf("%s: QueueRun Scheduler = %q, want %q", tc.name, res.Scheduler, tc.want)
		}
	}
}

func TestStructuredResultMigrationValidationAndRetention(t *testing.T) {
	t.Run("migrates from version 16 and supports read-only open on prior version", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, databaseName)
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 16 {
			if _, err := db.Exec(migrations[i]); err != nil {
				_ = db.Close()
				t.Fatalf("apply migration %d: %v", i+1, err)
			}
		}
		if _, err := db.Exec(`PRAGMA user_version=16`); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		now := FormatTime(time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC))
		if _, err := db.Exec(`INSERT INTO projects(id, path, created_at) VALUES(1, '/tmp/proj', ?)`, now); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO runs(id, project_id, job, status, trigger, digest, created_at, started_at, finished_at) VALUES(1, 1, 'old', 'succeeded', 'manual', 'd', ?, ?, ?)`, now, now, now); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}

		ro, err := OpenExisting(dir)
		if err != nil {
			t.Fatalf("OpenExisting v16: %v", err)
		}
		oldRun, err := ro.RunByID(1)
		_ = ro.Close()
		if err != nil {
			t.Fatalf("read v16 run: %v", err)
		}
		if oldRun.ResultPath.Valid || oldRun.ResultStatus.Valid || oldRun.ResultError.Valid {
			t.Fatalf("v16 run unexpectedly has result fields: %+v", oldRun)
		}

		rw, err := Open(dir)
		if err != nil {
			t.Fatalf("Open migrates v16 -> v17: %v", err)
		}
		defer rw.Close()
		var version int
		if err := rw.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			t.Fatal(err)
		}
		if version != len(migrations) {
			t.Fatalf("migrated user_version = %d, want %d", version, len(migrations))
		}
		migrated, err := rw.RunByID(1)
		if err != nil {
			t.Fatalf("read migrated run: %v", err)
		}
		if migrated.ResultPath.Valid || migrated.ResultStatus.Valid || migrated.ResultError.Valid {
			t.Fatalf("migrated prior run unexpectedly has result fields: %+v", migrated)
		}
	})

	t.Run("validates, secures, and rejects untrusted result files without leaking contents", func(t *testing.T) {
		s, project := testStore(t)
		const secret = "TOP_SECRET_TOKEN_987654"

		// Absent file.
		rAbsent := createTestRun(t, s, project, "absent")
		if _, err := s.PrepareResultPath(rAbsent.ID); err != nil {
			t.Fatal(err)
		}
		if rel, status, errMsg := s.FinalizeResult(rAbsent.ID); rel != "" || status != "" || errMsg != "" {
			t.Fatalf("absent result = (%q, %q, %q), want empty", rel, status, errMsg)
		}
		exit := 0
		if err := s.FinishRun(rAbsent.ID, project, "absent", Outcome{Status: "succeeded", FinishedAt: time.Now(), ExitCode: &exit}); err != nil {
			t.Fatal(err)
		}

		// Valid file.
		rValid := createTestRun(t, s, project, "valid")
		validPath, err := s.PrepareResultPath(rValid.ID)
		if err != nil {
			t.Fatal(err)
		}
		validJSON := `{"schema_version":1,"summary":"All checks passed","findings":[{"severity":"warn","title":"Slow test","detail":"took 5s","location":"pkg/foo_test.go:12"}],"artifacts":[{"label":"report","path":"/nonexistent/secret.txt","url":"https://example.com/r/1"}]}`
		if err := os.WriteFile(validPath, []byte(validJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		rel, status, errMsg := s.FinalizeResult(rValid.ID)
		if status != "ok" || errMsg != "" || rel == "" {
			t.Fatalf("valid result = (%q, %q, %q)", rel, status, errMsg)
		}
		info, err := os.Stat(validPath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("result file mode = %v err=%v, want 0600", info, err)
		}
		if err := s.FinishRun(rValid.ID, project, "valid", Outcome{Status: "succeeded", FinishedAt: time.Now(), ExitCode: &exit, ResultPath: rel, ResultStatus: status}); err != nil {
			t.Fatal(err)
		}
		storedValid, err := s.RunByID(rValid.ID)
		if err != nil {
			t.Fatal(err)
		}
		parsed, readErr := s.ReadRunResult(storedValid)
		if readErr != "" || parsed == nil || parsed.Summary != "All checks passed" || len(parsed.Findings) != 1 || len(parsed.Artifacts) != 1 {
			t.Fatalf("ReadRunResult = %+v err=%q", parsed, readErr)
		}

		// Malformed / unknown field / trailing garbage / invalid UTF-8 / oversized / symlink.
		symlinkTarget := filepath.Join(t.TempDir(), "target-secret.json")
		if err := os.WriteFile(symlinkTarget, []byte(`{"schema_version":1,"summary":"`+secret+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			name       string
			setup      func(path string) error
			wantStatus string
		}{
			{
				name:       "malformed json",
				setup:      func(path string) error { return os.WriteFile(path, []byte("not json "+secret), 0o600) },
				wantStatus: "invalid",
			},
			{
				name: "unknown field",
				setup: func(path string) error {
					return os.WriteFile(path, []byte(`{"schema_version":1,"summary":"ok","`+secret+`":true}`), 0o600)
				},
				wantStatus: "invalid",
			},
			{
				name: "trailing garbage",
				setup: func(path string) error {
					return os.WriteFile(path, []byte(`{"schema_version":1,"summary":"ok"} `+secret), 0o600)
				},
				wantStatus: "invalid",
			},
			{
				name: "invalid utf8",
				setup: func(path string) error {
					return os.WriteFile(path, append([]byte(`{"schema_version":1,"summary":"ok`), 0xff, '"', '}'), 0o600)
				},
				wantStatus: "invalid",
			},
			{
				name: "oversized",
				setup: func(path string) error {
					payload := `{"schema_version":1,"summary":"` + secret + strings.Repeat("x", MaxResultBytes) + `"}`
					return os.WriteFile(path, []byte(payload), 0o600)
				},
				wantStatus: "oversized",
			},
			{
				name:       "symlink",
				setup:      func(path string) error { return os.Symlink(symlinkTarget, path) },
				wantStatus: "invalid",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				run := createTestRun(t, s, project, "bad-"+tc.name)
				p, err := s.PrepareResultPath(run.ID)
				if err != nil {
					t.Fatal(err)
				}
				if err := tc.setup(p); err != nil {
					t.Fatal(err)
				}
				gotRel, gotStatus, gotErr := s.FinalizeResult(run.ID)
				if gotRel != "" || gotStatus != tc.wantStatus || gotErr == "" {
					t.Fatalf("FinalizeResult = (%q, %q, %q), want status %q with error", gotRel, gotStatus, gotErr, tc.wantStatus)
				}
				if strings.Contains(gotErr, secret) {
					t.Fatalf("result_error leaked untrusted file content: %q", gotErr)
				}
				if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("untrusted result file was not removed: err=%v", err)
				}
				if err := s.FinishRun(run.ID, project, "bad-"+tc.name, Outcome{Status: "succeeded", FinishedAt: time.Now(), ExitCode: &exit, ResultStatus: gotStatus, ResultError: gotErr}); err != nil {
					t.Fatal(err)
				}
			})
		}
		if _, err := os.Stat(symlinkTarget); err != nil {
			t.Fatalf("symlink target was modified or removed: %v", err)
		}
	})

	t.Run("retention prunes result files past 10 per job and marks pruned runs honestly", func(t *testing.T) {
		s, project := testStore(t)
		exit := 0
		var ids []int64
		var paths []string
		for i := range 12 {
			run := createTestRun(t, s, project, "retain")
			ids = append(ids, run.ID)
			path, err := s.PrepareResultPath(run.ID)
			if err != nil {
				t.Fatal(err)
			}
			paths = append(paths, path)
			outcome := Outcome{Status: "succeeded", FinishedAt: time.Now().Add(time.Duration(i) * time.Second), ExitCode: &exit}
			switch i {
			case 0:
				// Run 0 never wrote a result.
			case 2:
				// Run 2 wrote invalid JSON.
				if err := os.WriteFile(path, []byte(`{bad`), 0o600); err != nil {
					t.Fatal(err)
				}
				outcome.ResultPath, outcome.ResultStatus, outcome.ResultError = s.FinalizeResult(run.ID)
			default:
				if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"schema_version":1,"summary":"run %d"}`, i)), 0o600); err != nil {
					t.Fatal(err)
				}
				outcome.ResultPath, outcome.ResultStatus, outcome.ResultError = s.FinalizeResult(run.ID)
			}
			if err := s.FinishRun(run.ID, project, "retain", outcome); err != nil {
				t.Fatal(err)
			}
		}

		// Run 0 (12th newest, never wrote a result): row preserved, result_status stays NULL.
		r0, err := s.RunByID(ids[0])
		if err != nil || r0.ResultPath.Valid || r0.ResultStatus.Valid {
			t.Fatalf("run 0 (absent) = %+v err=%v", r0, err)
		}
		// Run 1 (11th newest, wrote valid result): row preserved, file deleted, result_status = "pruned".
		r1, err := s.RunByID(ids[1])
		if err != nil || r1.ResultPath.Valid || r1.ResultStatus.String != "pruned" {
			t.Fatalf("run 1 (pruned) = %+v err=%v", r1, err)
		}
		if _, err := os.Stat(paths[1]); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("run 1 result file was not removed: err=%v", err)
		}
		// Run 2 (10th newest, invalid): keeps invalid status.
		r2, err := s.RunByID(ids[2])
		if err != nil || r2.ResultStatus.String != "invalid" || !r2.ResultError.Valid {
			t.Fatalf("run 2 (invalid) = %+v err=%v", r2, err)
		}
		// Runs 3..11 (newest 9 valid): retained on disk with result_status = "ok".
		for i := 3; i < 12; i++ {
			ri, err := s.RunByID(ids[i])
			if err != nil || !ri.ResultPath.Valid || ri.ResultStatus.String != "ok" {
				t.Fatalf("run %d = %+v err=%v", i, ri, err)
			}
			if _, err := os.Stat(paths[i]); err != nil {
				t.Fatalf("run %d result file missing: %v", i, err)
			}
		}
	})
}

func TestWebhookDeliveryReplayAndPruning(t *testing.T) {
	s, _ := testStore(t)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	projectPath := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(projectPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.EnableProject(projectPath, nil, map[string]string{}, now); err != nil {
		t.Fatal(err)
	}
	records, err := s.ProjectRecords()
	if err != nil {
		t.Fatal(err)
	}
	projectID := records[len(records)-1].ID

	// Record initial webhook delivery.
	first, err := s.QueueRun(QueueRunInput{
		ProjectID: projectID, Job: "deploy", Digest: "d", IdempotencyKey: "deliv-old",
		Trigger: "webhook", Now: now, DueAt: now, JobExists: true, JobEnabled: true, Coalesce: true,
	})
	if err != nil || !first.Created {
		t.Fatalf("first webhook queue = %+v err=%v", first, err)
	}
	exit0 := 0
	if _, err := s.RequestCancelRun(first.Run.ID, now); err != nil {
		t.Fatal(err)
	}

	// Prune the original run with 55 newer runs.
	for i := 0; i < 55; i++ {
		now = now.Add(time.Second)
		run, err := s.CreateRun(NewRun{ProjectID: projectID, Job: "deploy", Trigger: "manual", Digest: "d", Now: now})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishRun(run.ID, projectID, "deploy", Outcome{Status: "succeeded", FinishedAt: now, ExitCode: &exit0}); err != nil {
			t.Fatal(err)
		}
	}

	// Replaying deliv-old still returns duplicate without creating a run.
	replay, err := s.QueueRun(QueueRunInput{
		ProjectID: projectID, Job: "deploy", Digest: "d", IdempotencyKey: "deliv-old",
		Trigger: "webhook", Now: now, DueAt: now, JobExists: true, JobEnabled: true, Coalesce: true,
	})
	if err != nil || replay.Created || replay.Reason != "duplicate" {
		t.Fatalf("replayed webhook = %+v err=%v, want created=false reason=duplicate", replay, err)
	}

	// Entries older than 7 days expire and are pruned on subsequent recordings.
	after8Days := now.Add(8 * 24 * time.Hour)
	aged, err := s.QueueRun(QueueRunInput{
		ProjectID: projectID, Job: "deploy", Digest: "d", IdempotencyKey: "deliv-old",
		Trigger: "webhook", Now: after8Days, DueAt: after8Days, JobExists: true, JobEnabled: true, Coalesce: true,
	})
	if err != nil || !aged.Created {
		t.Fatalf("expired delivery after 8 days = %+v err=%v, want created=true", aged, err)
	}

	// Cap per-job webhook_deliveries rows at webhookDeliveryRetentionMax (1000).
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < webhookDeliveryRetentionMax+5; i++ {
		if err := s.recordWebhookDelivery(tx, projectID, "deploy", fmt.Sprintf("bulk-%04d", i), after8Days.Add(time.Duration(i)*time.Millisecond)); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM webhook_deliveries WHERE project_id=? AND job=?`, projectID, "deploy").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != webhookDeliveryRetentionMax {
		t.Fatalf("webhook_deliveries count = %d, want %d", count, webhookDeliveryRetentionMax)
	}
}

func TestReadRunLogRange(t *testing.T) {
	s, project := testStore(t)
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)

	if _, _, err := s.ReadRunLogRange(Run{}, 0, 16); !errors.Is(err, ErrLogUnavailable) {
		t.Fatalf("unset log path err = %v, want ErrLogUnavailable", err)
	}
	if _, _, err := s.ReadRunLogRange(Run{LogPath: sql.NullString{String: "../escape.log", Valid: true}}, 0, 16); err == nil {
		t.Fatal("unsafe log path succeeded, want error")
	}
	if _, _, err := s.ReadRunLogRange(Run{LogPath: sql.NullString{String: "logs/missing.log", Valid: true}}, 0, 16); !errors.Is(err, ErrLogUnavailable) {
		t.Fatalf("missing log file err = %v, want ErrLogUnavailable", err)
	}

	run, err := s.CreateRun(NewRun{ProjectID: project, Job: "range", Trigger: "manual", Digest: "d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	log, err := s.RunLog(project, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("0123456789abcdef")
	if _, err := log.Write(content); err != nil {
		t.Fatal(err)
	}
	if _, _, err := log.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunLog(run.ID, log.Path()); err != nil {
		t.Fatal(err)
	}
	stored, err := s.RunByID(run.ID)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := s.ReadRunLogRange(stored, -1, 4); err == nil {
		t.Fatal("negative offset succeeded, want error")
	}

	// Head slice capped at maxBytes.
	chunk, total, err := s.ReadRunLogRange(stored, 0, 4)
	if err != nil || string(chunk) != "0123" || total != int64(len(content)) {
		t.Fatalf("range(0, 4) = (%q, %d, %v), want (%q, %d, nil)", chunk, total, err, "0123", len(content))
	}
	// Middle slice capped at maxBytes.
	chunk, total, err = s.ReadRunLogRange(stored, 4, 5)
	if err != nil || string(chunk) != "45678" || total != int64(len(content)) {
		t.Fatalf("range(4, 5) = (%q, %d, %v), want (%q, %d, nil)", chunk, total, err, "45678", len(content))
	}
	// Unbounded read from offset to EOF.
	chunk, total, err = s.ReadRunLogRange(stored, 9, -1)
	if err != nil || string(chunk) != "9abcdef" || total != int64(len(content)) {
		t.Fatalf("range(9, -1) = (%q, %d, %v), want (%q, %d, nil)", chunk, total, err, "9abcdef", len(content))
	}
	// At EOF: empty slice and exact totalSize.
	chunk, total, err = s.ReadRunLogRange(stored, int64(len(content)), 16)
	if err != nil || len(chunk) != 0 || total != int64(len(content)) {
		t.Fatalf("range(size, 16) = (%q, %d, %v), want empty slice and size %d", chunk, total, err, len(content))
	}
	// Past EOF: empty slice and exact totalSize.
	chunk, total, err = s.ReadRunLogRange(stored, int64(len(content))+10, 16)
	if err != nil || len(chunk) != 0 || total != int64(len(content)) {
		t.Fatalf("range(size+10, 16) = (%q, %d, %v), want empty slice and size %d", chunk, total, err, len(content))
	}
	// Zero maxBytes: stat-only, empty slice and exact totalSize.
	chunk, total, err = s.ReadRunLogRange(stored, 0, 0)
	if err != nil || len(chunk) != 0 || total != int64(len(content)) {
		t.Fatalf("range(0, 0) = (%q, %d, %v), want empty slice and size %d", chunk, total, err, len(content))
	}
}

func TestQueueRunInputsIdentity(t *testing.T) {
	t.Parallel()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	project, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	projectID, err := s.RegisterProject(project, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnableProject(project, nil, map[string]string{"review": "d1"}, now); err != nil {
		t.Fatal(err)
	}
	queue := func(inputsJSON string, cooldown time.Duration) QueueRunResult {
		t.Helper()
		res, err := s.QueueRun(QueueRunInput{
			ProjectID: projectID, Job: "review", Digest: "d1", RequestedBy: "cli",
			DueAt: now, Now: now, JobExists: true, JobEnabled: true, JobShared: true,
			Coalesce: true, Cooldown: cooldown, InputsJSON: inputsJSON,
		})
		if err != nil {
			t.Fatalf("QueueRun(%s) failed: %v", inputsJSON, err)
		}
		return res
	}
	r1 := queue(`{"pr":"123"}`, 5*time.Minute)
	if !r1.Created || !r1.Run.InputsJSON.Valid || r1.Run.InputsJSON.String != `{"pr":"123"}` {
		t.Fatalf("first run = %+v", r1)
	}
	// Identical inputs hit cooldown (and without cooldown, coalesce).
	r1Dup := queue(`{"pr":"123"}`, 5*time.Minute)
	if r1Dup.Created || r1Dup.Reason != "cooldown" || r1Dup.Run.ID != r1.Run.ID {
		t.Fatalf("identical cooldown = %+v", r1Dup)
	}
	r1Merge := queue(`{"pr":"123"}`, 0)
	if r1Merge.Created || r1Merge.Reason != "queued" || r1Merge.Run.ID != r1.Run.ID {
		t.Fatalf("identical merge = %+v", r1Merge)
	}
	// Distinct inputs neither collide on cooldown nor coalesce under requests: merge.
	r2 := queue(`{"pr":"456"}`, 5*time.Minute)
	if !r2.Created || r2.Run.ID == r1.Run.ID || r2.Run.InputsJSON.String != `{"pr":"456"}` {
		t.Fatalf("distinct inputs run = %+v", r2)
	}
}

func TestRunsIndexesAndMigration(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, databaseName)
	legacy, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	priorVersion := len(migrations) - 1
	for i := 0; i < priorVersion; i++ {
		if _, err := legacy.Exec(migrations[i]); err != nil {
			legacy.Close()
			t.Fatalf("legacy migration %d: %v", i+1, err)
		}
		if _, err := legacy.Exec(fmt.Sprintf("PRAGMA user_version=%d", i+1)); err != nil {
			legacy.Close()
			t.Fatal(err)
		}
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open migrated store: %v", err)
	}
	defer s.Close()

	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != len(migrations) {
		t.Fatalf("user_version = %d err = %v, want %d", version, err, len(migrations))
	}

	explain := func(query string, args ...any) string {
		t.Helper()
		rows, err := s.db.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN %q: %v", query, err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(details, "; ")
	}

	activePlan := explain(`SELECT id FROM runs WHERE status IN ('queued','running')`)
	if !strings.Contains(activePlan, "runs_active") {
		t.Fatalf("active runs query plan = %q, want runs_active index", activePlan)
	}
	projectPlan := explain(`SELECT id FROM runs WHERE project_id=? ORDER BY id DESC`, 1)
	if !strings.Contains(projectPlan, "runs_by_project") {
		t.Fatalf("project runs query plan = %q, want runs_by_project index", projectPlan)
	}
}

func TestPurgeTemporaryJobsSkipsEmptyWriteTransaction(t *testing.T) {
	s, projectID := testStore(t)
	observer, err := OpenExisting(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()

	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	before, err := observer.DataVersion()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeTemporaryJobs(now); err != nil {
		t.Fatal(err)
	}
	after, err := observer.DataVersion()
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("empty PurgeTemporaryJobs bumped data_version from %d to %d", before, after)
	}

	// Active temporary job that has not ended yet must also skip write tx.
	_, created, err := s.CreateTemporaryJob(TemporaryJob{
		ProjectID: projectID, Name: "watch", Definition: []byte(`{}`), Digest: "d",
		Until: now.Add(time.Hour), CreatedAt: now, RequestedBy: "cli",
	}, now)
	if err != nil || !created {
		t.Fatalf("CreateTemporaryJob: created=%v err=%v", created, err)
	}
	before, err = observer.DataVersion()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeTemporaryJobs(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	after, err = observer.DataVersion()
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("non-expired PurgeTemporaryJobs bumped data_version from %d to %d", before, after)
	}

	// Once until_at is reached, PurgeTemporaryJobs must record ended_at.
	if err := s.PurgeTemporaryJobs(now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	after, err = observer.DataVersion()
	if err != nil {
		t.Fatal(err)
	}
	if after == before {
		t.Fatalf("expired PurgeTemporaryJobs did not commit write (data_version stayed %d)", after)
	}
}

func TestScheduleTickSkipsIdleWriteTransaction(t *testing.T) {
	s, _ := testStore(t)
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	if err := s.SetScheduler(SchedulerRecord{
		PID: 1, StartIdentity: "test", StartedAt: FormatTime(now), HeartbeatAt: FormatTime(now),
	}); err != nil {
		t.Fatal(err)
	}
	observer, err := OpenExisting(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()

	before, err := observer.DataVersion()
	if err != nil {
		t.Fatal(err)
	}
	noopPlan := func(SchedulerSnapshot) (SchedulerPlan, error) { return SchedulerPlan{}, nil }
	noopDispatch := func(SchedulerSnapshot) (DispatchPlan, error) { return DispatchPlan{}, nil }

	for _, offset := range []time.Duration{time.Second, 2 * time.Second} {
		if _, err := s.ScheduleTick(now.Add(offset), 1, "test", noopPlan, noopDispatch); err != nil {
			t.Fatalf("idle tick +%s: %v", offset, err)
		}
		after, err := observer.DataVersion()
		if err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Fatalf("idle tick +%s bumped data_version from %d to %d", offset, before, after)
		}
	}

	// At HeartbeatInterval, heartbeat_at must be written.
	if _, err := s.ScheduleTick(now.Add(HeartbeatInterval), 1, "test", noopPlan, noopDispatch); err != nil {
		t.Fatalf("heartbeat tick: %v", err)
	}
	after, err := observer.DataVersion()
	if err != nil {
		t.Fatal(err)
	}
	if after == before {
		t.Fatalf("heartbeat tick at +%s did not update data_version", HeartbeatInterval)
	}
	rec, ok, err := s.SchedulerInfo()
	if err != nil || !ok || rec.HeartbeatAt != FormatTime(now.Add(HeartbeatInterval)) {
		t.Fatalf("SchedulerInfo = %+v ok=%v err=%v", rec, ok, err)
	}
}

func TestSchedulerDrainMigrationAndOwnership(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Seed a prior-version (v20) database before drain_requested_at existed.
	raw, err := sql.Open("sqlite", filepath.Join(dir, databaseName))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if _, err := raw.Exec(migrations[i]); err != nil {
			_ = raw.Close()
			t.Fatalf("seed migration %d: %v", i+1, err)
		}
	}
	if _, err := raw.Exec("PRAGMA user_version=20"); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	if _, err := raw.Exec(`INSERT INTO scheduler(id, pid, start_identity, version, started_at, heartbeat_at, build_commit) VALUES(1, 4242, 'ident-a', '1.0.0', ?, ?, 'abc')`, FormatTime(now), FormatTime(now)); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	// Read-only open on v18 must succeed and report empty DrainRequestedAt.
	ro, err := OpenExisting(dir)
	if err != nil {
		t.Fatalf("OpenExisting v18: %v", err)
	}
	info, exists, err := ro.SchedulerInfo()
	if err != nil || !exists || info.PID != 4242 || info.DrainRequestedAt != "" {
		_ = ro.Close()
		t.Fatalf("v18 SchedulerInfo = (%+v, %v, %v)", info, exists, err)
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}

	// Writable open migrates cleanly to v19.
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open migrate to v19: %v", err)
	}
	defer s.Close()

	// Wrong PID or identity must not update drain_requested_at.
	if ok, err := s.RequestSchedulerDrain(9999, "ident-a", now); err != nil || ok {
		t.Fatalf("wrong pid RequestSchedulerDrain = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := s.RequestSchedulerDrain(4242, "ident-b", now); err != nil || ok {
		t.Fatalf("wrong identity RequestSchedulerDrain = (%v, %v), want (false, nil)", ok, err)
	}
	info, exists, err = s.SchedulerInfo()
	if err != nil || !exists || info.DrainRequestedAt != "" {
		t.Fatalf("after mismatched drain requests: (%+v, %v, %v)", info, exists, err)
	}

	// Matching (pid, start_identity) sets drain_requested_at.
	drainAt := now.Add(5 * time.Second)
	if ok, err := s.RequestSchedulerDrain(4242, "ident-a", drainAt); err != nil || !ok {
		t.Fatalf("matching RequestSchedulerDrain = (%v, %v), want (true, nil)", ok, err)
	}
	info, exists, err = s.SchedulerInfo()
	if err != nil || !exists || info.DrainRequestedAt != FormatTime(drainAt) {
		t.Fatalf("after matching drain request: (%+v, %v, %v), want %q", info, exists, err, FormatTime(drainAt))
	}

	// Wrong (pid, start_identity) must not clear drain_requested_at.
	if err := s.ClearSchedulerDrain(9999, "ident-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearSchedulerDrain(4242, "ident-b"); err != nil {
		t.Fatal(err)
	}
	info, _, err = s.SchedulerInfo()
	if err != nil || info.DrainRequestedAt != FormatTime(drainAt) {
		t.Fatalf("after mismatched clear: %+v err=%v", info, err)
	}

	// Matching (pid, start_identity) clears drain_requested_at.
	if err := s.ClearSchedulerDrain(4242, "ident-a"); err != nil {
		t.Fatal(err)
	}
	info, _, err = s.SchedulerInfo()
	if err != nil || info.DrainRequestedAt != "" {
		t.Fatalf("after matching clear: %+v err=%v", info, err)
	}

	// SetScheduler clears any prior drain_requested_at when a fresh scheduler claims ownership.
	if ok, err := s.RequestSchedulerDrain(4242, "ident-a", drainAt); err != nil || !ok {
		t.Fatalf("re-request drain = (%v, %v)", ok, err)
	}
	if err := s.SetScheduler(SchedulerRecord{PID: 5000, StartIdentity: "ident-new", Version: "1.0.1", Commit: "def", StartedAt: FormatTime(drainAt), HeartbeatAt: FormatTime(drainAt)}); err != nil {
		t.Fatal(err)
	}
	info, _, err = s.SchedulerInfo()
	if err != nil || info.PID != 5000 || info.DrainRequestedAt != "" {
		t.Fatalf("after SetScheduler: %+v err=%v", info, err)
	}
}

// Migrating an existing v21 database with an already-queued run must preserve
// NULL expires_at so the planner keeps the legacy one-hour expiry rule.
func TestRunExpiryMigrationKeepsLegacyOneHourRule(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", filepath.Join(dir, databaseName))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 21; i++ {
		if _, err := raw.Exec(migrations[i]); err != nil {
			_ = raw.Close()
			t.Fatalf("seed migration %d: %v", i+1, err)
		}
	}
	if _, err := raw.Exec("PRAGMA user_version=21"); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	due := now.Add(time.Hour)
	if _, err := raw.Exec(`INSERT INTO projects(id, path, created_at, enabled, enabled_at) VALUES(1, '/legacy', ?, 1, ?)`, FormatTime(now), FormatTime(now)); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO runs(project_id, job, status, trigger, digest, scheduled_at, due_at, created_at, requested_by) VALUES(1, 'a', 'queued', 'queued', 'd', ?, ?, ?, 'cli')`, FormatTime(due), FormatTime(due), FormatTime(now)); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	// Read-only open on v21 succeeds and reads NULL expires_at.
	ro, err := OpenExisting(dir)
	if err != nil {
		t.Fatalf("OpenExisting v21: %v", err)
	}
	run, err := ro.RunByID(1)
	_ = ro.Close()
	if err != nil || run.Status != "queued" || run.ExpiresAt.Valid {
		t.Fatalf("v21 RunByID = (%+v, %v), want queued with NULL ExpiresAt", run, err)
	}

	// Writable open migrates cleanly to v22 and preserves NULL expires_at on the legacy row.
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open migrate to v22: %v", err)
	}
	defer s.Close()
	snap, err := s.ReadSchedulerSnapshot(now)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Runs) != 1 || snap.Runs[0].ID != 1 || snap.Runs[0].ExpiresAt.Valid {
		t.Fatalf("migrated snapshot runs = %+v, want legacy run with NULL ExpiresAt (1h rule)", snap.Runs)
	}
}

// Migrating a v22 database with a recurring temporary job must preserve it
// unchanged; concurrent one-time creations for one name must serialize to one
// definition and one queued run; cancelling by run ID must end the definition.
func TestOneTimeJobMigrationConcurrencyAndCancelByID(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", filepath.Join(dir, databaseName))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 22; i++ {
		if _, err := raw.Exec(migrations[i]); err != nil {
			_ = raw.Close()
			t.Fatalf("seed migration %d: %v", i+1, err)
		}
	}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	until := now.Add(2 * time.Hour)
	projectPath := "/tmp/one-time-project"
	if _, err := raw.Exec(`INSERT INTO projects(id, path, created_at, enabled, enabled_at) VALUES(1, ?, ?, 1, ?)`, projectPath, FormatTime(now), FormatTime(now)); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	def := []byte("jobs:\n  rec:\n    schedule: every 1h\n    until: " + until.Format(time.RFC3339) + "\n    run: ['true']\n")
	if _, err := raw.Exec(`INSERT INTO temporary_jobs(project_id, name, definition, digest, until_at, created_at, requested_by, request_key, ended_at) VALUES(1, 'rec', ?, 'dig-rec', ?, ?, 'cli', 'k-rec', NULL)`, def, FormatTime(until), FormatTime(now)); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if _, err := raw.Exec("PRAGMA user_version=22"); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open migrate to v23: %v", err)
	}
	defer s.Close()

	// Existing recurring temporary job reads back unchanged and ends at its until.
	rows, err := s.TemporaryJobs(projectPath, now.Add(time.Hour))
	if err != nil || len(rows) != 1 || rows[0].Name != "rec" || rows[0].IsOnce() || !rows[0].Until.Equal(until) || rows[0].EndedAt != nil {
		t.Fatalf("before until: rows=%+v err=%v", rows, err)
	}
	rows, err = s.TemporaryJobs(projectPath, until)
	if err != nil || len(rows) != 1 || rows[0].EndedAt == nil || !rows[0].EndedAt.Equal(until) {
		t.Fatalf("at until: rows=%+v err=%v", rows, err)
	}

	// 10 concurrent one-time creations with distinct keys leave one definition and one queued run.
	due := now.Add(8 * 24 * time.Hour)
	onceDef := []byte("jobs:\n  ping:\n    run: ['true']\n")
	var wg sync.WaitGroup
	var mu sync.Mutex
	createdCount, existsCount := 0, 0
	var createdRunID int64
	for i := range 10 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			job := TemporaryJob{ProjectID: 1, Name: "ping", Definition: onceDef, Digest: "dig-ping", CreatedAt: now, RequestedBy: "cli", Key: fmt.Sprintf("k-%d", idx)}
			runIn := QueueRunInput{ProjectID: 1, Job: "ping", Digest: "dig-ping", RequestedBy: "cli", Trigger: "queued", DueAt: due, Now: now, NeverExpires: true}
			got, created, _, err := s.CreateOneTimeJob(job, runIn, now)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil && created:
				createdCount++
				if got.OnceRunID != nil {
					createdRunID = *got.OnceRunID
				}
			case errors.Is(err, ErrJobExists):
				existsCount++
			default:
				t.Errorf("worker %d unexpected result: created=%v err=%v", idx, created, err)
			}
		}(i)
	}
	wg.Wait()
	if createdCount != 1 || existsCount != 9 || createdRunID == 0 {
		t.Fatalf("concurrent create: created=%d exists=%d runID=%d", createdCount, existsCount, createdRunID)
	}
	runs, err := s.RunsForProject(projectPath, "ping", 20)
	if err != nil || len(runs) != 1 || runs[0].ID != createdRunID || runs[0].Status != "queued" {
		t.Fatalf("runs after concurrent create: %+v err=%v", runs, err)
	}

	// Cancelling the run by ID immediately makes the one-time job read as ended.
	cancelAt := now.Add(5 * time.Minute)
	if _, err := s.RequestCancelRun(createdRunID, cancelAt); err != nil {
		t.Fatalf("RequestCancelRun: %v", err)
	}
	rows, err = s.TemporaryJobs(projectPath, cancelAt)
	if err != nil {
		t.Fatal(err)
	}
	var found *TemporaryJob
	for i := range rows {
		if rows[i].Name == "ping" {
			found = &rows[i]
		}
	}
	if found == nil || !found.IsOnce() || found.EndedAt == nil || !found.EndedAt.Equal(cancelAt) {
		t.Fatalf("after cancel by ID: %+v", found)
	}
}

// CheckSchemaVersion must detect an in-place PRAGMA user_version bump made by
// another connection on an already-open Store.
func TestCheckSchemaVersionDetectsRuntimeBump(t *testing.T) {
	stateDir := t.TempDir()
	s, err := Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.CheckSchemaVersion(); err != nil {
		t.Fatalf("CheckSchemaVersion on current schema = %v, want nil", err)
	}

	other, err := sql.Open("sqlite", filepath.Join(stateDir, databaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	bumped := len(migrations) + 1
	if _, err := other.Exec(fmt.Sprintf("PRAGMA user_version=%d", bumped)); err != nil {
		t.Fatalf("bump user_version: %v", err)
	}

	err = s.CheckSchemaVersion()
	var newer *StateTooNewError
	if !errors.As(err, &newer) || newer.Version != bumped {
		t.Fatalf("CheckSchemaVersion after bump = %v, want *StateTooNewError{Version:%d}", err, bumped)
	}
}
