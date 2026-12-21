package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/runner"
	"github.com/brettinternet/noon/internal/store"
)

func explainSandbox(t *testing.T, manifest string) (config.Input, config.Config, string) {
	t.Helper()
	root := t.TempDir()
	project := filepath.Join(root, "repo")
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "noon.yaml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "state", "noon")
	in := config.Input{
		CWD:             project,
		UserConfigDir:   filepath.Join(root, "user"),
		StateDirDefault: stateDir,
	}
	cfg, err := config.Load(in)
	if err != nil {
		t.Fatal(err)
	}
	return in, cfg, stateDir
}

func blockerCodes(blockers []Blocker) []string {
	codes := make([]string, len(blockers))
	for i, b := range blockers {
		codes[i] = b.Code
	}
	return codes
}

func findBlocker(blockers []Blocker, code string) (Blocker, bool) {
	for _, b := range blockers {
		if b.Code == code {
			return b, true
		}
	}
	return Blocker{}, false
}

func setSchedulerRunning(t *testing.T, stateDir string, now time.Time) {
	t.Helper()
	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if err := state.SetScheduler(store.SchedulerRecord{
		PID:           os.Getpid(),
		StartIdentity: "test-sched",
		Version:       "1.0.0",
		StartedAt:     store.FormatTime(now),
		HeartbeatAt:   store.FormatTime(now),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestExplainJob(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("unenabled project and read-only guarantee", func(t *testing.T) {
		in, _, stateDir := explainSandbox(t, "version: 1\ntimezone: UTC\njobs:\n  tests:\n    schedule: every 1h\n    run: [echo, ok]\n")
		got, err := ExplainJob(in, "tests", now)
		if err != nil {
			t.Fatal(err)
		}
		if got.SchemaVersion != 1 {
			t.Fatalf("schema_version=%d, want 1", got.SchemaVersion)
		}
		if !got.Foreground.Eligible || len(got.Foreground.Blockers) != 0 {
			t.Fatalf("foreground should be eligible when project is unenabled: %+v", got.Foreground)
		}
		if got.Queue.Eligible {
			t.Fatalf("queue should be blocked: %+v", got.Queue)
		}
		if b, ok := findBlocker(got.Queue.Blockers, "not_enabled"); !ok || b.Command != "noon enable" {
			t.Fatalf("queue missing not_enabled -> noon enable: %+v", got.Queue.Blockers)
		}
		if got.Dispatch.Eligible {
			t.Fatalf("dispatch should be blocked: %+v", got.Dispatch)
		}
		if !slices.Contains(blockerCodes(got.Dispatch.Blockers), "not_enabled") {
			t.Fatalf("dispatch missing not_enabled: %+v", got.Dispatch.Blockers)
		}
		// Read-only guarantee: state directory and SQLite DB must not be created.
		if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
			t.Fatalf("ExplainJob created state dir %s: %v", stateDir, err)
		}
	})

	t.Run("unapproved shared job and digest change", func(t *testing.T) {
		in, cfg, stateDir := explainSandbox(t, "version: 1\ntimezone: UTC\njobs:\n  build:\n    schedule: every 1h\n    run: [echo, v1]\n")
		if _, _, err := Enable(cfg, now); err != nil {
			t.Fatal(err)
		}
		setSchedulerRunning(t, stateDir, now)

		// Change shared job definition so digest differs from approved digest.
		if err := os.WriteFile(filepath.Join(cfg.Project, "noon.yaml"), []byte("version: 1\ntimezone: UTC\njobs:\n  build:\n    schedule: every 1h\n    run: [echo, v2]\n"), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := ExplainJob(in, "build", now)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Foreground.Eligible {
			t.Fatalf("foreground should stay eligible when unapproved: %+v", got.Foreground)
		}
		qb, ok := findBlocker(got.Queue.Blockers, "needs_approval")
		if !ok || qb.Command != "noon enable" || !strings.Contains(qb.Message, "digest") {
			t.Fatalf("queue needs_approval=%+v", qb)
		}
		db, ok := findBlocker(got.Dispatch.Blockers, "needs_approval")
		if !ok || db.Command != "noon enable" {
			t.Fatalf("dispatch needs_approval=%+v", db)
		}
		if got.Next != "noon enable" {
			t.Fatalf("next=%q, want noon enable", got.Next)
		}
	})

	t.Run("paused job with timed resume window", func(t *testing.T) {
		in, cfg, stateDir := explainSandbox(t, "version: 1\ntimezone: UTC\njobs:\n  sync:\n    schedule: every 1h\n    run: [echo, ok]\n")
		if _, _, err := Enable(cfg, now); err != nil {
			t.Fatal(err)
		}
		setSchedulerRunning(t, stateDir, now)
		resumeAt := now.Add(2 * time.Hour)
		if _, err := PauseJobs(cfg.StateDir, cfg.Project, []string{"sync"}, store.PauseWindow{End: &resumeAt}, "cli", now); err != nil {
			t.Fatal(err)
		}
		got, err := ExplainJob(in, "sync", now)
		if err != nil {
			t.Fatal(err)
		}
		if !got.Foreground.Eligible {
			t.Fatalf("foreground should stay eligible while paused: %+v", got.Foreground)
		}
		// Queue accepts runs while paused, with a warning.
		if !got.Queue.Eligible {
			t.Fatalf("queue should accept runs while paused: %+v", got.Queue)
		}
		if w, ok := findBlocker(got.Queue.Warnings, "paused"); !ok || w.Command != "noon resume sync" {
			t.Fatalf("queue warnings=%+v", got.Queue.Warnings)
		}
		if got.Dispatch.Eligible {
			t.Fatalf("dispatch should be blocked while paused: %+v", got.Dispatch)
		}
		pb, ok := findBlocker(got.Dispatch.Blockers, "paused")
		if !ok || pb.Command != "noon resume sync" || !strings.Contains(pb.Message, resumeAt.Format(time.RFC3339)) {
			t.Fatalf("dispatch paused blocker=%+v", pb)
		}
		if got.Dispatch.PauseEndsAt == nil || !got.Dispatch.PauseEndsAt.Equal(resumeAt) {
			t.Fatalf("pause_ends_at=%v, want %v", got.Dispatch.PauseEndsAt, resumeAt)
		}
	})

	t.Run("merge_coalesced and cooldown_active", func(t *testing.T) {
		in, cfg, stateDir := explainSandbox(t, "version: 1\ntimezone: UTC\njobs:\n  merged:\n    run: [echo, ok]\n  cooled:\n    cooldown: 10m\n    run: [echo, ok]\n")
		if _, _, err := Enable(cfg, now); err != nil {
			t.Fatal(err)
		}
		setSchedulerRunning(t, stateDir, now)

		queued, err := QueueRun(cfg, "merged", "", now, now, nil, true, "cli")
		if err != nil {
			t.Fatal(err)
		}
		gotMerged, err := ExplainJob(in, "merged", now)
		if err != nil {
			t.Fatal(err)
		}
		if gotMerged.Queue.Eligible {
			t.Fatalf("merged queue should report coalescing blocker: %+v", gotMerged.Queue)
		}
		if _, ok := findBlocker(gotMerged.Queue.Blockers, "merge_coalesced"); !ok {
			t.Fatalf("missing merge_coalesced: %+v", gotMerged.Queue.Blockers)
		}
		if gotMerged.Queue.CoalesceRunID == nil || *gotMerged.Queue.CoalesceRunID != queued.Run.ID {
			t.Fatalf("coalesce_run_id=%v, want %d", gotMerged.Queue.CoalesceRunID, queued.Run.ID)
		}

		if _, err := QueueRun(cfg, "cooled", "", now, now, nil, true, "cli"); err != nil {
			t.Fatal(err)
		}
		gotCooled, err := ExplainJob(in, "cooled", now.Add(2*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if gotCooled.Queue.Eligible {
			t.Fatalf("cooled queue should be blocked by cooldown_active: %+v", gotCooled.Queue)
		}
		if _, ok := findBlocker(gotCooled.Queue.Blockers, "cooldown_active"); !ok {
			t.Fatalf("missing cooldown_active: %+v", gotCooled.Queue.Blockers)
		}
		wantUntil := now.Add(10 * time.Minute)
		if gotCooled.Queue.CooldownUntil == nil || !gotCooled.Queue.CooldownUntil.Equal(wantUntil) {
			t.Fatalf("cooldown_until=%v, want %v", gotCooled.Queue.CooldownUntil, wantUntil)
		}
	})

	t.Run("queue_full", func(t *testing.T) {
		in, cfg, stateDir := explainSandbox(t, "version: 1\ntimezone: UTC\njobs:\n  events:\n    requests: each\n    run: [echo, ok]\n")
		if _, _, err := Enable(cfg, now); err != nil {
			t.Fatal(err)
		}
		setSchedulerRunning(t, stateDir, now)
		for range store.MaxQueuedRequestsPerJob {
			if _, err := QueueRun(cfg, "events", "", now, now, nil, true, "cli"); err != nil {
				t.Fatal(err)
			}
		}
		got, err := ExplainJob(in, "events", now)
		if err != nil {
			t.Fatal(err)
		}
		if got.Queue.Eligible {
			t.Fatalf("queue should be full: %+v", got.Queue)
		}
		if b, ok := findBlocker(got.Queue.Blockers, "queue_full"); !ok || b.Command != "noon cancel events" {
			t.Fatalf("queue_full blocker=%+v", got.Queue.Blockers)
		}
		if got.Queue.QueuedCount != store.MaxQueuedRequestsPerJob || got.Queue.QueueLimit != store.MaxQueuedRequestsPerJob {
			t.Fatalf("queued=%d limit=%d", got.Queue.QueuedCount, got.Queue.QueueLimit)
		}
	})

	t.Run("project_busy respecting parallel and global_concurrency_full", func(t *testing.T) {
		in, cfg, stateDir := explainSandbox(t, "version: 1\ntimezone: UTC\njobs:\n  excl:\n    run: [echo, excl]\n  par1:\n    parallel: true\n    run: [echo, par1]\n  par2:\n    parallel: true\n    run: [echo, par2]\n")
		if _, _, err := Enable(cfg, now); err != nil {
			t.Fatal(err)
		}
		setSchedulerRunning(t, stateDir, now)

		state, err := store.Open(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		identity, err := runner.ProcessStartIdentity(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		projID, err := state.RegisterProject(cfg.Project, now)
		if err != nil {
			t.Fatal(err)
		}
		// Start par1 as a live running run.
		if _, err := state.CreateRun(store.NewRun{
			ProjectID: projID, Job: "par1", Trigger: "manual", Digest: cfg.Jobs["par1"].Digest,
			Now: now, OwnerPID: os.Getpid(), OwnerStart: identity,
		}); err != nil {
			t.Fatal(err)
		}

		// par2 is parallel:true, so par1 running must NOT block par2.
		gotPar2, err := ExplainJob(in, "par2", now)
		if err != nil {
			t.Fatal(err)
		}
		if !gotPar2.Dispatch.Eligible {
			t.Fatalf("parallel job par2 should not be blocked by parallel job par1: %+v", gotPar2.Dispatch)
		}
		// excl is exclusive, so par1 running MUST block excl with project_busy.
		gotExcl, err := ExplainJob(in, "excl", now)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := findBlocker(gotExcl.Dispatch.Blockers, "project_busy"); !ok {
			t.Fatalf("exclusive job should be blocked by project_busy: %+v", gotExcl.Dispatch.Blockers)
		}

		// Fill global concurrency to 4 across other projects.
		for i := range 3 {
			otherID, err := state.RegisterProject(t.TempDir(), now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := state.CreateRun(store.NewRun{
				ProjectID: otherID, Job: "work", Trigger: "manual", Digest: "d",
				Now: now.Add(time.Duration(i) * time.Second), OwnerPID: os.Getpid(), OwnerStart: identity,
			}); err != nil {
				t.Fatal(err)
			}
		}
		gotGlobal, err := ExplainJob(in, "par2", now)
		if err != nil {
			t.Fatal(err)
		}
		if gotGlobal.Dispatch.Eligible {
			t.Fatalf("par2 should be blocked by global_concurrency_full: %+v", gotGlobal.Dispatch)
		}
		if _, ok := findBlocker(gotGlobal.Dispatch.Blockers, "global_concurrency_full"); !ok {
			t.Fatalf("missing global_concurrency_full: %+v", gotGlobal.Dispatch.Blockers)
		}
		if gotGlobal.Dispatch.GlobalRunning != 4 || gotGlobal.Dispatch.GlobalLimit != 4 {
			t.Fatalf("global=%d/%d, want 4/4", gotGlobal.Dispatch.GlobalRunning, gotGlobal.Dispatch.GlobalLimit)
		}
	})

	t.Run("scheduler_offline and orphaned_run", func(t *testing.T) {
		in, cfg, stateDir := explainSandbox(t, "version: 1\ntimezone: UTC\njobs:\n  task:\n    schedule: every 1h\n    run: [echo, ok]\n")
		if _, _, err := Enable(cfg, now); err != nil {
			t.Fatal(err)
		}
		state, err := store.Open(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		projID, err := state.RegisterProject(cfg.Project, now)
		if err != nil {
			t.Fatal(err)
		}
		orphan, err := state.CreateRun(store.NewRun{
			ProjectID: projID, Job: "task", Trigger: "manual", Digest: cfg.Jobs["task"].Digest,
			Now: now, OwnerPID: os.Getpid(), OwnerStart: "stale-dead-owner-identity",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := state.Close(); err != nil {
			t.Fatal(err)
		}

		got, err := ExplainJob(in, "task", now)
		if err != nil {
			t.Fatal(err)
		}
		// Foreground is blocked by orphaned_run on the same job.
		if got.Foreground.Eligible {
			t.Fatalf("foreground should be blocked by orphaned_run: %+v", got.Foreground)
		}
		if b, ok := findBlocker(got.Foreground.Blockers, "orphaned_run"); !ok || !strings.Contains(b.Command, "noon cancel") {
			t.Fatalf("foreground orphaned_run=%+v", got.Foreground.Blockers)
		}
		// Dispatch is blocked by scheduler_offline then orphaned_run (deterministic order).
		wantOrder := []string{"scheduler_offline", "orphaned_run"}
		if gotCodes := blockerCodes(got.Dispatch.Blockers); !slices.Equal(gotCodes, wantOrder) {
			t.Fatalf("dispatch blockers=%v, want %v (orphan id %d)", gotCodes, wantOrder, orphan.ID)
		}
		// Queue warns about scheduler_offline.
		if _, ok := findBlocker(got.Queue.Warnings, "scheduler_offline"); !ok {
			t.Fatalf("queue warnings missing scheduler_offline: %+v", got.Queue.Warnings)
		}
	})

	t.Run("pending one-time job", func(t *testing.T) {
		in, cfg, stateDir := explainSandbox(t, "version: 1\ntimezone: America/Denver\njobs: {}\n")
		loc, err := time.LoadLocation("America/Denver")
		if err != nil {
			t.Fatal(err)
		}
		dueAt := now.Add(2 * time.Hour)
		added, err := AddOneTimeJob(cfg, config.Job{Name: "demo", Run: []string{"true"}, Enabled: true, Timeout: "1h"}, "", dueAt, now)
		if err != nil {
			t.Fatal(err)
		}
		runTag := fmt.Sprintf("#%d", added.Job.Once.RunID)

		// Scheduler offline: dispatch blocker suggests starting the scheduler, never noon remove.
		offline, err := ExplainJob(in, "demo", now)
		if err != nil {
			t.Fatal(err)
		}
		if offline.Dispatch.Eligible {
			t.Fatalf("offline dispatch should be blocked: %+v", offline.Dispatch)
		}
		if b, ok := findBlocker(offline.Queue.Blockers, "one_time"); !ok || b.Command != "" {
			t.Fatalf("offline queue one_time blocker=%+v (ok=%v), want empty command", b, ok)
		}
		if offline.Next != "noon service install" && offline.Next != "noon serve" {
			t.Fatalf("offline next=%q, want scheduler start command", offline.Next)
		}

		// Healthy pending one-time job (future due_at, scheduler running).
		setSchedulerRunning(t, stateDir, now)
		healthy, err := ExplainJob(in, "demo", now)
		if err != nil {
			t.Fatal(err)
		}
		if healthy.Next != "" {
			t.Fatalf("healthy one-time next=%q, want empty", healthy.Next)
		}
		if healthy.Queue.Eligible {
			t.Fatalf("healthy one-time queue should be blocked: %+v", healthy.Queue)
		}
		if b, ok := findBlocker(healthy.Queue.Blockers, "one_time"); !ok || b.Command != "" {
			t.Fatalf("healthy queue one_time blocker=%+v (ok=%v), want empty command", b, ok)
		}
		if !healthy.Dispatch.Eligible {
			t.Fatalf("healthy one-time dispatch should be eligible: %+v", healthy.Dispatch)
		}
		wantLocalTime := dueAt.In(loc).Format("2006-01-02 15:04")
		if !strings.Contains(healthy.Dispatch.Summary, runTag) || !strings.Contains(healthy.Dispatch.Summary, wantLocalTime) {
			t.Fatalf("healthy dispatch summary=%q, want run %s and local time %s", healthy.Dispatch.Summary, runTag, wantLocalTime)
		}
		if strings.Contains(healthy.Dispatch.Summary, "right now") || strings.Contains(healthy.Dispatch.Summary, "no recurring schedule") {
			t.Fatalf("healthy dispatch summary=%q should not mention 'right now' or 'no recurring schedule'", healthy.Dispatch.Summary)
		}

		// Healthy pending one-time job when due_at <= now.
		setSchedulerRunning(t, stateDir, dueAt)
		due, err := ExplainJob(in, "demo", dueAt)
		if err != nil {
			t.Fatal(err)
		}
		if due.Next != "" {
			t.Fatalf("due one-time next=%q, want empty", due.Next)
		}
		if !due.Dispatch.Eligible {
			t.Fatalf("due one-time dispatch should be eligible: %+v", due.Dispatch)
		}
		if !strings.Contains(due.Dispatch.Summary, runTag) || !strings.Contains(due.Dispatch.Summary, "due and ready for scheduler dispatch") {
			t.Fatalf("due dispatch summary=%q, want run %s due message", due.Dispatch.Summary, runTag)
		}
		if strings.Contains(due.Dispatch.Summary, "right now") || strings.Contains(due.Dispatch.Summary, "no recurring schedule") {
			t.Fatalf("due dispatch summary=%q should not mention 'right now' or 'no recurring schedule'", due.Dispatch.Summary)
		}
		if _, hasMerge := findBlocker(due.Queue.Blockers, "merge_coalesced"); hasMerge {
			t.Fatalf("due one-time job should not report merge_coalesced: %+v", due.Queue.Blockers)
		}

		// Paused one-time job still suggests noon resume.
		setSchedulerRunning(t, stateDir, now)
		if _, err := PauseJobs(cfg.StateDir, cfg.Project, []string{"demo"}, store.PauseWindow{}, "cli", now); err != nil {
			t.Fatal(err)
		}
		paused, err := ExplainJob(in, "demo", now)
		if err != nil {
			t.Fatal(err)
		}
		if paused.Dispatch.Eligible {
			t.Fatalf("paused one-time dispatch should be blocked: %+v", paused.Dispatch)
		}
		if paused.Next != "noon resume demo" {
			t.Fatalf("paused one-time next=%q, want %q", paused.Next, "noon resume demo")
		}
	})

	t.Run("unknown job returns not_found", func(t *testing.T) {
		in, _, _ := explainSandbox(t, "version: 1\ntimezone: UTC\njobs:\n  tests:\n    run: [echo, ok]\n")
		_, err := ExplainJob(in, "missing", now)
		var appErr *Error
		if !errors.As(err, &appErr) || appErr.Code != "not_found" || !strings.Contains(appErr.Hint, "noon list") {
			t.Fatalf("err=%v, want not_found with noon list hint", err)
		}
	})
}
