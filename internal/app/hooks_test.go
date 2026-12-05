package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/runner"
	"github.com/brettinternet/noon/internal/service"
	"github.com/brettinternet/noon/internal/store"
)

// A notification must link to its own run, and a stale or inherited link must
// never reach a hook or job when no public URL is configured.
func TestHookRunURL(t *testing.T) {
	state, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	project := t.TempDir()
	projectID, err := state.RegisterProject(project, now)
	if err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(t.TempDir(), "env")
	job := config.Job{Name: "fail", CWD: project, Hooks: config.Hooks{OnFailure: "env > " + strconv.Quote(envFile)}}
	inherited := []string{"PATH=" + os.Getenv("PATH"), "NOON_RUN_URL=https://stale.example.com/runs/1"}
	if slices.ContainsFunc(JobEnvironment(project, job, inherited), func(entry string) bool { return strings.HasPrefix(entry, "NOON_RUN_URL=") }) {
		t.Fatal("job environment must not carry NOON_RUN_URL")
	}
	for _, tc := range []struct{ trigger, publicURL string }{
		{"schedule", "https://noon.example.com"},
		{"manual", "https://noon.example.com/base"},
		{"manual", ""},
	} {
		run, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: job.Name, Trigger: tc.trigger, Digest: "test", Now: now})
		if err != nil {
			t.Fatal(err)
		}
		exit := 1
		if _, err := FinishRunWithHook(state, run, project, job, JobEnvironment(project, job, inherited), tc.publicURL, store.Outcome{Status: "failed", FinishedAt: now, ExitCode: &exit}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for line := range strings.Lines(string(data)) {
			if strings.HasPrefix(line, "NOON_RUN_URL=") {
				got = append(got, strings.TrimSpace(line))
			}
		}
		var want []string
		if tc.publicURL != "" {
			want = []string{"NOON_RUN_URL=" + tc.publicURL + "/runs/" + strconv.FormatInt(run.ID, 10)}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s run with %q: hook NOON_RUN_URL = %q, want %q", tc.trigger, tc.publicURL, got, want)
		}
	}
}

// Heartbeat monitors need a ping for every correct run, and a noop must not
// inflate or reset the failure streak that pause-after thresholds read.
func TestNoopHook(t *testing.T) {
	state, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	project := t.TempDir()
	projectID, err := state.RegisterProject(project, now)
	if err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(t.TempDir(), "env")
	record := "env > " + strconv.Quote(envFile)
	job := config.Job{Name: "check", CWD: project, NoopExitCode: 3, Hooks: config.Hooks{OnSuccess: "exit 9", OnFailure: "true", OnNoop: record}}
	finish := func(status string, code int) (store.Run, *HookResult) {
		t.Helper()
		run, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: job.Name, Trigger: "manual", Digest: "test", Now: now})
		if err != nil {
			t.Fatal(err)
		}
		result, err := FinishRunWithHook(state, run, project, job, JobEnvironment(project, job, []string{"PATH=" + os.Getenv("PATH")}), "", store.Outcome{Status: status, FinishedAt: now, ExitCode: &code})
		if err != nil {
			t.Fatal(err)
		}
		return run, result
	}
	finish("failed", 1)
	run, result := finish("noop", 3)
	if result == nil || result.Event != "on_noop" || result.Status != "ok" {
		t.Fatalf("noop hook result = %+v", result)
	}
	data, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"NOON_STATUS=noop", "NOON_EXIT_CODE=3", "NOON_CONSECUTIVE_FAILURES=1", "NOON_PREVIOUS_STATUS=failed"} {
		if !strings.Contains(string(data), want+"\n") {
			t.Fatalf("noop hook environment lacks %s:\n%s", want, data)
		}
	}
	stored, err := state.RunByID(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if hook := RunFromStore(state, stored).Hook; hook == nil || hook.Event != "on_noop" || hook.Status != "ok" {
		t.Fatalf("history hook = %+v", hook)
	}
}

type noopServiceRunner struct{}

func (noopServiceRunner) Run(context.Context, string, ...string) ([]byte, error) {
	return nil, nil
}

// Shutdown cancellation must terminate a slow hook promptly within KillGrace
// and persist a valid failed hook status rather than blocking for 30s.
func TestFinishRunWithHookContextCancelsSlowHook(t *testing.T) {
	state, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	project := t.TempDir()
	projectID, err := state.RegisterProject(project, now)
	if err != nil {
		t.Fatal(err)
	}
	startedFile := filepath.Join(t.TempDir(), "hook-started")
	job := config.Job{
		Name:  "slow-hook",
		CWD:   project,
		Hooks: config.Hooks{OnSuccess: "touch " + strconv.Quote(startedFile) + "; sleep 30"},
	}
	run, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: job.Name, Trigger: "manual", Digest: "test", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(startedFile); err == nil {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	exit := 0
	start := time.Now()
	result, err := FinishRunWithHookContext(
		ctx, state, run, project, job,
		JobEnvironment(project, job, []string{"PATH=" + os.Getenv("PATH")}),
		"",
		store.Outcome{Status: "succeeded", FinishedAt: now, ExitCode: &exit},
		HookOptions{KillGrace: 50 * time.Millisecond},
	)
	if err != nil {
		t.Fatalf("FinishRunWithHookContext error: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("cancelled hook took %s, expected prompt cancellation", elapsed)
	}
	if result == nil || result.Event != "on_success" || result.Status != "failed" || result.ExitCode == nil || *result.ExitCode == 0 {
		t.Fatalf("cancelled hook result = %+v", result)
	}
	stored, err := state.RunByID(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.HookStatus.String != "failed" || !stored.HookExitCode.Valid || stored.HookExitCode.Int64 == 0 {
		t.Fatalf("persisted cancelled hook = status:%q exit:%+v", stored.HookStatus.String, stored.HookExitCode)
	}
}

// All app liveness call sites (WithScheduler, Enable, InspectService, and
// schedulerLive) must share store.HeartbeatAlive semantics.
func TestHeartbeatLivenessSharedHelper(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	stateDir := t.TempDir()
	project := t.TempDir()
	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	identity, err := runner.ProcessStartIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	svcCfg := service.Config{StateDir: stateDir, Executable: "/usr/bin/true", Path: "/usr/bin", Home: home, XDGConfigHome: filepath.Join(home, ".config")}

	for _, tc := range []struct {
		name      string
		heartbeat time.Time
		wantState string
		wantLive  bool
	}{
		{name: "slight negative skew 1s ahead", heartbeat: now.Add(time.Second), wantState: "running", wantLive: true},
		{name: "far future 3s ahead", heartbeat: now.Add(3 * time.Second), wantState: "offline", wantLive: false},
		{name: "stale 5s behind", heartbeat: now.Add(-store.HeartbeatWindow), wantState: "offline", wantLive: false},
	} {
		record := store.SchedulerRecord{
			PID:           os.Getpid(),
			StartIdentity: identity,
			Version:       "1.0.0",
			Commit:        "abc123",
			StartedAt:     store.FormatTime(now),
			HeartbeatAt:   store.FormatTime(tc.heartbeat),
		}
		if err := state.SetScheduler(record); err != nil {
			t.Fatal(err)
		}
		// 1. app/scheduler.go: WithScheduler
		view, err := WithScheduler(Inspection{StateDir: stateDir, Project: Project{Path: project, Timezone: "UTC", Scheduler: "offline"}}, now)
		if err != nil {
			t.Fatalf("%s: WithScheduler: %v", tc.name, err)
		}
		if view.Project.Scheduler != tc.wantState {
			t.Errorf("%s: WithScheduler Scheduler = %q, want %q", tc.name, view.Project.Scheduler, tc.wantState)
		}
		// 2. app/approval.go: Enable
		enabledProj, _, err := Enable(config.Config{Project: project, Timezone: "UTC", StateDir: stateDir}, now)
		if err != nil {
			t.Fatalf("%s: Enable: %v", tc.name, err)
		}
		if enabledProj.Scheduler != tc.wantState {
			t.Errorf("%s: Enable Scheduler = %q, want %q", tc.name, enabledProj.Scheduler, tc.wantState)
		}
		// 3. app/service.go: InspectService and schedulerLive
		svcView, err := InspectService(context.Background(), svcCfg, noopServiceRunner{}, now)
		if err != nil {
			t.Fatalf("%s: InspectService: %v", tc.name, err)
		}
		if svcView.SchedulerState != tc.wantState {
			t.Errorf("%s: InspectService SchedulerState = %q, want %q", tc.name, svcView.SchedulerState, tc.wantState)
		}
		if gotLive := schedulerLive(record, now); gotLive != tc.wantLive {
			t.Errorf("%s: schedulerLive = %v, want %v", tc.name, gotLive, tc.wantLive)
		}
	}
}
