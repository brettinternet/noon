package app

import (
	"os"
	"path/filepath"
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
