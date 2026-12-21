package tui_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/charmbracelet/x/ansi"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/cli"
	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/store"
	"github.com/brettinternet/noon/internal/tui"
)

// Ended state-backed jobs must remain visibly temporary and faint, with their
// removal deadline still available instead of looking runnable.
func TestEndedTemporaryJob(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "user"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	for _, key := range []string{"NOON_PROJECT", "NOON_CONFIG", "NOON_TIMEZONE", "NOON_STATE_DIR", "NOON_DEPTH"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	input := config.Input{CWD: project, UserConfigDir: filepath.Join(root, "user", "noon"), StateDirDefault: filepath.Join(root, "state", "noon")}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	until := now.Add(time.Hour)
	if _, err := app.AddTemporaryJob(cfg, config.Job{Name: "watch", Run: []string{"true"}, Enabled: true, Until: &until}, "", &now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Cancel(cfg.StateDir, cfg.Project, nil, "watch", now); err != nil {
		t.Fatal(err)
	}
	model, err := tui.NewModel(input)
	if err != nil {
		t.Fatal(err)
	}
	content := screen(model)
	for _, want := range []string{"temporary", "ended", "removes "} {
		if !strings.Contains(content, want) {
			t.Fatalf("missing %q:\n%s", want, content)
		}
	}
	found := false
	for _, row := range strings.Split(model.View().Content, "\n") {
		plain := ansi.Strip(row)
		if !strings.Contains(plain, "watch") || !strings.Contains(plain, "temporary") {
			continue
		}
		found = true
		if !strings.Contains(plain, "ended") {
			t.Fatalf("NEXT is not ended: %s", plain)
		}
		// Mono theme uses SGR 2 for every rendered cell (name, schedule, next,
		// last); padding also inherits the same faint cell style.
		if count := len(regexp.MustCompile(`\x1b\[[0-9;]*2[;m]`).FindAllString(row, -1)); count < 4 {
			t.Fatalf("row not entirely faint (%d spans): %q", count, row)
		}
	}
	if !found {
		t.Fatal("temporary row absent")
	}
}

// One-time jobs must show the `once` schedule cell and `never` under LAST RUN
// (not `queued`), avoid inflating the top `queued` summary badge while scheduled
// in the future, refuse `r` without queuing another run, and render faint with
// `ended` and removal time once ended. A due-now queued run still increments
// the top `queued` summary badge.
func TestOneTimeJobTUI(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".git", "noon.yaml"), []byte("version: 1\njobs:\n  build:\n    schedule: every 1h\n    run: [\"true\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "user"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	for _, key := range []string{"NOON_PROJECT", "NOON_CONFIG", "NOON_TIMEZONE", "NOON_STATE_DIR", "NOON_DEPTH"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	input := config.Input{CWD: project, UserConfigDir: filepath.Join(root, "user", "noon"), StateDirDefault: filepath.Join(root, "state", "noon")}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// Pending one-time job scheduled 2 days in the future.
	if _, err := app.AddOneTimeJob(cfg, config.Job{Name: "ping", Run: []string{"true"}, Enabled: true, Timeout: "1h"}, "k1", now.Add(48*time.Hour), now); err != nil {
		t.Fatal(err)
	}
	// Recurring job with a finished run and a future --at queued run.
	state, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	projectID, err := state.RegisterProject(cfg.Project, now)
	if err != nil {
		t.Fatal(err)
	}
	doneRun, err := state.CreateRun(store.NewRun{
		ProjectID: projectID, Job: "build", Trigger: "schedule", Digest: cfg.Jobs["build"].Digest,
		Now: now.Add(-10 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	exitZero := 0
	if err := state.FinishRun(doneRun.ID, projectID, "build", store.Outcome{
		Status: "succeeded", FinishedAt: now.Add(-9 * time.Minute), ExitCode: &exitZero,
	}); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := app.QueueRun(cfg, "build", "", now.Add(48*time.Hour), now, time.Now, false, "cli"); err != nil {
		t.Fatal(err)
	}

	model, err := tui.NewModel(input)
	if err != nil {
		t.Fatal(err)
	}
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	model = updated.(*tui.Model)
	s := screen(model)
	if strings.Contains(s, "queued") {
		t.Fatalf("future-scheduled queued runs must not show queued in LAST RUN or summary badge:\n%s", s)
	}
	var pingRow, buildRow string
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, "ping") && strings.Contains(line, "once") {
			pingRow = line
		}
		if strings.Contains(line, "build") && strings.Contains(line, "every 1h") {
			buildRow = line
		}
	}
	if pingRow == "" || !strings.Contains(pingRow, "never") || strings.Contains(pingRow, "in 2d") {
		t.Fatalf("pending one-time job must render once and never under LAST RUN (not queued in 2d): %q\n%s", pingRow, s)
	}
	if buildRow == "" || !strings.Contains(buildRow, "✓ succeeded") {
		t.Fatalf("recurring job with future queued run must retain its last finished run: %q\n%s", buildRow, s)
	}

	// Queueing a due-now run increments the top queued summary badge without replacing LAST RUN.
	if _, err := app.QueueRun(cfg, "build", "", now, now, time.Now, false, "cli"); err != nil {
		t.Fatal(err)
	}
	model = refreshOnce(t, model)
	sDue := screen(model)
	if !strings.Contains(sDue, "◌ 1 queued") {
		t.Fatalf("due-now queued run did not increment top queued summary badge:\n%s", sDue)
	}

	// Select ping (second row after build) and verify r refuses without queuing a second run.
	model = press(t, model, "j")
	model = press(t, model, "r")
	if s := screen(model); !strings.Contains(s, "already has its single run") {
		t.Fatalf("r on one-time job did not report refusal:\n%s", s)
	}
	if runs := readRuns(t, cfg.StateDir, cfg.Project, "ping"); len(runs) != 1 {
		t.Fatalf("r queued a second run: %+v", runs)
	}

	// After cancellation, the row renders faint with `once`, `ended`, and `removes `.
	if _, err := app.Cancel(cfg.StateDir, cfg.Project, nil, "ping", now); err != nil {
		t.Fatal(err)
	}
	model, err = tui.NewModel(input)
	if err != nil {
		t.Fatal(err)
	}
	model = press(t, model, "j")
	content := screen(model)
	for _, want := range []string{"once", "ended", "removes "} {
		if !strings.Contains(content, want) {
			t.Fatalf("ended one-time job missing %q:\n%s", want, content)
		}
	}
	found := false
	for _, row := range strings.Split(model.View().Content, "\n") {
		plain := ansi.Strip(row)
		if !strings.Contains(plain, "ping") || !strings.Contains(plain, "once") {
			continue
		}
		found = true
		if !strings.Contains(plain, "ended") {
			t.Fatalf("NEXT is not ended: %s", plain)
		}
		if count := len(regexp.MustCompile(`\x1b\[[0-9;]*2[;m]`).FindAllString(row, -1)); count < 4 {
			t.Fatalf("ended one-time row not faint (%d spans): %q", count, row)
		}
	}
	if !found {
		t.Fatal("ended one-time row absent")
	}
}

// After switching projects, the header must name the opened project and every
// action must target it, never the project noon tui started in.
func TestSwitchProject(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "user"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	for _, key := range []string{"NOON_PROJECT", "NOON_CONFIG", "NOON_TIMEZONE", "NOON_STATE_DIR", "NOON_DEPTH"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	inputAt := func(dir string) config.Input {
		return config.Input{CWD: dir, UserConfigDir: filepath.Join(root, "user"), StateDirDefault: filepath.Join(root, "state", "noon")}
	}
	paths := map[string]string{}
	for _, name := range []string{"alpha", "beta"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".git", "noon.yaml"), []byte("jobs:\n  check:\n    schedule: every 1h\n    run: [\"true\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(inputAt(dir))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := app.Enable(cfg, time.Now()); err != nil {
			t.Fatal(err)
		}
		paths[name] = cfg.Project
	}
	stateDir := filepath.Join(root, "state", "noon")

	// Outside any project, the list opens with no project named in the header.
	outside := filepath.Join(root, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	model, err := tui.NewModel(inputAt(outside))
	if err != nil {
		t.Fatal(err)
	}
	if header := strings.SplitN(screen(model), "\n", 2)[0]; !strings.Contains(screen(model), "projects  2") || strings.Contains(header, "outside") {
		t.Fatalf("outside launch did not open the projects list:\n%s", screen(model))
	}

	model, err = tui.NewModel(inputAt(paths["alpha"]))
	if err != nil {
		t.Fatal(err)
	}
	model = press(t, model, "esc")
	if !strings.Contains(screen(model), "alpha  open") {
		t.Fatalf("projects list does not mark alpha open:\n%s", screen(model))
	}
	model = press(t, press(t, model, "j"), "enter")
	if header := strings.SplitN(screen(model), "\n", 2)[0]; !strings.Contains(header, "beta") {
		t.Fatalf("header does not name beta: %q", header)
	}
	press(t, model, "p")
	if !readPaused(t, stateDir, paths["beta"])["check"] || readPaused(t, stateDir, paths["alpha"])["check"] {
		t.Fatalf("pause targeted the wrong project: alpha=%v beta=%v", readPaused(t, stateDir, paths["alpha"]), readPaused(t, stateDir, paths["beta"]))
	}
}

func TestTUIModel(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "user-config"))
	for _, name := range []string{"NOON_PROJECT", "NOON_CONFIG", "NOON_TIMEZONE", "NOON_STATE_DIR", "NOON_DEPTH"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(project)
	input := config.Input{
		CWD: project, UserConfigDir: filepath.Join(root, "user-config"),
		StateDirDefault: filepath.Join(root, "state", "noon"),
	}
	shared := filepath.Join(project, "noon.yaml")
	if err := os.WriteFile(shared, []byte("jobs:\n  review:\n    run: \"printf original\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(root, "release-live")
	uniqueGate := filepath.Join(root, "release-live-after-unique")
	capOpenGate := filepath.Join(root, "release-cap-open")
	capFollowStartGate := filepath.Join(root, "release-cap-follow-start")
	capFollowReleaseGate := filepath.Join(root, "release-cap-follow-end")
	var local strings.Builder
	fmt.Fprint(&local, `jobs:
  hooked:
    run: "printf job-output; exit 3"
    on_failure: [sh, -c, "printf hook-output"]
  long:
    run: |
      i=1
      while [ "$i" -le 1200 ]; do
        printf 'line-%04d-' "$i"
        head -c 50 /dev/zero | tr '\000' x
        printf '\n'
        i=$((i + 1))
      done
  orphan:
    run: ["true"]
  tests:
    run: [sh, -c, "printf queued"]
  zlive:
    run: |
      printf 'before\n'
      while [ ! -f `)
	fmt.Fprint(&local, gate)
	fmt.Fprint(&local, ` ]; do sleep 0.02; done
      printf 'unique-after-G-%045d\n' 0
      while [ ! -f `)
	fmt.Fprint(&local, uniqueGate)
	fmt.Fprint(&local, ` ]; do sleep 0.02; done
      printf 'after\n'
  zzcapopen:
    run: |
      head -c 1048577 /dev/zero | tr '\000' x
      while [ ! -f `)
	fmt.Fprint(&local, capOpenGate)
	fmt.Fprint(&local, ` ]; do sleep 0.02; done
      printf '\n'
  zzcapfollow:
    run: |
      printf 'cap-follow-start\n'
      while [ ! -f `)
	fmt.Fprint(&local, capFollowStartGate)
	fmt.Fprint(&local, ` ]; do sleep 0.02; done
      head -c 1048577 /dev/zero | tr '\000' x
      while [ ! -f `)
	fmt.Fprint(&local, capFollowReleaseGate)
	fmt.Fprint(&local, ` ]; do sleep 0.02; done
      printf '\n'
`)
	if err := os.WriteFile(filepath.Join(project, ".git", "noon.yaml"), []byte(local.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	initialConfig, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	project = initialConfig.Project
	if _, _, err := app.Enable(initialConfig, time.Now()); err != nil {
		t.Fatalf("enable fixture project: %v", err)
	}
	// Changing the shared job after approval creates a real needs-approval
	// notice while leaving the private test job safe to queue.
	if err := os.WriteFile(shared, []byte("jobs:\n  review:\n    run: \"printf changed\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		want int
	}{{"long", 0}, {"hooked", 3}} {
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{"noon", "run", tc.name}, config.BuildOpts{}, &stdout, &stderr)
		if code != tc.want {
			t.Fatalf("run %s: exit=%d want=%d stdout=%q stderr=%q", tc.name, code, tc.want, stdout.String(), stderr.String())
		}
	}

	model, err := tui.NewModel(input)
	if err != nil {
		t.Fatal(err)
	}
	content := screen(model)
	for _, expected := range []string{"hooked", "long", "orphan", "review", "tests", "zlive", "needs approval", "noon enable", "scheduler offline"} {
		if !strings.Contains(content, expected) {
			t.Fatalf("initial view missing %q:\n%s", expected, content)
		}
	}

	stateDir := input.StateDirDefault
	beforeRuns := readRuns(t, stateDir, project, "")
	beforePaused := readPaused(t, stateDir, project)

	// Selection, rendering, history filtering, and log reads must be read-only.
	model = press(t, model, "enter")
	if !strings.Contains(screen(model), "jobs › hooked") || !strings.Contains(screen(model), "all runs") {
		t.Fatalf("all-status run view:\n%s", screen(model))
	}
	model = press(t, model, "f")
	if !strings.Contains(screen(model), "failed, timed out, or interrupted runs") {
		t.Fatalf("failure status filter view:\n%s", screen(model))
	}
	model = press(t, model, "f")
	if !strings.Contains(screen(model), "running or queued runs") {
		t.Fatalf("queued/running status filter not shown:\n%s", screen(model))
	}
	model = press(t, model, "f")
	if !strings.Contains(screen(model), "all runs") {
		t.Fatalf("all status filter not restored:\n%s", screen(model))
	}
	model = press(t, model, "esc")
	model = press(t, model, "j")
	model = press(t, model, "down")
	model = press(t, model, "k")
	model = press(t, model, "enter")
	if !strings.Contains(screen(model), "jobs › long") {
		t.Fatalf("enter did not open selected job history:\n%s", screen(model))
	}
	model = press(t, model, "esc")
	model = press(t, model, "l")
	content = screen(model)
	if !strings.Contains(content, "long › run 1") || !strings.Contains(content, "✓ succeeded") || !strings.Contains(content, "line-1200") || strings.Contains(content, "line-0001") {
		t.Fatalf("log did not open on the last screenful:\n%s", content)
	}
	timestampPattern := regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}[+-][0-9]{2}:[0-9]{2} line-1200`)
	if !timestampPattern.MatchString(content) {
		t.Fatalf("TUI did not show default local timestamps with an explicit offset:\n%s", content)
	}
	model = press(t, model, "t")
	content = screen(model)
	if timestampPattern.MatchString(content) || !strings.Contains(content, "line-1200") {
		t.Fatalf("timestamp toggle changed log position or did not hide timestamps:\n%s", content)
	}
	model = press(t, model, "t")
	model = press(t, model, "g")
	if !strings.Contains(screen(model), "line-0001") {
		t.Fatalf("g did not jump to the beginning of the log:\n%s", screen(model))
	}
	model = refreshOnce(t, model)
	model = refreshOnce(t, model)
	if content := screen(model); !strings.Contains(content, "line-0001") || strings.Contains(content, "line-1200") {
		t.Fatalf("refresh after g autoscrolled away from the first page:\n%s", content)
	}
	for range 5000 {
		model = press(t, model, "j")
	}
	if !strings.Contains(screen(model), "line-1200") {
		t.Fatalf("scrolling after g could not reach the completed log's later page:\n%s", screen(model))
	}
	model = press(t, model, "G")
	if !strings.Contains(screen(model), "line-1200") {
		t.Fatalf("G did not jump to the end of the log:\n%s", screen(model))
	}
	model = press(t, model, "/")
	model = typeText(t, model, "line-00[0-9][0-9]")
	model = press(t, model, "enter")
	for range 60 {
		model = press(t, model, "n")
	}
	searchMatch := regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{3}[+-][0-9]{2}:[0-9]{2} 61:line-0061`)
	content = screen(model)
	if !searchMatch.MatchString(content) || !strings.Contains(content, "match 61/99") {
		t.Fatalf("log search did not select its middle wrapped match:\n%s", content)
	}
	model = press(t, model, "t")
	content = screen(model)
	if searchMatch.MatchString(content) || !strings.Contains(content, "61:line-0061") || !strings.Contains(content, "match 61/99") {
		t.Fatalf("timestamp toggle lost selected wrapped search match:\n%s", content)
	}
	model = press(t, model, "t")
	if !strings.Contains(screen(model), "61:line-0061") || !strings.Contains(screen(model), "match 61/99") {
		t.Fatalf("restoring timestamps lost the selected search match:\n%s", screen(model))
	}
	model = press(t, model, "esc")
	if !strings.Contains(screen(model), "line-1200") || strings.Contains(screen(model), "42:line-0042") {
		t.Fatalf("escape did not return to the log tail:\n%s", screen(model))
	}
	model = press(t, model, "?")
	if !strings.Contains(screen(model), "never adds, edits, enables, or approves") || !strings.Contains(screen(model), "toggle timestamps") {
		t.Fatalf("help view missing safety or timestamp-toggle contract:\n%s", screen(model))
	}
	model = press(t, model, "esc")
	model = press(t, model, "esc")

	// A failed run with hook output opens on job output, then cycles job → hook → all.
	model = press(t, model, "up")
	model = press(t, model, "l")
	content = screen(model)
	if !strings.Contains(content, "Showing job output") || !strings.Contains(content, "job-output") || strings.Contains(content, "hook-output") {
		t.Fatalf("failed run did not open on job output:\n%s", content)
	}
	model = press(t, model, "s")
	content = screen(model)
	if !strings.Contains(content, "Showing hook output") || strings.Contains(content, "job-output") || !strings.Contains(content, "hook-output") {
		t.Fatalf("hook section did not isolate hook output:\n%s", content)
	}
	model = press(t, model, "s")
	content = screen(model)
	if !strings.Contains(content, "Showing all output") || !strings.Contains(content, "job-output") || !strings.Contains(content, "hook-output") {
		t.Fatalf("all section did not include both outputs:\n%s", content)
	}
	model = press(t, model, "s")
	if strings.Contains(screen(model), "hook-output") {
		t.Fatalf("cycling back to job section retained hook output:\n%s", screen(model))
	}
	model = press(t, model, "esc")
	if afterRuns := readRuns(t, stateDir, project, ""); !reflect.DeepEqual(runIDs(beforeRuns), runIDs(afterRuns)) {
		t.Fatalf("selection, views, or log reads changed run history: before=%+v after=%+v", beforeRuns, afterRuns)
	}
	if afterPaused := readPaused(t, stateDir, project); !reflect.DeepEqual(beforePaused, afterPaused) {
		t.Fatalf("selection or rendering changed pause state: before=%v after=%v", beforePaused, afterPaused)
	}

	// r queues with the same authorization rules as `noon run --detach`.
	model = press(t, model, "j")
	model = press(t, model, "j")
	model = press(t, model, "j")
	model = press(t, model, "j")
	if !strings.Contains(screen(model), "▎ tests") {
		t.Fatalf("test job was not selected:\n%s", screen(model))
	}
	model = press(t, model, "r")
	testsRuns := readRuns(t, stateDir, project, "tests")
	if len(testsRuns) == 0 || testsRuns[0].Status != "queued" || !strings.Contains(screen(model), fmt.Sprintf("Queued tests as run %d", testsRuns[0].ID)) {
		t.Fatalf("r did not queue the selected job: runs=%+v\n%s", testsRuns, screen(model))
	}
	model = press(t, model, "p")
	if !strings.Contains(screen(model), "paused") || !readPaused(t, stateDir, project)["tests"] {
		t.Fatalf("p did not pause the selected job:\n%s", screen(model))
	}
	model = press(t, model, "p")
	if readPaused(t, stateDir, project)["tests"] {
		t.Fatalf("p did not resume the selected job:\n%s", screen(model))
	}
	// Pausing intentionally cancels queued work. Queue a fresh run after resume
	// so the confirmation keys exercise both the no-op and confirmed paths.
	model = press(t, model, "r")
	testsRuns = readRuns(t, stateDir, project, "tests")
	if len(testsRuns) == 0 || testsRuns[0].Status != "queued" {
		t.Fatalf("run after resume was not queued: %+v", testsRuns)
	}
	queuedID := testsRuns[0].ID

	model = press(t, model, "enter")
	if !strings.Contains(screen(model), "jobs › tests") {
		t.Fatalf("enter did not open queued job history:\n%s", screen(model))
	}
	model = press(t, model, "c")
	if s := screen(model); !strings.Contains(s, fmt.Sprintf("Cancel run %d of tests?", queuedID)) || !strings.Contains(s, "y/n") {
		t.Fatalf("c did not ask for cancellation confirmation:\n%s", screen(model))
	}
	model = press(t, model, "n")
	testsRuns = readRuns(t, stateDir, project, "tests")
	if len(testsRuns) == 0 || testsRuns[0].ID != queuedID || testsRuns[0].Status != "queued" {
		t.Fatalf("n changed the queued run: %+v", testsRuns)
	}
	model = press(t, model, "c")
	model = press(t, model, "y")
	testsRuns = readRuns(t, stateDir, project, "tests")
	if len(testsRuns) == 0 || testsRuns[0].ID != queuedID || testsRuns[0].Status != "cancelled" {
		t.Fatalf("y did not cancel the selected queued run: %+v", testsRuns)
	}

	// A queued log shows the shared waiting notice until its owner starts.
	model = press(t, model, "esc")
	model = press(t, model, "j")
	if !strings.Contains(screen(model), "▎ zlive") {
		t.Fatalf("live job was not selected:\n%s", screen(model))
	}
	model = press(t, model, "r")
	liveRuns := readRuns(t, stateDir, project, "zlive")
	if len(liveRuns) == 0 || liveRuns[0].Status != "queued" {
		t.Fatalf("r did not queue zlive: %+v", liveRuns)
	}
	queuedLiveID := liveRuns[0].ID
	model = press(t, model, "enter")
	model = press(t, model, "l")
	if !strings.Contains(screen(model), fmt.Sprintf("noon: run %d is queued; waiting for it to start", queuedLiveID)) {
		t.Fatalf("queued log omitted waiting notice:\n%s", screen(model))
	}
	model = press(t, model, "esc")
	model = press(t, model, "c")
	press(t, model, "y")
	liveRuns = readRuns(t, stateDir, project, "zlive")
	if len(liveRuns) == 0 || liveRuns[0].Status != "cancelled" {
		t.Fatalf("confirmed cancellation did not cancel the queued live run: %+v", liveRuns)
	}

	// A running log follows only bytes after its initial cursor.
	liveCtx, cancelLive := context.WithCancel(context.Background())
	liveDone := make(chan int, 1)
	liveFinished := false
	go func() {
		var stdout, stderr bytes.Buffer
		liveDone <- cli.Run(liveCtx, []string{"noon", "run", "zlive"}, config.BuildOpts{}, &stdout, &stderr)
	}()
	defer func() {
		cancelLive()
		if liveFinished {
			return
		}
		select {
		case <-liveDone:
		case <-time.After(3 * time.Second):
			t.Error("live job did not stop during cleanup")
		}
	}()
	liveRun := waitForLogText(t, stateDir, project, "zlive", "before")
	followModel, err := tui.NewModel(input)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		followModel = press(t, followModel, "j")
	}
	followModel = press(t, followModel, "l")
	if !strings.Contains(screen(followModel), "before") || !strings.Contains(screen(followModel), "running") {
		t.Fatalf("active log did not open at its current tail: run=%+v\n%s", liveRun, screen(followModel))
	}
	followModel = press(t, followModel, "t")
	followModel = refreshOnce(t, followModel)
	if strings.Contains(screen(followModel), "after") {
		t.Fatalf("live job passed its gate before the test released it:\n%s", screen(followModel))
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitForLogText(t, stateDir, project, "zlive", "unique-after-G")
	followModel = refreshOnce(t, followModel)
	if strings.Count(screen(followModel), "unique-after-G") != 1 {
		t.Fatalf("timestamp toggle stopped the active log from following new output:\n%s", screen(followModel))
	}
	followModel = press(t, followModel, "G")
	if strings.Count(screen(followModel), "unique-after-G") != 1 {
		t.Fatalf("G snapshot did not contain the new unique output once:\n%s", screen(followModel))
	}
	followModel = refreshOnce(t, followModel)
	if strings.Count(screen(followModel), "unique-after-G") != 1 {
		t.Fatalf("refresh duplicated output already included in the G snapshot:\n%s", screen(followModel))
	}
	if err := os.WriteFile(uniqueGate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-liveDone:
		liveFinished = true
		if code != 0 {
			t.Fatalf("live job exit=%d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("live job did not finish after its gate opened")
	}
	followModel = press(t, followModel, "t")
	followModel = refreshOnce(t, followModel)
	if content := screen(followModel); strings.Count(content, "before") != 1 || strings.Count(content, "unique-after-G") != 1 || !strings.Contains(content, " after\n") {
		t.Fatalf("log follow repeated or missed output after its cursor:\n%s", content)
	}

	capOpenDone := startTUIRun(t, input, "zzcapopen")
	waitForRunLogSize(t, stateDir, project, "zzcapopen", 1<<20)
	capOpenModel := openLatestLog(t, input, "zzcapopen")
	if content := screen(capOpenModel); !strings.Contains(content, "running") || !strings.Contains(content, "output past 1 MiB") {
		t.Fatalf("opening an active unfinished log at the persisted cap omitted its notice:\n%s", content)
	}
	if err := os.WriteFile(capOpenGate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitTUIRun(t, capOpenDone, "zzcapopen")

	capFollowDone := startTUIRun(t, input, "zzcapfollow")
	waitForLogText(t, stateDir, project, "zzcapfollow", "cap-follow-start")
	capFollowModel := openLatestLog(t, input, "zzcapfollow")
	if content := screen(capFollowModel); !strings.Contains(content, "cap-follow-start") || !strings.Contains(content, "running") {
		t.Fatalf("cap-follow log did not open before output reached the cap:\n%s", content)
	}
	if err := os.WriteFile(capFollowStartGate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitForRunLogSize(t, stateDir, project, "zzcapfollow", 1<<20)
	capFollowModel = refreshOnce(t, capFollowModel)
	if content := screen(capFollowModel); !strings.Contains(content, "output past 1 MiB") {
		t.Fatalf("following an active unfinished log at the persisted cap omitted its notice:\n%s", content)
	}
	if err := os.WriteFile(capFollowReleaseGate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitTUIRun(t, capFollowDone, "zzcapfollow")

	orphanID := seedOrphanRun(t, input)
	orphanModel, err := tui.NewModel(input)
	if err != nil {
		t.Fatal(err)
	}
	content = screen(orphanModel)
	if !strings.Contains(content, "orphaned") {
		t.Fatalf("orphaned job list omitted the orphan label:\n%s", content)
	}
	orphanModel = press(t, orphanModel, "j")
	orphanModel = press(t, orphanModel, "j")
	orphanModel = press(t, orphanModel, "enter")
	content = screen(orphanModel)
	if !strings.Contains(content, "orphaned") {
		t.Fatalf("orphaned run list omitted the orphan label:\n%s", content)
	}
	orphanModel = press(t, orphanModel, "esc")
	orphanModel = press(t, orphanModel, "l")
	content = screen(orphanModel)
	if !strings.Contains(content, fmt.Sprintf("run %d's owner process exited without recording a result", orphanID)) || !strings.Contains(content, fmt.Sprintf("noon cancel %d", orphanID)) {
		t.Fatalf("orphan log did not show its diagnostic and cancel hint:\n%s", content)
	}
}

func refreshOnce(t *testing.T, model *tui.Model) *tui.Model {
	t.Helper()
	command := model.Init()
	if command == nil {
		t.Fatal("model has no refresh tick")
	}
	message := command()
	if message == nil {
		t.Fatal("refresh tick returned no message")
	}
	updated, _ := model.Update(message)
	result, ok := updated.(*tui.Model)
	if !ok {
		t.Fatalf("Update returned %T, want *tui.Model", updated)
	}
	return result
}

func waitForLogText(t *testing.T, stateDir, project, job, text string) app.Run {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		runs := readRuns(t, stateDir, project, job)
		if len(runs) > 0 && runs[0].Status == "running" {
			limit := 64 << 10
			detail, err := app.GetRun(context.Background(), stateDir, runs[0].ID, 0, app.LogQuery{LimitBytes: &limit})
			if err == nil && strings.Contains(detail.Log, text) {
				return runs[0]
			}
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("run %s did not write %q before the deadline", job, text)
		}
	}
}

func startTUIRun(t *testing.T, input config.Input, job string) <-chan int {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		done <- cli.Run(ctx, []string{"noon", "run", job}, config.BuildOpts{}, &stdout, &stderr)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("run %s did not stop during cleanup", job)
		}
	})
	return done
}

func waitTUIRun(t *testing.T, done <-chan int, job string) {
	t.Helper()
	select {
	case code, ok := <-done:
		if !ok {
			t.Fatalf("run %s finished without an exit code", job)
		}
		if code != 0 {
			t.Fatalf("run %s exit=%d", job, code)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("run %s did not finish before the deadline", job)
	}
}

func waitForRunLogSize(t *testing.T, stateDir, project, job string, size int64) app.Run {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	limit := 64 << 10
	for {
		runs := readRuns(t, stateDir, project, job)
		if len(runs) > 0 && runs[0].Status == "running" {
			detail, err := app.GetRun(context.Background(), stateDir, runs[0].ID, 0, app.LogQuery{LimitBytes: &limit})
			if err == nil && detail.Size >= size {
				return runs[0]
			}
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("run %s did not persist %d log bytes before the deadline", job, size)
		}
	}
}

func openLatestLog(t *testing.T, input config.Input, job string) *tui.Model {
	t.Helper()
	model, err := tui.NewModel(input)
	if err != nil {
		t.Fatal(err)
	}
	for range 25 {
		if strings.Contains(screen(model), "▎ "+job+" ") {
			model = press(t, model, "enter")
			return press(t, model, "l")
		}
		model = press(t, model, "j")
	}
	t.Fatalf("job %s was not selectable in the TUI:\n%s", job, screen(model))
	return nil
}

func seedOrphanRun(t *testing.T, input config.Input) int64 {
	t.Helper()
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	projectID, err := state.RegisterProject(cfg.Project, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	job := cfg.Jobs["orphan"]
	run, err := state.CreateRun(store.NewRun{
		ProjectID: projectID, Job: "orphan", Trigger: "manual", Digest: job.Digest,
		Now: time.Now(), OwnerPID: 2147483647, OwnerStart: "not-real",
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
	if _, err := log.Write([]byte("orphaned-output\n")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := log.Close(); err != nil {
		t.Fatal(err)
	}
	return run.ID
}

// screen returns the visible text of the model's view without styling.
func screen(model *tui.Model) string {
	return ansi.Strip(model.View().Content)
}

func press(t *testing.T, model *tui.Model, key string) *tui.Model {
	t.Helper()
	var message tea.KeyPressMsg
	switch key {
	case "enter":
		message = tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter})
	case "esc":
		message = tea.KeyPressMsg(tea.Key{Code: tea.KeyEscape})
	case "up":
		message = tea.KeyPressMsg(tea.Key{Code: tea.KeyUp})
	case "down":
		message = tea.KeyPressMsg(tea.Key{Code: tea.KeyDown})
	case "G":
		message = tea.KeyPressMsg(tea.Key{Code: 'g', Text: "G", ShiftedCode: 'G'})
	case "ctrl+c":
		message = tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModCtrl})
	default:
		runes := []rune(key)
		if len(runes) != 1 {
			t.Fatalf("unsupported test key %q", key)
		}
		message = tea.KeyPressMsg(tea.Key{Code: runes[0], Text: key})
	}
	updated, _ := model.Update(message)
	result, ok := updated.(*tui.Model)
	if !ok {
		t.Fatalf("Update returned %T, want *tui.Model", updated)
	}
	return result
}

func typeText(t *testing.T, model *tui.Model, text string) *tui.Model {
	t.Helper()
	for _, r := range text {
		model = press(t, model, string(r))
	}
	return model
}

func readRuns(t *testing.T, stateDir, project, job string) []app.Run {
	t.Helper()
	runs, err := app.RunsWithStatuses(stateDir, project, job, nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

func readPaused(t *testing.T, stateDir, project string) map[string]bool {
	t.Helper()
	state, err := store.OpenExisting(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	pauses, err := state.Pauses(project, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	paused := map[string]bool{}
	for name, pause := range pauses {
		paused[name] = pause.Active
	}
	return paused
}

func runIDs(runs []app.Run) []string {
	ids := make([]string, len(runs))
	for i, run := range runs {
		ids[i] = fmt.Sprintf("%d:%s:%s", run.ID, run.Job, run.Status)
	}
	return ids
}

func TestPeriodicRefreshGatedOnDBAndConfigChanges(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "project")
	stateDir := filepath.Join(root, "state")
	userConfig := filepath.Join(root, "user")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(project, "noon.yaml")
	if err := os.WriteFile(manifestPath, []byte("version: 1\ntimezone: UTC\njobs:\n  alpha:\n    run: \"true\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := config.Input{CWD: project, UserConfigDir: userConfig, StateDirDefault: stateDir}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, _, err := app.Enable(cfg, now); err != nil {
		t.Fatal(err)
	}

	model, err := tui.NewModel(input)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = model.Close() }()
	reloads := func() int64 {
		return reflect.ValueOf(model).Elem().FieldByName("reloadCount").Int()
	}

	// Idle ticks with unchanged DB and config must skip reloading.
	model = refreshOnce(t, model)
	model = refreshOnce(t, model)
	if got := reloads(); got != 0 {
		t.Fatalf("idle refresh triggered %d reloads, want 0", got)
	}

	// External DB state change must trigger a reload and appear immediately.
	if err := app.SetPaused(stateDir, project, "alpha", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	model = refreshOnce(t, model)
	if got := reloads(); got != 1 {
		t.Fatalf("after external DB change, reloads = %d, want 1", got)
	}
	if !strings.Contains(screen(model), "paused") {
		t.Fatalf("TUI did not reflect external pause:\n%s", screen(model))
	}

	// Subsequent idle tick must skip reloading again.
	model = refreshOnce(t, model)
	if got := reloads(); got != 1 {
		t.Fatalf("second idle refresh triggered reload: got %d, want 1", got)
	}

	// External config change must trigger a reload and appear immediately.
	if err := os.WriteFile(manifestPath, []byte("version: 1\ntimezone: UTC\njobs:\n  alpha:\n    run: \"true\"\n  beta:\n    run: \"true\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	model = refreshOnce(t, model)
	if got := reloads(); got != 2 {
		t.Fatalf("after external config change, reloads = %d, want 2", got)
	}
	if !strings.Contains(screen(model), "beta") {
		t.Fatalf("TUI did not reflect external config edit:\n%s", screen(model))
	}

	// Explicit user action (p to resume alpha) must immediately update state.
	model = press(t, model, "p")
	if !strings.Contains(screen(model), "Resumed alpha") {
		t.Fatalf("TUI did not reflect explicit resume action:\n%s", screen(model))
	}
}

// OSC 7577 Program Resume reports must carry resolved flags, update when
// switching projects, clear on explicit quit (q/ctrl+c), stay intact on
// terminal exit (context cancel), and emit nothing without OSC7577_TOKEN.
func TestProgramResume(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	userConfig := filepath.Join(root, "user")
	stateDir := filepath.Join(root, "state", "noon")
	t.Setenv("XDG_CONFIG_HOME", userConfig)
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	for _, key := range []string{"NOON_PROJECT", "NOON_CONFIG", "NOON_TIMEZONE", "NOON_STATE_DIR", "NOON_DEPTH"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}

	alpha := filepath.Join(root, "alpha")
	beta := filepath.Join(root, "beta")
	for _, dir := range []string{alpha, beta} {
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".git", "noon.yaml"), []byte("jobs:\n  check:\n    schedule: every 1h\n    run: [\"true\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(config.Input{CWD: dir, UserConfigDir: userConfig, StateDirDefault: stateDir})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := app.Enable(cfg, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	userDir := filepath.Join(userConfig, "noon")
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDir, "config.yaml"), []byte("version: 1\njobs:\n  personal:\n    schedule: every 1h\n    run: [\"true\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	userCfg, err := config.Load(config.Input{CWD: alpha, UserConfigDir: userConfig, User: true, StateDirDefault: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.Enable(userCfg, time.Now()); err != nil {
		t.Fatal(err)
	}

	alphaReal, err := filepath.EvalSymlinks(alpha)
	if err != nil {
		alphaReal = alpha
	}
	betaReal, err := filepath.EvalSymlinks(beta)
	if err != nil {
		betaReal = beta
	}

	// Default project launch reports bare "noon tui" with launch cwd.
	model, err := tui.NewModel(config.Input{CWD: alphaReal, UserConfigDir: userConfig, StateDirDefault: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = model.Close() }()
	pr := model.View().ProgramResume
	if pr == nil || !slices.Equal(pr.Args, []string{"noon", "tui"}) || pr.Dir != alphaReal {
		t.Fatalf("initial ProgramResume = %+v, want Args=[noon tui] Dir=%q", pr, alphaReal)
	}

	// Switching projects updates ProgramResume to target the newly opened project
	// without spuriously injecting --state-dir. Projects are sorted by path:
	// alpha, beta, user/noon.
	model = press(t, model, "esc")
	model = press(t, press(t, model, "j"), "enter")
	pr = model.View().ProgramResume
	if pr == nil || !slices.Equal(pr.Args, []string{"noon", "-C", betaReal, "tui"}) || pr.Dir != alphaReal {
		t.Fatalf("after switching to beta, ProgramResume = %+v, want Args=[noon -C %s tui] Dir=%q", pr, betaReal, alphaReal)
	}

	// Switching to the user project reports --user.
	model = press(t, model, "esc")
	model = press(t, press(t, model, "j"), "enter")
	pr = model.View().ProgramResume
	if pr == nil || !slices.Equal(pr.Args, []string{"noon", "--user", "tui"}) {
		t.Fatalf("after switching to user project, ProgramResume = %+v, want Args=[noon --user tui]", pr)
	}

	// Explicit overrides (NOON_PROJECT/CONFIG/TIMEZONE/STATE_DIR) are preserved as CLI flags.
	customCfg := filepath.Join(alphaReal, "custom.yaml")
	if err := os.WriteFile(customCfg, []byte("version: 1\njobs:\n  one:\n    run: [\"true\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	relCfg := "custom.yaml"
	tz := "UTC"
	overrideState := filepath.Join(root, "custom-state")
	overrideModel, err := tui.NewModel(config.Input{
		CWD: alphaReal, UserConfigDir: userConfig, StateDirDefault: stateDir,
		Project: &alphaReal, File: &relCfg, Timezone: &tz, StateDir: &overrideState,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = overrideModel.Close() }()
	overrideModel.SetResumeExecutable("/usr/local/bin/noon")
	pr = overrideModel.View().ProgramResume
	wantArgs := []string{"/usr/local/bin/noon", "-C", alphaReal, "--config", customCfg, "--timezone", "UTC", "--state-dir", overrideState, "tui"}
	if pr == nil || !slices.Equal(pr.Args, wantArgs) || pr.Dir != alphaReal {
		t.Fatalf("override ProgramResume = %+v, want Args=%v Dir=%q", pr, wantArgs, alphaReal)
	}

	// Explicit quit clears ProgramResume on the final view.
	for _, quitKey := range []string{"q", "ctrl+c"} {
		qm, err := tui.NewModel(config.Input{CWD: alphaReal, UserConfigDir: userConfig, StateDirDefault: stateDir})
		if err != nil {
			t.Fatal(err)
		}
		qm = press(t, qm, quitKey)
		if qm.View().ProgramResume != nil {
			t.Fatalf("after %q, ProgramResume = %+v, want nil", quitKey, qm.View().ProgramResume)
		}
	}

	// End-to-end Bubble Tea emission checks with and without OSC7577_TOKEN.
	const token = "test-token-0123456789abcdef"
	parseOSC7577 := func(t *testing.T, out string) []string {
		t.Helper()
		var bodies []string
		for _, part := range strings.Split(out, "\x1b]7577;")[1:] {
			seq, _, ok := strings.Cut(part, "\x07")
			if !ok {
				t.Fatalf("unterminated OSC 7577 sequence: %q", part)
			}
			body, mac, ok := strings.Cut(seq, ":mac=")
			if !ok {
				t.Fatalf("missing mac in OSC 7577 sequence: %q", seq)
			}
			sum := sha256.Sum256([]byte(body + ":" + token))
			if mac != hex.EncodeToString(sum[:]) {
				t.Fatalf("invalid mac in %q", seq)
			}
			if !strings.HasPrefix(body, "pid="+strconv.Itoa(os.Getpid())+":time=") {
				t.Fatalf("unexpected pid/time prefix in %q", body)
			}
			bodies = append(bodies, body)
		}
		return bodies
	}

	// 1. User quit ("q") emits report then clear=1.
	t.Run("bubbletea quit emits report and clear", func(t *testing.T) {
		m, err := tui.NewModel(config.Input{CWD: alphaReal, UserConfigDir: userConfig, StateDirDefault: stateDir})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = m.Close() }()
		var out syncBuffer
		inR, inW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer inR.Close()
		defer inW.Close()
		p := tea.NewProgram(m,
			tea.WithInput(inR),
			tea.WithOutput(&out),
			tea.WithEnvironment([]string{"TERM=xterm-256color", ansi.ProgramResumeTokenEnv + "=" + token}),
		)
		go func() {
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if strings.Contains(out.String(), "\x1b]7577;") {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			_, _ = inW.WriteString("q")
		}()
		if _, err := p.Run(); err != nil {
			t.Fatal(err)
		}
		bodies := parseOSC7577(t, out.String())
		hasArgv := slices.ContainsFunc(bodies, func(b string) bool { return strings.Contains(b, ":argv=") })
		hasClear := slices.ContainsFunc(bodies, func(b string) bool { return strings.Contains(b, ":clear=1") })
		if !hasArgv || !hasClear {
			t.Fatalf("quit reports = %q, want both argv= and clear=1", bodies)
		}
	})

	// 2. Context cancellation (SIGTERM/SIGHUP) emits report and does NOT clear.
	t.Run("bubbletea context cancel preserves report", func(t *testing.T) {
		m, err := tui.NewModel(config.Input{CWD: alphaReal, UserConfigDir: userConfig, StateDirDefault: stateDir})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = m.Close() }()
		var out syncBuffer
		inR, inW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer inR.Close()
		defer inW.Close()
		ctx, cancel := context.WithCancel(context.Background())
		p := tea.NewProgram(m,
			tea.WithContext(ctx),
			tea.WithInput(inR),
			tea.WithOutput(&out),
			tea.WithEnvironment([]string{"TERM=xterm-256color", ansi.ProgramResumeTokenEnv + "=" + token}),
		)
		go func() {
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if strings.Contains(out.String(), "\x1b]7577;") {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
		}()
		_, _ = p.Run()
		bodies := parseOSC7577(t, out.String())
		if len(bodies) == 0 || !strings.Contains(bodies[0], ":argv=") {
			t.Fatalf("context cancel reports = %q, want initial argv= report", bodies)
		}
		if slices.ContainsFunc(bodies, func(b string) bool { return strings.Contains(b, ":clear=1") }) {
			t.Fatalf("context cancel must not emit clear=1; got %q", bodies)
		}
	})

	// 3. Without OSC7577_TOKEN, nothing is emitted.
	t.Run("bubbletea without token emits nothing", func(t *testing.T) {
		m, err := tui.NewModel(config.Input{CWD: alphaReal, UserConfigDir: userConfig, StateDirDefault: stateDir})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = m.Close() }()
		var out bytes.Buffer
		p := tea.NewProgram(m,
			tea.WithInput(bytes.NewBufferString("q")),
			tea.WithOutput(&out),
			tea.WithEnvironment([]string{"TERM=xterm-256color"}),
		)
		if _, err := p.Run(); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "7577") {
			t.Fatalf("unexpected OSC 7577 output without token: %q", out.String())
		}
	})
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

// Structured run results must surface in the runs detail, log header, and full-result view
// without letting job-authored ESC sequences reach the terminal.
func TestRunResults(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "user"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	for _, key := range []string{"NOON_PROJECT", "NOON_CONFIG", "NOON_TIMEZONE", "NOON_STATE_DIR", "NOON_DEPTH"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(project, ".git", "noon.yaml"), []byte("jobs:\n  check:\n    run: [\"true\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := config.Input{
		CWD:             project,
		UserConfigDir:   filepath.Join(root, "user"),
		StateDirDefault: filepath.Join(root, "state", "noon"),
	}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.Enable(cfg, time.Now()); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	records, err := state.ProjectRecords()
	if err != nil {
		t.Fatal(err)
	}
	var projectID int64
	for _, rec := range records {
		if rec.Path == cfg.Project {
			projectID = rec.ID
		}
	}
	now := time.Now().Add(-5 * time.Minute)
	exitZero := 0
	writeLog := func(runID int64, body string) (string, int64) {
		t.Helper()
		rel := filepath.ToSlash(filepath.Join("logs", fmt.Sprintf("%d.log", runID)))
		abs := filepath.Join(cfg.StateDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return rel, int64(len(body))
	}

	// Run 1 (oldest): no result.
	absentRun, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "check", Trigger: "manual", Digest: "d", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	logRel, logSize := writeLog(absentRun.ID, "absent-log-line\n")
	if err := state.FinishRun(absentRun.ID, projectID, "check", store.Outcome{
		Status: "succeeded", FinishedAt: now.Add(time.Second), ExitCode: &exitZero, LogPath: logRel, LogBytes: logSize,
	}); err != nil {
		t.Fatal(err)
	}

	// Run 2 (middle): pruned result.
	prunedRun, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "check", Trigger: "manual", Digest: "d", Now: now.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	logRel, logSize = writeLog(prunedRun.ID, "pruned-log-line\n")
	if err := state.FinishRun(prunedRun.ID, projectID, "check", store.Outcome{
		Status: "succeeded", FinishedAt: now.Add(time.Minute + time.Second), ExitCode: &exitZero, LogPath: logRel, LogBytes: logSize,
		ResultStatus: "pruned",
	}); err != nil {
		t.Fatal(err)
	}

	// Run 3 (newest): valid result with ESC sequence and HTML tag in summary, 1 error finding, 1 artifact.
	validRun, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "check", Trigger: "manual", Digest: "d", Now: now.Add(2 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	logRel, logSize = writeLog(validRun.ID, "valid-log-line\n")
	resultFile, err := state.PrepareResultPath(validRun.ID)
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"schema_version":1,"summary":"CI \u001b[31mgreen\u001b[0m <script>alert(1)</script>","findings":[{"severity":"error","title":"Flaky test","detail":"Timed out once","location":"main.go:42"}],"artifacts":[{"label":"report","path":"out/report.txt","url":"https://example.com/r/1"}]}`
	if err := os.WriteFile(resultFile, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	resRel, resStatus, resErr := state.FinalizeResult(validRun.ID)
	if resStatus != "ok" || resErr != "" {
		t.Fatalf("FinalizeResult = (%q, %q, %q)", resRel, resStatus, resErr)
	}
	if err := state.FinishRun(validRun.ID, projectID, "check", store.Outcome{
		Status: "succeeded", FinishedAt: now.Add(2*time.Minute + time.Second), ExitCode: &exitZero, LogPath: logRel, LogBytes: logSize,
		ResultPath: resRel, ResultStatus: resStatus,
	}); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	model, err := tui.NewModel(input)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = model.Close() }()
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	model = updated.(*tui.Model)

	// Open runs view: newest run (valid result) is selected first.
	model = press(t, model, "enter")
	runsView := screen(model)
	rawRunsView := model.View().Content
	if !strings.Contains(runsView, "Result") || !strings.Contains(runsView, "CI green <script>alert(1)</script>") ||
		!strings.Contains(runsView, "1 finding") || !strings.Contains(runsView, "1 artifact") {
		t.Fatalf("runs detail missing Result line with summary and counts:\n%s", runsView)
	}
	if strings.Contains(rawRunsView, "\x1b[31m") || strings.Contains(runsView, "[31m") {
		t.Fatalf("ESC control sequence leaked into runs view:\n%q", rawRunsView)
	}
	// Run status remains succeeded even with an error finding.
	if !strings.Contains(runsView, "✓ succeeded") {
		t.Fatalf("error finding altered run status:\n%s", runsView)
	}

	// Open log view for valid run: header shows Result line without ESC sequence.
	model = press(t, model, "enter")
	logView := screen(model)
	rawLogView := model.View().Content
	if !strings.Contains(logView, "Result") || !strings.Contains(logView, "CI green <script>alert(1)</script>") ||
		!strings.Contains(logView, "1 finding") || !strings.Contains(logView, "1 artifact") || !strings.Contains(logView, "valid-log-line") {
		t.Fatalf("log header missing Result line or log body:\n%s", logView)
	}
	if strings.Contains(rawLogView, "\x1b[31m") || strings.Contains(logView, "[31m") {
		t.Fatalf("ESC control sequence leaked into log header:\n%q", rawLogView)
	}

	// Press 'v' to open full-result view; check finding and artifact details.
	model = press(t, model, "v")
	fullView := screen(model)
	for _, want := range []string{"Summary", "CI green <script>alert(1)</script>", "Findings", "error", "Flaky test", "Timed out once", "main.go:42", "Artifacts", "report", "out/report.txt", "https://example.com/r/1"} {
		if !strings.Contains(fullView, want) {
			t.Fatalf("full-result view missing %q:\n%s", want, fullView)
		}
	}
	if strings.Contains(fullView, "valid-log-line") {
		t.Fatalf("full-result view did not replace log body:\n%s", fullView)
	}

	// Pressing 'esc' returns to the log view, not runs view.
	model = press(t, model, "esc")
	if back := screen(model); !strings.Contains(back, "valid-log-line") {
		t.Fatalf("esc from full-result view did not return to log:\n%s", back)
	}

	// Pressing 'v' again opens full-result view and 'v' closes it back to the log.
	model = press(t, press(t, model, "v"), "v")
	if back := screen(model); !strings.Contains(back, "valid-log-line") {
		t.Fatalf("second v did not return to log:\n%s", back)
	}

	// Return to runs view, move to run 2 (pruned result).
	model = press(t, model, "esc")
	model = press(t, model, "j")
	prunedView := screen(model)
	if !strings.Contains(prunedView, "Result") || !strings.Contains(prunedView, "pruned") {
		t.Fatalf("pruned run detail missing pruned Result line:\n%s", prunedView)
	}

	// Move to run 1 (absent result): no Result line in runs detail or log header.
	model = press(t, model, "j")
	absentRunsView := screen(model)
	if strings.Contains(absentRunsView, " Result  ") {
		t.Fatalf("run without result showed a Result line in runs detail:\n%s", absentRunsView)
	}
	model = press(t, model, "enter")
	absentLogView := screen(model)
	if strings.Contains(absentLogView, " Result  ") {
		t.Fatalf("run without result showed a Result line in log header:\n%s", absentLogView)
	}
}
