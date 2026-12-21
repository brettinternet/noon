package scheduler

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/runner"
	"github.com/brettinternet/noon/internal/store"
	_ "modernc.org/sqlite"
)

var serveTestStart = time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)

// State-backed jobs must be discovered without config edits, preserve phase
// across restart, and expire without losing history or executing queued work.
func TestServeTemporaryJobs(t *testing.T) {
	add := func(t *testing.T, f *serveFixture) config.Input {
		t.Helper()
		input := config.Input{CWD: f.project, UserConfigDir: f.userConfig, StateDirDefault: f.stateDir}
		cfg, err := config.Load(input)
		if err != nil {
			t.Fatal(err)
		}
		source := fmt.Sprintf("jobs:\n  watch:\n    schedule: every 1m\n    until: %s\n    run: ['true']\n", serveTestStart.Add(3*time.Minute).Format(time.RFC3339))
		job, err := config.JobFromSource([]byte(source), "watch", cfg.Agents, cfg.DefaultAgent, cfg.Hooks, false, cfg.Project, cfg.Timezone, false)
		if err != nil {
			t.Fatal(err)
		}
		if result, err := app.AddTemporaryJob(cfg, job, "watch", nil, serveTestStart); err != nil || !result.Created {
			t.Fatalf("add temporary: %+v %v", result, err)
		}
		return input
	}
	t.Run("poll restart end grace and history", func(t *testing.T) {
		f := newServeFixture(t, "")
		defer f.stop(t)
		f.step(t, serveTestStart)
		input := add(t, f)
		f.step(t, serveTestStart.Add(time.Second))
		if states := f.states(t); len(states) != 1 {
			t.Fatalf("state-only creation not polled: %+v", states)
		}
		f.step(t, serveTestStart.Add(61*time.Second))
		waitFor(t, func() bool { runs := f.runs(t); return len(runs) == 1 && runs[0].Status == "succeeded" })
		f.step(t, serveTestStart.Add(121*time.Second))
		waitFor(t, func() bool { runs := f.runs(t); return len(runs) == 2 && runs[0].Status == "succeeded" })
		f.stop(t)
		f.start(t)
		f.step(t, serveTestStart.Add(121*time.Second))
		if len(f.runs(t)) != 2 {
			t.Fatal("restart duplicated an occurrence")
		}
		cfg, err := app.LoadJobs(input, serveTestStart.Add(122*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		queued, err := app.QueueRun(cfg, "watch", "pending", serveTestStart.Add(170*time.Second), serveTestStart.Add(122*time.Second), nil, false, "cli")
		if err != nil {
			t.Fatal(err)
		}
		end := serveTestStart.Add(3 * time.Minute)
		f.step(t, end)
		if got := f.runByID(t, queued.Run.ID); got.Status != "cancelled" || got.StartedAt != "" {
			t.Fatalf("end queued: %+v", got)
		}
		f.step(t, end.Add(time.Minute))
		if len(f.runs(t)) != 3 {
			t.Fatalf("run started after end: %+v", f.runs(t))
		}
		for _, run := range f.runs(t) {
			if run.RequestedBy.String != "cli" {
				t.Fatalf("provenance: %+v", run)
			}
		}
		view, err := app.ListJobs(input, end.Add(24*time.Hour-time.Millisecond))
		if err != nil || len(view.Jobs) != 1 || !view.Jobs[0].Ended || view.Jobs[0].Temporary.EndedAt == nil || !view.Jobs[0].Temporary.RemovesAt.Equal(end.Add(24*time.Hour)) {
			t.Fatalf("grace: %+v %v", view, err)
		}
		f.step(t, end.Add(24*time.Hour))
		view, err = app.ListJobs(input, end.Add(24*time.Hour))
		if err != nil || len(view.Jobs) != 0 {
			t.Fatalf("purged view: %+v %v", view, err)
		}
		state, err := store.OpenExisting(f.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		snapshot, err := state.ReadSchedulerSnapshot(serveTestStart)
		if err != nil || len(snapshot.TemporaryJobs) != 0 {
			t.Fatalf("row not purged: %+v %v", snapshot.TemporaryJobs, err)
		}
		history, err := app.ListRuns(input, ptrString("watch"), nil, 50)
		if err != nil || len(history.Runs) != 3 {
			t.Fatalf("history lost: %+v %v", history, err)
		}
	})
	// Inherited defaults may change the effective digest without replacing the
	// stored definition. Neither scheduling nor queue guards may mistake that
	// for a stale identity and strand the job.
	t.Run("default agent reload preserves temporary identity", func(t *testing.T) {
		manifest := "default_agent: a\n"
		f := newServeFixture(t, "")
		defer f.stop(t)
		if err := os.MkdirAll(filepath.Join(f.userConfig, "noon"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.userConfig, "noon", "config.yaml"), []byte("agents:\n  a: {command: [sh, -c, 'true']}\n  b: {command: [sh, -c, 'true']}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.writeConfig(t, manifest)
		f.step(t, serveTestStart)
		input := config.Input{CWD: f.project, UserConfigDir: f.userConfig, StateDirDefault: f.stateDir}
		cfg, err := config.Load(input)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := config.JobFromSource([]byte("jobs:\n  watch: {schedule: every 1m, prompt: check}\n"), "watch", cfg.Agents, cfg.DefaultAgent, config.Hooks{}, false, cfg.Project, cfg.Timezone, false)
		if err != nil {
			t.Fatal(err)
		}
		until := serveTestStart.Add(3 * time.Minute)
		added, err := app.AddTemporaryJob(cfg, config.Job{Name: "watch", Prompt: parsed.Prompt, Schedule: parsed.Schedule, Until: &until, Enabled: true}, "", nil, serveTestStart)
		if err != nil {
			t.Fatal(err)
		}
		f.step(t, serveTestStart.Add(time.Second))
		f.writeConfig(t, strings.Replace(manifest, "default_agent: a", "default_agent: b", 1))
		f.step(t, serveTestStart.Add(3*time.Second))
		cfg, err = app.LoadJobs(input, serveTestStart.Add(3*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Jobs["watch"].Agent != "b" || cfg.Jobs["watch"].Digest == added.Job.Digest {
			t.Fatalf("default not inherited: %+v", cfg.Jobs["watch"])
		}
		if _, err := app.QueueRun(cfg, "watch", "changed-default", serveTestStart.Add(4*time.Second), serveTestStart.Add(3*time.Second), nil, false, "cli"); err != nil {
			t.Fatalf("queue after default change: %v", err)
		}
		f.step(t, serveTestStart.Add(4*time.Second))
		waitFor(t, func() bool { runs := f.runs(t); return len(runs) == 1 && runs[0].Status == "succeeded" })
		// A CLI can see a new profile before serve's next 2s config poll.
		if err := os.WriteFile(filepath.Join(f.userConfig, "noon", "config.yaml"), []byte("agents:\n  a: {command: [sh, -c, 'true']}\n  b: {command: [sh, -c, 'true']}\n  c: {command: [sh, -c, 'true']}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err = config.Load(input)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := app.AddTemporaryJob(cfg, config.Job{Name: "newcomer", Prompt: parsed.Prompt, Agent: "c", Schedule: parsed.Schedule, Until: &until, Enabled: true}, "", nil, serveTestStart.Add(4100*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		f.step(t, serveTestStart.Add(4500*time.Millisecond))
		if states := f.states(t); len(states) != 2 {
			t.Fatalf("new profile was not reloaded on state poll: %+v", states)
		}
		f.step(t, serveTestStart.Add(61*time.Second))
		waitFor(t, func() bool { runs := f.runs(t); return len(runs) == 2 && runs[0].Status == "succeeded" })
		// Effective B digests differ from stored creation A digests, but
		// shadow deletion must cancel every request belonging to this name.
		pending, err := app.QueueRun(cfg, "watch", "shadowed", serveTestStart.Add(90*time.Second), serveTestStart.Add(62*time.Second), nil, false, "cli")
		if err != nil {
			t.Fatal(err)
		}
		if run := f.runByID(t, pending.Run.ID); run.Digest == added.Job.Digest {
			t.Fatal("fixture did not change effective digest")
		}
		marker := filepath.Join(f.root, "replacement-ran")
		f.writeConfig(t, fmt.Sprintf("default_agent: b\njobs:\n  watch: {run: [touch, %q]}\n", marker))
		f.step(t, serveTestStart.Add(63*time.Second))
		if run := f.runByID(t, pending.Run.ID); run.Status != "cancelled" {
			t.Fatalf("shadow retained changed-digest request: %+v", run)
		}
		f.step(t, serveTestStart.Add(90*time.Second))
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("temporary request executed replacement config: %v", err)
		}
	})
	// Removing config and creating a temporary name between polls must not
	// let the old config snapshot delete the new definition or its requests.
	t.Run("removed config does not delete new temporary job before config poll", func(t *testing.T) {
		f := newServeFixture(t, "jobs:\n  watch: {run: ['true']}\n")
		defer f.stop(t)
		f.step(t, serveTestStart)
		f.writeConfig(t, "{}\n")
		input := add(t, f)
		cfg, err := app.LoadJobs(input, serveTestStart)
		if err != nil {
			t.Fatal(err)
		}
		queued, err := app.QueueRun(cfg, "watch", "first", serveTestStart.Add(2*time.Minute), serveTestStart, nil, false, "cli")
		if err != nil {
			t.Fatal(err)
		}
		f.step(t, serveTestStart.Add(time.Second))
		state, err := store.OpenExisting(f.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		values, err := state.TemporaryJobs(f.project, serveTestStart.Add(time.Second))
		if err != nil || len(values) != 1 {
			t.Fatalf("stale config deleted new definition: %+v %v", values, err)
		}
		if run := f.runByID(t, queued.Run.ID); run.Status != "queued" {
			t.Fatalf("stale config cancelled first request: %+v", run)
		}
	})
	t.Run("config shadows and deletes definition", func(t *testing.T) {
		f := newServeFixture(t, "")
		defer f.stop(t)
		f.step(t, serveTestStart)
		input := add(t, f)
		f.step(t, serveTestStart.Add(time.Second))
		f.writeConfig(t, "jobs:\n  watch: {run: ['true'], description: config wins}\n")
		f.step(t, serveTestStart.Add(3*time.Second))
		state, err := store.OpenExisting(f.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		values, err := state.TemporaryJobs(f.project, serveTestStart)
		if err != nil || len(values) != 0 {
			t.Fatalf("shadowed row retained: %+v %v", values, err)
		}
		view, err := app.ListJobs(input, serveTestStart.Add(3*time.Second))
		if err != nil || len(view.Jobs) != 1 || view.Jobs[0].Temporary != nil || view.Jobs[0].Description != "config wins" {
			t.Fatalf("shadow: %+v %v", view, err)
		}
	})
	// A config edit can leave a stored definition unresolvable. It must not
	// stop the project's other jobs, and removal must clear the recorded error.
	t.Run("unresolvable definition skips only itself", func(t *testing.T) {
		f := newServeFixture(t, "jobs:\n  tick: {schedule: every 1m, run: ['true']}\n")
		defer f.stop(t)
		profile := filepath.Join(f.userConfig, "noon", "config.yaml")
		if err := os.MkdirAll(filepath.Dir(profile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(profile, []byte("agents:\n  a: {command: [sh, -c, 'true']}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.step(t, serveTestStart)
		input := config.Input{CWD: f.project, UserConfigDir: f.userConfig, StateDirDefault: f.stateDir}
		cfg, err := config.Load(input)
		if err != nil {
			t.Fatal(err)
		}
		schedule, err := config.JobFromSource([]byte("jobs:\n  watch: {schedule: every 1m, agent: a, prompt: check}\n"), "watch", cfg.Agents, cfg.DefaultAgent, config.Hooks{}, false, cfg.Project, cfg.Timezone, false)
		if err != nil {
			t.Fatal(err)
		}
		until := serveTestStart.Add(3 * time.Minute)
		if _, err := app.AddTemporaryJob(cfg, config.Job{Name: "watch", Agent: "a", Prompt: schedule.Prompt, Schedule: schedule.Schedule, Until: &until, Enabled: true}, "", nil, serveTestStart); err != nil {
			t.Fatal(err)
		}
		f.step(t, serveTestStart.Add(time.Second))
		if err := os.WriteFile(profile, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.step(t, serveTestStart.Add(3*time.Second))
		if message := f.configError(t); !strings.Contains(message, "noon remove watch") {
			t.Fatalf("unresolvable definition not recorded: %q", message)
		}
		f.stop(t)
		f.start(t)
		f.step(t, serveTestStart.Add(61*time.Second))
		waitFor(t, func() bool {
			runs := f.runs(t)
			return len(runs) == 1 && runs[0].Job == "tick" && runs[0].Status == "succeeded"
		})
		if err := app.RemoveTemporaryJob(cfg, "watch", serveTestStart.Add(62*time.Second)); err != nil {
			t.Fatal(err)
		}
		f.step(t, serveTestStart.Add(62*time.Second))
		if message := f.configError(t); message != "" {
			t.Fatalf("removal did not clear error: %q", message)
		}
	})
}

// A transaction can see creation/replacement after its config cache was
// captured. Live first-run requests must wait, not be cancelled as missing.
func TestTemporaryJobsCreatedAfterConfigCapture(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%t", replace), func(t *testing.T) {
			f := newServeFixture(t, "")
			f.step(t, serveTestStart)
			f.stop(t)
			input := config.Input{CWD: f.project, UserConfigDir: f.userConfig, StateDirDefault: f.stateDir}
			cfg, err := config.Load(input)
			if err != nil {
				t.Fatal(err)
			}
			end, due := serveTestStart.Add(time.Hour), serveTestStart.Add(30*time.Minute)
			requested := config.Job{Name: "watch", Run: []string{"true"}, Enabled: true, Until: &end}
			if replace {
				if _, err := app.AddTemporaryJob(cfg, requested, "old", &due, serveTestStart); err != nil {
					t.Fatal(err)
				}
				cfg, err = app.LoadJobs(input, serveTestStart)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := app.Cancel(cfg.StateDir, cfg.Project, nil, "watch", serveTestStart); err != nil {
					t.Fatal(err)
				}
			}
			// cfg is intentionally captured before the new identity is committed.
			if _, err := app.AddTemporaryJob(cfg, requested, "new", &due, serveTestStart.Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			state, err := store.Open(f.stateDir)
			if err != nil {
				t.Fatal(err)
			}
			defer state.Close()
			snapshot, err := state.ReadSchedulerSnapshot(serveTestStart)
			if err != nil || len(snapshot.Projects) != 1 {
				t.Fatalf("snapshot: %+v %v", snapshot, err)
			}
			project := snapshot.Projects[0]
			configs := map[int64]*projectConfig{project.ID: {project: project, config: &cfg, configSelection: configSelection(project)}}
			queued, err := state.QueuedRunsForProject(f.project)
			if err != nil || len(queued) != 1 {
				t.Fatalf("first request: %+v %v", queued, err)
			}
			id := queued[0].ID
			if err := state.SetScheduler(store.SchedulerRecord{PID: 1, StartIdentity: "test", StartedAt: store.FormatTime(serveTestStart), HeartbeatAt: store.FormatTime(serveTestStart)}); err != nil {
				t.Fatal(err)
			}
			tick := func(now time.Time) {
				t.Helper()
				_, err := state.ScheduleTick(now, 1, "test", func(store.SchedulerSnapshot) (store.SchedulerPlan, error) { return store.SchedulerPlan{}, nil }, func(snapshot store.SchedulerSnapshot) (store.DispatchPlan, error) {
					jobs, err := makeJobInputs(snapshot, configs)
					if err != nil {
						return store.DispatchPlan{}, err
					}
					runs, err := plannerRuns(withoutUnloaded(snapshot, configs, now).Runs)
					if err != nil {
						return store.DispatchPlan{}, err
					}
					start, expire, cancel := Dispatch(now, jobs, runs)
					return store.DispatchPlan{Start: start, Expire: expire, Cancel: cancel}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			tick(serveTestStart.Add(2 * time.Second))
			if run, err := state.RunByID(id); err != nil || run.Status != "queued" {
				t.Fatalf("uncached identity cancelled first request: %+v %v", run, err)
			}
			// Deferral must never make an expired identity eligible or immortal.
			tick(end)
			if run, err := state.RunByID(id); err != nil || run.Status != "cancelled" {
				t.Fatalf("ended identity remained deferred: %+v %v", run, err)
			}
		})
	}
}

func ptrString(value string) *string { return &value }

// Expiry must cancel queued work, not interrupt a process that already started.
func TestServeUntil(t *testing.T) {
	t.Run("running finishes and queued cancels", func(t *testing.T) {
		release := filepath.Join(t.TempDir(), "release")
		command := "while [ ! -f " + shellQuote(release) + " ]; do sleep 0.01; done"
		fixture := newServeFixture(t, fmt.Sprintf("jobs:\n  probe:\n    until: %s\n    run: %s\n", serveTestStart.Add(time.Minute).Format(time.RFC3339), strconv.Quote(command)))
		defer fixture.stop(t)
		first := createQueuedRun(t, fixture, "probe", serveTestStart, "first")
		second := createQueuedRun(t, fixture, "probe", serveTestStart.Add(30*time.Second), "second")
		fixture.step(t, serveTestStart)
		waitFor(t, func() bool { return fixture.runByID(t, first.ID).Status == "running" })
		fixture.step(t, serveTestStart.Add(time.Minute))
		if got := fixture.runByID(t, second.ID); got.Status != "cancelled" || got.StartedAt != "" {
			t.Fatalf("ended queued run: %+v", got)
		}
		if got := fixture.runByID(t, first.ID); got.Status != "running" {
			t.Fatalf("expiry interrupted started work: %+v", got)
		}
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { return fixture.runByID(t, first.ID).Status == "succeeded" })
	})
	t.Run("transaction clock crosses end", func(t *testing.T) {
		fixture := newServeFixture(t, fmt.Sprintf("jobs:\n  probe:\n    until: %s\n    run: 'touch should-not-run'\n", serveTestStart.Add(time.Minute).Format(time.RFC3339)))
		defer fixture.stop(t)
		fixture.step(t, serveTestStart)
		fixture.stop(t)
		queued := createQueuedRun(t, fixture, "probe", serveTestStart, "")
		var calls atomic.Int32
		fixture.now = func() time.Time {
			// Startup and the tick begin before expiry; acquiring the transaction
			// crosses it. The injected clock makes that wait deterministic.
			if calls.Add(1) <= 2 {
				return serveTestStart
			}
			return serveTestStart.Add(time.Minute)
		}
		fixture.start(t)
		fixture.step(t, serveTestStart)
		if run := fixture.runByID(t, queued.ID); run.Status != "cancelled" || run.StartedAt != "" {
			t.Fatalf("stale pre-transaction time dispatched ended work: %+v", run)
		}
		if _, err := os.Stat(filepath.Join(fixture.project, "should-not-run")); !os.IsNotExist(err) {
			t.Fatalf("ended process executed: %v", err)
		}
	})
	t.Run("offline across end drops state without catchup", func(t *testing.T) {
		fixture := newServeFixture(t, fmt.Sprintf("jobs:\n  probe:\n    schedule: every 1h\n    until: %s\n    run: 'true'\n", serveTestStart.Add(3*time.Hour).Format(time.RFC3339)))
		defer fixture.stop(t)
		fixture.step(t, serveTestStart)
		if len(fixture.states(t)) != 1 {
			t.Fatal("schedule not initialized")
		}
		fixture.stop(t)
		fixture.clock.Store(serveTestStart.Add(4 * time.Hour).UnixNano())
		fixture.start(t)
		fixture.step(t, serveTestStart.Add(4*time.Hour))
		if len(fixture.states(t)) != 0 || len(fixture.runs(t)) != 0 {
			t.Fatalf("ended schedule caught up: states=%+v runs=%+v", fixture.states(t), fixture.runs(t))
		}
	})
}

// Durable temporary phases must not duplicate after restart or outlive authorization.
func TestServeTemporarySchedules(t *testing.T) {
	create := func(t *testing.T, f *serveFixture, duration string) {
		t.Helper()
		cfg, err := config.Load(config.Input{CWD: f.project, UserConfigDir: f.userConfig, StateDirDefault: f.stateDir})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := app.ScheduleTemporary(cfg, "probe", "every 1m", duration, "", "", "mcp:test/1", "mcp", []byte(`{"pr":42}`), serveTestStart, nil); err != nil {
			t.Fatal(err)
		}
	}
	read := func(t *testing.T, f *serveFixture) []store.TemporarySchedule {
		t.Helper()
		state, err := store.OpenExisting(f.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		values, err := state.TemporarySchedules(f.project)
		if err != nil {
			t.Fatal(err)
		}
		return values
	}
	t.Run("occurrences payloads expiry and restart", func(t *testing.T) {
		f := newServeFixture(t, "timezone: UTC\njobs:\n  probe: {run: ['true']}\n")
		defer f.stop(t)
		create(t, f, "3m")
		f.step(t, serveTestStart.Add(time.Minute))
		waitFor(t, func() bool { runs := f.runs(t); return len(runs) == 1 && runs[0].Status == "succeeded" })
		next := read(t, f)[0].NextAt
		f.stop(t)
		f.start(t)
		f.step(t, serveTestStart.Add(time.Minute))
		if !read(t, f)[0].NextAt.Equal(next) || len(f.runs(t)) != 1 {
			t.Fatal("restart repeated or reset occurrence")
		}
		f.step(t, serveTestStart.Add(2*time.Minute))
		waitFor(t, func() bool { runs := f.runs(t); return len(runs) == 2 && runs[0].Status == "succeeded" })
		runs := f.runs(t)
		for _, run := range runs {
			if run.RequestedBy.String != "mcp:test/1" || run.Trigger != "schedule" || !run.EventPath.Valid {
				t.Fatalf("metadata: %+v", run)
			}
			data, err := os.ReadFile(filepath.Join(f.stateDir, run.EventPath.String))
			if err != nil {
				t.Fatal(err)
			}
			var event struct {
				Data struct {
					PR int `json:"pr"`
				} `json:"data"`
			}
			if err := json.Unmarshal(data, &event); err != nil || event.Data.PR != 42 {
				t.Fatalf("event: %s %v", data, err)
			}
		}
		if runs[0].EventPath == runs[1].EventPath {
			t.Fatal("runs shared an event file")
		}
		f.step(t, serveTestStart.Add(3*time.Minute))
		f.step(t, serveTestStart.Add(4*time.Minute))
		if len(read(t, f)) != 0 || len(f.runs(t)) != 2 {
			t.Fatal("schedule ran at or after end")
		}
	})
	t.Run("coinciding config occurrence skips second", func(t *testing.T) {
		f := newServeFixture(t, "timezone: UTC\njobs:\n  probe: {schedule: every 1m, overlap: queue, run: ['true']}\n")
		defer f.stop(t)
		f.step(t, serveTestStart)
		create(t, f, "1h")
		f.step(t, serveTestStart.Add(time.Minute))
		waitFor(t, func() bool {
			runs := f.runs(t)
			return len(runs) == 2 && (runs[0].Status == "succeeded" || runs[1].Status == "succeeded")
		})
		skipped := 0
		for _, run := range f.runs(t) {
			if run.Status == "skipped" {
				skipped++
			}
		}
		if skipped != 1 {
			t.Fatalf("coinciding runs: %+v", f.runs(t))
		}
	})
	for _, missed := range []string{"run_once", "skip"} {
		t.Run("downtime "+missed, func(t *testing.T) {
			f := newServeFixture(t, "jobs:\n  probe: {missed: "+missed+", run: ['true']}\n")
			defer f.stop(t)
			create(t, f, "1h")
			f.step(t, serveTestStart.Add(5*time.Minute))
			f.step(t, serveTestStart.Add(5*time.Minute))
			runs := f.runs(t)
			if len(runs) != 1 {
				t.Fatalf("burst or missing: %+v", runs)
			}
			if missed == "skip" && runs[0].Status != "missed" || missed == "run_once" && runs[0].Trigger != "catch_up" {
				t.Fatalf("missed policy: %+v", runs)
			}
			if !read(t, f)[0].NextAt.Equal(serveTestStart.Add(6 * time.Minute)) {
				t.Fatal("downtime lost interval phase")
			}
		})
	}
	for _, change := range []string{"pause", "disable", "digest", "remove", "platform", "project", "ended"} {
		t.Run("permanent removal "+change, func(t *testing.T) {
			original := "jobs:\n  probe: {run: ['true']}\n"
			f := newServeFixture(t, original)
			defer f.stop(t)
			create(t, f, "1h")
			state, err := store.Open(f.stateDir)
			if err != nil {
				t.Fatal(err)
			}
			defer state.Close()
			switch change {
			case "pause":
				err = state.SetPaused(f.project, "probe", true, serveTestStart)
			case "project":
				err = state.DisableProject(f.project, serveTestStart)
			case "disable":
				f.writeConfig(t, "jobs:\n  probe: {run: ['true'], enabled: false}\n")
			case "digest":
				f.writeConfig(t, "jobs:\n  probe: {run: ['false']}\n")
			case "remove":
				f.writeConfig(t, "jobs: {}\n")
			case "platform":
				f.writeConfig(t, "jobs:\n  probe: {run: ['true'], os: [linux], arch: [arm64]}\n")
				f.stop(t)
				f.platform = &config.Platform{OS: "darwin", Arch: "amd64"}
				f.start(t)
			case "ended":
				f.writeConfig(t, "jobs:\n  probe: {run: ['true'], until: '2000-01-01 00:00'}\n")
			}
			if err != nil {
				t.Fatal(err)
			}
			f.step(t, serveTestStart.Add(2*time.Second))
			if len(read(t, f)) != 0 {
				t.Fatal("ineligible schedule retained")
			}
			if err := state.SetPaused(f.project, "probe", false, serveTestStart); err != nil {
				t.Fatal(err)
			}
			if err := state.EnableProject(f.project, nil, map[string]string{}, serveTestStart); err != nil {
				t.Fatal(err)
			}
			f.writeConfig(t, original)
			f.step(t, serveTestStart.Add(2*time.Minute))
			if len(read(t, f)) != 0 || len(f.runs(t)) != 0 {
				t.Fatal("reactivation restored removed schedule")
			}
		})
	}
}

func TestFileStampsDetectPermissionChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vars.env")
	if err := os.WriteFile(path, []byte("SCHEDULE=every 1h\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	before := statPaths([]string{path})
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, beforeInfo.ModTime(), beforeInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatalf("test filesystem changed mtime while changing mode: before=%v after=%v", beforeInfo.ModTime(), afterInfo.ModTime())
	}
	if sameStamps(before, statPaths([]string{path})) {
		t.Fatal("permission change was not detected")
	}
}

func TestServePauseWindows(t *testing.T) {
	const manifest = "timezone: UTC\njobs:\n  tests: {schedule: every 10m, missed: run_once, run: ['true']}\n"
	at := func(minutes int) time.Time { return serveTestStart.Add(time.Duration(minutes) * time.Minute) }
	pause := func(t *testing.T, f *serveFixture, window store.PauseWindow) {
		t.Helper()
		state, err := store.Open(f.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		if _, err := state.PauseJobs(f.project, []string{"tests"}, window, "cli", serveTestStart); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("pending then active then expired", func(t *testing.T) {
		f := newServeFixture(t, manifest)
		defer f.stop(t)
		f.step(t, at(0))
		state, err := store.Open(f.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		queued, err := state.QueueRun(store.QueueRunInput{
			ProjectID: f.projectID(t), Job: "tests", Digest: "test", RequestedBy: "test",
			DueAt: at(5), Now: at(0), JobExists: true, JobEnabled: true,
		})
		_ = state.Close()
		if err != nil || !queued.Created {
			t.Fatalf("queue: %+v %v", queued, err)
		}
		start, end := at(2), at(30)
		pause(t, f, store.PauseWindow{Start: &start, End: &end})
		f.step(t, at(1))
		if runs := f.runs(t); len(runs) != 1 || runs[0].Status != "queued" {
			t.Fatalf("pending window cancelled work: %+v", runs)
		}
		for _, minutes := range []int{2, 10, 20, 30} {
			f.step(t, at(minutes))
		}
		if runs := f.runs(t); len(runs) != 1 || runs[0].Status != "cancelled" {
			t.Fatalf("active window dispatched or kept queued work: %+v", runs)
		}
		f.step(t, at(40))
		runs := f.runs(t)
		if len(runs) != 2 || runs[0].Trigger != "schedule" || runs[0].ScheduledAt.String != store.FormatTime(at(40)) {
			t.Fatalf("after expiry: %+v", runs)
		}
	})
	for _, restart := range []int{35, 45} {
		t.Run(fmt.Sprintf("stopped across expiry restart +%dm", restart), func(t *testing.T) {
			f := newServeFixture(t, manifest)
			defer f.stop(t)
			f.step(t, at(0))
			end := at(30)
			pause(t, f, store.PauseWindow{End: &end})
			f.step(t, at(1))
			f.stop(t)
			f.start(t)
			f.step(t, at(restart))
			runs := f.runs(t)
			if restart == 35 {
				if len(runs) != 0 {
					t.Fatalf("caught up an occurrence inside the window: %+v", runs)
				}
				f.step(t, at(40))
				runs = f.runs(t)
				if len(runs) != 1 || runs[0].Trigger != "schedule" {
					t.Fatalf("first occurrence after window: %+v", runs)
				}
				return
			}
			if len(runs) != 1 || runs[0].Trigger != "catch_up" {
				t.Fatalf("occurrence after window missed offline: %+v", runs)
			}
		})
	}
}

// Deleting a broken optional vars-file link must clear the error and restore
// defaults, even when its parent is nested and the project mtime stays unchanged.
func TestServeVarsFileDanglingToAbsent(t *testing.T) {
	fixture := newServeFixture(t, "vars_file: nested/vars.env\njobs:\n  probe:\n    schedule: ${SCHEDULE:-every 1h}\n    run: 'true'\n")
	defer fixture.stop(t)
	fixture.step(t, serveTestStart)
	path := filepath.Join(fixture.project, "nested", "vars.env")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("SCHEDULE=every 2h\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.step(t, serveTestStart.Add(2*time.Second))
	if message := fixture.configError(t); message != "" {
		t.Fatal(message)
	}
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".missing", path); err != nil {
		t.Fatal(err)
	}
	fixture.step(t, serveTestStart.Add(4*time.Second))
	if message := fixture.configError(t); !strings.Contains(message, "vars_file") {
		t.Fatalf("dangling link error = %q", message)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	fixture.step(t, serveTestStart.Add(6*time.Second))
	if message := fixture.configError(t); message != "" {
		t.Fatalf("deleted broken link did not recover: %s", message)
	}
	fixture.step(t, serveTestStart.Add(time.Hour+6*time.Second))
	waitFor(t, func() bool { return len(fixture.runs(t)) == 1 })
}

type serveFixture struct {
	root, project, stateDir, userConfig string
	stateDirDefault                     string
	listenAddr                          string
	platform                            *config.Platform
	environment                         []string
	logger                              io.Writer
	clock                               atomic.Int64
	now                                 func() time.Time
	ticks                               chan time.Time
	ack                                 chan struct{}
	cancel                              context.CancelFunc
	done                                chan error
}

// IDs for scheduled and queued prompt executions must stay null until dispatch,
// then match the child argv, environment, shared run JSON, and hook payload.
func TestServeAgentSessionIDs(t *testing.T) {
	fixture := newServeFixture(t, "")
	fixture.stop(t)

	recordDir := filepath.Join(fixture.root, "records")
	if err := os.Mkdir(recordDir, 0o700); err != nil {
		t.Fatal(err)
	}
	agent := filepath.Join(fixture.root, "record-agent")
	agentScript := "#!/bin/sh\nprintf '%s\\0' \"$@\" > \"$RECORD_DIR/argv-$NOON_AGENT_SESSION_ID\"\nprintf '%s' \"$NOON_AGENT_SESSION_ID\" > \"$RECORD_DIR/env-$NOON_AGENT_SESSION_ID\"\n"
	if err := os.WriteFile(agent, []byte(agentScript), 0o700); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(fixture.root, "record-hook")
	hookScript := "#!/bin/sh\nprintf '%s' \"$NOON_AGENT_SESSION_ID\" > \"$RECORD_DIR/hook-env-$NOON_RUN_ID\"\ncat > \"$RECORD_DIR/hook-json-$NOON_RUN_ID\"\n"
	if err := os.WriteFile(hook, []byte(hookScript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(fixture.userConfig, "noon"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeUserConfig := func(sessionIDFlag string) {
		t.Helper()
		userConfig := fmt.Sprintf("agents:\n  session:\n    command: [%s]\n    prompt: argument\n    session_id_flag: %s\non_success: [%s]\non_failure: [%s]\n", strconv.Quote(agent), sessionIDFlag, strconv.Quote(hook), strconv.Quote(hook))
		if err := os.WriteFile(filepath.Join(fixture.userConfig, "noon", "config.yaml"), []byte(userConfig), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeUserConfig("--old-session-id")
	fixture.writeConfig(t, `jobs:
  scheduled:
    schedule: every 1m
    prompt: scheduled prompt
    agent: session
  queued:
    prompt: queued prompt
    agent: session
  cancelled:
    prompt: cancelled prompt
    agent: session
`)
	fixture.environment = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + fixture.root, "RECORD_DIR=" + recordDir, "NOON_AGENT_SESSION_ID=inherited-session-leak"}
	fixture.start(t)
	defer fixture.stop(t)
	fixture.step(t, serveTestStart)

	queued := createQueuedRun(t, fixture, "queued", serveTestStart, "")
	cancelled := createQueuedRun(t, fixture, "cancelled", serveTestStart, "")
	if queued.AgentSessionID.Valid || cancelled.AgentSessionID.Valid {
		t.Fatalf("queued runs acquired session IDs before dispatch: queued=%+v cancelled=%+v", queued.AgentSessionID, cancelled.AgentSessionID)
	}
	state, err := store.Open(fixture.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	cancelledRun, err := state.RequestCancelRun(cancelled.ID, serveTestStart)
	if err != nil || cancelledRun.Status != "cancelled" || cancelledRun.AgentSessionID.Valid {
		_ = state.Close()
		t.Fatalf("cancel before dispatch = %+v err=%v, want null session ID", cancelledRun, err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	writeUserConfig("--session-id")
	assertExecution := func(run store.Run, prompt string) {
		t.Helper()
		if !run.AgentSessionID.Valid {
			t.Fatalf("run %d has no session ID: %+v", run.ID, run)
		}
		sessionID := run.AgentSessionID.String
		if len(sessionID) != 36 || sessionID[14] != '4' || !strings.ContainsRune("89ab", rune(sessionID[19])) {
			t.Fatalf("run %d session ID is not UUID v4: %q", run.ID, sessionID)
		}
		argvData, err := os.ReadFile(filepath.Join(recordDir, "argv-"+sessionID))
		if err != nil {
			t.Fatal(err)
		}
		argv := strings.Split(strings.TrimSuffix(string(argvData), "\x00"), "\x00")
		if fmt.Sprint(argv) != fmt.Sprint([]string{"--session-id", sessionID, prompt}) {
			t.Fatalf("child argv = %q, want session flag and ID before prompt %q", argv, prompt)
		}
		if got, err := os.ReadFile(filepath.Join(recordDir, "env-"+sessionID)); err != nil || string(got) != sessionID {
			t.Fatalf("child session environment = %q err=%v, want %s", got, err, sessionID)
		}
		if got, err := os.ReadFile(filepath.Join(recordDir, fmt.Sprintf("hook-env-%d", run.ID))); err != nil || string(got) != sessionID {
			t.Fatalf("hook session environment = %q err=%v, want %s", got, err, sessionID)
		}
		var payload map[string]any
		hookData, err := os.ReadFile(filepath.Join(recordDir, fmt.Sprintf("hook-json-%d", run.ID)))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(hookData, &payload); err != nil {
			t.Fatalf("hook JSON: %v", err)
		}
		hookRun := payload["run"].(map[string]any)
		if hookRun["agent_session_id"] != sessionID {
			t.Fatalf("hook run session ID = %v, want %s", hookRun["agent_session_id"], sessionID)
		}
		inspection, err := store.OpenExisting(fixture.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer inspection.Close()
		shared, err := json.Marshal(app.RunFromStore(inspection, run))
		if err != nil {
			t.Fatal(err)
		}
		var sharedRun map[string]any
		if err := json.Unmarshal(shared, &sharedRun); err != nil || sharedRun["agent_session_id"] != sessionID {
			t.Fatalf("shared run JSON session ID = %v err=%v, want %s", sharedRun["agent_session_id"], err, sessionID)
		}
	}

	fixture.step(t, serveTestStart.Add(2*time.Second))
	waitFor(t, func() bool {
		run := fixture.runByID(t, queued.ID)
		return run.Status == "succeeded" && run.HookStatus.String == "ok"
	})
	queuedRun := fixture.runByID(t, queued.ID)
	assertExecution(queuedRun, "queued prompt")
	fixture.step(t, serveTestStart.Add(time.Minute))
	waitFor(t, func() bool {
		for _, run := range fixture.runs(t) {
			if run.Job == "scheduled" && run.Status == "succeeded" && run.HookStatus.String == "ok" {
				return true
			}
		}
		return false
	})
	var scheduledRun store.Run
	for _, run := range fixture.runs(t) {
		if run.Job == "scheduled" {
			scheduledRun = run
			break
		}
	}
	if scheduledRun.ID == 0 || scheduledRun.Trigger != "schedule" {
		t.Fatalf("scheduled prompt run = %+v", scheduledRun)
	}
	assertExecution(scheduledRun, "scheduled prompt")
	if run := fixture.runByID(t, cancelled.ID); run.AgentSessionID.Valid || run.Status != "cancelled" {
		t.Fatalf("cancelled pre-dispatch run = %+v", run)
	}
}

// A newly selected config must not inherit local execution permission from the
// old selection, and a restored checkout must recover without touching its
// external config file.
func TestServeConfigSelectionRecovery(t *testing.T) {
	fixture := newServeFixture(t, scheduledManifest("every 1m", "true"))
	defer fixture.stop(t)
	fixture.step(t, serveTestStart)
	explicit := filepath.Join(fixture.root, "external.yaml")
	if err := os.WriteFile(explicit, []byte("jobs: [invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(fixture.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if err := state.EnableProject(fixture.project, &explicit, nil, serveTestStart); err != nil {
		t.Fatal(err)
	}
	fixture.step(t, serveTestStart.Add(time.Minute))
	if runs := fixture.runs(t); len(runs) != 0 {
		t.Fatalf("old local configuration dispatched after selection changed: %+v", runs)
	}
	fixture.stop(t)
	if err := os.WriteFile(explicit, []byte(scheduledManifest("every 1m", "true")), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Input{CWD: fixture.project, Project: &fixture.project, File: &explicit, StateDirDefault: fixture.stateDir})
	if err != nil {
		t.Fatal(err)
	}
	digests := map[string]string{}
	for name, job := range cfg.Jobs {
		digests[name] = job.Digest
	}
	if err := state.EnableProject(fixture.project, &explicit, digests, serveTestStart); err != nil {
		t.Fatal(err)
	}
	moved := fixture.project + "-moved"
	if err := os.Rename(fixture.project, moved); err != nil {
		t.Fatal(err)
	}
	fixture.start(t)
	fixture.step(t, serveTestStart.Add(2*time.Minute))
	if fixture.configError(t) == "" {
		t.Fatal("missing checkout did not record config error")
	}
	if err := os.Rename(moved, fixture.project); err != nil {
		t.Fatal(err)
	}
	fixture.step(t, serveTestStart.Add(2*time.Minute+2*time.Second))
	if fixture.configError(t) != "" || len(fixture.states(t)) != 1 {
		t.Fatal("restored checkout did not reload unchanged external config")
	}
	fixture.step(t, serveTestStart.Add(3*time.Minute+2*time.Second))
	// Explicit-config loads still validate the user config, so editing only it must reload.
	userFile := filepath.Join(fixture.userConfig, "noon", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(userFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userFile, []byte("timezone: [invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.step(t, serveTestStart.Add(3*time.Minute+4*time.Second))
	if message := fixture.configError(t); !strings.Contains(message, "config.yaml") || len(fixture.states(t)) != 1 {
		t.Fatalf("user config edit under explicit config: error=%q states=%d", message, len(fixture.states(t)))
	}
	fixture.step(t, serveTestStart.Add(4*time.Minute+2*time.Second))
	fixture.stop(t)
	if runs := fixture.runs(t); len(runs) != 2 {
		t.Fatalf("restored checkout runs with last-good config: %+v", runs)
	}
}

// A persistent config error must be logged once per distinct message, and a
// project that never loaded must not reload (and log) on every tick.
func TestServeLogsPersistentConfigErrorOnce(t *testing.T) {
	fixture := newServeFixture(t, scheduledManifest("every 1m", "true"))
	fixture.stop(t)
	countErrors := func(log *bytes.Buffer) int { return strings.Count(log.String(), "config error") }
	ticks := func(from time.Time) {
		for i := range 6 {
			fixture.step(t, from.Add(time.Duration(i)*time.Second))
		}
	}

	running := &bytes.Buffer{}
	fixture.logger = running
	fixture.start(t)
	fixture.step(t, serveTestStart)
	fixture.writeConfig(t, "jobs: {tests: {schedule: every 1m, runn: ['true']}}\n")
	ticks(serveTestStart.Add(2 * time.Second))
	fixture.writeConfig(t, "jobs: [invalid\n")
	ticks(serveTestStart.Add(10 * time.Second))
	fixture.step(t, serveTestStart.Add(time.Minute))
	waitFor(t, func() bool {
		runs := fixture.runs(t)
		return len(runs) == 1 && runs[0].Status == "succeeded"
	})
	fixture.stop(t)
	if got := countErrors(running); got != 2 {
		t.Fatalf("config error lines across two distinct errors = %d; want 2\n%s", got, running)
	}

	restarted := &bytes.Buffer{}
	fixture.logger = restarted
	fixture.start(t)
	fixture.step(t, serveTestStart.Add(2*time.Minute))
	// Clearing the recorded error exposes any reload, which records it again.
	state, err := store.Open(fixture.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SetProjectConfigError(fixture.projectID(t), ""); err != nil {
		t.Fatal(err)
	}
	_ = state.Close()
	ticks(serveTestStart.Add(2*time.Minute + time.Second))
	if message := fixture.configError(t); message != "" {
		t.Fatalf("never-loaded project reloaded on an unchanged tick: %q", message)
	}
	fixture.stop(t)
	if got := countErrors(restarted); got != 1 {
		t.Fatalf("config error lines after restart = %d; want 1\n%s", got, restarted)
	}
}

func TestServeUserProjectIsolationAndLastGoodReload(t *testing.T) {
	fixture := newServeFixture(t, "jobs: {regular: {run: 'true'}}\n")
	fixture.stop(t)

	userProject, err := config.UserProjectDir(fixture.userConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(userProject, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(fixture.root, "user-cwd")
	command := "pwd >> " + shellQuote(marker)
	userConfig := filepath.Join(userProject, "config.yaml")
	userManifest := fmt.Sprintf("jobs:\n  personal:\n    schedule: every 1m\n    run: %s\n", strconv.Quote(command))
	if err := os.WriteFile(userConfig, []byte(userManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userProject, "noon.yaml"), []byte("jobs: {tree: {schedule: every 1m, run: 'touch tree-ran'}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userProject, ".git", "noon.yaml"), []byte("jobs: {private: {schedule: every 1m, run: 'touch private-ran'}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := config.Input{CWD: fixture.root, UserConfigDir: fixture.userConfig, Project: &userProject, StateDirDefault: fixture.stateDir}
	userConfigSnapshot, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.Enable(userConfigSnapshot, serveTestStart); err != nil {
		t.Fatalf("enable user project: %v", err)
	}
	fixture.start(t)
	fixture.step(t, serveTestStart)

	regular, err := app.ListJobs(config.Input{CWD: fixture.project, UserConfigDir: fixture.userConfig, StateDirDefault: fixture.stateDir}, serveTestStart)
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range regular.Jobs {
		if job.Name == "personal" || job.Name == "tree" || job.Name == "private" {
			t.Fatalf("user/repository job appeared in regular list: %+v", regular.Jobs)
		}
	}

	waitForUserRuns := func(count int) {
		t.Helper()
		state, err := store.OpenExisting(fixture.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		waitFor(t, func() bool {
			runs, err := state.RunsForProject(userProject, "", 50)
			return err == nil && len(runs) == count && runs[0].Status == "succeeded"
		})
	}

	fixture.step(t, serveTestStart.Add(time.Minute))
	waitFor(t, func() bool {
		data, err := os.ReadFile(marker)
		return err == nil && strings.TrimSpace(string(data)) == userProject
	})
	// Output can arrive before completion is persisted. Advancing the clock then
	// would skip the next occurrence under the default overlap policy.
	waitForUserRuns(1)
	broken := "jobs: {personal: {schedule: every day, run: 'true'}}\n"
	if err := os.WriteFile(userConfig, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.step(t, serveTestStart.Add(time.Minute+2*time.Second))
	state, err := store.OpenExisting(fixture.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	message, _, err := state.ProjectConfigError(userProject)
	_ = state.Close()
	if err != nil || !strings.Contains(message, "config.yaml") || !strings.Contains(message, "every day") {
		t.Fatalf("broken user config error=%q err=%v", message, err)
	}
	fixture.step(t, serveTestStart.Add(2*time.Minute))
	waitFor(t, func() bool {
		data, err := os.ReadFile(marker)
		return err == nil && strings.Count(string(data), "\n") == 2
	})
	data, err := os.ReadFile(marker)
	if err != nil || strings.TrimSpace(string(data)) != userProject+"\n"+userProject {
		t.Fatalf("last-good user schedule output=%q err=%v", data, err)
	}
	waitForUserRuns(2)
	fixture.stop(t)

	state, err = store.OpenExisting(fixture.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	userRuns, err := state.RunsForProject(userProject, "", 50)
	if err != nil {
		_ = state.Close()
		t.Fatal(err)
	}
	regularRuns, err := state.RunsForProject(fixture.project, "", 50)
	_ = state.Close()
	if err != nil || len(userRuns) != 2 || len(regularRuns) != 0 || userRuns[0].Job != "personal" || userRuns[1].Job != "personal" {
		t.Fatalf("user/regular runs: user=%+v regular=%+v err=%v", userRuns, regularRuns, err)
	}
}

func TestServeLifecycleHooks(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "hook.json")
	hookCommand := "cat > " + shellQuote(marker)
	manifest := fmt.Sprintf("jobs:\n  tests:\n    schedule: every 1m\n    run: 'true'\n    on_success: %s\n", strconv.Quote(hookCommand))
	fixture := newServeFixture(t, manifest)
	defer fixture.stop(t)
	fixture.step(t, serveTestStart)
	fixture.step(t, serveTestStart.Add(time.Minute))
	waitFor(t, func() bool {
		runs := fixture.runs(t)
		return len(runs) == 1 && runs[0].HookStatus.Valid && runs[0].HookStatus.String == "ok"
	})
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	var input map[string]any
	if err := json.Unmarshal(data, &input); err != nil {
		t.Fatalf("scheduled hook stdin is not JSON: %v: %s", err, data)
	}
	project := input["project"].(map[string]any)
	run := input["run"].(map[string]any)
	if input["schema_version"] != float64(1) || project["path"] != fixture.project || run["status"] != "succeeded" || run["trigger"] != "schedule" {
		t.Fatalf("scheduled hook payload: %+v", input)
	}
	if hook := run["hook"].(map[string]any); hook["event"] != "on_success" || hook["status"] != "running" {
		t.Fatalf("scheduled hook transition: %+v", run["hook"])
	}
	stored := fixture.runs(t)[0]
	if stored.Status != "succeeded" || stored.HookStatus.String != "ok" || !stored.HookExitCode.Valid || stored.HookExitCode.Int64 != 0 {
		t.Fatalf("scheduled hook result: %+v", stored)
	}
}

func TestServeNoopLifecycle(t *testing.T) {
	fixtureDir := t.TempDir()
	failedOnce := filepath.Join(fixtureDir, "failed-once")
	noopedOnce := filepath.Join(fixtureDir, "nooped-once")
	run := fmt.Sprintf("if [ ! -e %s ]; then touch %s; exit 3; fi; if [ ! -e %s ]; then touch %s; exit 78; fi; exit 0",
		shellQuote(failedOnce), shellQuote(failedOnce), shellQuote(noopedOnce), shellQuote(noopedOnce))
	failureHook := filepath.Join(fixtureDir, "failure-hook")
	successHook := filepath.Join(fixtureDir, "success-hook")
	manifest := fmt.Sprintf("jobs:\n  poll:\n    schedule: every 1m\n    run: %s\n    noop_exit_code: 78\n    on_failure: %s\n    on_success: %s\n",
		strconv.Quote(run), strconv.Quote("echo $NOON_STATUS >> "+shellQuote(failureHook)), strconv.Quote("echo $NOON_PREVIOUS_STATUS >> "+shellQuote(successHook)))
	fixture := newServeFixture(t, manifest)
	defer fixture.stop(t)
	fixture.step(t, serveTestStart)

	for i, expected := range []string{"failed", "noop", "succeeded"} {
		fixture.step(t, serveTestStart.Add(time.Duration(i+1)*time.Minute))
		wantRuns := i + 1
		waitFor(t, func() bool {
			runs := fixture.runs(t)
			if len(runs) != wantRuns || runs[0].Status != expected {
				return false
			}
			return expected == "noop" || (runs[0].HookStatus.Valid && runs[0].HookStatus.String == "ok")
		})
	}

	failureData, err := os.ReadFile(failureHook)
	if err != nil || string(failureData) != "failed\n" {
		t.Fatalf("failure hook ran for noop: output=%q err=%v", failureData, err)
	}
	successData, err := os.ReadFile(successHook)
	if err != nil || string(successData) != "failed\n" {
		t.Fatalf("success hook did not receive last result, or ran for noop: output=%q err=%v", successData, err)
	}
	runs := fixture.runs(t)
	if len(runs) != 3 || runs[0].Status != "succeeded" || runs[1].Status != "noop" || !runs[1].ExitCode.Valid || runs[1].ExitCode.Int64 != 78 || runs[2].Status != "failed" {
		t.Fatalf("failed/noop/succeeded sequence = %+v", runs)
	}
}

func TestServeNoopDoesNotOverrideStops(t *testing.T) {
	command := "trap 'exit 78' TERM; while :; do sleep 0.01; done"
	t.Run("timeout", func(t *testing.T) {
		manifest := fmt.Sprintf("jobs:\n  poll:\n    schedule: every 1m\n    run: %s\n    timeout: 1s\n    noop_exit_code: 78\n", strconv.Quote(command))
		fixture := newServeFixture(t, manifest)
		defer fixture.stop(t)
		fixture.step(t, serveTestStart)
		fixture.step(t, serveTestStart.Add(time.Minute))
		waitFor(t, func() bool {
			runs := fixture.runs(t)
			return len(runs) == 1 && runs[0].Status == "timed_out"
		})
	})

	t.Run("cancellation", func(t *testing.T) {
		manifest := fmt.Sprintf("jobs:\n  poll:\n    schedule: every 1m\n    run: %s\n    noop_exit_code: 78\n", strconv.Quote(command))
		fixture := newServeFixture(t, manifest)
		defer fixture.stop(t)
		fixture.step(t, serveTestStart)
		fixture.step(t, serveTestStart.Add(time.Minute))
		waitFor(t, func() bool {
			runs := fixture.runs(t)
			return len(runs) == 1 && runs[0].Status == "running"
		})
		runID := fixture.runs(t)[0].ID
		state, err := store.Open(fixture.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := state.RequestCancelRun(runID, serveTestStart.Add(time.Minute)); err != nil {
			_ = state.Close()
			t.Fatal(err)
		}
		if err := state.Close(); err != nil {
			t.Fatal(err)
		}
		fixture.step(t, serveTestStart.Add(time.Minute+time.Second))
		waitFor(t, func() bool {
			runs := fixture.runs(t)
			return len(runs) == 1 && runs[0].Status == "cancelled"
		})
	})
}

func TestServePlatformEligibility(t *testing.T) {
	mismatchMarker := filepath.Join(t.TempDir(), "unsupported-ran")
	matchMarker := filepath.Join(t.TempDir(), "supported-ran")
	manifest := fmt.Sprintf("jobs:\n  elsewhere:\n    os: [darwin]\n    schedule: every 1m\n    run: [touch, %q]\n  here:\n    os: [linux]\n    arch: [amd64]\n    schedule: every 1m\n    run: [touch, %q]\n", mismatchMarker, matchMarker)
	fixture := newServeFixture(t, manifest)
	defer fixture.stop(t)
	fixture.stop(t)
	fixture.platform = &config.Platform{OS: "linux", Arch: "amd64"}
	fixture.start(t)

	fixture.step(t, serveTestStart)
	states := fixture.states(t)
	if len(states) != 1 || states[0].Job != "here" {
		t.Fatalf("platform-ineligible job got schedule state: %+v", states)
	}

	state, err := store.Open(fixture.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := state.QueueRun(store.QueueRunInput{
		ProjectID: fixture.projectID(t), Job: "elsewhere", Digest: "test", RequestedBy: "test",
		DueAt: serveTestStart, Now: serveTestStart, JobExists: true, JobEnabled: true,
	})
	_ = state.Close()
	if err != nil || !queued.Created {
		t.Fatalf("seed previously queued nonmatching run: %+v err=%v", queued, err)
	}

	fixture.step(t, serveTestStart.Add(5*time.Minute))
	waitFor(t, func() bool {
		for _, run := range fixture.runs(t) {
			if run.Job == "here" && run.Status == "succeeded" {
				return true
			}
		}
		return false
	})
	fixture.stop(t)

	if _, err := os.Stat(mismatchMarker); !os.IsNotExist(err) {
		t.Fatalf("platform-ineligible job ran: %v", err)
	}
	if _, err := os.Stat(matchMarker); err != nil {
		t.Fatalf("matching job did not run: %v", err)
	}
	runs := fixture.runs(t)
	if len(runs) != 2 {
		t.Fatalf("runs = %+v; want one cancelled queued run and one catch-up", runs)
	}
	statuses := map[string]store.Run{}
	for _, run := range runs {
		statuses[run.Job] = run
	}
	if statuses["elsewhere"].Status != "cancelled" {
		t.Fatalf("queued nonmatching job was not cancelled: %+v", statuses["elsewhere"])
	}
	if statuses["here"].Status != "succeeded" || statuses["here"].Trigger != "catch_up" {
		t.Fatalf("matching job failed to catch up normally: %+v", statuses["here"])
	}
	states = fixture.states(t)
	if len(states) != 1 || states[0].Job != "here" {
		t.Fatalf("post-dispatch schedule state = %+v", states)
	}
}

func TestServe(t *testing.T) {
	t.Run("(a) due job runs exactly once with schedule trigger", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		command := `printf '%s %s' "$NOON_TRIGGER" "$NOON_SCHEDULED_AT" > ` + shellQuote(marker)
		fixture := newServeFixture(t, scheduledManifest("every 1m", command))
		fixture.step(t, serveTestStart)
		fixture.step(t, serveTestStart.Add(time.Minute))
		waitFor(t, func() bool {
			data, err := os.ReadFile(marker)
			return err == nil && string(data) == "schedule 2026-10-16T00:01:00Z"
		})
		data, err := os.ReadFile(marker)
		if err != nil || string(data) != "schedule 2026-10-16T00:01:00Z" {
			t.Fatalf("scheduled environment = %q err=%v", data, err)
		}
		fixture.step(t, serveTestStart.Add(time.Minute))
		fixture.stop(t)
		runs := fixture.runs(t)
		if len(runs) != 1 || runs[0].Trigger != "schedule" {
			t.Fatalf("runs = %+v; want one schedule run", runs)
		}
	})

	t.Run("(b) downtime creates one catch_up and no burst", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		fixture := newServeFixture(t, scheduledManifest("every 1m", "touch "+shellQuote(marker)))
		fixture.step(t, serveTestStart)
		fixture.step(t, serveTestStart.Add(5*time.Minute))
		waitFor(t, func() bool { _, err := os.Stat(marker); return err == nil })
		fixture.step(t, serveTestStart.Add(5*time.Minute))
		fixture.stop(t)
		runs := fixture.runs(t)
		if len(runs) != 1 || runs[0].Trigger != "catch_up" {
			t.Fatalf("runs = %+v; want one catch_up run", runs)
		}
	})

	t.Run("(c) invalid edit keeps last valid jobs and fixing clears error", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		fixture := newServeFixture(t, scheduledManifest("every 1m", "touch "+shellQuote(marker)))
		fixture.step(t, serveTestStart)
		fixture.writeConfig(t, "jobs: [invalid\n")
		fixture.step(t, serveTestStart.Add(2*time.Second))
		if message := fixture.configError(t); !strings.Contains(message, "/.git/noon.yaml:") {
			t.Fatalf("config error = %q; want source file and line", message)
		}
		fixture.step(t, serveTestStart.Add(121*time.Second))
		waitFor(t, func() bool { _, err := os.Stat(marker); return err == nil })
		fixture.writeConfig(t, scheduledManifest("every 2m", "touch "+shellQuote(marker)))
		fixture.step(t, serveTestStart.Add(124*time.Second))
		if message := fixture.configError(t); message != "" {
			t.Fatalf("config error after repair = %q", message)
		}
		fixture.stop(t)
		runs := fixture.runs(t)
		if len(runs) != 1 || runs[0].Trigger != "catch_up" {
			t.Fatalf("last valid job did not run once: %+v", runs)
		}
		states := fixture.states(t)
		if len(states) != 1 || states[0].ScheduleKey != "every 2m|Local" {
			t.Fatalf("fixed config schedule state: %+v", states)
		}
	})

	t.Run("(d) shutdown interrupts and kills the running process group", func(t *testing.T) {
		childFile := filepath.Join(t.TempDir(), "child.pid")
		command := fmt.Sprintf(`trap "" TERM; (echo $$ > %s; trap "" TERM; while :; do :; done) & wait`, shellQuote(childFile))
		fixture := newServeFixture(t, scheduledManifest("every 1m", command))
		fixture.step(t, serveTestStart)
		fixture.step(t, serveTestStart.Add(time.Minute))
		waitFor(t, func() bool {
			data, err := os.ReadFile(childFile)
			return err == nil && strings.HasSuffix(string(data), "\n")
		})
		data, err := os.ReadFile(childFile)
		if err != nil {
			t.Fatal(err)
		}
		childPID, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			t.Fatal(err)
		}
		identity, err := runner.ProcessStartIdentity(childPID)
		if err != nil {
			t.Fatalf("identify child %d: %v", childPID, err)
		}
		fixture.stop(t)
		runs := fixture.runs(t)
		if len(runs) != 1 || runs[0].Status != "interrupted" || !runs[0].PGID.Valid {
			t.Fatalf("shutdown run = %+v; want interrupted with process group", runs)
		}
		waitFor(t, func() bool {
			alive, err := runner.ProcessOwnerAlive(childPID, identity)
			return err != nil || !alive
		})
	})

	t.Run("(e) dead previous scheduler runs are interrupted and not rerun", func(t *testing.T) {
		fixture := newServeFixture(t, scheduledManifest("every 1h", "true"))
		owner := exec.Command("sh", "-c", "sleep 60")
		if err := owner.Start(); err != nil {
			t.Fatal(err)
		}
		pid := owner.Process.Pid
		identity, err := runner.ProcessStartIdentity(pid)
		if err != nil {
			t.Fatal(err)
		}
		if err := owner.Process.Signal(syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		_ = owner.Wait()
		fixture.stop(t)
		state, err := store.Open(fixture.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		stale, err := state.CreateRun(store.NewRun{ProjectID: fixture.projectID(t), Job: "tests", Trigger: "schedule", Digest: "old", Now: serveTestStart, OwnerPID: pid, OwnerStart: identity})
		if err != nil {
			t.Fatal(err)
		}
		if err := state.Close(); err != nil {
			t.Fatal(err)
		}
		fixture.start(t)
		fixture.step(t, serveTestStart)
		fixture.stop(t)
		result := fixture.runByID(t, stale.ID)
		if result.Status != "interrupted" {
			t.Fatalf("stale run status = %q", result.Status)
		}
		if runs := fixture.runs(t); len(runs) != 1 {
			t.Fatalf("stale run was scheduled again: %+v", runs)
		}
	})

	t.Run("(f) disabling a project stops later scheduled runs", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "runs")
		fixture := newServeFixture(t, scheduledManifest("every 1m", "printf x >> "+shellQuote(marker)))
		fixture.step(t, serveTestStart)
		fixture.step(t, serveTestStart.Add(time.Minute))
		waitFor(t, func() bool { data, err := os.ReadFile(marker); return err == nil && len(data) == 1 })
		state, err := store.Open(fixture.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := state.DisableProject(fixture.project, serveTestStart.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		_ = state.Close()
		fixture.step(t, serveTestStart.Add(2*time.Minute))
		fixture.stop(t)
		if runs := fixture.runs(t); len(runs) != 1 {
			t.Fatalf("disabled project continued scheduling: %+v", runs)
		}
	})

	t.Run("(g) disable and re-enable clears overdue phase while stopped", func(t *testing.T) {
		fixture := newServeFixture(t, scheduledManifest("every 1m", "true"))
		fixture.step(t, serveTestStart)
		fixture.stop(t)
		state, err := store.Open(fixture.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := state.DisableProject(fixture.project, serveTestStart.Add(4*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := state.EnableProject(fixture.project, nil, map[string]string{}, serveTestStart.Add(4*time.Minute)); err != nil {
			t.Fatal(err)
		}
		_ = state.Close()
		fixture.start(t)
		fixture.step(t, serveTestStart.Add(5*time.Minute))
		fixture.stop(t)
		if runs := fixture.runs(t); len(runs) != 0 {
			t.Fatalf("re-enabled project caught up stale run: %+v", runs)
		}
		states := fixture.states(t)
		if len(states) != 1 || states[0].NextAt != store.FormatTime(serveTestStart.Add(6*time.Minute)) {
			t.Fatalf("re-enabled interval phase = %+v", states)
		}
	})

	t.Run("(h) a local config file created after startup is loaded", func(t *testing.T) {
		fixture := newServeFixture(t, "")
		fixture.step(t, serveTestStart)
		fixture.writeConfig(t, scheduledManifest("every 1m", "true"))
		fixture.step(t, serveTestStart.Add(2*time.Second))
		fixture.stop(t)
		states := fixture.states(t)
		if len(states) != 1 || states[0].ScheduleKey != "every 1m|Local" {
			t.Fatalf("created local config was not scheduled: %+v", states)
		}
	})
}

func scheduledManifest(schedule, run string) string {
	return fmt.Sprintf("jobs:\n  tests:\n    schedule: %s\n    run: '%s'\n", schedule, strings.ReplaceAll(run, "'", "''"))
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }

func newServeFixture(t *testing.T, manifest string) *serveFixture {
	t.Helper()
	fixture := &serveFixture{root: t.TempDir(), ticks: make(chan time.Time), ack: make(chan struct{}, 20), done: make(chan error, 1)}
	fixture.project = filepath.Join(fixture.root, "project")
	if err := os.MkdirAll(filepath.Join(fixture.project, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	var err error
	fixture.project, err = filepath.EvalSymlinks(fixture.project)
	if err != nil {
		t.Fatal(err)
	}
	fixture.stateDir = filepath.Join(fixture.root, "state")
	fixture.userConfig = filepath.Join(fixture.root, "user-config")
	if err := os.MkdirAll(fixture.userConfig, 0o700); err != nil {
		t.Fatal(err)
	}
	fixture.clock.Store(serveTestStart.UnixNano())
	if manifest != "" {
		fixture.writeConfig(t, manifest)
	}
	state, err := store.Open(fixture.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.EnableProject(fixture.project, nil, map[string]string{}, serveTestStart); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	fixture.start(t)
	return fixture
}

func (f *serveFixture) start(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	f.cancel = cancel
	logger := f.logger
	if logger == nil {
		logger = io.Discard
	}
	environment := f.environment
	if environment == nil {
		environment = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.root}
	}
	stateDirDefault := f.stateDirDefault
	if stateDirDefault == "" {
		stateDirDefault = f.stateDir
	}
	go func() {
		f.done <- Serve(ctx, ServeOptions{
			StateDir: f.stateDir, StateDirDefault: stateDirDefault, UserConfigDir: f.userConfig, Version: "test",
			Environment: environment, ListenAddr: f.listenAddr, Platform: f.platform,
			Now: func() time.Time {
				if f.now != nil {
					return f.now()
				}
				return time.Unix(0, f.clock.Load()).UTC()
			}, Ticks: f.ticks,
			KillGrace: 20 * time.Millisecond, Logger: logger, IgnoreSignals: true, OnTick: func() { f.ack <- struct{}{} },
		})
	}()
}

func (f *serveFixture) step(t *testing.T, now time.Time) {
	t.Helper()
	f.clock.Store(now.UnixNano())
	select {
	case f.ticks <- now:
	case err := <-f.done:
		t.Fatalf("scheduler exited before tick: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting to send scheduler tick")
	}
	select {
	case <-f.ack:
	case err := <-f.done:
		t.Fatalf("scheduler exited before completing tick: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for scheduler tick completion")
	}
}

func (f *serveFixture) stop(t *testing.T) {
	t.Helper()
	if f.cancel == nil {
		return
	}
	f.cancel()
	select {
	case err := <-f.done:
		f.cancel = nil
		if err != nil {
			t.Fatalf("scheduler shutdown: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("scheduler did not stop")
	}
}

func (f *serveFixture) writeConfig(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.project, ".git", "noon.yaml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *serveFixture) runs(t *testing.T) []store.Run {
	t.Helper()
	state, err := store.OpenExisting(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	runs, err := state.RunsForProject(f.project, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

func (f *serveFixture) projectID(t *testing.T) int64 {
	t.Helper()
	state, err := store.OpenExisting(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	snapshot, err := state.ReadSchedulerSnapshot(serveTestStart)
	if err != nil || len(snapshot.Projects) != 1 {
		t.Fatalf("project snapshot: %+v %v", snapshot, err)
	}
	return snapshot.Projects[0].ID
}

func (f *serveFixture) runByID(t *testing.T, id int64) store.Run {
	t.Helper()
	state, err := store.OpenExisting(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	run, err := state.RunByID(id)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func (f *serveFixture) states(t *testing.T) []store.PersistedJobState {
	t.Helper()
	state, err := store.OpenExisting(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	states, err := state.ScheduleStatesForProject(f.project)
	if err != nil {
		t.Fatal(err)
	}
	return states
}

func (f *serveFixture) configError(t *testing.T) string {
	t.Helper()
	state, err := store.OpenExisting(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	message, _, err := state.ProjectConfigError(f.project)
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if condition() {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("timed out waiting for process condition")
		case <-ticker.C:
		}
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

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A transient tick error (including a post-commit pruneRuns error after
// ScheduleTick commits started runs) must log once without interrupting active
// or newly committed jobs, and recover cleanly on the next tick.
func TestServeTickTransientErrorRecovery(t *testing.T) {
	slowStarted := filepath.Join(t.TempDir(), "slow-started")
	slowRelease := filepath.Join(t.TempDir(), "slow-release")
	manifest := fmt.Sprintf(`jobs:
  slow:
    schedule: every 1m
    parallel: true
    run: "touch %s; while [ ! -f %s ]; do sleep 0.01; done"
  cleanup:
    schedule: every 1m
    missed: skip
    parallel: true
    run: ["true"]
  other:
    schedule: every 1m
    parallel: true
    run: ["true"]
`, slowStarted, slowRelease)

	logs := &syncBuffer{}
	f := newServeFixture(t, manifest)
	f.stop(t)
	f.logger = logs
	f.start(t)
	defer f.stop(t)

	// Seed 10 terminal runs for cleanup with the oldest run's log_path pointing
	// to a non-empty directory so post-commit pruneRuns returns an unlink error
	// once a newer terminal run pushes it past the 10-log retention window.
	projectID := f.projectID(t)
	blockedPath := filepath.Join(f.stateDir, "logs", fmt.Sprint(projectID), "blocked.log")
	if err := os.MkdirAll(filepath.Join(blockedPath, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		run, err := state.CreateRun(store.NewRun{
			ProjectID: projectID, Job: "cleanup", Trigger: "manual", Digest: "test",
			Now: serveTestStart.Add(time.Duration(i-100) * time.Second),
		})
		if err != nil {
			t.Fatal(err)
		}
		exit := 0
		outcome := store.Outcome{
			Status: "succeeded", FinishedAt: serveTestStart.Add(time.Duration(i-100) * time.Second), ExitCode: &exit,
		}
		if i == 0 {
			outcome.LogPath = filepath.ToSlash(filepath.Join("logs", fmt.Sprint(projectID), "blocked.log"))
		}
		if err := state.FinishRun(run.ID, projectID, "cleanup", outcome); err != nil {
			t.Fatal(err)
		}
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	// Tick 1: initialize schedule watermarks.
	f.step(t, serveTestStart)

	// Tick 2: slow becomes due and starts running.
	f.step(t, serveTestStart.Add(time.Minute))
	waitFor(t, func() bool {
		_, err := os.Stat(slowStarted)
		return err == nil
	})
	var slowRunID int64
	for _, r := range f.runs(t) {
		if r.Job == "slow" && r.Status == "running" {
			slowRunID = r.ID
			break
		}
	}
	if slowRunID == 0 {
		t.Fatalf("did not find running slow job: %+v", f.runs(t))
	}
	// Wait for the first other run to finish so we can observe the next one.
	waitFor(t, func() bool {
		for _, r := range f.runs(t) {
			if r.Job == "other" && r.Status == "succeeded" {
				return true
			}
		}
		return false
	})

	// Tick 3: jump past two minutes so cleanup records a missed (terminal) run
	// triggering post-commit pruneRuns failure, while other is also committed as
	// started in the same ScheduleTick transaction.
	f.step(t, serveTestStart.Add(3*time.Minute+5*time.Second))

	// Both the already-running slow job and the newly committed other run must
	// survive the post-commit prune error.
	waitFor(t, func() bool {
		otherSucceeded := 0
		for _, r := range f.runs(t) {
			if r.Job == "other" && r.Status == "succeeded" {
				otherSucceeded++
			}
		}
		return otherSucceeded >= 2
	})
	if got := f.runByID(t, slowRunID); got.Status != "running" {
		t.Fatalf("slow job was interrupted by transient tick error: %+v", got)
	}
	if count := strings.Count(logs.String(), "tick error"); count != 1 {
		t.Fatalf("expected 1 tick error log, got %d:\n%s", count, logs.String())
	}

	// Tick 4: same prune error repeats -> error log must be deduplicated.
	f.step(t, serveTestStart.Add(5*time.Minute+5*time.Second))
	if count := strings.Count(logs.String(), "tick error"); count != 1 {
		t.Fatalf("expected deduplicated tick error log (count 1), got %d:\n%s", count, logs.String())
	}

	// Clear the blocking directory so the next tick recovers cleanly.
	if err := os.RemoveAll(blockedPath); err != nil {
		t.Fatal(err)
	}
	f.step(t, serveTestStart.Add(5*time.Minute+6*time.Second))
	if !strings.Contains(logs.String(), "tick recovered") {
		t.Fatalf("expected tick recovered log:\n%s", logs.String())
	}

	// Release slow and verify it finishes cleanly as succeeded.
	if err := os.WriteFile(slowRelease, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		return f.runByID(t, slowRunID).Status == "succeeded"
	})
}

// Losing scheduler ownership in the database must remain fatal so two
// schedulers never operate on the same state directory.
func TestServeOwnershipLossIsFatal(t *testing.T) {
	f := newServeFixture(t, "jobs:\n  ok:\n    schedule: every 1m\n    run: ['true']\n")
	defer func() {
		if f.cancel != nil {
			f.cancel()
		}
	}()
	f.step(t, serveTestStart)

	state, err := store.Open(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SetScheduler(store.SchedulerRecord{
		PID:           os.Getpid() + 1000,
		StartIdentity: "stolen-owner",
		Version:       "test",
		StartedAt:     store.FormatTime(serveTestStart),
		HeartbeatAt:   store.FormatTime(serveTestStart),
	}); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	f.clock.Store(serveTestStart.Add(time.Second).UnixNano())
	f.ticks <- serveTestStart.Add(time.Second)
	select {
	case err := <-f.done:
		f.cancel = nil
		if !errors.Is(err, store.ErrOwnershipLost) {
			t.Fatalf("Serve error = %v, want store.ErrOwnershipLost", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not exit after ownership loss")
	}
}

// Cancelling Serve while a slow hook is executing must cancel the hook promptly
// within KillGrace rather than blocking shutdown for the hook's 30s timeout.
func TestServeShutdownCancelsSlowHook(t *testing.T) {
	hookStarted := filepath.Join(t.TempDir(), "hook-started")
	manifest := fmt.Sprintf(`jobs:
  fast:
    schedule: every 1m
    run: ["true"]
    on_success: "touch %s; sleep 30"
`, hookStarted)

	f := newServeFixture(t, manifest)
	defer f.stop(t)

	f.step(t, serveTestStart)
	f.step(t, serveTestStart.Add(time.Minute))
	waitFor(t, func() bool {
		_, err := os.Stat(hookStarted)
		return err == nil
	})

	start := time.Now()
	f.stop(t)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Serve shutdown waited %s for slow hook, want prompt cancellation within KillGrace", elapsed)
	}
	runs := f.runs(t)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v, want 1", runs)
	}
	if runs[0].Status != "succeeded" {
		t.Fatalf("run status = %q, want succeeded", runs[0].Status)
	}
	if runs[0].HookStatus.String != "failed" || !runs[0].HookExitCode.Valid || runs[0].HookExitCode.Int64 == 0 {
		t.Fatalf("hook state = status:%q exit:%+v, want failed nonzero", runs[0].HookStatus.String, runs[0].HookExitCode)
	}
}

func TestServeStructuredResult(t *testing.T) {
	manifest := `jobs:
  ok-job:
    schedule: every 1m
    parallel: true
    run: |
      printf '{"schema_version":1,"summary":"scheduled review clean","findings":[{"severity":"info","title":"Checked 4 PRs"}]}' > "$NOON_RESULT_FILE"
  fail-claim:
    schedule: every 1m
    parallel: true
    run: |
      printf '{"schema_version":1,"summary":"all passed"}' > "$NOON_RESULT_FILE"
      exit 1
  oversized-job:
    schedule: every 1m
    parallel: true
    run: |
      printf '{"schema_version":1,"summary":"%017000d"}' 0 > "$NOON_RESULT_FILE"
`
	f := newServeFixture(t, manifest)
	defer f.stop(t)
	f.step(t, serveTestStart)
	f.step(t, serveTestStart.Add(61*time.Second))
	waitFor(t, func() bool {
		runs := f.runs(t)
		if len(runs) != 3 {
			return false
		}
		for _, r := range runs {
			if r.Status == "queued" || r.Status == "running" {
				return false
			}
		}
		return true
	})

	state, err := store.OpenExisting(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	byJob := map[string]app.Run{}
	for _, r := range f.runs(t) {
		byJob[r.Job] = app.RunFromStore(state, r)
	}

	okRun := byJob["ok-job"]
	if okRun.Status != "succeeded" || okRun.ResultStatus != "ok" || okRun.Result == nil || okRun.Result.Summary != "scheduled review clean" || len(okRun.Result.Findings) != 1 {
		t.Fatalf("ok-job = %+v", okRun)
	}
	failRun := byJob["fail-claim"]
	if failRun.Status != "failed" || failRun.ResultStatus != "ok" || failRun.Result == nil || failRun.Result.Summary != "all passed" {
		t.Fatalf("fail-claim must remain failed despite claiming all passed: %+v", failRun)
	}
	overRun := byJob["oversized-job"]
	if overRun.Status != "succeeded" || overRun.ResultStatus != "oversized" || overRun.Result != nil || overRun.ResultError == "" {
		t.Fatalf("oversized-job = %+v", overRun)
	}
}

// Serve must enforce Options.MaxConcurrentRuns across multiple due projects and
// dispatch waiting runs once active slots free up.
func TestServeMaxConcurrentRuns(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	userConfig := filepath.Join(root, "xdg")
	gateDir := filepath.Join(root, "gates")
	if err := os.MkdirAll(gateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	releaseFile := filepath.Join(gateDir, "release")

	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	projects := make([]string, 0, 4)
	for i := 1; i <= 4; i++ {
		project := filepath.Join(root, fmt.Sprintf("repo-%d", i))
		projects = append(projects, project)
		if err := os.MkdirAll(filepath.Join(project, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		startedFile := filepath.Join(gateDir, fmt.Sprintf("started-%d", i))
		manifest := fmt.Sprintf("jobs:\n  work:\n    schedule: every 1m\n    run: \"touch %s; while [ ! -f %s ]; do sleep 0.02; done\"\n", startedFile, releaseFile)
		if err := os.WriteFile(filepath.Join(project, ".git", "noon.yaml"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := state.EnableProject(project, nil, map[string]string{}, serveTestStart); err != nil {
			t.Fatal(err)
		}
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	allRuns := func() []store.Run {
		t.Helper()
		st, err := store.OpenExisting(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		var out []store.Run
		for _, p := range projects {
			runs, err := st.RunsForProject(p, "", 50)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, runs...)
		}
		return out
	}

	var logs syncBuffer
	f := &serveFixture{
		root:       root,
		stateDir:   stateDir,
		userConfig: userConfig,
		ticks:      make(chan time.Time, 8),
		ack:        make(chan struct{}, 8),
		done:       make(chan error, 1),
		logger:     &logs,
	}
	f.clock.Store(serveTestStart.UnixNano())
	ctx, cancel := context.WithCancel(context.Background())
	f.cancel = cancel
	go func() {
		f.done <- Serve(ctx, ServeOptions{
			StateDir:          f.stateDir,
			StateDirDefault:   f.stateDir,
			UserConfigDir:     f.userConfig,
			Version:           "test",
			Environment:       []string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.root},
			MaxConcurrentRuns: 2,
			Now:               func() time.Time { return time.Unix(0, f.clock.Load()).UTC() },
			Ticks:             f.ticks,
			KillGrace:         20 * time.Millisecond,
			Logger:            &logs,
			IgnoreSignals:     true,
			OnTick:            func() { f.ack <- struct{}{} },
		})
	}()
	defer f.stop(t)

	// First tick seeds schedules; second tick makes all 4 projects due simultaneously.
	f.step(t, serveTestStart)
	f.step(t, serveTestStart.Add(time.Minute))

	waitFor(t, func() bool {
		runs := allRuns()
		running, queued := 0, 0
		for _, r := range runs {
			switch r.Status {
			case "running":
				running++
			case "queued":
				queued++
			}
		}
		return running == 2 && queued == 2
	})

	// Another tick while still blocked must not exceed 2 concurrent runs.
	f.step(t, serveTestStart.Add(time.Minute+time.Second))
	runningCount := 0
	for _, r := range allRuns() {
		if r.Status == "running" {
			runningCount++
		}
	}
	if runningCount != 2 {
		t.Fatalf("concurrent running jobs = %d, want 2", runningCount)
	}
	if !strings.Contains(logs.String(), "max_concurrent_runs=2") {
		t.Fatalf("startup log missing max_concurrent_runs=2:\n%s", logs.String())
	}

	// Release jobs and verify all 4 complete.
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		f.step(t, serveTestStart.Add(time.Minute+2*time.Second))
		succeeded := 0
		for _, r := range allRuns() {
			if r.Status == "succeeded" {
				succeeded++
			}
		}
		return succeeded == 4
	})
}

func TestServeQueuedRunWithInputs(t *testing.T) {
	t.Setenv("NOON_INPUT_STALE", "leak")
	t.Setenv("NOON_INPUT_PR", "wrong")
	outFile := filepath.Join(t.TempDir(), "env.txt")
	manifest := fmt.Sprintf("jobs:\n  review:\n    run: [sh, -c, 'printf \"PR=%%s STALE=%%s\" \"$NOON_INPUT_PR\" \"${NOON_INPUT_STALE:-unset}\" > %s']\n    inputs:\n      - name: pr\n        pattern: '^[0-9]+$'\n", outFile)
	f := newServeFixture(t, manifest)
	defer f.stop(t)
	f.step(t, serveTestStart)

	input := config.Input{CWD: f.project, UserConfigDir: f.userConfig, StateDirDefault: f.stateDir}
	cfg, err := app.LoadJobs(input, serveTestStart)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := app.QueueRun(cfg, "review", "", serveTestStart, serveTestStart, nil, true, "cli", app.QueueOptions{
		EventSource: "cli",
		Inputs:      map[string]string{"pr": "123"},
	})
	if err != nil || !queued.Created {
		t.Fatalf("QueueRun failed: %+v err=%v", queued, err)
	}
	f.step(t, serveTestStart.Add(time.Second))
	waitFor(t, func() bool {
		run := f.runByID(t, queued.Run.ID)
		return run.Status == "succeeded"
	})
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "PR=123 STALE=unset" {
		t.Fatalf("dispatched env = %q, want %q", string(got), "PR=123 STALE=unset")
	}
	run := f.runByID(t, queued.Run.ID)
	if !run.InputsJSON.Valid || run.InputsJSON.String != `{"pr":"123"}` {
		t.Fatalf("stored inputs_json = %+v", run.InputsJSON)
	}
}

// Idle ticks must not re-parse YAML for vars_file discovery or bump SQLite
// data_version every second, while still detecting edits to noon.yaml,
// already-referenced vars_file, and newly added vars_file, and dispatching
// scheduled and queued runs on their exact 1s tick.
func TestServeIdleChurnAndVarsFileCaching(t *testing.T) {
	var varsCalls atomic.Int64
	origVarsFunc := varsFilePathsFunc
	varsFilePathsFunc = func(input config.Input) []string {
		varsCalls.Add(1)
		return origVarsFunc(input)
	}
	t.Cleanup(func() { varsFilePathsFunc = origVarsFunc })

	outFile := filepath.Join(t.TempDir(), "out.txt")
	dir1, dir2, dir3 := filepath.Join(t.TempDir(), "v1"), filepath.Join(t.TempDir(), "v2-from-vars"), filepath.Join(t.TempDir(), "v3-from-extra")
	for _, d := range []string{dir1, dir2, dir3} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	manifest := fmt.Sprintf(`vars_file: vars.env
jobs:
  ping:
    schedule: "* * * * *"
    cwd: ${WORK_DIR}
    run: "pwd >> %s"
`, outFile)

	f := newServeFixture(t, "")
	defer f.stop(t)
	varsPath := filepath.Join(f.project, "vars.env")
	if err := os.WriteFile(varsPath, []byte("WORK_DIR="+dir1+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(f.project, "noon.yaml")
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	// Approve shared noon.yaml job (digest includes vars.env values).
	reapprove := func(t *testing.T, at time.Time) {
		t.Helper()
		cfg, err := config.Load(config.Input{CWD: f.project, UserConfigDir: f.userConfig, StateDirDefault: f.stateDir})
		if err != nil {
			t.Fatal(err)
		}
		state, err := store.Open(f.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		approvals := map[string]string{}
		for name, job := range cfg.Jobs {
			if job.Shared {
				approvals[name] = job.Digest
			}
		}
		if err := state.EnableProject(f.project, nil, approvals, at); err != nil {
			t.Fatal(err)
		}
	}
	reapprove(t, serveTestStart)

	// First tick establishes job_state and initial vars_file stamp.
	f.step(t, serveTestStart)
	// Advance past initial 2s poll so cached stamps settle on noon.yaml + vars.env.
	f.step(t, serveTestStart.Add(2*time.Second))
	// Force a heartbeat at +3s so we start our idle measurement right after a heartbeat.
	f.step(t, serveTestStart.Add(3*time.Second))

	observer, err := store.OpenExisting(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	dvBefore, err := observer.DataVersion()
	if err != nil {
		t.Fatal(err)
	}
	varsBefore := varsCalls.Load()

	// Two idle 1s ticks (+4s, +5s): within HeartbeatInterval (3s), crossing a 2s config poll at +5s.
	f.step(t, serveTestStart.Add(4*time.Second))
	f.step(t, serveTestStart.Add(5*time.Second))

	if got := varsCalls.Load(); got != varsBefore {
		t.Fatalf("idle ticks called VarsFilePaths %d times, want 0", got-varsBefore)
	}
	dvAfter, err := observer.DataVersion()
	if err != nil {
		t.Fatal(err)
	}
	if dvAfter != dvBefore {
		t.Fatalf("idle ticks bumped SQLite data_version from %d to %d", dvBefore, dvAfter)
	}

	// Edit already-referenced vars.env: reload must trigger without re-calling VarsFilePaths.
	if err := os.WriteFile(varsPath, []byte("WORK_DIR="+dir2+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Bump mtime explicitly so filesystem timestamp granularity cannot hide the edit.
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(varsPath, future, future); err != nil {
		t.Fatal(err)
	}
	reapprove(t, serveTestStart.Add(7*time.Second))
	varsBefore = varsCalls.Load()
	f.step(t, serveTestStart.Add(7*time.Second))
	if got := varsCalls.Load(); got != varsBefore {
		t.Fatalf("vars_file-only edit called VarsFilePaths %d times, want 0", got-varsBefore)
	}

	// Queue a run for exact 1s tick +8s and verify it starts on +8s with v2-from-vars.
	cfg, err := config.Load(config.Input{CWD: f.project, UserConfigDir: f.userConfig, StateDirDefault: f.stateDir})
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.QueueRun(store.QueueRunInput{
		ProjectID: f.projectID(t), Job: "ping", Digest: cfg.Jobs["ping"].Digest,
		Now: serveTestStart.Add(7 * time.Second), DueAt: serveTestStart.Add(8 * time.Second),
		JobExists: true, JobEnabled: true, JobShared: true,
	}); err != nil {
		state.Close()
		t.Fatal(err)
	}
	state.Close()
	f.step(t, serveTestStart.Add(8*time.Second))
	waitFor(t, func() bool {
		runs := f.runs(t)
		data, err := os.ReadFile(outFile)
		return len(runs) == 1 && runs[0].Status == "succeeded" && err == nil && strings.Contains(string(data), "v2-from-vars")
	})

	// Edit noon.yaml to add a newly referenced vars_file and verify it is detected and loaded.
	extraPath := filepath.Join(f.project, "extra.env")
	if err := os.WriteFile(extraPath, []byte("WORK_DIR="+dir3+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	updatedManifest := fmt.Sprintf(`vars_file: extra.env
jobs:
  ping:
    schedule: "* * * * *"
    cwd: ${WORK_DIR}
    run: "pwd >> %s"
`, outFile)
	if err := os.WriteFile(manifestPath, []byte(updatedManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	future = future.Add(2 * time.Second)
	if err := os.Chtimes(manifestPath, future, future); err != nil {
		t.Fatal(err)
	}
	reapprove(t, serveTestStart.Add(10*time.Second))
	varsBefore = varsCalls.Load()
	f.step(t, serveTestStart.Add(10*time.Second))
	if got := varsCalls.Load(); got <= varsBefore {
		t.Fatalf("noon.yaml edit did not refresh VarsFilePaths (before=%d after=%d)", varsBefore, got)
	}

	// Scheduled run at exact 1m mark (+60s) must start on that tick with v3-from-extra.
	f.step(t, serveTestStart.Add(59*time.Second))
	if data, _ := os.ReadFile(outFile); strings.Contains(string(data), "v3-from-extra") {
		t.Fatalf("scheduled run started early at +59s: %q", string(data))
	}
	f.step(t, serveTestStart.Add(60*time.Second))
	waitFor(t, func() bool {
		data, err := os.ReadFile(outFile)
		return err == nil && strings.Contains(string(data), "v3-from-extra")
	})
}

func TestSyncWebhookProjectsDeduplicatesAndThrottlesInactive(t *testing.T) {
	stateDir := t.TempDir()
	userConfigDir := t.TempDir()
	enabledDir := t.TempDir()
	disabledDir := t.TempDir()

	writeManifest := func(dir, secretEnv string) {
		t.Helper()
		content := fmt.Sprintf("jobs:\n  hook:\n    run: ['true']\n    webhook:\n      secret_env: %s\n", secretEnv)
		if err := os.WriteFile(filepath.Join(dir, "noon.yaml"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeManifest(enabledDir, "HOOK_SECRET")
	writeManifest(disabledDir, "HOOK_SECRET")

	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()

	now := serveTestStart
	if err := state.EnableProject(enabledDir, nil, map[string]string{}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := state.RegisterProject(disabledDir, now); err != nil {
		t.Fatal(err)
	}

	options := ServeOptions{
		StateDir:      stateDir,
		UserConfigDir: userConfigDir,
		Environment:   []string{"HOOK_SECRET=secret1", "HOOK_SECRET_2=secret2"},
	}
	snapshot, err := state.ReadSchedulerSnapshot(now)
	if err != nil {
		t.Fatal(err)
	}
	configs := map[int64]*projectConfig{}
	logger := schedulerLogger{writer: io.Discard, now: func() time.Time { return now }}
	for _, p := range snapshot.Projects {
		cached := &projectConfig{project: p}
		configs[p.ID] = cached
		if err := reloadProject(state, cached, options, now, &logger, true); err != nil {
			t.Fatal(err)
		}
	}
	inactive := map[int64]*projectConfig{}
	var syncState webhookSync

	projects, changed, err := syncWebhookProjects(state, snapshot.Projects, snapshot.TemporaryJobs, configs, inactive, options, now, &syncState)
	if err != nil || !changed || len(projects) != 2 {
		t.Fatalf("initial sync: changed=%v len=%d err=%v", changed, len(projects), err)
	}

	// Second call with no changes must skip rebuild.
	_, changed, err = syncWebhookProjects(state, snapshot.Projects, snapshot.TemporaryJobs, configs, inactive, options, now.Add(time.Second), &syncState)
	if err != nil || changed {
		t.Fatalf("idle sync: changed=%v err=%v, want false", changed, err)
	}

	// Edit disabled project's config: throttled at +1s, picked up at +2s.
	writeManifest(disabledDir, "HOOK_SECRET_2")
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(filepath.Join(disabledDir, "noon.yaml"), future, future); err != nil {
		t.Fatal(err)
	}
	_, changed, err = syncWebhookProjects(state, snapshot.Projects, snapshot.TemporaryJobs, configs, inactive, options, now.Add(time.Second), &syncState)
	if err != nil || changed {
		t.Fatalf("throttled inactive edit at +1s: changed=%v err=%v, want false", changed, err)
	}
	_, changed, err = syncWebhookProjects(state, snapshot.Projects, snapshot.TemporaryJobs, configs, inactive, options, now.Add(2*time.Second), &syncState)
	if err != nil || !changed {
		t.Fatalf("inactive edit at +2s: changed=%v err=%v, want true", changed, err)
	}

	// Pausing a job on the enabled project must trigger a rebuild immediately.
	if err := state.SetPaused(enabledDir, "hook", true, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	snapshot, err = state.ReadSchedulerSnapshot(now.Add(3 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	_, changed, err = syncWebhookProjects(state, snapshot.Projects, snapshot.TemporaryJobs, configs, inactive, options, now.Add(3*time.Second), &syncState)
	if err != nil || !changed {
		t.Fatalf("pause sync: changed=%v err=%v, want true", changed, err)
	}
}

func TestServeGracefulDrain(t *testing.T) {
	startedFile := filepath.Join(t.TempDir(), "active-started")
	releaseFile := filepath.Join(t.TempDir(), "active-release")
	manifest := fmt.Sprintf(`jobs:
  active:
    schedule: every 1m
    parallel: true
    run: "touch %s; while [ ! -f %s ]; do sleep 0.05; done"
  queued-later:
    parallel: true
    run: ["true"]
`, startedFile, releaseFile)

	f := newServeFixture(t, manifest)
	defer f.stop(t)

	// Start the active job.
	f.step(t, serveTestStart)
	f.step(t, serveTestStart.Add(time.Minute))
	waitFor(t, func() bool {
		_, err := os.Stat(startedFile)
		return err == nil
	})

	// Request drain and queue another job while active is still running.
	state, err := store.Open(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	info, exists, err := state.SchedulerInfo()
	if err != nil || !exists {
		t.Fatalf("SchedulerInfo = (%+v, %v, %v)", info, exists, err)
	}
	if ok, err := state.RequestSchedulerDrain(info.PID, info.StartIdentity, serveTestStart.Add(65*time.Second)); err != nil || !ok {
		t.Fatalf("RequestSchedulerDrain = (%v, %v)", ok, err)
	}
	if _, err := state.QueueRun(store.QueueRunInput{
		ProjectID:   f.projectID(t),
		Job:         "queued-later",
		Digest:      "d",
		Now:         serveTestStart.Add(65 * time.Second),
		DueAt:       serveTestStart.Add(65 * time.Second),
		RequestedBy: "cli",
		JobExists:   true,
		JobEnabled:  true,
	}); err != nil {
		t.Fatal(err)
	}

	// Step a tick while draining: queued-later must NOT be dispatched.
	f.step(t, serveTestStart.Add(66*time.Second))
	runs := f.runs(t)
	byJob := map[string]store.Run{}
	for _, r := range runs {
		byJob[r.Job] = r
	}
	if byJob["active"].Status != "running" {
		t.Fatalf("active status = %q, want running", byJob["active"].Status)
	}
	if byJob["queued-later"].Status != "queued" {
		t.Fatalf("queued-later status = %q, want queued while draining", byJob["queued-later"].Status)
	}

	// Release active job: it must finish cleanly as succeeded and Serve must exit nil promptly.
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-f.done:
		f.cancel = nil
		if err != nil {
			t.Fatalf("Serve returned %v after drain, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not exit after active run completed during drain")
	}

	runs = f.runs(t)
	byJob = map[string]store.Run{}
	for _, r := range runs {
		byJob[r.Job] = r
	}
	if byJob["active"].Status != "succeeded" {
		t.Fatalf("active status after drain = %q, want succeeded", byJob["active"].Status)
	}
	if byJob["queued-later"].Status != "queued" {
		t.Fatalf("queued-later status after drain = %q, want queued", byJob["queued-later"].Status)
	}
	if _, exists, err := state.SchedulerInfo(); err != nil || exists {
		t.Fatalf("scheduler row still present after clean drain exit: exists=%v err=%v", exists, err)
	}
}

func TestServeClearDrainResumesDispatch(t *testing.T) {
	startedFile := filepath.Join(t.TempDir(), "active-started")
	releaseFile := filepath.Join(t.TempDir(), "active-release")
	manifest := fmt.Sprintf(`jobs:
  active:
    schedule: every 1m
    parallel: true
    run: "touch %s; while [ ! -f %s ]; do sleep 0.05; done"
  queued-later:
    parallel: true
    run: ["true"]
`, startedFile, releaseFile)

	f := newServeFixture(t, manifest)
	defer f.stop(t)

	f.step(t, serveTestStart)
	f.step(t, serveTestStart.Add(time.Minute))
	waitFor(t, func() bool {
		_, err := os.Stat(startedFile)
		return err == nil
	})

	state, err := store.Open(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	info, exists, err := state.SchedulerInfo()
	if err != nil || !exists {
		t.Fatalf("SchedulerInfo = (%+v, %v, %v)", info, exists, err)
	}
	if ok, err := state.RequestSchedulerDrain(info.PID, info.StartIdentity, serveTestStart.Add(65*time.Second)); err != nil || !ok {
		t.Fatalf("RequestSchedulerDrain = (%v, %v)", ok, err)
	}
	if _, err := state.QueueRun(store.QueueRunInput{
		ProjectID:   f.projectID(t),
		Job:         "queued-later",
		Digest:      "d",
		Now:         serveTestStart.Add(65 * time.Second),
		DueAt:       serveTestStart.Add(65 * time.Second),
		RequestedBy: "cli",
		JobExists:   true,
		JobEnabled:  true,
	}); err != nil {
		t.Fatal(err)
	}

	// While draining, queued-later stays queued.
	f.step(t, serveTestStart.Add(66*time.Second))
	for _, r := range f.runs(t) {
		if r.Job == "queued-later" && r.Status != "queued" {
			t.Fatalf("queued-later status while draining = %q, want queued", r.Status)
		}
	}

	// Clear drain: next tick resumes normal dispatch and runs queued-later.
	if err := state.ClearSchedulerDrain(info.PID, info.StartIdentity); err != nil {
		t.Fatal(err)
	}
	f.step(t, serveTestStart.Add(67*time.Second))
	waitFor(t, func() bool {
		for _, r := range f.runs(t) {
			if r.Job == "queued-later" && r.Status == "succeeded" {
				return true
			}
		}
		return false
	})

	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		for _, r := range f.runs(t) {
			if r.Job == "active" && r.Status == "succeeded" {
				return true
			}
		}
		return false
	})
}

func TestServeCancelDuringDrainInterruptsImmediately(t *testing.T) {
	startedFile := filepath.Join(t.TempDir(), "slow-started")
	manifest := fmt.Sprintf(`jobs:
  slow:
    schedule: every 1m
    run: "touch %s; sleep 30"
`, startedFile)

	f := newServeFixture(t, manifest)
	defer f.stop(t)

	f.step(t, serveTestStart)
	f.step(t, serveTestStart.Add(time.Minute))
	waitFor(t, func() bool {
		_, err := os.Stat(startedFile)
		return err == nil
	})

	state, err := store.Open(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	info, exists, err := state.SchedulerInfo()
	if err != nil || !exists {
		t.Fatalf("SchedulerInfo = (%+v, %v, %v)", info, exists, err)
	}
	if ok, err := state.RequestSchedulerDrain(info.PID, info.StartIdentity, serveTestStart.Add(65*time.Second)); err != nil || !ok {
		t.Fatalf("RequestSchedulerDrain = (%v, %v)", ok, err)
	}
	f.step(t, serveTestStart.Add(66*time.Second))

	// Context cancel (equivalent to SIGTERM) during drain must interrupt immediately.
	start := time.Now()
	f.stop(t)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("cancel during drain took %s, want immediate interrupt", elapsed)
	}
	runs := f.runs(t)
	if len(runs) != 1 || runs[0].Status != "interrupted" {
		t.Fatalf("runs = %+v, want 1 interrupted run", runs)
	}
}

// Serve must fire OnReady only after acquiring the lock, and must never pass
// OSC7577_TOKEN into scheduled job environments.
func TestServeOnReadyAndStripsOSC7577Token(t *testing.T) {
	outFile := filepath.Join(t.TempDir(), "job-token.txt")
	root := t.TempDir()
	project := filepath.Join(root, "project")
	stateDir := filepath.Join(root, "state")
	userConfig := filepath.Join(root, "user")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf("jobs:\n  probe:\n    schedule: every 1m\n    run: 'printf \"%%s\" \"${OSC7577_TOKEN:-absent}\" > %s'\n", outFile)
	if err := os.WriteFile(filepath.Join(project, ".git", "noon.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.EnableProject(project, nil, map[string]string{}, serveTestStart); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	ticks := make(chan time.Time)
	ack := make(chan struct{}, 4)
	ready := make(chan struct{}, 2)
	var clock atomic.Int64
	clock.Store(serveTestStart.UnixNano())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeOptions{
			StateDir: stateDir, StateDirDefault: stateDir, UserConfigDir: userConfig, Version: "test",
			Environment:   []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "OSC7577_TOKEN=secret-token-0123456789abcdef"},
			Now:           func() time.Time { return time.Unix(0, clock.Load()).UTC() },
			Ticks:         ticks,
			KillGrace:     20 * time.Millisecond,
			Logger:        io.Discard,
			IgnoreSignals: true,
			OnReady:       func() { ready <- struct{}{} },
			OnTick:        func() { ack <- struct{}{} },
		})
	}()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("scheduler shutdown: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("scheduler did not stop")
		}
	}()

	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("Serve exited before OnReady: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnReady")
	}

	// A second concurrent Serve must fail with SchedulerRunningError and never call OnReady.
	secondReady := false
	err = Serve(context.Background(), ServeOptions{
		StateDir: stateDir, StateDirDefault: stateDir, UserConfigDir: userConfig, Version: "test",
		Logger: io.Discard, IgnoreSignals: true,
		OnReady: func() { secondReady = true },
	})
	var running *SchedulerRunningError
	if !errors.As(err, &running) {
		t.Fatalf("second Serve error = %v, want SchedulerRunningError", err)
	}
	if secondReady {
		t.Fatal("second Serve fired OnReady despite holding no lock")
	}

	// Step twice so the every-1m job executes and verify OSC7577_TOKEN was scrubbed.
	for _, ts := range []time.Time{serveTestStart, serveTestStart.Add(time.Minute)} {
		clock.Store(ts.UnixNano())
		ticks <- ts
		<-ack
	}
	waitFor(t, func() bool {
		data, err := os.ReadFile(outFile)
		return err == nil && len(data) > 0
	})
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "absent" {
		t.Fatalf("scheduled job observed OSC7577_TOKEN=%q, want absent", string(got))
	}
}

// A future-dated run queued with `at` on a default (run_once) job must still
// start once when the scheduler first ticks hours after the due time.
func TestServeFutureQueuedRunSurvivesDowntime(t *testing.T) {
	f := newServeFixture(t, "timezone: UTC\njobs:\n  report:\n    run: ['true']\n")
	defer f.stop(t)

	cfg, err := config.Load(config.Input{CWD: f.project, UserConfigDir: f.userConfig, StateDir: &f.stateDir})
	if err != nil {
		t.Fatal(err)
	}
	dueAt, err := app.QueueDueAt("at", "", serveTestStart.Add(time.Hour).Format("2006-01-02 15:04"), serveTestStart, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := app.QueueRun(cfg, "report", "", dueAt, serveTestStart, nil, false, "cli")
	if err != nil {
		t.Fatalf("QueueRun failed: %v", err)
	}
	if queued.Run.ExpiresAt != nil {
		t.Fatalf("future run_once run got unexpected expires_at = %v", *queued.Run.ExpiresAt)
	}

	// Simulate scheduler downtime until 3 hours after dueAt.
	wake := dueAt.Add(3 * time.Hour)
	f.step(t, wake)
	waitFor(t, func() bool {
		runs := f.runs(t)
		return len(runs) == 1 && runs[0].Status == "succeeded"
	})
	// A subsequent tick must not start it a second time.
	f.step(t, wake.Add(time.Minute))
	runs := f.runs(t)
	if len(runs) != 1 || runs[0].ID != queued.Run.ID || runs[0].Status != "succeeded" || runs[0].Trigger != "queued" {
		t.Fatalf("runs after wake = %+v, want single succeeded queued run %d", runs, queued.Run.ID)
	}
}

// One-time jobs must start when created while serving, survive 3h downtime
// without expiring, hold while paused and run after resume, expire when
// --expire-after is exceeded, retain ended rows for 7 days (vs 24h for
// recurring temporary jobs), and never start twice across a restart.
func TestServeOneTimeJobs(t *testing.T) {
	addOnce := func(t *testing.T, f *serveFixture, name string, due, now time.Time, expireAfter string) (config.Input, app.AddedTemporaryJob) {
		t.Helper()
		input := config.Input{CWD: f.project, UserConfigDir: f.userConfig, StateDirDefault: f.stateDir}
		cfg, err := config.Load(input)
		if err != nil {
			t.Fatal(err)
		}
		if err := app.MergeTemporaryJobs(&cfg, now, true); err != nil {
			t.Fatal(err)
		}
		job := config.Job{Name: name, Run: []string{"true"}, Enabled: true, Timeout: "1h"}
		res, err := app.AddOneTimeJob(cfg, job, name+"-key", due, now, expireAfter)
		if err != nil || !res.Created {
			t.Fatalf("AddOneTimeJob(%s): %+v %v", name, res, err)
		}
		return input, res
	}

	t.Run("created while running, 7d vs 24h retention, and restart safety", func(t *testing.T) {
		f := newServeFixture(t, "")
		defer f.stop(t)
		f.step(t, serveTestStart)

		due := serveTestStart.Add(2 * time.Minute)
		input, _ := addOnce(t, f, "once-task", due, serveTestStart, "")

		// Also add a recurring temporary job ending at the same time to verify 24h vs 7d retention.
		cfg, err := app.LoadJobs(input, serveTestStart)
		if err != nil {
			t.Fatal(err)
		}
		recUntil := due.Add(time.Minute)
		recSrc := fmt.Sprintf("jobs:\n  rec-task:\n    schedule: every 1m\n    until: %s\n    run: ['true']\n", recUntil.Format(time.RFC3339))
		recJob, err := config.JobFromSource([]byte(recSrc), "rec-task", cfg.Agents, cfg.DefaultAgent, cfg.Hooks, false, cfg.Project, cfg.Timezone, false)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := app.AddTemporaryJob(cfg, recJob, "rec-key", nil, serveTestStart); err != nil || !res.Created {
			t.Fatalf("AddTemporaryJob: %+v %v", res, err)
		}

		// Tick at due time: one-time job starts and succeeds with no config change.
		f.step(t, due)
		waitFor(t, func() bool {
			for _, run := range f.runs(t) {
				if run.Job == "once-task" && run.Status == "succeeded" {
					return true
				}
			}
			return false
		})
		// Restart scheduler: must never start the one-time job twice.
		f.stop(t)
		f.start(t)
		f.step(t, due.Add(2*time.Minute))
		onceRuns := 0
		var finishedAt time.Time
		for _, run := range f.runs(t) {
			if run.Job == "once-task" {
				onceRuns++
				if run.FinishedAt.Valid {
					finishedAt, _ = time.Parse(store.TimestampLayout, run.FinishedAt.String)
				}
			}
		}
		if onceRuns != 1 || finishedAt.IsZero() {
			t.Fatalf("onceRuns=%d finishedAt=%v", onceRuns, finishedAt)
		}

		// After 24h, recurring temporary job is purged while one-time job is still listed.
		after24h := recUntil.Add(24 * time.Hour)
		f.step(t, after24h)
		view, err := app.ListJobs(input, after24h)
		if err != nil {
			t.Fatal(err)
		}
		if len(view.Jobs) != 1 || view.Jobs[0].Name != "once-task" || !view.Jobs[0].Ended {
			t.Fatalf("at +24h expected only ended once-task, got %+v", view.Jobs)
		}
		if view.Jobs[0].Temporary.RemovesAt == nil || !view.Jobs[0].Temporary.RemovesAt.Equal(finishedAt.Add(7*24*time.Hour)) {
			t.Fatalf("once RemovesAt=%v want %v", view.Jobs[0].Temporary.RemovesAt, finishedAt.Add(7*24*time.Hour))
		}

		// Just before 7d: still listed.
		before7d := finishedAt.Add(7*24*time.Hour - time.Millisecond)
		f.step(t, before7d)
		view, err = app.ListJobs(input, before7d)
		if err != nil || len(view.Jobs) != 1 {
			t.Fatalf("before 7d: jobs=%+v err=%v", view.Jobs, err)
		}

		// At 7d: definition is gone, history remains.
		at7d := finishedAt.Add(7 * 24 * time.Hour)
		f.step(t, at7d)
		view, err = app.ListJobs(input, at7d)
		if err != nil || len(view.Jobs) != 0 {
			t.Fatalf("at 7d: jobs=%+v err=%v", view.Jobs, err)
		}
		history, err := app.ListRuns(input, ptrString("once-task"), nil, 10)
		if err != nil || len(history.Runs) != 1 || history.Runs[0].Status != "succeeded" {
			t.Fatalf("history after 7d purge: %+v err=%v", history, err)
		}
	})

	t.Run("first tick 3h after due time starts once", func(t *testing.T) {
		f := newServeFixture(t, "")
		defer f.stop(t)
		due := serveTestStart.Add(10 * time.Minute)
		_, res := addOnce(t, f, "late-once", due, serveTestStart, "")
		wake := due.Add(3 * time.Hour)
		f.step(t, wake)
		waitFor(t, func() bool {
			runs := f.runs(t)
			return len(runs) == 1 && runs[0].Status == "succeeded"
		})
		f.step(t, wake.Add(time.Minute))
		runs := f.runs(t)
		if len(runs) != 1 || runs[0].ID != res.Job.Once.RunID {
			t.Fatalf("late runs = %+v", runs)
		}
	})

	t.Run("paused across due time stays queued and starts after resume", func(t *testing.T) {
		f := newServeFixture(t, "")
		defer f.stop(t)
		f.step(t, serveTestStart)
		due := serveTestStart.Add(5 * time.Minute)
		_, res := addOnce(t, f, "hold-once", due, serveTestStart, "")
		if _, err := app.PauseJobs(f.stateDir, f.project, []string{"hold-once"}, store.PauseWindow{}, "cli", serveTestStart.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		f.step(t, due.Add(10*time.Minute))
		if run := f.runByID(t, res.Job.Once.RunID); run.Status != "queued" {
			t.Fatalf("paused one-time run status = %q, want queued", run.Status)
		}
		if _, err := app.SetJobsPaused(f.stateDir, f.project, []string{"hold-once"}, false, due.Add(15*time.Minute)); err != nil {
			t.Fatal(err)
		}
		f.step(t, due.Add(16*time.Minute))
		waitFor(t, func() bool {
			return f.runByID(t, res.Job.Once.RunID).Status == "succeeded"
		})
	})

	t.Run("expire-after exceeded records expired and ends job", func(t *testing.T) {
		f := newServeFixture(t, "")
		defer f.stop(t)
		due := serveTestStart.Add(10 * time.Minute)
		input, res := addOnce(t, f, "exp-once", due, serveTestStart, "10m")
		afterExpiry := due.Add(11 * time.Minute)
		f.step(t, afterExpiry)
		if run := f.runByID(t, res.Job.Once.RunID); run.Status != "expired" {
			t.Fatalf("expired one-time run status = %q, want expired", run.Status)
		}
		view, err := app.ListJobs(input, afterExpiry)
		if err != nil || len(view.Jobs) != 1 || !view.Jobs[0].Ended {
			t.Fatalf("expired one-time job list = %+v err=%v", view.Jobs, err)
		}
	})
}

func TestServeIncompleteHook(t *testing.T) {
	newHookFixture := func(t *testing.T, manifest, userYAML string) (*serveFixture, string, string) {
		t.Helper()
		recordDir := t.TempDir()
		logFile := filepath.Join(recordDir, "statuses.txt")
		jsonDir := filepath.Join(recordDir, "json")
		if err := os.MkdirAll(jsonDir, 0o700); err != nil {
			t.Fatal(err)
		}
		hookScript := filepath.Join(recordDir, "hook.sh")
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$NOON_STATUS\" >> %s\ncat > %s/run-\"$NOON_RUN_ID\".json\nprintf 'hook-saw-%%s\\n' \"$NOON_STATUS\"\n", shellQuote(logFile), shellQuote(jsonDir))
		if err := os.WriteFile(hookScript, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		manifest = strings.ReplaceAll(manifest, "__HOOK__", strconv.Quote(hookScript))
		userYAML = strings.ReplaceAll(userYAML, "__HOOK__", strconv.Quote(hookScript))
		f := newServeFixture(t, manifest)
		if userYAML != "" {
			if err := os.MkdirAll(filepath.Join(f.userConfig, "noon"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.userConfig, "noon", "config.yaml"), []byte(userYAML), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return f, logFile, jsonDir
	}

	readLines := func(path string) []string {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		trimmed := strings.TrimSpace(string(data))
		if trimmed == "" {
			return nil
		}
		return strings.Split(trimmed, "\n")
	}

	readJSON := func(t *testing.T, path string) map[string]any {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read hook json %s: %v", path, err)
		}
		var out map[string]any
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("decode hook json %s: %v\n%s", path, err, data)
		}
		return out
	}

	openStore := func(t *testing.T, f *serveFixture) *store.Store {
		t.Helper()
		s, err := store.Open(f.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	t.Run("expired queued run fires once and ignores incomplete in streak", func(t *testing.T) {
		f, logFile, jsonDir := newHookFixture(t, "jobs:\n  exp:\n    run: 'true'\n    on_incomplete: [__HOOK__]\n", "")
		defer f.stop(t)

		// Seed a prior failed run so previous_status="failed" and consecutive_failures=1.
		state := openStore(t, f)
		projectID := f.projectID(t)
		prior, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "exp", Trigger: "schedule", Digest: "d", Now: serveTestStart.Add(-2 * time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		exitOne := 1
		if err := state.FinishRun(prior.ID, projectID, "exp", store.Outcome{Status: "failed", ExitCode: &exitOne, FinishedAt: serveTestStart.Add(-2*time.Hour + time.Second)}); err != nil {
			t.Fatal(err)
		}
		// Seed a pre-feature expired run (hook_status IS NULL): must never fire.
		legacy, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "exp", Trigger: "schedule", Digest: "d", Now: serveTestStart.Add(-90 * time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if err := state.FinishRun(legacy.ID, projectID, "exp", store.Outcome{Status: "expired", FinishedAt: serveTestStart.Add(-89 * time.Minute)}); err != nil {
			t.Fatal(err)
		}
		// Queue a run due at serveTestStart that will expire after 1h.
		queued, err := state.QueueRun(store.QueueRunInput{
			ProjectID: projectID, Job: "exp", Digest: "d", JobExists: true, JobEnabled: true,
			Now: serveTestStart, DueAt: serveTestStart,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = state.Close()

		f.step(t, serveTestStart.Add(2*time.Hour))
		waitFor(t, func() bool {
			r := f.runByID(t, queued.Run.ID)
			return r.Status == "expired" && r.HookStatus.String == "ok"
		})
		if got := readLines(logFile); !reflect.DeepEqual(got, []string{"expired"}) {
			t.Fatalf("expired hook lines = %v, want [expired]", got)
		}
		payload := readJSON(t, filepath.Join(jsonDir, fmt.Sprintf("run-%d.json", queued.Run.ID)))
		runObj := payload["run"].(map[string]any)
		if runObj["status"] != "expired" {
			t.Fatalf("stdin run.status = %v, want expired", runObj["status"])
		}
		if payload["previous_status"] != "failed" || int(payload["consecutive_failures"].(float64)) != 1 {
			t.Fatalf("stdin streak = prev:%v failures:%v, want failed / 1", payload["previous_status"], payload["consecutive_failures"])
		}
		// Restarting must not fire a second time.
		f.stop(t)
		f.start(t)
		f.step(t, serveTestStart.Add(2*time.Hour+time.Minute))
		if got := readLines(logFile); !reflect.DeepEqual(got, []string{"expired"}) {
			t.Fatalf("after restart hook lines = %v, want [expired]", got)
		}
	})

	t.Run("missed skip occurrence fires once after offline gap", func(t *testing.T) {
		f, logFile, jsonDir := newHookFixture(t, "timezone: UTC\njobs:\n  skipper:\n    schedule: every 10m\n    missed: skip\n    run: 'true'\n    on_incomplete: [__HOOK__]\n", "")
		defer f.stop(t)

		f.step(t, serveTestStart)
		// Jump past an occurrence (>1h gap so it's missed).
		f.step(t, serveTestStart.Add(2*time.Hour))
		waitFor(t, func() bool {
			for _, r := range f.runs(t) {
				if r.Status == "missed" && r.HookStatus.String == "ok" {
					return true
				}
			}
			return false
		})
		if got := readLines(logFile); !reflect.DeepEqual(got, []string{"missed"}) {
			t.Fatalf("missed hook lines = %v, want [missed]", got)
		}
		var missedID int64
		for _, r := range f.runs(t) {
			if r.Status == "missed" {
				missedID = r.ID
			}
		}
		payload := readJSON(t, filepath.Join(jsonDir, fmt.Sprintf("run-%d.json", missedID)))
		if payload["run"].(map[string]any)["status"] != "missed" {
			t.Fatalf("stdin run.status = %v, want missed", payload["run"].(map[string]any)["status"])
		}
	})

	t.Run("interrupted by scheduler stop fires only after restart and not twice", func(t *testing.T) {
		f, logFile, jsonDir := newHookFixture(t, "jobs:\n  slow:\n    run: [sleep, '30']\n    on_incomplete: [__HOOK__]\n", "")
		state := openStore(t, f)
		queued, err := state.QueueRun(store.QueueRunInput{
			ProjectID: f.projectID(t), Job: "slow", Digest: "d", JobExists: true, JobEnabled: true,
			Now: serveTestStart, DueAt: serveTestStart,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = state.Close()

		f.step(t, serveTestStart)
		waitFor(t, func() bool { return f.runByID(t, queued.Run.ID).Status == "running" })
		f.stop(t)

		stoppedRun := f.runByID(t, queued.Run.ID)
		if stoppedRun.Status != "interrupted" || stoppedRun.HookStatus.String != "pending" {
			t.Fatalf("stopped run = status:%q hook:%q, want interrupted/pending", stoppedRun.Status, stoppedRun.HookStatus.String)
		}
		if got := readLines(logFile); len(got) != 0 {
			t.Fatalf("hook ran during shutdown: %v", got)
		}

		// Start a new scheduler: hook fires once.
		f.start(t)
		defer f.stop(t)
		f.step(t, serveTestStart.Add(time.Minute))
		waitFor(t, func() bool { return f.runByID(t, queued.Run.ID).HookStatus.String == "ok" })
		if got := readLines(logFile); !reflect.DeepEqual(got, []string{"interrupted"}) {
			t.Fatalf("interrupted hook lines = %v, want [interrupted]", got)
		}
		payload := readJSON(t, filepath.Join(jsonDir, fmt.Sprintf("run-%d.json", queued.Run.ID)))
		if payload["run"].(map[string]any)["status"] != "interrupted" {
			t.Fatalf("stdin run.status = %v, want interrupted", payload["run"].(map[string]any)["status"])
		}

		// Further restart must not fire a second time.
		f.stop(t)
		f.start(t)
		f.step(t, serveTestStart.Add(2*time.Minute))
		if got := readLines(logFile); !reflect.DeepEqual(got, []string{"interrupted"}) {
			t.Fatalf("after second restart hook lines = %v, want [interrupted]", got)
		}
	})

	t.Run("recovered dead-owner background run fires once; foreground manual run does not", func(t *testing.T) {
		f, logFile, _ := newHookFixture(t, "jobs:\n  rec:\n    run: 'true'\n    on_incomplete: [__HOOK__]\n  fg:\n    run: 'true'\n    on_incomplete: [__HOOK__]\n", "")
		f.stop(t)

		state := openStore(t, f)
		projectID := f.projectID(t)
		bgRun, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "rec", Trigger: "schedule", Digest: "d", Now: serveTestStart, OwnerPID: 999999, OwnerStart: "dead-owner"})
		if err != nil {
			t.Fatal(err)
		}
		fgRun, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "fg", Trigger: "manual", Digest: "d", Now: serveTestStart, OwnerPID: 999999, OwnerStart: "dead-owner"})
		if err != nil {
			t.Fatal(err)
		}
		_ = state.Close()

		f.start(t)
		defer f.stop(t)
		f.step(t, serveTestStart.Add(time.Minute))
		waitFor(t, func() bool { return f.runByID(t, bgRun.ID).HookStatus.String == "ok" })
		if fg := f.runByID(t, fgRun.ID); fg.Status != "interrupted" || fg.HookStatus.Valid {
			t.Fatalf("foreground recovered run = status:%q hook:%+v, want interrupted with no hook", fg.Status, fg.HookStatus)
		}
		if got := readLines(logFile); !reflect.DeepEqual(got, []string{"interrupted"}) {
			t.Fatalf("recovered hook lines = %v, want [interrupted]", got)
		}
	})

	t.Run("no firing for cancelled, ended-cancelled, or opt-out job", func(t *testing.T) {
		f, logFile, _ := newHookFixture(t,
			"jobs:\n  c:\n    run: [sleep, '30']\n  ended:\n    run: 'true'\n    until: 2026-01-01T00:05:00Z\n  optout:\n    run: 'true'\n    on_incomplete: []\n",
			"on_incomplete: [__HOOK__]\n",
		)
		defer f.stop(t)

		state := openStore(t, f)
		projectID := f.projectID(t)
		// (a) Run cancelled by a person.
		cancelled, err := state.QueueRun(store.QueueRunInput{ProjectID: projectID, Job: "c", Digest: "d", JobExists: true, JobEnabled: true, Now: serveTestStart, DueAt: serveTestStart})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := state.RequestCancelRun(cancelled.Run.ID, serveTestStart.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		// (b) Run cancelled because its job ended.
		endedQueued, err := state.QueueRun(store.QueueRunInput{ProjectID: projectID, Job: "ended", Digest: "d", JobExists: true, JobEnabled: true, Now: serveTestStart, DueAt: serveTestStart.Add(10 * time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		// (c) Expired run on a job with on_incomplete: [] overriding user default.
		optoutQueued, err := state.QueueRun(store.QueueRunInput{ProjectID: projectID, Job: "optout", Digest: "d", JobExists: true, JobEnabled: true, Now: serveTestStart, DueAt: serveTestStart})
		if err != nil {
			t.Fatal(err)
		}
		_ = state.Close()

		f.step(t, serveTestStart.Add(2*time.Hour))
		if r := f.runByID(t, endedQueued.Run.ID); r.Status != "cancelled" || r.HookStatus.Valid {
			t.Fatalf("ended-cancelled run = status:%q hook:%+v, want cancelled/none", r.Status, r.HookStatus)
		}
		if r := f.runByID(t, optoutQueued.Run.ID); r.Status != "expired" || r.HookStatus.Valid {
			t.Fatalf("optout expired run = status:%q hook:%+v, want expired/none", r.Status, r.HookStatus)
		}
		if got := readLines(logFile); len(got) != 0 {
			t.Fatalf("unexpected hook firings: %v", got)
		}
	})
}

// A running scheduler whose SQLite database is migrated in-place to a newer
// user_version must stop with StateTooNewError without cancelling queued runs
// or deleting temporary_jobs rows.
func TestServeStopsOnRuntimeSchemaBumpWithoutMutatingState(t *testing.T) {
	logBuf := &syncBuffer{}
	f := newServeFixture(t, "")
	f.stop(t)
	f.logger = logBuf
	f.start(t)

	input := config.Input{CWD: f.project, UserConfigDir: f.userConfig, StateDirDefault: f.stateDir}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	due := serveTestStart.Add(2 * time.Hour)
	added, err := app.AddOneTimeJob(cfg, config.Job{
		Name:    "later",
		Run:     []string{"true"},
		Enabled: true,
		Timeout: "1h",
	}, "k-bump", due, serveTestStart)
	if err != nil || !added.Created || added.Job.Once == nil {
		t.Fatalf("AddOneTimeJob: %+v err=%v", added, err)
	}
	runID := added.Job.Once.RunID

	// Bump PRAGMA user_version via a separate connection to simulate a newer CLI
	// migrating the database while the older scheduler is still running.
	raw, err := sql.Open("sqlite", filepath.Join(f.stateDir, "noon.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	var currentVersion int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&currentVersion); err != nil {
		t.Fatal(err)
	}
	bumpedVersion := currentVersion + 1
	if _, err := raw.Exec(fmt.Sprintf("PRAGMA user_version=%d", bumpedVersion)); err != nil {
		t.Fatalf("bump user_version: %v", err)
	}

	// Advance clock well past the due time and tick once: the scheduler must exit
	// immediately with *store.StateTooNewError without touching runs or temporary_jobs.
	f.clock.Store(due.Add(24 * time.Hour).UnixNano())
	f.ticks <- due.Add(24 * time.Hour)

	var serveErr error
	select {
	case serveErr = <-f.done:
	case <-time.After(5 * time.Second):
		f.cancel()
		t.Fatal("Serve did not exit after PRAGMA user_version bump")
	}

	var newer *store.StateTooNewError
	if !errors.As(serveErr, &newer) || newer.Version != bumpedVersion {
		t.Fatalf("Serve error = %v, want *store.StateTooNewError{Version:%d}", serveErr, bumpedVersion)
	}
	logged := logBuf.String()
	for _, want := range []string{fmt.Sprintf("version %d", bumpedVersion), "noon service install"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("scheduler log missing %q:\n%s", want, logged)
		}
	}

	// Verify the queued run and temporary_jobs row were left untouched.
	var runStatus string
	if err := raw.QueryRow("SELECT status FROM runs WHERE id = ?", runID).Scan(&runStatus); err != nil {
		t.Fatalf("read run %d: %v", runID, err)
	}
	if runStatus != "queued" {
		t.Fatalf("run %d status = %q, want queued", runID, runStatus)
	}
	var tempCount int
	var endedAt sql.NullString
	if err := raw.QueryRow("SELECT COUNT(*), MAX(ended_at) FROM temporary_jobs WHERE name = 'later'").Scan(&tempCount, &endedAt); err != nil {
		t.Fatalf("read temporary_jobs: %v", err)
	}
	if tempCount != 1 || endedAt.Valid {
		t.Fatalf("temporary_jobs after bump: count=%d ended_at=%+v, want count=1 ended_at=NULL", tempCount, endedAt)
	}
}
