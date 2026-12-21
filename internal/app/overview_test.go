package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/schedule"
	"github.com/brettinternet/noon/internal/store"
)

func upcomingFor(t *testing.T, id int64, name string, schedules map[string]string, now time.Time) []UpcomingRun {
	t.Helper()
	cfg := config.Config{Project: "/projects/" + name, Timezone: "UTC", Jobs: map[string]config.Job{}}
	for job, text := range schedules {
		parsed, err := schedule.Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Jobs[job] = config.Job{Schedule: &parsed, Enabled: true}
	}
	view, err := inspectConfig(cfg, now)
	if err != nil {
		t.Fatal(err)
	}
	return upcomingDay(OverviewProject{ID: id, Name: name, Path: cfg.Project, Timezone: "UTC"}, view.Jobs, now)
}

// A frequent job must not crowd every other start out of the capped list.
func TestUpcomingDayCollapsesFrequentJobsAndCaps(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 30, 0, time.UTC)
	rows := upcomingFor(t, 1, "alpha", map[string]string{"tick": "every 1m", "hourly": "every 1h"}, now)
	var ticks, hourly int
	var last time.Time
	for _, row := range rows {
		switch row.Job {
		case "tick":
			ticks++
			if row.Every != "every 1m" || row.At.After(now.Add(time.Minute)) {
				t.Fatalf("collapsed row = %+v", row)
			}
		case "hourly":
			hourly++
			if row.Every != "" || !last.IsZero() && row.At.Sub(last) != time.Hour {
				t.Fatalf("hourly row collapsed or skipped: %+v after %s", row, last)
			}
			last = row.At
		}
	}
	if ticks != 1 || hourly < 23 {
		t.Fatalf("rows: %d tick, %d hourly; want 1 and one per hour", ticks, hourly)
	}

	// Three projects of hourly jobs exceed the cap; the first 50 starts survive in time order.
	for i, name := range []string{"beta", "gamma"} {
		rows = append(rows, upcomingFor(t, int64(i+2), name, map[string]string{"hourly": "every 1h"}, now)...)
	}
	sorted := sortUpcoming(rows)
	if len(sorted) != upcomingLimit {
		t.Fatalf("len = %d, want %d", len(sorted), upcomingLimit)
	}
	projects := map[string]bool{}
	for i, row := range sorted {
		projects[row.Project] = true
		if i > 0 && row.At.Before(sorted[i-1].At) {
			t.Fatalf("row %d at %s precedes row %d at %s", i, row.At, i-1, sorted[i-1].At)
		}
	}
	if len(projects) != 3 {
		t.Fatalf("capped rows span %v, want all three projects", projects)
	}
}

// Overview failing jobs must match Job.Failing(), Dashboard, and ProjectStatuses.
func TestOverviewFailingMatchesJobFailingSemantics(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	stateDir := filepath.Join(root, "state")
	userConfigDir := filepath.Join(root, "user-config")
	projectDir := filepath.Join(root, "proj")
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := `version: 1
timezone: UTC
jobs:
  interrupted-only:
    run: "true"
  paused-fail:
    run: "false"
  disabled-fail:
    enabled: false
    run: "false"
  ended-fail:
    until: "2026-11-24T11:00:00Z"
    run: "false"
  after-noop:
    run: "false"
  after-cancelled:
    run: "false"
`
	if err := os.WriteFile(filepath.Join(projectDir, "noon.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	input := config.Input{CWD: projectDir, UserConfigDir: userConfigDir, StateDirDefault: stateDir}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Enable(cfg, now); err != nil {
		t.Fatal(err)
	}
	if _, err := PauseJobs(stateDir, projectDir, []string{"paused-fail"}, store.PauseWindow{}, "cli", now); err != nil {
		t.Fatal(err)
	}

	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	records, err := state.ProjectRecords()
	if err != nil {
		t.Fatal(err)
	}
	var projectID int64
	for _, record := range records {
		if record.Path == projectDir {
			projectID = record.ID
		}
	}
	if projectID == 0 {
		t.Fatalf("project %q not found in records", projectDir)
	}
	insertRun := func(job, status string, at time.Time) int64 {
		t.Helper()
		run, err := state.CreateRun(store.NewRun{
			ProjectID: projectID,
			Job:       job,
			Trigger:   "manual",
			Digest:    cfg.Jobs[job].Digest,
			Now:       at,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := state.FinishRun(run.ID, projectID, job, store.Outcome{Status: status, FinishedAt: at.Add(time.Second)}); err != nil {
			t.Fatal(err)
		}
		return run.ID
	}

	// (1) interrupted latest run must not make a job failing.
	insertRun("interrupted-only", "interrupted", now.Add(-10*time.Minute))
	// (2) paused, disabled, and ended jobs with failed runs must not appear in Overview.Failing.
	insertRun("paused-fail", "failed", now.Add(-9*time.Minute))
	insertRun("disabled-fail", "failed", now.Add(-8*time.Minute))
	insertRun("ended-fail", "failed", now.Add(-7*time.Minute))
	// (3) active jobs with failed followed by noop or cancelled must appear, linking to the failed run.
	noopFailID := insertRun("after-noop", "failed", now.Add(-6*time.Minute))
	insertRun("after-noop", "noop", now.Add(-5*time.Minute))
	cancelFailID := insertRun("after-cancelled", "failed", now.Add(-4*time.Minute))
	insertRun("after-cancelled", "cancelled", now.Add(-3*time.Minute))

	overview, err := Overview(input, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(overview.Failing) != 2 {
		t.Fatalf("overview.Failing = %+v, want 2 jobs (after-cancelled, after-noop)", overview.Failing)
	}
	if overview.Failing[0].Job != "after-cancelled" || overview.Failing[0].Run.ID != cancelFailID || overview.Failing[0].Run.Status != "failed" {
		t.Fatalf("Failing[0] = %+v, want after-cancelled run #%d failed", overview.Failing[0], cancelFailID)
	}
	if overview.Failing[1].Job != "after-noop" || overview.Failing[1].Run.ID != noopFailID || overview.Failing[1].Run.Status != "failed" {
		t.Fatalf("Failing[1] = %+v, want after-noop run #%d failed", overview.Failing[1], noopFailID)
	}
	if len(overview.Projects) != 1 || overview.Projects[0].State != "failing" {
		t.Fatalf("overview.Projects = %+v, want 1 failing project", overview.Projects)
	}

	// Must match Dashboard and ProjectStatuses.
	dash, err := Dashboard(input, now)
	if err != nil {
		t.Fatal(err)
	}
	var dashFailing []string
	for _, job := range dash.Jobs {
		if job.Failing() {
			dashFailing = append(dashFailing, job.Name)
		}
	}
	if len(dashFailing) != 2 || dashFailing[0] != "after-cancelled" || dashFailing[1] != "after-noop" {
		t.Fatalf("Dashboard failing jobs = %v, want [after-cancelled after-noop]", dashFailing)
	}
	statuses, err := ProjectStatuses(input, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses.Projects) != 1 || statuses.Projects[0].State != "failing" {
		t.Fatalf("ProjectStatuses = %+v, want 1 failing project", statuses.Projects)
	}
	count, err := FailingCount(input, now)
	if err != nil {
		t.Fatal(err)
	}
	if count != len(overview.Failing) {
		t.Fatalf("FailingCount = %d, want %d (len(overview.Failing))", count, len(overview.Failing))
	}
}

func TestEnabledProjectIsolatesFromOtherProjects(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	stateDir := filepath.Join(root, "state")
	userConfigDir := filepath.Join(root, "user-config")
	writeProject := func(name, manifest string) (string, config.Config) {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "noon.yaml"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(config.Input{CWD: dir, UserConfigDir: userConfigDir, StateDirDefault: stateDir})
		if err != nil {
			t.Fatal(err)
		}
		return dir, cfg
	}

	goodDir, goodCfg := writeProject("good", "version: 1\ntimezone: UTC\njobs:\n  ok:\n    run: \"true\"\n")
	brokenDir, brokenCfg := writeProject("broken", "version: 1\ntimezone: UTC\njobs:\n  bad:\n    run: \"true\"\n")
	missingDir, missingCfg := writeProject("missing", "version: 1\ntimezone: UTC\njobs:\n  gone:\n    run: \"true\"\n")
	disabledDir, disabledCfg := writeProject("disabled", "version: 1\ntimezone: UTC\njobs:\n  off:\n    run: \"true\"\n")

	for _, cfg := range []config.Config{goodCfg, brokenCfg, missingCfg, disabledCfg} {
		if _, _, err := Enable(cfg, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Disable(disabledCfg, now); err != nil {
		t.Fatal(err)
	}
	// Break the unrelated project's config and remove the missing project's directory.
	if err := os.WriteFile(filepath.Join(brokenDir, "noon.yaml"), []byte(":::not-valid-yaml\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(missingDir); err != nil {
		t.Fatal(err)
	}

	state, err := store.OpenExisting(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	records, err := state.ProjectRecords()
	_ = state.Close()
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for _, r := range records {
		ids[r.Path] = r.ID
	}

	baseInput := config.Input{CWD: goodDir, UserConfigDir: userConfigDir, StateDirDefault: stateDir}
	goodView, err := EnabledProject(baseInput, ids[goodDir], "", nil, 10, now)
	if err != nil {
		t.Fatalf("EnabledProject(good) failed: %v", err)
	}
	if goodView.Project.State != "ok" || len(goodView.Dashboard.Jobs) != 1 || goodView.Dashboard.Jobs[0].Name != "ok" {
		t.Fatalf("goodView = %+v", goodView)
	}

	brokenView, err := EnabledProject(baseInput, ids[brokenDir], "", nil, 10, now)
	if err != nil {
		t.Fatalf("EnabledProject(broken) failed: %v", err)
	}
	if brokenView.Project.State != "config_error" || brokenView.Project.ConfigError == "" {
		t.Fatalf("brokenView = %+v, want config_error", brokenView)
	}

	missingView, err := EnabledProject(baseInput, ids[missingDir], "", nil, 10, now)
	if err != nil {
		t.Fatalf("EnabledProject(missing) failed: %v", err)
	}
	if missingView.Project.State != "missing" {
		t.Fatalf("missingView = %+v, want missing", missingView)
	}

	for _, id := range []int64{ids[disabledDir], 999999} {
		if _, err := EnabledProject(baseInput, id, "", nil, 10, now); err == nil {
			t.Fatalf("EnabledProject(%d) succeeded, want not_found", id)
		}
	}

	if count, err := FailingCount(baseInput, now); err != nil || count != 0 {
		t.Fatalf("FailingCount = (%d, %v), want (0, nil)", count, err)
	}
}

func TestReadPathsDoNotCreateMissingDatabase(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	stateDir := filepath.Join(root, "missing-state")
	userConfigDir := filepath.Join(root, "user-config")
	projectDir := filepath.Join(root, "proj")
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "noon.yaml"), []byte("version: 1\ntimezone: UTC\njobs:\n  ok:\n    run: \"true\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := config.Input{CWD: projectDir, UserConfigDir: userConfigDir, StateDirDefault: stateDir}

	dash, err := Dashboard(input, now)
	if err != nil {
		t.Fatalf("Dashboard: %v", err)
	}
	if len(dash.Jobs) != 1 || dash.Jobs[0].Name != "ok" {
		t.Fatalf("Dashboard jobs = %+v", dash.Jobs)
	}
	overview, err := Overview(input, now)
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	if len(overview.Projects) != 0 || len(overview.Failing) != 0 {
		t.Fatalf("Overview = %+v, want empty", overview)
	}
	statuses, err := ProjectStatuses(input, now)
	if err != nil {
		t.Fatalf("ProjectStatuses: %v", err)
	}
	if len(statuses.Projects) != 0 {
		t.Fatalf("ProjectStatuses = %+v, want empty", statuses)
	}
	count, err := FailingCount(input, now)
	if err != nil || count != 0 {
		t.Fatalf("FailingCount = (%d, %v), want (0, nil)", count, err)
	}
	if _, err := EnabledProject(input, 1, "", nil, 10, now); err == nil {
		t.Fatal("EnabledProject succeeded with missing DB, want not_found")
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("stateDir %s exists (err=%v), read paths must not create state", stateDir, err)
	}
}

// Pending one-time jobs across projects must exclude ended ones, flag paused
// ones, and order by run time, then project, then job.
func TestPendingOnceJobsAcrossProjects(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	stateDir := filepath.Join(root, "state")
	userConfigDir := filepath.Join(root, "user-config")

	makeProject := func(name string) (string, config.Config) {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "noon.yaml"), []byte("version: 1\ntimezone: UTC\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(config.Input{CWD: dir, UserConfigDir: userConfigDir, StateDirDefault: stateDir})
		if err != nil {
			t.Fatal(err)
		}
		return dir, cfg
	}

	alphaDir, alphaCfg := makeProject("alpha")
	betaDir, betaCfg := makeProject("beta")

	t1 := now.Add(2 * time.Hour)
	t2 := now.Add(5 * time.Hour)
	t3 := now.Add(8 * 24 * time.Hour)

	// Same time t2 across projects and within alpha to verify tie-breaking: time -> project -> job.
	if _, err := AddOneTimeJob(betaCfg, config.Job{Name: "first", Run: "echo hi", Enabled: true, Timeout: "1h"}, "", t1, now, "30m"); err != nil {
		t.Fatal(err)
	}
	if _, err := AddOneTimeJob(betaCfg, config.Job{Name: "tie-b", Run: []string{"true"}, Enabled: true, Timeout: "1h"}, "", t2, now); err != nil {
		t.Fatal(err)
	}
	if _, err := AddOneTimeJob(alphaCfg, config.Job{Name: "tie-z", Run: "true", Enabled: true, Timeout: "1h"}, "", t2, now); err != nil {
		t.Fatal(err)
	}
	if _, err := AddOneTimeJob(alphaCfg, config.Job{Name: "tie-a", Run: "true", Enabled: true, Timeout: "1h"}, "", t2, now); err != nil {
		t.Fatal(err)
	}
	if _, err := AddOneTimeJob(alphaCfg, config.Job{Name: "later", Run: "true", Enabled: true, Timeout: "1h"}, "", t3, now); err != nil {
		t.Fatal(err)
	}
	ended, err := AddOneTimeJob(betaCfg, config.Job{Name: "ended", Run: "true", Enabled: true, Timeout: "1h"}, "", now.Add(time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Cancel(stateDir, betaDir, &ended.Job.Once.RunID, "", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := PauseJobs(stateDir, alphaDir, []string{"tie-z"}, store.PauseWindow{}, "cli", now); err != nil {
		t.Fatal(err)
	}

	input := config.Input{CWD: alphaDir, UserConfigDir: userConfigDir, StateDirDefault: stateDir}
	overview, err := Overview(input, now)
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	statuses, err := ProjectStatuses(input, now)
	if err != nil {
		t.Fatalf("ProjectStatuses: %v", err)
	}

	type wantRow struct {
		project string
		job     string
		at      time.Time
		paused  bool
		command string
		hasExp  bool
	}
	want := []wantRow{
		{project: "beta", job: "first", at: t1, paused: false, command: "echo hi", hasExp: true},
		{project: "alpha", job: "tie-a", at: t2, paused: false, command: "true"},
		{project: "alpha", job: "tie-z", at: t2, paused: true, command: "true"},
		{project: "beta", job: "tie-b", at: t2, paused: false, command: `"true"`},
		{project: "alpha", job: "later", at: t3, paused: false, command: "true"},
	}

	for label, got := range map[string][]PendingOnce{"Overview": overview.Once, "ProjectStatuses": statuses.Once} {
		if len(got) != len(want) {
			t.Fatalf("%s.Once len = %d (%+v), want %d", label, len(got), got, len(want))
		}
		for i, w := range want {
			row := got[i]
			if row.ProjectID <= 0 || row.Project != w.project || row.Job != w.job || !row.At.Equal(w.at) || row.Paused != w.paused || row.Command != w.command || (row.ExpiresAt != nil) != w.hasExp {
				t.Fatalf("%s.Once[%d] = %+v, want %+v", label, i, row, w)
			}
		}
	}
}

func TestIncompleteAttentionAndOneTimeFailing(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 24, 13, 35, 0, 0, time.UTC)
	stateDir := filepath.Join(root, "state")
	userConfigDir := filepath.Join(root, "user-config")
	projectDir := filepath.Join(root, "proj")
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := `version: 1
timezone: UTC
jobs:
  exp:
    schedule: every 1h
    run: "true"
  intr:
    schedule: every 1h
    run: "true"
  cleared:
    schedule: every 1h
    run: "true"
  ignored:
    schedule: every 1h
    run: "true"
  paused-exp:
    schedule: every 1h
    run: "true"
  disabled-exp:
    schedule: every 1h
    enabled: false
    run: "true"
`
	if err := os.WriteFile(filepath.Join(projectDir, "noon.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	input := config.Input{CWD: projectDir, UserConfigDir: userConfigDir, StateDirDefault: stateDir}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Enable(cfg, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := PauseJobs(stateDir, projectDir, []string{"paused-exp"}, store.PauseWindow{}, "cli", now.Add(-90*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Add two retained one-time jobs (one failed, one expired) and one ended recurring temporary job.
	onceFail, err := AddOneTimeJob(cfg, config.Job{
		Name: "once-fail", Run: "false", Enabled: true,
	}, "", now.Add(-20*time.Minute), now.Add(-30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	onceExp, err := AddOneTimeJob(cfg, config.Job{
		Name: "once-exp", Run: "true", Enabled: true,
	}, "", now.Add(-15*time.Minute), now.Add(-30*time.Minute), "10m")
	if err != nil {
		t.Fatal(err)
	}
	endedUntil := now.Add(-10 * time.Minute)
	if _, err := AddTemporaryJob(cfg, config.Job{
		Name: "ended-temp", ScheduleExpression: "every 1h", Until: &endedUntil, Run: "false", Enabled: true,
	}, "", nil, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	projectID, err := state.RegisterProject(projectDir, now)
	if err != nil {
		t.Fatal(err)
	}
	addRun := func(job, trigger, status string, at time.Time) int64 {
		t.Helper()
		run, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: job, Trigger: trigger, Digest: cfg.Jobs[job].Digest, Now: at})
		if err != nil {
			t.Fatal(err)
		}
		if err := state.FinishRun(run.ID, projectID, job, store.Outcome{Status: status, FinishedAt: at.Add(time.Second)}); err != nil {
			t.Fatal(err)
		}
		return run.ID
	}

	// exp: expired followed by missed, cancelled, skipped, noop -> stays incomplete "expired".
	expID := addRun("exp", "schedule", "expired", now.Add(-10*time.Minute))
	addRun("exp", "schedule", "missed", now.Add(-9*time.Minute))
	addRun("exp", "schedule", "cancelled", now.Add(-8*time.Minute))
	addRun("exp", "schedule", "skipped", now.Add(-7*time.Minute))
	addRun("exp", "schedule", "noop", now.Add(-6*time.Minute))

	// intr: background interrupted -> incomplete "interrupted".
	addRun("intr", "schedule", "interrupted", now.Add(-5*time.Minute))

	// cleared: expired then succeeded -> cleared.
	addRun("cleared", "schedule", "expired", now.Add(-10*time.Minute))
	addRun("cleared", "schedule", "succeeded", now.Add(-4*time.Minute))

	// ignored: missed, cancelled, skipped, noop alone never set incomplete.
	addRun("ignored", "schedule", "missed", now.Add(-9*time.Minute))
	addRun("ignored", "schedule", "cancelled", now.Add(-8*time.Minute))
	addRun("ignored", "schedule", "skipped", now.Add(-7*time.Minute))
	addRun("ignored", "schedule", "noop", now.Add(-6*time.Minute))

	// paused-exp & disabled-exp: incomplete set, but Failing() is false due to gates.
	addRun("paused-exp", "schedule", "expired", now.Add(-5*time.Minute))
	addRun("disabled-exp", "schedule", "expired", now.Add(-5*time.Minute))

	// Finish the two one-time jobs (failed and expired) and the ended recurring temporary job (failed).
	if err := state.FinishRun(onceFail.Job.Once.RunID, projectID, "once-fail", store.Outcome{Status: "failed", FinishedAt: now.Add(-19 * time.Minute)}); err == nil {
		t.Fatal("expected queued one-time run not running")
	}
	if err := state.SetScheduler(store.SchedulerRecord{PID: 1, StartIdentity: "test", StartedAt: store.FormatTime(now), HeartbeatAt: store.FormatTime(now)}); err != nil {
		t.Fatal(err)
	}
	if _, err := state.ScheduleTick(now.Add(-19*time.Minute), 1, "test",
		func(store.SchedulerSnapshot) (store.SchedulerPlan, error) { return store.SchedulerPlan{}, nil },
		func(store.SchedulerSnapshot) (store.DispatchPlan, error) {
			return store.DispatchPlan{Start: []int64{onceFail.Job.Once.RunID}, Expire: []int64{onceExp.Job.Once.RunID}}, nil
		},
	); err != nil {
		t.Fatal(err)
	}
	exitCode := 1
	if err := state.FinishRun(onceFail.Job.Once.RunID, projectID, "once-fail", store.Outcome{Status: "failed", ExitCode: &exitCode, FinishedAt: now.Add(-18 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	addRun("ended-temp", "schedule", "failed", now.Add(-20*time.Minute))

	if !FailedStatus("expired") {
		t.Fatal("FailedStatus(expired) = false, want true")
	}

	view, err := ListJobs(input, now)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]Job{}
	for _, job := range view.Jobs {
		byName[job.Name] = job
	}
	if j := byName["exp"]; !j.Failing() || j.Incomplete != "expired" || j.ConsecutiveFailures != 0 {
		t.Fatalf("exp = %+v, want Failing=true Incomplete=expired ConsecutiveFailures=0", j)
	}
	if j := byName["intr"]; !j.Failing() || j.Incomplete != "interrupted" || j.ConsecutiveFailures != 0 {
		t.Fatalf("intr = %+v, want Failing=true Incomplete=interrupted ConsecutiveFailures=0", j)
	}
	if j := byName["cleared"]; j.Failing() || j.Incomplete != "" || j.ConsecutiveFailures != 0 {
		t.Fatalf("cleared = %+v, want Failing=false Incomplete=''", j)
	}
	if j := byName["ignored"]; j.Failing() || j.Incomplete != "" || j.ConsecutiveFailures != 0 {
		t.Fatalf("ignored = %+v, want Failing=false Incomplete=''", j)
	}
	if j := byName["paused-exp"]; j.Failing() {
		t.Fatalf("paused-exp Failing=true, want false")
	}
	if j := byName["disabled-exp"]; j.Failing() {
		t.Fatalf("disabled-exp Failing=true, want false")
	}
	if j := byName["once-fail"]; !j.Ended || !j.Failing() || j.ConsecutiveFailures != 1 {
		t.Fatalf("once-fail = %+v, want Ended=true Failing=true ConsecutiveFailures=1", j)
	}
	if j := byName["once-exp"]; !j.Ended || !j.Failing() || j.Incomplete != "expired" || j.ConsecutiveFailures != 0 {
		t.Fatalf("once-exp = %+v, want Ended=true Failing=true Incomplete=expired", j)
	}
	if j := byName["ended-temp"]; !j.Ended || j.Failing() {
		t.Fatalf("ended-temp = %+v, want Ended=true Failing=false", j)
	}

	overview, err := Overview(input, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(overview.Failing) != 4 {
		t.Fatalf("overview.Failing len = %d (%+v), want 4 (exp, intr, once-fail, once-exp)", len(overview.Failing), overview.Failing)
	}
	count, err := FailingCount(input, now)
	if err != nil || count != 4 {
		t.Fatalf("FailingCount = (%d, %v), want (4, nil)", count, err)
	}
	statuses, err := ProjectStatuses(input, now)
	if err != nil || len(statuses.Projects) != 1 || statuses.Projects[0].State != "failing" {
		t.Fatalf("ProjectStatuses = %+v err=%v, want failing", statuses, err)
	}

	// Single incomplete job dashboard notice and suggested action.
	if err := state.SetScheduler(store.SchedulerRecord{PID: 1, StartIdentity: "test", StartedAt: store.FormatTime(now), HeartbeatAt: store.FormatTime(now)}); err != nil {
		t.Fatal(err)
	}
	if _, err := PauseJobs(stateDir, projectDir, []string{"intr", "once-fail", "once-exp"}, store.PauseWindow{}, "cli", now); err != nil {
		t.Fatal(err)
	}
	dash, err := Dashboard(input, now)
	if err != nil {
		t.Fatal(err)
	}
	wantNotice := fmt.Sprintf("exp did not run: run %d expired Thu 13:25.", expID)
	foundNotice := false
	for _, n := range dash.Notices {
		if n.Code == "failing" && n.Message == wantNotice {
			foundNotice = true
		}
	}
	if !foundNotice || dash.Next != "noon history exp" {
		t.Fatalf("dashboard notices=%+v next=%q, want notice %q and next %q", dash.Notices, dash.Next, wantNotice, "noon history exp")
	}
}

func TestDashboardAndAddSchedulerVersionMismatch(t *testing.T) {
	root := t.TempDir()
	projectDir := filepath.Join(root, "app")
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "noon.yaml"), []byte("version: 1\njobs:\n  tests:\n    schedule: every 1h\n    run: ['true']\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 21, 17, 0, 0, 0, time.UTC)
	input := config.Input{CWD: projectDir, UserConfigDir: filepath.Join(root, "config"), StateDirDefault: stateDir}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Enable(cfg, now); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SetScheduler(store.SchedulerRecord{
		PID:           123,
		StartIdentity: "test",
		Version:       "0.22.0",
		Commit:        "aaa1111",
		StartedAt:     store.FormatTime(now),
		HeartbeatAt:   store.FormatTime(now),
	}); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	// Known differing build triggers scheduler_version_mismatch notice and warning.
	dash, err := Dashboard(input, now, config.BuildOpts{Version: "0.23.0", Commit: "bbb2222"})
	if err != nil {
		t.Fatal(err)
	}
	var mismatchNotice *Notice
	for i := range dash.Notices {
		if dash.Notices[i].Code == "scheduler_version_mismatch" {
			mismatchNotice = &dash.Notices[i]
		}
	}
	if mismatchNotice == nil || !strings.Contains(mismatchNotice.Message, "0.22.0") || !strings.Contains(mismatchNotice.Message, "0.23.0") || !strings.Contains(mismatchNotice.Message, "noon service install") {
		t.Fatalf("dashboard notices = %+v, want scheduler_version_mismatch mentioning 0.22.0, 0.23.0, and noon service install", dash.Notices)
	}
	if dash.Next != "noon service install" {
		t.Fatalf("dashboard Next = %q, want %q", dash.Next, "noon service install")
	}

	warning, err := SchedulerVersionMismatch(stateDir, config.BuildOpts{Version: "0.23.0", Commit: "bbb2222"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warning, "0.22.0") || !strings.Contains(warning, "0.23.0") || !strings.Contains(warning, "noon service install") {
		t.Fatalf("SchedulerVersionMismatch = %q, want versions and noon service install", warning)
	}

	// Matching builds and dev/unknown builds must not false-warn.
	for _, build := range []config.BuildOpts{
		{Version: "0.22.0", Commit: "aaa1111"},
		{Version: "dev", Commit: "unknown"},
		{Version: "", Commit: ""},
	} {
		dash, err := Dashboard(input, now, build)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range dash.Notices {
			if n.Code == "scheduler_version_mismatch" {
				t.Fatalf("unexpected mismatch notice for build %+v: %+v", build, n)
			}
		}
		warn, err := SchedulerVersionMismatch(stateDir, build, now)
		if err != nil || warn != "" {
			t.Fatalf("SchedulerVersionMismatch(%+v) = %q, %v; want empty", build, warn, err)
		}
	}

	// Stale heartbeat is offline and must not warn about version mismatch.
	warn, err := SchedulerVersionMismatch(stateDir, config.BuildOpts{Version: "0.23.0", Commit: "bbb2222"}, now.Add(time.Minute))
	if err != nil || warn != "" {
		t.Fatalf("stale heartbeat SchedulerVersionMismatch = %q, %v; want empty", warn, err)
	}
}
