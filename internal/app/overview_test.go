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
}
