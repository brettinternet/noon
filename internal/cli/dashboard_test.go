package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/runner"
	"github.com/brettinternet/noon/internal/service"
	"github.com/brettinternet/noon/internal/store"
	urfave "github.com/urfave/cli/v3"
)

var diagnosticNow = time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)

func diagnosticSandbox(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, key := range []string{"NOON_PROJECT", "NOON_CONFIG", "NOON_TIMEZONE", "NOON_STATE_DIR"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "user"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Chdir(root)
	return root
}

func diagnosticCommand(t *testing.T, doctor bool, jsonMode bool) (int, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	root := NewRootCommand(config.BuildOpts{}, &out, &stderr)
	// Inject time at the command boundary, without changing production clocks.
	root.Action = func(_ context.Context, cmd *urfave.Command) error { return dashboardAt(cmd, diagnosticNow) }
	args := []string{"noon"}
	if doctor {
		for _, cmd := range root.Commands {
			if cmd.Name == "doctor" {
				cmd.Action = func(ctx context.Context, cmd *urfave.Command) error {
					return doctorAt(ctx, cmd, diagnosticNow, config.BuildOpts{})
				}
			}
		}
		args = append(args, "doctor")
	}
	if jsonMode {
		args = append(args, "--json")
	}
	code := 0
	if err := root.Run(context.Background(), args); err != nil {
		var exit runExit
		if !errors.As(err, &exit) {
			t.Fatalf("command failed: %v %s", err, &stderr)
		}
		code = int(exit)
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr: %s", &stderr)
	}
	return code, out.String()
}

func diagnosticConfig(t *testing.T, root, manifest string) config.Config {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Input{CWD: root, UserConfigDir: filepath.Join(root, "user"), StateDirDefault: filepath.Join(root, "state", "noon")})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func diagnosticState(t *testing.T, cfg config.Config, fresh bool) *store.Store {
	t.Helper()
	if _, _, err := app.Enable(cfg, diagnosticNow); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if fresh {
		if err := state.SetScheduler(store.SchedulerRecord{PID: 123, StartIdentity: "test", Version: "test", StartedAt: store.FormatTime(diagnosticNow), HeartbeatAt: store.FormatTime(diagnosticNow)}); err != nil {
			t.Fatal(err)
		}
	}
	return state
}

// Build mismatch must be visible alongside genuine config errors, without changing state.
func TestDoctorSchedulerBuild(t *testing.T) {
	root := diagnosticSandbox(t)
	cfg := diagnosticConfig(t, root, "version: 1\njobs: {}\n")
	state := diagnosticState(t, cfg, false)
	identity, err := runner.ProcessStartIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	record := store.SchedulerRecord{PID: os.Getpid(), StartIdentity: identity, Version: "1.0.0", Commit: "oldcommit", StartedAt: store.FormatTime(diagnosticNow), HeartbeatAt: store.FormatTime(diagnosticNow)}
	if err := state.SetScheduler(record); err != nil {
		t.Fatal(err)
	}
	projects, err := state.ProjectRecords()
	if err != nil || len(projects) != 1 {
		t.Fatalf("projects=%v err=%v", projects, err)
	}
	if err := state.SetProjectConfigError(projects[0].ID, "old scheduler rejected config"); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(cfg.StateDir, "noon.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, jsonMode := range []bool{false, true} {
		var out, stderr bytes.Buffer
		command := NewRootCommand(config.BuildOpts{}, &out, &stderr)
		for _, cmd := range command.Commands {
			if cmd.Name == "doctor" {
				cmd.Action = func(ctx context.Context, cmd *urfave.Command) error {
					return doctorAt(ctx, cmd, diagnosticNow, config.BuildOpts{Version: "1.1.0", Commit: "newcommit"})
				}
			}
		}
		args := []string{"noon", "doctor"}
		if jsonMode {
			args = append(args, "--json")
		}
		_ = command.Run(t.Context(), args)
		for _, want := range []string{"scheduler_version_mismatch", "scheduler_config", "oldcommit", "newcommit", "service install"} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("missing %q: %s %s", want, &out, &stderr)
			}
		}
		_, dashboard := diagnosticCommand(t, false, jsonMode)
		if !strings.Contains(dashboard, "oldcommit") || !strings.Contains(dashboard, "1.0.0") {
			t.Fatalf("dashboard missing build: %s", dashboard)
		}
	}
	after, err := os.ReadFile(filepath.Join(cfg.StateDir, "noon.db"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("read-only diagnostics changed state: %v", err)
	}
}

func TestDashboard(t *testing.T) {
	t.Run("copy guidance across directories", func(t *testing.T) {
		root := diagnosticSandbox(t)
		project := filepath.Join(root, "project '$(touch injected); space")
		state := filepath.Join(root, "state '$(touch injected); space")
		file := filepath.Join(root, "config '$(touch injected); space.yaml")
		if err := os.MkdirAll(project, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("jobs:\n  check:\n    run: [printf, 'keep-one\\nignore\\nkeep-two\\n']\n"), 0600); err != nil {
			t.Fatal(err)
		}
		invoke := func(args ...string) (string, string) {
			t.Helper()
			var out, stderr bytes.Buffer
			if code := Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &out, &stderr); code != 0 {
				t.Fatalf("exit %d: %s %s", code, &out, &stderr)
			}
			return out.String(), stderr.String()
		}
		selectors := []string{"-C", filepath.Base(project), "--config", filepath.Base(file), "--state-dir", filepath.Base(state), "--timezone", "UTC"}
		invoke(append(selectors, "run", "check")...)
		_, hint := invoke(append(selectors, "logs", "check", "--section", "job", "--match", "^keep|noon run", "--context", "0", "--after-cursor", "0", "--limit-bytes", "11")...)
		command := strings.TrimSuffix(strings.TrimPrefix(hint, "Continue: "), "\n")
		other := filepath.Join(root, "other")
		if err := os.Mkdir(other, 0700); err != nil {
			t.Fatal(err)
		}
		t.Chdir(other)
		// A shell function captures the actual argv after shell expansion, then
		// the public CLI executes those exact arguments from the new cwd.
		shell := exec.Command("sh", "-c", "noon() { printf '%s\\000' \"$@\"; }; "+command)
		argv, err := shell.Output()
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Split(strings.TrimSuffix(string(argv), "\x00"), "\x00")
		out, _ := invoke(args...)
		if out != "3:keep-two\n" {
			t.Fatalf("resumed wrong selection: %q; command %s", out, command)
		}
		for _, dir := range []string{root, other, project} {
			if _, err := os.Stat(filepath.Join(dir, "injected")); !os.IsNotExist(err) {
				t.Fatalf("shell metacharacters executed in %s: %v", dir, err)
			}
		}
		t.Chdir(root)
		for _, pair := range [][2]string{{"NOON_PROJECT", project}, {"NOON_CONFIG", file}, {"NOON_STATE_DIR", state}, {"NOON_TIMEZONE", "UTC"}} {
			t.Setenv(pair[0], pair[1])
		}
		invoke("enable")
		out, _ = invoke("--json")
		var dashboard struct{ Next string }
		if err := json.Unmarshal([]byte(out), &dashboard); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(dashboard.Next, "env -u NOON_PROJECT -u NOON_CONFIG -u NOON_TIMEZONE noon service install --state-dir ") || strings.Contains(dashboard.Next, "--project") || strings.Contains(dashboard.Next, "--config") || strings.Contains(dashboard.Next, "--timezone") {
			t.Fatalf("unsupported service selectors: %s", dashboard.Next)
		}
		// Verify the environment-clearing command through the same shell, but
		// replace noon with a harmless executable that records argv.
		bin := filepath.Join(root, "bin")
		if err := os.Mkdir(bin, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "noon"), []byte("#!/bin/sh\nprintf '%s\\000' \"$@\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		argv, err = exec.Command("sh", "-c", dashboard.Next+" --print").Output()
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"NOON_PROJECT", "NOON_CONFIG", "NOON_TIMEZONE"} {
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
		out, _ = invoke(strings.Split(strings.TrimSuffix(string(argv), "\x00"), "\x00")...)
		if !strings.Contains(out, "serve") {
			t.Fatalf("not a printed service unit: %s", out)
		}
	})
	for _, tc := range []struct {
		name           string
		enabled, fresh bool
		notices        []string
		next           string
	}{
		{"empty", false, false, []string{}, "noon add"},
		{"not enabled", false, false, []string{"not_enabled"}, "noon enable"},
		{"needs approval", true, true, []string{"needs_approval"}, "noon enable"},
		{"offline", true, false, []string{"scheduler_offline"}, "noon service install"},
		{"installed offline", true, false, []string{"scheduler_offline"}, "noon serve"},
		{"fresh", true, true, []string{}, "noon run t"},
		{"paused first", true, true, []string{}, "noon run u"},
		{"all paused", true, true, []string{}, "noon add"},
		{"recorded config error", true, true, []string{"config_error"}, "noon config check"},
		{"invalid config", false, false, []string{"config_error"}, "noon config check"},
		{"queued", true, true, []string{"queued"}, "noon run t"},
		{"orphaned", true, true, []string{"orphaned"}, "noon cancel 1"},
		{"offline orphan", true, false, []string{"scheduler_offline", "orphaned", "queued"}, "noon service install"},
		{"failing", true, true, []string{"failing"}, "noon logs t -s failed"},
		{"paused failing", true, true, []string{}, "noon run u"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := diagnosticSandbox(t)
			manifest := "timezone: UTC\njobs:\n  t:\n    schedule: every 1h\n    run: [/bin/sh, -c, 'true']\n"
			if tc.name == "empty" {
				manifest = "timezone: UTC\n"
			}
			if tc.name == "paused first" || tc.name == "paused failing" {
				manifest += "  u:\n    schedule: every 1h\n    run: [/bin/sh, -c, 'true']\n"
			}
			cfg := diagnosticConfig(t, root, manifest)
			if tc.enabled {
				state := diagnosticState(t, cfg, tc.fresh)
				id, err := state.RegisterProject(cfg.Project, diagnosticNow)
				if err != nil {
					t.Fatal(err)
				}
				if tc.name == "paused first" || tc.name == "all paused" || tc.name == "paused failing" {
					if err := state.SetPaused(cfg.Project, "t", true, diagnosticNow); err != nil {
						t.Fatal(err)
					}
				}
				if tc.name == "recorded config error" {
					if err := state.SetProjectConfigError(id, "noon.yaml: invalid schedule"); err != nil {
						t.Fatal(err)
					}
				}
				if tc.name == "queued" || tc.name == "offline orphan" {
					if _, err := state.QueueRun(store.QueueRunInput{ProjectID: id, Job: "t", Digest: cfg.Jobs["t"].Digest, JobExists: true, JobEnabled: true, JobShared: true, Now: diagnosticNow, DueAt: diagnosticNow}); err != nil {
						t.Fatal(err)
					}
				}
				if tc.name == "failing" || tc.name == "paused failing" {
					for i := range 2 {
						run, err := state.CreateRun(store.NewRun{ProjectID: id, Job: "t", Trigger: "manual", Digest: "test", Now: diagnosticNow, OwnerPID: os.Getpid()})
						if err != nil {
							t.Fatal(err)
						}
						if err := state.FinishRun(run.ID, id, "t", store.Outcome{Status: "failed", FinishedAt: diagnosticNow.Add(time.Duration(i) * time.Minute)}); err != nil {
							t.Fatal(err)
						}
					}
				}
				if tc.name == "orphaned" || tc.name == "offline orphan" {
					for _, name := range []string{"removed-low", "removed-high"} {
						if _, err := state.CreateRun(store.NewRun{ProjectID: id, Job: name, Trigger: "manual", Digest: "test", Now: diagnosticNow, OwnerPID: os.Getpid(), OwnerStart: "stale-owner-identity"}); err != nil {
							t.Fatal(err)
						}
					}
				}
				if err := state.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "needs approval" {
				diagnosticConfig(t, root, strings.ReplaceAll(manifest, "true", "false"))
			}
			if tc.name == "invalid config" {
				if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte("jobs: [invalid]"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "installed offline" {
				options, err := service.CurrentConfig(cfg.StateDir)
				if err != nil {
					t.Fatal(err)
				}
				unit, err := service.CurrentUnit(options)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(unit.Path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(unit.Path, unit.Contents, 0600); err != nil {
					t.Fatal(err)
				}
			}
			code, out := diagnosticCommand(t, false, true)
			var result struct {
				app.DashboardView
				SchemaVersion int `json:"schema_version"`
			}
			if err := json.Unmarshal([]byte(out), &result); err != nil {
				t.Fatal(err)
			}
			codes := []string{}
			for _, notice := range result.Notices {
				codes = append(codes, notice.Code)
			}
			if code != 0 || result.SchemaVersion != 1 || !reflect.DeepEqual(codes, tc.notices) || result.Next != tc.next {
				t.Fatalf("exit %d: %s", code, out)
			}
			if tc.name == "orphaned" {
				message := result.Notices[0].Message
				for _, part := range []string{"#1 removed-low", "#2 removed-high", "noon cancel 1", "block background runs in this project"} {
					if !strings.Contains(message, part) {
						t.Fatalf("orphan notice omitted %q: %s", part, message)
					}
				}
			}
			_, human := diagnosticCommand(t, false, false)
			if strings.Count(human, "Suggested action:") != 1 {
				t.Fatal(human)
			}
			if tc.name == "failing" && (!strings.Contains(human, "t failing: 2 runs since "+diagnosticNow.Format("Mon 15:04")+".") || !strings.Contains(human, "Suggested action: noon logs t -s failed")) {
				t.Fatalf("failing dashboard omitted notice or logs guidance:\n%s", human)
			}
			if tc.name == "orphaned" {
				if !strings.Contains(human, "removed-low") || !strings.Contains(human, "removed-high") || !strings.Contains(human, "Suggested action: noon cancel 1") {
					t.Fatalf("orphaned dashboard omitted removed jobs or cancel guidance:\n%s", human)
				}
				// Copyable cancel commands in the notice must target the same state as Next.
				t.Setenv("NOON_STATE_DIR", cfg.StateDir)
				_, out := diagnosticCommand(t, false, true)
				var selected app.DashboardView
				if err := json.Unmarshal([]byte(out), &selected); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(selected.Next, "--state-dir") || len(selected.Notices) == 0 || !strings.Contains(selected.Notices[0].Message, "("+selected.Next+")") {
					t.Fatalf("orphan notice dropped state selector: %s", out)
				}
			}
			for _, line := range strings.Split(human, "\n") {
				if len([]rune(line)) > 80 {
					t.Fatalf("wide dashboard line: %q", line)
				}
			}
		})
	}
}

func diagnosticFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			files[path] = "directory"
			return nil
		}
		// SQLite coordination is the sole operator-approved filesystem exception.
		if path == filepath.Join(root, "state", "noon", "noon.db-wal") || path == filepath.Join(root, "state", "noon", "noon.db-shm") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[path] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestDoctor(t *testing.T) {
	for _, healthy := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing command", true: "healthy"}[healthy], func(t *testing.T) {
			root := diagnosticSandbox(t)
			command := "definitely-not-a-command-xyz"
			if healthy {
				command = "/bin/sh"
			}
			// A disabled job cannot run, so its missing command must not fail doctor.
			cfg := diagnosticConfig(t, root, "timezone: UTC\njobs:\n  t:\n    schedule: every 1h\n    run: ["+command+"]\n  off:\n    enabled: false\n    run: [definitely-not-a-command-xyz]\n")
			if healthy {
				state := diagnosticState(t, cfg, true)
				if err := state.Close(); err != nil {
					t.Fatal(err)
				}
			}
			before := diagnosticFiles(t, root)
			code, out := diagnosticCommand(t, true, true)
			var result app.DoctorView
			if err := json.Unmarshal([]byte(out), &result); err != nil {
				t.Fatal(err)
			}
			if result.OK != healthy || code != map[bool]int{false: 1, true: 0}[healthy] {
				t.Fatalf("exit %d: %s", code, out)
			}
			found := false
			for _, check := range result.Checks {
				if check.Name == "job t command" {
					found = true
					if !healthy && (check.Status != "fail" || !strings.Contains(check.Message, command)) {
						t.Fatal(check)
					}
				}
			}
			if !found {
				t.Fatal(out)
			}
			if after := diagnosticFiles(t, root); !reflect.DeepEqual(before, after) {
				t.Fatalf("doctor changed files: before keys=%v after keys=%v", fileNames(before), fileNames(after))
			}
		})
	}
	t.Run("job PATH cwd and prompt", func(t *testing.T) {
		root := diagnosticSandbox(t)
		if err := os.Mkdir(filepath.Join(root, "work"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "work", "tool"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
		diagnosticConfig(t, root, "jobs:\n  t:\n    cwd: work\n    env: {PATH: .}\n    run: [tool]\n  prompt:\n    agent: codex\n    prompt_file: absent.txt\n")
		_, out := diagnosticCommand(t, true, true)
		var result app.DoctorView
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatal(err)
		}
		seen := map[string]string{}
		for _, check := range result.Checks {
			seen[check.Name] = check.Status
		}
		if seen["job t command"] != "ok" || seen["job prompt prompt_file"] != "fail" {
			t.Fatal(out)
		}
	})
	// A command on this shell's PATH but not the installed unit's fails at 2am.
	t.Run("scheduler PATH", func(t *testing.T) {
		root := diagnosticSandbox(t)
		bin := filepath.Join(root, "shell-bin")
		if err := os.Mkdir(bin, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "tool"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
		diagnosticConfig(t, root, "jobs:\n  t:\n    run: [tool]\n  pinned:\n    env: {PATH: "+bin+"}\n    run: [tool]\n")
		commandChecks := func() map[string]app.Check {
			_, out := diagnosticCommand(t, true, true)
			var result app.DoctorView
			if err := json.Unmarshal([]byte(out), &result); err != nil {
				t.Fatal(err)
			}
			checks := map[string]app.Check{}
			for _, check := range result.Checks {
				checks[check.Name] = check
			}
			return checks
		}
		if checks := commandChecks(); checks["job t command"].Status != "ok" || checks["job pinned command"].Status != "ok" {
			t.Fatalf("without a unit: %v", checks)
		}
		options, err := service.CurrentConfig(filepath.Join(root, "state", "noon"))
		if err != nil {
			t.Fatal(err)
		}
		options.Path = "/usr/bin:/bin"
		unit, err := service.CurrentUnit(options)
		if service.IsUnsupported(err) {
			t.Skip(err)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(unit.Path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(unit.Path, unit.Contents, 0600); err != nil {
			t.Fatal(err)
		}
		checks := commandChecks()
		if check := checks["job t command"]; check.Status != "fail" || check.Message != "tool not found on the scheduler's PATH" || !strings.Contains(check.Hint, "noon service install") {
			t.Fatalf("unit PATH lacks tool: %+v", check)
		}
		if check := checks["job pinned command"]; check.Status != "ok" {
			t.Fatalf("job env PATH: %+v", check)
		}
	})
}

func fileNames(files map[string]string) []string {
	names := []string{}
	for name := range files {
		names = append(names, name)
	}
	return names
}

func TestProjects(t *testing.T) {
	root := diagnosticSandbox(t)
	stateDir := filepath.Join(root, "state", "noon")
	projects := func(args ...string) (int, string) {
		t.Helper()
		var out, stderr bytes.Buffer
		code := Run(context.Background(), append([]string{"noon", "projects"}, args...), config.BuildOpts{}, &out, &stderr)
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %s", &stderr)
		}
		return code, out.String()
	}
	if code, out := projects(); code != 0 || out != "No enabled projects.\n" {
		t.Fatalf("empty: %d %q", code, out)
	}
	if _, err := os.Stat(stateDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("projects created state: %v", err)
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"app", "old"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "noon.yaml"), []byte("jobs:\n  tests:\n    schedule: every 1h\n    run: ['true']\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if code := Run(context.Background(), []string{"noon", "-C", dir, "enable"}, config.BuildOpts{}, &out, &out); code != 0 {
			t.Fatalf("enable %s: %s", name, &out)
		}
	}
	if err := os.RemoveAll(filepath.Join(root, "old")); err != nil {
		t.Fatal(err)
	}
	code, out := projects("--json")
	var view struct {
		Projects []struct {
			Name, Path, State string
			NextAt            *time.Time `json:"next_at"`
		}
		Once []struct {
			ProjectID int64      `json:"project_id"`
			Project   string     `json:"project"`
			Job       string     `json:"job"`
			At        time.Time  `json:"at"`
			ExpiresAt *time.Time `json:"expires_at"`
			Paused    bool       `json:"paused"`
		}
		Next string
	}
	if err := json.Unmarshal([]byte(out), &view); err != nil || code != 0 {
		t.Fatalf("json: %d %v %s", code, err, out)
	}
	if view.Once == nil || len(view.Once) != 0 {
		t.Fatalf("empty once: %#v", view.Once)
	}
	old := filepath.Join(canonical, "old")
	if len(view.Projects) != 2 || view.Projects[0].Name != "app" || view.Projects[0].State != "ok" || view.Projects[0].NextAt == nil ||
		view.Projects[1].Path != old || view.Projects[1].State != "missing" || view.Projects[1].NextAt != nil {
		t.Fatalf("projects: %+v", view.Projects)
	}
	if view.Next != "noon -C "+old+" disable" {
		t.Fatalf("next: %q", view.Next)
	}
	if code, out := projects(); code != 0 || !strings.Contains(out, "missing checkout") || strings.Contains(out, "One-time:") || !strings.HasSuffix(out, "Suggested action: noon -C ~/old disable\n") {
		t.Fatalf("human: %d %s", code, out)
	}
	// The suggestion must check the --config file recorded at enable, not noon.yaml.
	app, custom := filepath.Join(canonical, "app"), filepath.Join(canonical, "app", "custom.yaml")
	if err := os.WriteFile(custom, []byte("jobs:\n  tests:\n    run: ['true']\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"-C", old, "disable"}, {"-C", app, "--config", custom, "enable"}} {
		var out bytes.Buffer
		if code := Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &out, &out); code != 0 {
			t.Fatalf("%v: %s", args, &out)
		}
	}
	if err := os.WriteFile(custom, []byte("jobs: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out = projects("--json"); code != 0 {
		t.Fatalf("config error: %d %s", code, out)
	}
	view.Next = ""
	if err := json.Unmarshal([]byte(out), &view); err != nil || view.Next != "noon -C "+app+" --config "+custom+" config check" {
		t.Fatalf("config next: %v %s", err, out)
	}
	var checkOut bytes.Buffer
	if code := Run(context.Background(), strings.Fields(view.Next), config.BuildOpts{}, &checkOut, &checkOut); code != 1 {
		t.Fatalf("suggested check passed: %d %s", code, &checkOut)
	}

	// Pending one-time jobs across two projects appear in order in JSON and on one human One-time: line.
	one, two := filepath.Join(root, "one"), filepath.Join(root, "two")
	for _, dir := range []string{one, two} {
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"-C", one, "add", "later", "--once", "--in", "8d", "--sh", "true"},
		{"-C", two, "add", "sooner", "--once", "--in", "2h", "--sh", "true"},
		{"-C", two, "add", "gone", "--once", "--in", "1h", "--sh", "true"},
		{"-C", two, "cancel", "gone"},
	} {
		var cmdOut bytes.Buffer
		if code := Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &cmdOut, &cmdOut); code != 0 {
			t.Fatalf("%v: %d %s", args, code, &cmdOut)
		}
	}
	code, out = projects("--json")
	view.Once = nil
	if err := json.Unmarshal([]byte(out), &view); err != nil || code != 0 {
		t.Fatalf("once json: %d %v %s", code, err, out)
	}
	if len(view.Once) != 2 || view.Once[0].Project != "two" || view.Once[0].Job != "sooner" || view.Once[0].ProjectID <= 0 || view.Once[0].Paused ||
		view.Once[1].Project != "one" || view.Once[1].Job != "later" || view.Once[1].ProjectID <= 0 || view.Once[1].Paused {
		t.Fatalf("once entries = %+v", view.Once)
	}
	code, out = projects()
	if code != 0 {
		t.Fatalf("once human: %d %s", code, out)
	}
	wantLaterDate := view.Once[1].At.Format("2006-01-02")
	wantLine := fmt.Sprintf("One-time: two/sooner %s · one/later %s", view.Once[0].At.Format("Mon 15:04"), view.Once[1].At.Format("2006-01-02 15:04"))
	if !strings.Contains(out, wantLine) || !strings.Contains(out, wantLaterDate) {
		t.Fatalf("human output missing %q:\n%s", wantLine, out)
	}
	for _, args := range [][]string{{"-C", one, "remove", "later"}, {"-C", two, "remove", "sooner"}} {
		var cmdOut bytes.Buffer
		if code := Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &cmdOut, &cmdOut); code != 0 {
			t.Fatalf("%v: %d %s", args, code, &cmdOut)
		}
	}
	if code, out = projects(); code != 0 || strings.Contains(out, "One-time:") {
		t.Fatalf("after remove human: %d %s", code, out)
	}
	code, out = projects("--json")
	view.Once = nil
	if err := json.Unmarshal([]byte(out), &view); err != nil || code != 0 || view.Once == nil || len(view.Once) != 0 {
		t.Fatalf("after remove json: %d %v %#v %s", code, err, view.Once, out)
	}
}

func TestStatusJobExplanation(t *testing.T) {
	root := diagnosticSandbox(t)
	secret := "SUPER_SECRET_TOKEN_VALUE_987654"
	diagnosticConfig(t, root, "version: 1\ntimezone: UTC\njobs:\n  deploy:\n    schedule: \"0 2 * * *\"\n    env:\n      API_TOKEN: "+secret+"\n    run: [echo, ok]\n")

	runCLI := func(args ...string) (int, string, string) {
		t.Helper()
		var out, stderr bytes.Buffer
		code := Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &out, &stderr)
		return code, out.String(), stderr.String()
	}

	// No-argument `noon` and `noon status` remain identical project dashboards.
	codeRoot, outRoot, errRoot := runCLI("--json")
	codeStatus, outStatus, errStatus := runCLI("--json", "status")
	if codeRoot != 0 || codeStatus != 0 || errRoot != "" || errStatus != "" {
		t.Fatalf("dashboard codes=%d/%d stderr=%q/%q", codeRoot, codeStatus, errRoot, errStatus)
	}
	if outRoot != outStatus {
		t.Fatalf("noon --json and noon --json status diverged:\n%s\nvs\n%s", outRoot, outStatus)
	}

	// Bare `noon unknown` still fails as an unknown positional argument / usage error.
	codeUnknown, _, errUnknown := runCLI("unknown")
	if codeUnknown == 0 || !strings.Contains(errUnknown, "unexpected argument") {
		t.Fatalf("bare noon unknown: code=%d stderr=%q", codeUnknown, errUnknown)
	}

	// `noon status missing` exits non-zero with not_found and hint pointing to noon list.
	codeMissing, outMissing, _ := runCLI("--json", "status", "missing")
	if codeMissing == 0 {
		t.Fatalf("expected non-zero exit for missing job")
	}
	var missingEnv struct {
		Error struct {
			Code string `json:"code"`
			Hint string `json:"hint"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(outMissing), &missingEnv); err != nil {
		t.Fatalf("parse missing error json: %v %s", err, outMissing)
	}
	if missingEnv.Error.Code != "not_found" || !strings.Contains(missingEnv.Error.Hint, "noon list") {
		t.Fatalf("missing error=%+v", missingEnv.Error)
	}

	// `noon status deploy` and `noon --json status deploy` render consistent explanations
	// and never expose env values or create state.
	codeJSON, outJSON, errJSON := runCLI("--json", "status", "deploy")
	if codeJSON != 0 || errJSON != "" {
		t.Fatalf("json status deploy: code=%d err=%q out=%s", codeJSON, errJSON, outJSON)
	}
	if strings.Contains(outJSON, secret) {
		t.Fatalf("json output leaked secret env value")
	}
	var explained app.JobExplanation
	if err := json.Unmarshal([]byte(outJSON), &explained); err != nil {
		t.Fatalf("unmarshal explanation: %v %s", err, outJSON)
	}
	if explained.SchemaVersion != 1 || !explained.Foreground.Eligible || explained.Queue.Eligible || explained.Dispatch.Eligible {
		t.Fatalf("unexpected eligibility: %+v", explained)
	}

	codeHuman, outHuman, errHuman := runCLI("status", "deploy")
	if codeHuman != 0 || errHuman != "" {
		t.Fatalf("human status deploy: code=%d err=%q out=%s", codeHuman, errHuman, outHuman)
	}
	if strings.Contains(outHuman, secret) {
		t.Fatalf("human output leaked secret env value")
	}
	for _, want := range []string{"deploy", "Foreground", "eligible", "Queue", "not_enabled", "Dispatch", "Suggested action: noon enable"} {
		if !strings.Contains(outHuman, want) {
			t.Fatalf("human output missing %q:\n%s", want, outHuman)
		}
	}

	// Read-only guarantee: state directory was not created.
	if _, err := os.Stat(filepath.Join(root, "state", "noon")); !os.IsNotExist(err) {
		t.Fatalf("status NAME created state directory: %v", err)
	}
}

func TestStatusOneTimeJobExplanation(t *testing.T) {
	root := diagnosticSandbox(t)
	cfg := diagnosticConfig(t, root, "version: 1\ntimezone: UTC\njobs: {}\n")
	dueAt := diagnosticNow.Add(2 * time.Hour)
	added, err := app.AddOneTimeJob(cfg, config.Job{Name: "demo", Run: []string{"true"}, Enabled: true, Timeout: "1h"}, "", dueAt, diagnosticNow)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SetScheduler(store.SchedulerRecord{
		PID:           os.Getpid(),
		StartIdentity: "test-sched",
		Version:       "test",
		StartedAt:     store.FormatTime(diagnosticNow),
		HeartbeatAt:   store.FormatTime(diagnosticNow),
	}); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	runStatus := func(jsonMode bool) string {
		t.Helper()
		var out, stderr bytes.Buffer
		cmd := NewRootCommand(config.BuildOpts{}, &out, &stderr)
		for _, sub := range cmd.Commands {
			if sub.Name == "status" {
				sub.Action = func(_ context.Context, c *urfave.Command) error {
					return statusAt(c, diagnosticNow, config.BuildOpts{})
				}
			}
		}
		args := []string{"noon"}
		if jsonMode {
			args = append(args, "--json")
		}
		args = append(args, "status", "demo")
		if err := cmd.Run(context.Background(), args); err != nil {
			t.Fatalf("status demo (json=%v) failed: %v stderr=%q", jsonMode, err, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %s", stderr.String())
		}
		return out.String()
	}

	wantTime := dueAt.Format("2006-01-02 15:04")
	wantRun := fmt.Sprintf("One-time run #%d is scheduled for %s.", added.Job.Once.RunID, wantTime)

	human := runStatus(false)
	for _, forbidden := range []string{"Suggested action: noon remove", "noon remove", "no recurring schedule", "right now"} {
		if strings.Contains(human, forbidden) {
			t.Fatalf("human status demo must not contain %q:\n%s", forbidden, human)
		}
	}
	for _, want := range []string{"Schedule: once at ", "[one_time]", wantRun} {
		if !strings.Contains(human, want) {
			t.Fatalf("human status demo missing %q:\n%s", want, human)
		}
	}

	rawJSON := runStatus(true)
	if strings.Contains(rawJSON, "noon remove") {
		t.Fatalf("json status demo must not contain noon remove:\n%s", rawJSON)
	}
	var explained app.JobExplanation
	if err := json.Unmarshal([]byte(rawJSON), &explained); err != nil {
		t.Fatalf("unmarshal json status demo: %v\n%s", err, rawJSON)
	}
	if explained.Next != "" {
		t.Fatalf("json next=%q, want empty", explained.Next)
	}
	if !explained.Dispatch.Eligible || explained.Dispatch.Summary != wantRun {
		t.Fatalf("json dispatch=%+v, want eligible with summary %q", explained.Dispatch, wantRun)
	}
	foundOneTime := false
	for _, b := range explained.Queue.Blockers {
		if b.Code == "one_time" {
			foundOneTime = true
			if b.Command != "" {
				t.Fatalf("json one_time command=%q, want empty", b.Command)
			}
		}
	}
	if !foundOneTime {
		t.Fatalf("json queue blockers missing one_time: %+v", explained.Queue.Blockers)
	}
}

func TestDashboardSchedulerVersionMismatch(t *testing.T) {
	root := diagnosticSandbox(t)
	cfg := diagnosticConfig(t, root, "version: 1\njobs:\n  tests:\n    schedule: every 1h\n    run: ['true']\n")
	state := diagnosticState(t, cfg, false)
	now := time.Now().UTC()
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

	run := func(build config.BuildOpts, args ...string) (string, string) {
		t.Helper()
		var out, stderr bytes.Buffer
		cmd := NewRootCommand(build, &out, &stderr)
		if err := cmd.Run(t.Context(), append([]string{"noon"}, args...)); err != nil {
			t.Fatalf("noon %v: %v (stderr=%q)", args, err, stderr.String())
		}
		return out.String(), stderr.String()
	}

	mismatchBuild := config.BuildOpts{Version: "0.23.0", Commit: "bbb2222"}
	for _, base := range [][]string{{}, {"status"}} {
		out, _ := run(mismatchBuild, base...)
		for _, want := range []string{"0.22.0", "0.23.0", "noon service install", "Suggested action: noon service install"} {
			if !strings.Contains(out, want) {
				t.Fatalf("human noon %v missing %q:\n%s", base, want, out)
			}
		}

		jsonOut, _ := run(mismatchBuild, append(append([]string(nil), base...), "--json")...)
		var payload struct {
			Notices []app.Notice `json:"notices"`
			Next    string       `json:"next"`
		}
		if err := json.Unmarshal([]byte(jsonOut), &payload); err != nil {
			t.Fatalf("parse json for noon %v: %v\n%s", base, err, jsonOut)
		}
		found := false
		for _, n := range payload.Notices {
			if n.Code == "scheduler_version_mismatch" && strings.Contains(n.Message, "noon service install") {
				found = true
			}
		}
		if !found || payload.Next != "noon service install" {
			t.Fatalf("json noon %v notices=%+v next=%q, want scheduler_version_mismatch and noon service install", base, payload.Notices, payload.Next)
		}
	}

	// Dev/unknown CLI builds must not false-warn.
	for _, devBuild := range []config.BuildOpts{
		{Version: "dev", Commit: "unknown"},
		{Version: "unknown", Commit: "unknown"},
	} {
		jsonOut, _ := run(devBuild, "status", "--json")
		if strings.Contains(jsonOut, "scheduler_version_mismatch") {
			t.Fatalf("dev build %+v false-warned:\n%s", devBuild, jsonOut)
		}
	}
}
