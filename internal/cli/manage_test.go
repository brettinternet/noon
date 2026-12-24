package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/cli"
	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/scheduler"
	"github.com/brettinternet/noon/internal/store"
)

// Temporary creation must never replace a symlink or mutate shared config;
// keyed retries, collisions and ending must preserve durable name ownership.
func TestTemporaryJobs(t *testing.T) {
	root := sandbox(t)
	target := filepath.Join(t.TempDir(), "template.yaml")
	original := []byte("jobs:\n  ping: {run: ['true']}\n")
	if err := os.WriteFile(target, original, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, ".git", "noon.yaml")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	args := []string{"add", "watch", "every 10m", "--temporary", "--for", "2h", "--sh", "true", "--key", "k1", "--json"}
	before := time.Now()
	code, result := invoke(t, args...)
	if code != 0 || result["created"] != true || result["scheduler"] != "offline" {
		t.Fatalf("create: %d %+v", code, result)
	}
	job := result["job"].(map[string]any)
	until, err := time.Parse(time.RFC3339Nano, job["until"].(string))
	if err != nil || until.Second() != 0 || until.Nanosecond() != 0 || until.Before(before.Add(2*time.Hour)) || until.After(time.Now().Add(2*time.Hour+time.Minute)) {
		t.Fatalf("rounded end: %s %v", until, err)
	}
	if job["source"] != "temporary" || job["shared"] != false || job["approval"] != "not_required" || job["ended"] != false || job["temporary"].(map[string]any)["requested_by"] != "cli" {
		t.Fatalf("job: %+v", job)
	}
	if code, result = invoke(t, args...); code != 0 || result["created"] != false || result["reason"] != "duplicate" || result["job"].(map[string]any)["until"] != job["until"] {
		t.Fatalf("retry: %d %+v", code, result)
	}
	for _, flags := range [][]string{
		{"add", "invalid", "every 10m", "--temporary", "--sh", "true"},
		{"add", "invalid", "every 10m", "--temporary", "--for", "8d", "--sh", "true"},
		{"add", "invalid", "every 10m", "--temporary", "--for", "7d", "--sh", "true"},
		{"add", "invalid", "every 10m", "--temporary", "--for", "1h", "--until", "17:00", "--sh", "true"},
		{"add", "invalid", "every 10m", "--temporary", "--for", "1h", "--shared", "--sh", "true"},
		{"add", "invalid", "--temporary", "--for", "1h", "--sh", "true"},
		{"add", "invalid", "--key", "k", "--sh", "true"},
		{"run", "watch", "--schedule", "every 5m", "--for", "1h"},
	} {
		if code, _, stderr := invokeText(t, flags...); code != 2 {
			t.Fatalf("usage %v: %d %s", flags, code, stderr)
		}
	}
	for _, flags := range [][]string{
		{"add", "ping", "every 10m", "--temporary", "--for", "1h", "--sh", "true"},
		{"add", "watch", "every 5m", "--temporary", "--for", "1h", "--sh", "true", "--key", "k2"},
		{"add", "watch", "--sh", "true"},
	} {
		if code, result := invoke(t, append(flags, "--json")...); code != 1 || result["error"].(map[string]any)["code"] != "exists" {
			t.Fatalf("collision %v: %d %+v", flags, code, result)
		}
	}
	if code, result := invoke(t, "list", "--json"); code != 0 || result["project"].(map[string]any)["enabled"] != true {
		t.Fatalf("list: %d %+v", code, result)
	}
	if code, out, _ := invokeText(t, "list"); code != 0 || !strings.Contains(out, "temporary until") {
		t.Fatalf("list: %d %s", code, out)
	}
	if code, out, _ := invokeText(t); code != 0 || !strings.Contains(out, "temporary job: watch") {
		t.Fatalf("dashboard: %d %s", code, out)
	}
	if code, _, stderr := invokeText(t, "cancel", "watch"); code != 0 {
		t.Fatalf("cancel: %d %s", code, stderr)
	}
	code, result = invoke(t, "list", "--json")
	if code != 0 {
		t.Fatal(result)
	}
	for _, item := range result["jobs"].([]any) {
		ended := item.(map[string]any)
		if ended["name"] != "watch" {
			continue
		}
		metadata := ended["temporary"].(map[string]any)
		at, _ := time.Parse(time.RFC3339Nano, metadata["ended_at"].(string))
		removes, _ := time.Parse(time.RFC3339Nano, metadata["removes_at"].(string))
		if ended["ended"] != true || removes.Sub(at) != 24*time.Hour {
			t.Fatalf("ended: %+v", ended)
		}
	}
	if code, out, _ := invokeText(t, "list"); code != 0 || !strings.Contains(out, "temporary, ended") || !strings.Contains(out, "ended") {
		t.Fatalf("ended list: %d %s", code, out)
	}
	if code, result := invoke(t, "run", "watch", "--detach", "--json"); code != 1 || result["error"].(map[string]any)["code"] != "ended" {
		t.Fatalf("ended queue: %d %+v", code, result)
	}
	if code, _, stderr := invokeText(t, "run", "watch"); code != 0 {
		t.Fatalf("ended foreground: %d %s", code, stderr)
	}
	if code, result := invoke(t, "add", "watch", "every 10m", "--temporary", "--for", "1h", "--sh", "true", "--json"); code != 0 || result["created"] != true {
		t.Fatalf("replace: %d %+v", code, result)
	}
	// A never-run name must still resolve to empty history after removal.
	if code, _, stderr := invokeText(t, "add", "empty", "--temporary", "--for", "1h", "--in", "10m", "--sh", "true"); code != 0 {
		t.Fatalf("one shot: %d %s", code, stderr)
	}
	if code, _, stderr := invokeText(t, "remove", "watch", "empty"); code != 0 {
		t.Fatalf("remove: %d %s", code, stderr)
	}
	if code, _, stderr := invokeText(t, "history", "watch"); code != 0 {
		t.Fatalf("history: %d %s", code, stderr)
	}
	// Empty history without even a queued run.
	if code, _, stderr := invokeText(t, "add", "never", "every 10m", "--temporary", "--for", "1h", "--sh", "true"); code != 0 {
		t.Fatal(code, stderr)
	}
	if code, _, stderr := invokeText(t, "remove", "never"); code != 0 {
		t.Fatal(code, stderr)
	}
	if code, _, stderr := invokeText(t, "history", "never"); code != 0 {
		t.Fatal(code, stderr)
	}
	if got, err := os.Readlink(link); err != nil || got != target {
		t.Fatalf("link changed: %q %v", got, err)
	}
	if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("target changed: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, "noon.yaml")); !os.IsNotExist(err) {
		t.Fatalf("shared config written: %v", err)
	}
	// A definition that stops resolving after a config edit must not lock the
	// user out of cancelling or removing it.
	if err := os.WriteFile(target, []byte("default_agent: claude\njobs:\n  ping: {run: ['true']}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := invokeText(t, "add", "lost", "every 10m", "--temporary", "--for", "1h", "--prompt", "hi"); code != 0 {
		t.Fatalf("prompt job: %d %s", code, stderr)
	}
	if err := os.WriteFile(target, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := invokeText(t, "list"); code != 1 || !strings.Contains(stderr, "noon remove lost") {
		t.Fatalf("unresolved list: %d %s", code, stderr)
	}
	for _, flags := range [][]string{{"cancel", "lost"}, {"remove", "lost"}, {"list"}} {
		if code, _, stderr := invokeText(t, flags...); code != 0 {
			t.Fatalf("%v: %d %s", flags, code, stderr)
		}
	}
}

// Invalid end options must not leave a job definition behind; absolute end
// times must retain their offset through add's edit verification and approval.
func TestAddUntil(t *testing.T) {
	root := sandbox(t)
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte("timezone: America/Denver\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][]string{
		{"--until", "2000-01-01 00:00"},
		{"--for", "30s"},
		{"--for", "2h", "--until", "17:00"},
	} {
		args := append([]string{"add", "invalid", "every 1h"}, flags...)
		args = append(args, "--", "true")
		if code, _, stderr := invokeText(t, args...); code != 2 {
			t.Fatalf("invalid end: %d %s", code, stderr)
		}
		if _, err := os.Stat(filepath.Join(root, ".git", "noon.yaml")); !os.IsNotExist(err) {
			t.Fatalf("invalid end wrote config: %v", err)
		}
	}
	if code, _, stderr := invokeText(t, "add", "probe", "every 1h", "--until", "2099-01-01 00:00", "--", "true"); code != 0 {
		t.Fatalf("add until: %d %s", code, stderr)
	}
	data, err := os.ReadFile(filepath.Join(root, ".git", "noon.yaml"))
	if err != nil || !strings.Contains(string(data), "2099-01-01T00:00:00-07:00") {
		t.Fatalf("encoded end: %s %v", data, err)
	}
	if code, result := invoke(t, "list", "--json"); code != 0 || result["jobs"].([]any)[0].(map[string]any)["approval"] == "needs_approval" {
		t.Fatalf("add end approval: %d %+v", code, result)
	}
}

func TestAddJobs(t *testing.T) {
	t.Run("each action form serializes and validates", func(t *testing.T) {
		for _, tc := range []struct {
			name               string
			args               []string
			want               string
			job                string
			run                any
			prompt, promptFile *string
			schedule           string
		}{
			{"argv", []string{"add", "tests", "every 30m", "--", "go", "test", "./..."}, "run:", "tests", []string{"go", "test", "./..."}, nil, nil, "every 30m"},
			{"short flags in argv", []string{"add", "tests", "-t", "1m", "--", "echo", "-j", "--json", "-a", "-p", "-t"}, "run:", "tests", []string{"echo", "-j", "--json", "-a", "-p", "-t"}, nil, nil, ""},
			{"short prompt", []string{"add", "review", "-a", "claude", "-p", "-j", "-t", "1m"}, "prompt:", "review", nil, ptr("-j"), nil, ""},
			{"short prompt delimiter", []string{"add", "review", "-a", "claude", "-p", "--"}, "prompt:", "review", nil, ptr("--"), nil, ""},
			{"short prompt long json value", []string{"add", "review", "-a=claude", "-p=--json"}, "prompt:", "review", nil, ptr("--json"), nil, ""},
			{"schedule-like argv", []string{"add", "tests", "--", "daily", "--json"}, "run:", "tests", []string{"daily", "--json"}, nil, nil, ""},
			{"delimiter as flag value", []string{"add", "tests", "--description", "--", "--", "daily"}, "run:", "tests", []string{"daily"}, nil, nil, ""},
			{"shell", []string{"add", "lint", "every 30m", "--sh", "golangci-lint run ./..."}, "run:", "lint", "golangci-lint run ./...", nil, nil, "every 30m"},
			{"prompt", []string{"add", "review", "weekdays at 9am", "--agent", "claude", "--prompt", "Review open PRs"}, "prompt:", "review", nil, ptr("Review open PRs"), nil, "weekdays at 09:00"},
			{"prompt file", []string{"add", "notes", "--agent", "claude", "--prompt-file", "prompts/notes.md"}, "prompt_file:", "notes", nil, nil, ptr("prompts/notes.md"), ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := sandbox(t)
				code, out, stderr := invokeText(t, tc.args...)
				if code != 0 {
					t.Fatalf("add: %d %s", code, stderr)
				}
				data, err := os.ReadFile(filepath.Join(root, ".git", "noon.yaml"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(data), tc.want) {
					t.Fatalf("expected %q in config: %s", tc.want, data)
				}
				loaded, err := config.Load(config.Input{CWD: root})
				if err != nil {
					t.Fatalf("written config invalid: %v", err)
				}
				got := loaded.Jobs[tc.job]
				if !reflect.DeepEqual(got.Run, tc.run) || !reflect.DeepEqual(got.Prompt, tc.prompt) || !reflect.DeepEqual(got.PromptFile, tc.promptFile) {
					t.Fatalf("action fields: %+v", got)
				}
				if tc.schedule == "" && got.Schedule != nil || tc.schedule != "" && (got.Schedule == nil || got.Schedule.String() != tc.schedule) {
					t.Fatalf("schedule: %+v", got.Schedule)
				}
				if tc.name == "argv" && !strings.Contains(out, "every 30m") {
					t.Fatalf("normalized schedule absent: %s", out)
				}
			})
		}
	})

	t.Run("invalid schedule preserves bytes and suggests a correction", func(t *testing.T) {
		root := sandbox(t)
		path := filepath.Join(root, ".git", "noon.yaml")
		original := []byte("# preserve exact bytes\nversion: 1\n")
		if err := os.WriteFile(path, original, 0600); err != nil {
			t.Fatal(err)
		}
		for _, invalid := range []string{"every day", "nonsense"} {
			code, _, stderr := invokeText(t, "add", "bad", invalid, "--", "true")
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if code != 2 || !strings.Contains(stderr, "every day at 9am") || string(got) != string(original) {
				t.Fatalf("invalid schedule: exit=%d stderr=%q bytes=%q", code, stderr, got)
			}
		}
	})

	t.Run("collision and explicit config are refused", func(t *testing.T) {
		root := sandbox(t)
		path := filepath.Join(root, ".git", "noon.yaml")
		original := []byte("jobs:\n  tests:\n    run: 'true'\n")
		if err := os.WriteFile(path, original, 0600); err != nil {
			t.Fatal(err)
		}
		code, _, stderr := invokeText(t, "add", "tests", "--", "true")
		if code != 1 || !strings.Contains(stderr, "exists") || !strings.Contains(stderr, "noon remove tests") {
			t.Fatalf("collision: %d %s", code, stderr)
		}
		custom := filepath.Join(root, "custom.yaml")
		customBytes := []byte("version: 1\n")
		if err := os.WriteFile(custom, customBytes, 0600); err != nil {
			t.Fatal(err)
		}
		code, result := invoke(t, "--json", "--config", custom, "add", "other", "--", "true")
		got, err := os.ReadFile(custom)
		if err != nil {
			t.Fatal(err)
		}
		failure := result["error"].(map[string]any)
		if code != 2 || failure["code"] != "explicit_config" || string(got) != string(customBytes) {
			t.Fatalf("explicit config: %d %+v %q", code, result, got)
		}
		got, err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(original) {
			t.Fatal("collision changed target")
		}
	})

	// Replacing a link shared by several checkouts would silently fork the shared config.
	t.Run("symlinked config is never replaced", func(t *testing.T) {
		root := sandbox(t)
		target := filepath.Join(t.TempDir(), "shared.yaml")
		original := []byte("jobs:\n  tests:\n    run: 'true'\n")
		if err := os.WriteFile(target, original, 0600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(root, ".git", "noon.yaml")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", "other", "--sh", "true"}, {"remove", "tests"}} {
			code, result := invoke(t, append([]string{"--json"}, args...)...)
			got, err := os.ReadFile(target)
			info, lerr := os.Lstat(link)
			if err != nil || lerr != nil || code != 1 || result["error"].(map[string]any)["code"] != "config_edit" || !bytes.Equal(got, original) || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("%v: %d %+v %q %v", args, code, result, got, info.Mode())
			}
		}
	})

	t.Run("new file modes and scheduled enable", func(t *testing.T) {
		root := sandbox(t)
		if code, _, stderr := invokeText(t, "add", "local", "every 1h", "--sh", "true"); code != 0 {
			t.Fatalf("local add: %d %s", code, stderr)
		}
		localInfo, err := os.Stat(filepath.Join(root, ".git", "noon.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if localInfo.Mode().Perm() != 0600 {
			t.Fatalf("private mode=%o", localInfo.Mode().Perm())
		}
		localPath := filepath.Join(root, ".git", "noon.yaml")
		if err := os.Chmod(localPath, 0640); err != nil {
			t.Fatal(err)
		}
		if code, _, stderr := invokeText(t, "add", "second", "--sh", "true"); code != 0 {
			t.Fatalf("second add: %d %s", code, stderr)
		}
		localInfo, err = os.Stat(localPath)
		if err != nil {
			t.Fatal(err)
		}
		if localInfo.Mode().Perm() != 0640 {
			t.Fatalf("existing private mode changed to %o", localInfo.Mode().Perm())
		}
		cfg, err := config.Load(config.Input{CWD: root})
		if err != nil {
			t.Fatal(err)
		}
		state, err := store.OpenExisting(cfg.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		approval, err := state.ApprovalForProject(cfg.Project)
		_ = state.Close()
		if err != nil || !approval.Enabled {
			t.Fatalf("scheduled add did not enable project: %+v %v", approval, err)
		}
		root = sandbox(t)
		if code, _, stderr := invokeText(t, "add", "shared", "every 1h", "--sh", "true", "--shared"); code != 0 {
			t.Fatalf("shared add: %d %s", code, stderr)
		}
		sharedInfo, err := os.Stat(filepath.Join(root, "noon.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if sharedInfo.Mode().Perm() != 0644 {
			t.Fatalf("shared mode=%o", sharedInfo.Mode().Perm())
		}
	})

	// An in-tree private file would be committable and is never loaded, so
	// writing one outside Git would silently lose the job.
	t.Run("private add outside Git is refused", func(t *testing.T) {
		sandbox(t)
		plain := t.TempDir()
		code, _, stderr := invokeText(t, "-C", plain, "add", "local", "--sh", "true")
		if entries, err := os.ReadDir(plain); code != 2 || !strings.Contains(stderr, "--shared") || err != nil || len(entries) != 0 {
			t.Fatalf("private add outside Git: %d %s %v %v", code, stderr, entries, err)
		}
	})

	t.Run("only the added shared job is approved", func(t *testing.T) {
		root := sandbox(t)
		userConfigDir := filepath.Join(root, "user", "noon")
		if err := os.MkdirAll(userConfigDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(userConfigDir, "config.yaml"), []byte("on_success: [notify]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		manifest := []byte("jobs:\n  first:\n    run: first\n  changed:\n    run: old\n")
		path := filepath.Join(root, "noon.yaml")
		if err := os.WriteFile(path, manifest, 0644); err != nil {
			t.Fatal(err)
		}
		if code, _, stderr := invokeText(t, "enable"); code != 0 {
			t.Fatalf("enable: %d %s", code, stderr)
		}
		modified := strings.Replace(string(manifest), "run: old", "run: new", 1)
		if err := os.WriteFile(path, []byte(modified), 0644); err != nil {
			t.Fatal(err)
		}
		if code, _, stderr := invokeText(t, "add", "newjob", "every 1h", "--sh", "new command", "--shared"); code != 0 {
			t.Fatalf("shared add: %d %s", code, stderr)
		}
		input := config.Input{CWD: root, UserConfigDir: filepath.Join(root, "user")}
		cfg, err := config.Load(input)
		if err != nil {
			t.Fatal(err)
		}
		view, err := app.Inspect(input, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		view, err = app.WithApprovals(view)
		if err != nil {
			t.Fatal(err)
		}
		approvals := map[string]string{}
		for _, job := range view.Jobs {
			approvals[job.Name] = job.Approval
		}
		if approvals["newjob"] != "approved" || approvals["changed"] != "needs_approval" || approvals["first"] != "approved" {
			t.Fatalf("selective approvals: %+v", approvals)
		}
		if hooks, ok := cfg.Jobs["newjob"].OnSuccess.([]string); !ok || !reflect.DeepEqual(hooks, []string{"notify"}) {
			t.Fatalf("new shared job did not inherit its user hook default: %+v", cfg.Jobs["newjob"])
		}
	})

	t.Run("shared add approves job when noon.yaml sets timezone", func(t *testing.T) {
		root := sandbox(t)
		manifest := []byte("timezone: UTC\njobs:\n  existing:\n    run: 'true'\n    schedule: daily\n")
		if err := os.WriteFile(filepath.Join(root, "noon.yaml"), manifest, 0o644); err != nil {
			t.Fatal(err)
		}
		code, result := invoke(t, "add", "tests", "every day at 2am", "--shared", "--json", "--", "go", "test", "./...")
		if code != 0 {
			t.Fatalf("shared add with timezone: %d %+v", code, result)
		}
		code, listed := invoke(t, "list", "--json")
		if code != 0 {
			t.Fatalf("list: %d %+v", code, listed)
		}
		approvals := map[string]string{}
		for _, value := range listed["jobs"].([]any) {
			job := value.(map[string]any)
			approvals[job["name"].(string)] = job["approval"].(string)
		}
		if approvals["tests"] != "approved" || approvals["existing"] != "needs_approval" {
			t.Fatalf("approvals=%v want tests=approved existing=needs_approval", approvals)
		}
	})

	t.Run("local duplicate overrides shared and is disclosed", func(t *testing.T) {
		root := sandbox(t)
		shared := []byte("jobs:\n  tests:\n    run: shared\n")
		if err := os.WriteFile(filepath.Join(root, "noon.yaml"), shared, 0644); err != nil {
			t.Fatal(err)
		}
		code, out, stderr := invokeText(t, "add", "tests", "--sh", "local command")
		if code != 0 || !strings.Contains(out, "overrides the shared definition") {
			t.Fatalf("local override note: %d %q %q", code, out, stderr)
		}
		cfg, err := config.Load(config.Input{CWD: root})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Jobs["tests"].Run != "local command" {
			t.Fatalf("local override ineffective: %+v", cfg.Jobs["tests"])
		}
	})

	// These regressions guard approval of the written shared definition rather
	// than its local override, and preservation of hidden raw scalar values.
	t.Run("shared duplicate approves raw job and discloses local override", func(t *testing.T) {
		root := sandbox(t)
		if err := os.WriteFile(filepath.Join(root, ".git", "noon.yaml"), []byte("jobs:\n  tests:\n    run: local\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte("jobs:\n  other:\n    run: other\n"), 0644); err != nil {
			t.Fatal(err)
		}
		code, out, stderr := invokeText(t, "add", "tests", "every 1h", "--shared", "--sh", "shared")
		if code != 0 || !strings.Contains(out, "overrides the shared definition") {
			t.Fatalf("shared override: %d %q %q", code, out, stderr)
		}
		if code, _, stderr := invokeText(t, "remove", "tests", "--local"); code != 0 {
			t.Fatalf("remove override: %d %s", code, stderr)
		}
		code, result := invoke(t, "list", "--json")
		if code != 0 {
			t.Fatalf("list: %d %+v", code, result)
		}
		approvals := map[string]string{}
		for _, item := range result["jobs"].([]any) {
			job := item.(map[string]any)
			approvals[job["name"].(string)] = job["approval"].(string)
		}
		if approvals["tests"] != "approved" || approvals["other"] != "needs_approval" {
			t.Fatalf("raw shared approval: %+v", approvals)
		}
	})

	t.Run("shadowed raw scalar is preserved or edit fails before writing", func(t *testing.T) {
		for _, tc := range []struct {
			name, source string
			wantCode     int
		}{
			{"trailing blanks", "jobs:\n  tests:\n    run: |+\n      echo keep\n\n\n", 0},
			{"unterminated action", "jobs:\n  tests:\n    run: |+\n      echo keep", 1},
			{"unterminated description", "jobs:\n  tests:\n    run: echo\n    description: |+\n      keep", 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := sandbox(t)
				sharedPath := filepath.Join(root, "noon.yaml")
				original := []byte(tc.source)
				if err := os.WriteFile(sharedPath, original, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, ".git", "noon.yaml"), []byte("jobs:\n  tests:\n    run: local\n"), 0600); err != nil {
					t.Fatal(err)
				}
				code, result := invoke(t, "--json", "add", "added", "--shared", "--sh", "true")
				if code != tc.wantCode {
					t.Fatalf("edit: %d %+v", code, result)
				}
				got, err := os.ReadFile(sharedPath)
				if err != nil {
					t.Fatal(err)
				}
				if code != 0 {
					if result["error"].(map[string]any)["code"] != "config_edit" || !bytes.Equal(got, original) {
						t.Fatalf("unsafe edit not refused: %+v %q", result, got)
					}
					return
				}
				before, err := config.JobFromSource(original, "tests", nil, "", config.Hooks{}, false, "", "", false)
				if err != nil {
					t.Fatal(err)
				}
				after, err := config.JobFromSource(got, "tests", nil, "", config.Hooks{}, false, "", "", false)
				if err != nil || before.Digest != after.Digest {
					t.Fatalf("hidden raw action changed: before=%+v after=%+v err=%v", before, after, err)
				}
			})
		}
	})

	t.Run("finite management JSON is one object", func(t *testing.T) {
		sandbox(t)
		for _, args := range [][]string{
			{"add"}, {"remove"}, {"pause"}, {"resume"},
			{"add", "tests", "every 1h", "--sh", "true"},
			{"remove"}, {"pause"}, {"resume"},
			{"pause", "tests"}, {"resume", "tests"}, {"remove", "tests"},
		} {
			code, out, stderr := invokeText(t, append([]string{"--json"}, args...)...)
			var result map[string]any
			if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &result) != nil || result["schema_version"] != float64(1) {
				t.Fatalf("%v: code=%d stdout=%q stderr=%q", args, code, out, stderr)
			}
		}
	})

	t.Run("--in queues the new job", func(t *testing.T) {
		root := sandbox(t)
		if code, _, stderr := invokeText(t, "add", "later", "--in", "2h", "--", "echo", "hi"); code != 0 {
			t.Fatalf("queued add: %d %s", code, stderr)
		}
		cfg, err := config.Load(config.Input{CWD: root})
		if err != nil {
			t.Fatal(err)
		}
		queued, err := app.QueuedRuns(cfg.StateDir, cfg.Project)
		if err != nil {
			t.Fatal(err)
		}
		if len(queued) != 1 || queued[0].Job != "later" {
			t.Fatalf("queued runs: %+v", queued)
		}
	})

	t.Run("explicit config enablement is preserved across add and add --temporary", func(t *testing.T) {
		root := sandbox(t)
		ciDir := filepath.Join(root, "ci")
		if err := os.MkdirAll(ciDir, 0o755); err != nil {
			t.Fatal(err)
		}
		ciFile := filepath.Join(ciDir, "noon.yaml")
		if err := os.WriteFile(ciFile, []byte("version: 1\njobs:\n  ci-job:\n    schedule: every 1h\n    run: ['true']\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		otherFile := filepath.Join(ciDir, "other.yaml")
		if err := os.WriteFile(otherFile, []byte("version: 1\njobs:\n  other:\n    schedule: every 1h\n    run: ['true']\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if code, _, stderr := invokeText(t, "--config", "ci/noon.yaml", "enable"); code != 0 {
			t.Fatalf("enable explicit: %d %s", code, stderr)
		}
		cfg, err := config.Load(config.Input{CWD: root, File: ptr("ci/noon.yaml")})
		if err != nil {
			t.Fatal(err)
		}
		wantConfigFile := *cfg.ConfigFile
		approval := func() store.ProjectApproval {
			t.Helper()
			state, err := store.OpenExisting(cfg.StateDir)
			if err != nil {
				t.Fatal(err)
			}
			defer state.Close()
			got, err := state.ApprovalForProject(cfg.Project)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}

		// (1) Automatic noon add fails without writing .git/noon.yaml or changing config_file.
		code, result := invoke(t, "--json", "add", "local", "every 1h", "--", "true")
		failure := result["error"].(map[string]any)
		if code != 1 || failure["code"] != "explicit_config" || !strings.Contains(failure["message"].(string), "ci/noon.yaml") {
			t.Fatalf("automatic add on explicit project: %d %+v", code, result)
		}
		if _, err := os.Stat(filepath.Join(root, ".git", "noon.yaml")); !os.IsNotExist(err) {
			t.Fatalf("automatic add wrote .git/noon.yaml: %v", err)
		}
		if got := approval(); !got.Enabled || !got.ConfigFile.Valid || got.ConfigFile.String != wantConfigFile {
			t.Fatalf("automatic add changed config_file: %+v", got)
		}

		// (2) Temporary add without --config fails cleanly hinting --config ci/noon.yaml without clobbering config_file.
		code, result = invoke(t, "--json", "add", "watch", "every 10m", "--temporary", "--for", "1h", "--", "true")
		failure = result["error"].(map[string]any)
		if code != 1 || failure["code"] != "explicit_config" || !strings.Contains(failure["hint"].(string), "--config ci/noon.yaml") {
			t.Fatalf("temporary add without --config: %d %+v", code, result)
		}
		if got := approval(); !got.Enabled || !got.ConfigFile.Valid || got.ConfigFile.String != wantConfigFile {
			t.Fatalf("temporary add without --config changed config_file: %+v", got)
		}

		// Mismatched explicit --config also fails without clobbering config_file.
		code, result = invoke(t, "--json", "--config", "ci/other.yaml", "add", "watch", "every 10m", "--temporary", "--for", "1h", "--", "true")
		failure = result["error"].(map[string]any)
		if code != 1 || failure["code"] != "explicit_config" || !strings.Contains(failure["hint"].(string), "--config ci/noon.yaml") {
			t.Fatalf("temporary add with wrong --config: %d %+v", code, result)
		}
		if got := approval(); !got.Enabled || !got.ConfigFile.Valid || got.ConfigFile.String != wantConfigFile {
			t.Fatalf("temporary add with wrong --config changed config_file: %+v", got)
		}

		// (3) Matching --config ci/noon.yaml add --temporary checks collisions against ci/noon.yaml, succeeds, and preserves config_file.
		code, result = invoke(t, "--json", "--config", "ci/noon.yaml", "add", "ci-job", "every 10m", "--temporary", "--for", "1h", "--", "true")
		failure = result["error"].(map[string]any)
		if code != 1 || failure["code"] != "exists" {
			t.Fatalf("collision against ci/noon.yaml: %d %+v", code, result)
		}
		code, result = invoke(t, "--json", "--config", "ci/noon.yaml", "add", "watch", "every 10m", "--temporary", "--for", "1h", "--", "true")
		if code != 0 || result["created"] != true {
			t.Fatalf("matching explicit temporary add: %d %+v", code, result)
		}
		if got := approval(); !got.Enabled || !got.ConfigFile.Valid || got.ConfigFile.String != wantConfigFile {
			t.Fatalf("matching explicit temporary add changed config_file: %+v", got)
		}

		// Automatic-enabled project rejects --config FILE add --temporary.
		if code, _, stderr := invokeText(t, "enable"); code != 0 {
			t.Fatalf("switch to automatic enable: %d %s", code, stderr)
		}
		code, result = invoke(t, "--json", "--config", "ci/noon.yaml", "add", "watch2", "every 10m", "--temporary", "--for", "1h", "--", "true")
		failure = result["error"].(map[string]any)
		if code != 1 || failure["code"] != "explicit_config" || !strings.Contains(failure["message"].(string), "automatic config") {
			t.Fatalf("explicit temporary add on automatic project: %d %+v", code, result)
		}
		if got := approval(); !got.Enabled || got.ConfigFile.Valid {
			t.Fatalf("explicit temporary add clobbered automatic config_file: %+v", got)
		}

		// Disabled project enabled via --config FILE add --temporary records FILE.
		if code, _, stderr := invokeText(t, "disable"); code != 0 {
			t.Fatalf("disable: %d %s", code, stderr)
		}
		code, result = invoke(t, "--json", "--config", "ci/noon.yaml", "add", "watch3", "every 10m", "--temporary", "--for", "1h", "--", "true")
		if code != 0 || result["created"] != true {
			t.Fatalf("disabled explicit temporary add: %d %+v", code, result)
		}
		if got := approval(); !got.Enabled || !got.ConfigFile.Valid || got.ConfigFile.String != wantConfigFile {
			t.Fatalf("disabled explicit temporary add did not record config_file: %+v", got)
		}
	})
}

func TestUserJobEditingAndEnablement(t *testing.T) {
	root := sandbox(t)
	userConfigDir := filepath.Join(root, "user")
	userProject, err := config.UserProjectDir(userConfigDir)
	if err != nil {
		t.Fatal(err)
	}

	code, added, stderr := invokeText(t, "--user", "add", "where", "every day at 8am", "--", "pwd")
	if code != 0 {
		t.Fatalf("user add: exit=%d stdout=%s stderr=%s", code, added, stderr)
	}
	configFile := filepath.Join(userProject, "config.yaml")
	for path, want := range map[string]os.FileMode{userProject: 0o700, configFile: 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Fatalf("%s mode=%o, want %o", path, info.Mode().Perm(), want)
		}
	}
	if !strings.Contains(added, "noon --user run where") {
		t.Fatalf("copyable user guidance lost --user: %s", added)
	}

	values := config.Input{CWD: root, UserConfigDir: userConfigDir, User: true}
	cfg, err := config.Load(values)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Project != userProject || cfg.Jobs["where"].Shared || cfg.Jobs["where"].CWD != userProject {
		t.Fatalf("user config: %+v", cfg)
	}
	state, err := store.OpenExisting(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	approval, err := state.ApprovalForProject(cfg.Project)
	_ = state.Close()
	if err != nil || !approval.Enabled || len(approval.Approvals) != 0 {
		t.Fatalf("user schedule was not enabled without repository approvals: %+v %v", approval, err)
	}

	listed, result := invoke(t, "--user", "list", "--json")
	if listed != 0 {
		t.Fatalf("user list: exit=%d result=%+v", listed, result)
	}
	jobs := result["jobs"].([]any)
	job := jobs[0].(map[string]any)
	if job["name"] != "where" || job["shared"] != false || job["approval"] != "not_required" || result["project"].(map[string]any)["path"] != userProject {
		t.Fatalf("user job list: %+v", result)
	}

	code, output, stderr := invokeText(t, "--user", "run", "where")
	if code != 0 || strings.TrimSpace(output) != userProject {
		t.Fatalf("user run: exit=%d stdout=%q stderr=%s", code, output, stderr)
	}
	code, output, stderr = invokeText(t, "--user", "run", "where", "--detach")
	if code != 0 || !strings.Contains(output, "noon --user logs ") {
		t.Fatalf("detached user guidance: exit=%d stdout=%s stderr=%s", code, output, stderr)
	}
	code, _, stderr = invokeText(t, "--user", "remove", "where")
	if code != 0 {
		t.Fatalf("user remove: exit=%d stderr=%s", code, stderr)
	}
	cfg, err = config.Load(values)
	if err != nil || len(cfg.Jobs) != 0 {
		t.Fatalf("user job remains after remove: %+v err=%v", cfg.Jobs, err)
	}
}

func TestRemoveJobs(t *testing.T) {
	root := sandbox(t)
	sharedPath, localPath := filepath.Join(root, "noon.yaml"), filepath.Join(root, ".git", "noon.yaml")
	shared := []byte("jobs:\n  tests:\n    run: shared\n")
	local := []byte("jobs:\n  tests:\n    run: local\n")
	if err := os.WriteFile(sharedPath, shared, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localPath, local, 0600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := invokeText(t, "remove", "tests")
	if code != 2 || !strings.Contains(stderr, "both") || !strings.Contains(stderr, "--shared or --local") {
		t.Fatalf("ambiguous removal: %d %s", code, stderr)
	}
	if code, _, stderr = invokeText(t, "remove", "--local", "tests"); code != 0 {
		t.Fatalf("local removal: %d %s", code, stderr)
	}
	if got, err := os.ReadFile(sharedPath); err != nil || !bytes.Equal(got, shared) {
		t.Fatalf("shared file changed: %q %v", got, err)
	}
	if _, err := os.Stat(localPath); err != nil {
		t.Fatalf("local file removed: %v", err)
	}
	if code, _, stderr = invokeText(t, "rm", "--shared", "tests"); code != 0 {
		t.Fatalf("shared alias removal: %d %s", code, stderr)
	}
	remaining, err := os.ReadFile(sharedPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(remaining), "tests:") {
		t.Fatalf("shared job remained: %s", remaining)
	}

	custom := filepath.Join(root, "custom.yaml")
	customBytes := []byte("version: 1\n")
	if err := os.WriteFile(custom, customBytes, 0600); err != nil {
		t.Fatal(err)
	}
	code, result := invoke(t, "--json", "--config", custom, "remove", "tests")
	failure := result["error"].(map[string]any)
	if code != 2 || failure["code"] != "explicit_config" {
		t.Fatalf("explicit remove: %d %+v", code, result)
	}
}

// Guards project scoping and bulk resume of independently paused jobs.
func TestPauseResumeAll(t *testing.T) {
	root := sandbox(t)
	manifest := []byte("version: 1\njobs:\n  a:\n    run: [echo, a]\n  b:\n    run: [echo, b]\n")
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	userDir := filepath.Join(root, "user", "noon")
	if err := os.MkdirAll(userDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDir, "config.yaml"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	check := func(want float64, args ...string) {
		t.Helper()
		code, result := invoke(t, append(args, "--json")...)
		if code != 0 || result["changed"] != want {
			t.Fatalf("%v: %d %+v", args, code, result)
		}
	}
	check(0, "pause", "--all", "-C", t.TempDir())
	if code, result := invoke(t, "pause", "a", "missing", "--json"); code != 1 {
		t.Fatalf("invalid batch: %d %+v", code, result)
	}
	// Validation must not pause a before discovering the invalid second name.
	check(2, "pause", "b", "a", "b")
	if code, result := invoke(t, "resume", "a", "missing", "--json"); code != 1 {
		t.Fatalf("invalid resume batch: %d %+v", code, result)
	}
	check(2, "resume", "a", "b", "a")
	if code, result := invoke(t, "pause", "a", "--json"); code != 0 {
		t.Fatalf("individual pause: %d %+v", code, result)
	}
	check(1, "-C", root, "pause", "--all")
	check(0, "pause", "-a")
	// User jobs were not paused by the project operation.
	check(2, "--user", "pause", "-a")
	check(2, "resume", "--all")
	check(0, "resume", "-a")
	// Project resume must not touch the user project.
	check(2, "--user", "resume", "--all")
	for _, command := range []string{"pause", "resume"} {
		if code, result := invoke(t, command, "a", "--all", "--json"); code != 2 {
			t.Fatalf("ambiguous scope: %d %+v", code, result)
		}
	}
}

// A missing or ambiguous later target must not remove an earlier definition.
func TestRemoveMultiple(t *testing.T) {
	root := sandbox(t)
	shared := filepath.Join(root, "noon.yaml")
	local := filepath.Join(root, ".git", "noon.yaml")
	sharedBytes := []byte("jobs:\n  a: {run: 'true'}\n  b: {run: 'true'}\n  keep: {run: 'echo kept'}\n")
	localBytes := []byte("jobs:\n  b: {run: 'echo private'}\n  c: {run: 'true'}\n")
	for path, data := range map[string][]byte{shared: sharedBytes, local: localBytes} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, names := range [][]string{{"a", "missing"}, {"a", "b"}} {
		args := append([]string{"remove", "--json"}, names...)
		if code, result := invoke(t, args...); code == 0 {
			t.Fatalf("invalid removal: %+v", result)
		}
		for path, want := range map[string][]byte{shared: sharedBytes, local: localBytes} {
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("validation changed %s: %s (%v)", path, got, err)
			}
		}
	}
	code, result := invoke(t, "remove", "a", "b", "a", "--shared", "--json")
	if code != 0 || len(result["removed"].([]any)) != 2 {
		t.Fatalf("shared removal: %d %+v", code, result)
	}
	cfg, err := config.Load(config.Input{CWD: root})
	if err != nil || len(cfg.Jobs) != 3 || cfg.Jobs["b"].Run != "echo private" || cfg.Jobs["keep"].Run != "echo kept" {
		t.Fatalf("remaining definitions: %+v %v", cfg.Jobs, err)
	}
	code, result = invoke(t, "remove", "keep", "c", "--json")
	if code != 0 || len(result["removed"].([]any)) != 2 {
		t.Fatalf("cross-file removal: %d %+v", code, result)
	}
	cfg, err = config.Load(config.Input{CWD: root})
	if err != nil || len(cfg.Jobs) != 1 || cfg.Jobs["b"].Run != "echo private" {
		t.Fatalf("cross-file remaining definitions: %+v %v", cfg.Jobs, err)
	}
}

func TestPauseResume(t *testing.T) {
	t.Run("paused jobs are not dispatched and resume starts from now", func(t *testing.T) {
		f := newPauseFixture(t)
		defer f.stop(t)
		f.step(t, fixtureStart)
		if err := app.SetPaused(f.cfg.StateDir, f.cfg.Project, "tests", true, fixtureStart); err != nil {
			t.Fatal(err)
		}
		f.step(t, fixtureStart.Add(time.Minute))
		if _, err := os.Stat(f.marker); !os.IsNotExist(err) {
			t.Fatalf("paused job dispatched: %v", err)
		}
		listed, err := app.Inspect(config.Input{CWD: f.cfg.Project}, fixtureStart.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		listed, err = app.WithApprovals(listed)
		if err == nil {
			listed, err = app.WithScheduler(listed, fixtureStart.Add(time.Minute))
		}
		if err != nil {
			t.Fatal(err)
		}
		if !listed.Jobs[0].Paused {
			t.Fatal("paused state not exposed to list")
		}
		code, dashboard, dashboardErr := invokeText(t)
		if code != 0 || !strings.Contains(dashboard, "paused") {
			t.Fatalf("bare dashboard paused state: %d %s %s", code, dashboard, dashboardErr)
		}
		code, jsonResult := invoke(t, "--json", "list")
		if code != 0 {
			t.Fatalf("JSON list: %d %+v", code, jsonResult)
		}
		jsonJobs := jsonResult["jobs"].([]any)
		if jsonJobs[0].(map[string]any)["paused"] != true {
			t.Fatalf("JSON paused flag missing: %+v", jsonJobs)
		}
		resumeAt := fixtureStart.Add(5 * time.Minute)
		if err := app.SetPaused(f.cfg.StateDir, f.cfg.Project, "tests", false, resumeAt); err != nil {
			t.Fatal(err)
		}
		f.step(t, resumeAt)
		if _, err := os.Stat(f.marker); !os.IsNotExist(err) {
			t.Fatalf("resume caught up immediately: %v", err)
		}
		f.step(t, resumeAt.Add(time.Minute))
		waitForMarker(t, f.marker)
	})

	t.Run("pause and resume while stopped does not catch up", func(t *testing.T) {
		f := newPauseFixture(t)
		f.step(t, fixtureStart)
		f.stop(t)
		resumeAt := fixtureStart.Add(5 * time.Minute)
		if err := app.SetPaused(f.cfg.StateDir, f.cfg.Project, "tests", true, resumeAt); err != nil {
			t.Fatal(err)
		}
		if err := app.SetPaused(f.cfg.StateDir, f.cfg.Project, "tests", false, resumeAt); err != nil {
			t.Fatal(err)
		}
		f.clock.Store(resumeAt.UnixNano())
		f.start(t)
		defer f.stop(t)
		f.step(t, resumeAt)
		if _, err := os.Stat(f.marker); !os.IsNotExist(err) {
			t.Fatalf("stopped-loop resume caught up: %v", err)
		}
		f.step(t, resumeAt.Add(time.Minute))
		waitForMarker(t, f.marker)
	})
}

// Regression: .noon.yaml was private by name, so a PR committing it ran its
// jobs unattended without approval once checked out in an enabled project.
func TestCommittedDotNoonYAMLNeverRunsUnattended(t *testing.T) {
	root := sandbox(t)
	git := func(args ...string) {
		t.Helper()
		args = append([]string{"-C", root, "-c", "user.name=noon", "-c", "user.email=noon@example.invalid", "-c", "commit.gpgsign=false"}, args...)
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q")
	marker := filepath.Join(root, "ran")
	if err := os.WriteFile(filepath.Join(root, ".noon.yaml"), markerManifest(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "-f", ".noon.yaml")
	git("commit", "-qm", "pr")
	jobs := func() []any {
		t.Helper()
		code, result := invoke(t, "list", "--json")
		if code != 0 {
			t.Fatalf("list: %d %+v", code, result)
		}
		return result["jobs"].([]any)
	}
	f := startPauseFixture(t, root, marker)
	defer f.stop(t)
	if listed := jobs(); len(listed) != 0 {
		t.Fatalf("committed .noon.yaml loaded: %+v", listed)
	}
	f.step(t, fixtureStart)
	f.step(t, fixtureStart.Add(time.Minute))
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("committed .noon.yaml job ran: %v", err)
	}
	// The same job in the uncommittable private file is yours and needs no approval.
	if err := os.WriteFile(filepath.Join(root, ".git", "noon.yaml"), markerManifest(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	if listed := jobs(); len(listed) != 1 || listed[0].(map[string]any)["approval"] != "not_required" {
		t.Fatalf("private job: %+v", listed)
	}
	f.step(t, fixtureStart.Add(2*time.Minute))
	f.step(t, fixtureStart.Add(3*time.Minute))
	waitForMarker(t, marker)
}

var fixtureStart = time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)

type pauseFixture struct {
	t      *testing.T
	cfg    config.Config
	marker string
	clock  atomic.Int64
	ticks  chan time.Time
	ack    chan struct{}
	cancel context.CancelFunc
	done   chan error
}

func newPauseFixture(t *testing.T) *pauseFixture {
	t.Helper()
	root := sandbox(t)
	marker := filepath.Join(root, "ran")
	if err := os.WriteFile(filepath.Join(root, ".git", "noon.yaml"), markerManifest(marker), 0600); err != nil {
		t.Fatal(err)
	}
	return startPauseFixture(t, root, marker)
}

func markerManifest(marker string) []byte {
	return []byte("jobs:\n  tests:\n    schedule: every 1m\n    run: [touch, " + strconv.Quote(marker) + "]\n")
}

// startPauseFixture enables root and starts a scheduler driven by injected ticks.
func startPauseFixture(t *testing.T, root, marker string) *pauseFixture {
	t.Helper()
	cfg, err := config.Load(config.Input{CWD: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.Enable(cfg, fixtureStart); err != nil {
		t.Fatal(err)
	}
	f := &pauseFixture{t: t, cfg: cfg, marker: marker, ticks: make(chan time.Time), ack: make(chan struct{}, 8), done: make(chan error, 1)}
	f.clock.Store(fixtureStart.UnixNano())
	f.start(t)
	return f
}
func (f *pauseFixture) start(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	f.cancel = cancel
	go func() {
		f.done <- scheduler.Serve(ctx, scheduler.ServeOptions{StateDir: f.cfg.StateDir, StateDirDefault: f.cfg.StateDir, UserConfigDir: os.Getenv("XDG_CONFIG_HOME"), Version: "test", Environment: os.Environ(), Now: func() time.Time { return time.Unix(0, f.clock.Load()).UTC() }, Ticks: f.ticks, KillGrace: 20 * time.Millisecond, Logger: io.Discard, IgnoreSignals: true, OnTick: func() { f.ack <- struct{}{} }})
	}()
}
func (f *pauseFixture) step(t *testing.T, now time.Time) {
	t.Helper()
	f.clock.Store(now.UnixNano())
	f.ticks <- now
	select {
	case <-f.ack:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler did not acknowledge injected tick")
	}
}
func (f *pauseFixture) stop(t *testing.T) {
	t.Helper()
	if f.cancel == nil {
		return
	}
	f.cancel()
	select {
	case err := <-f.done:
		if err != nil {
			t.Fatalf("scheduler stopped: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler did not stop")
	}
	f.cancel = nil
}
func waitForMarker(t *testing.T, path string) {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			t.Fatalf("run marker %s not created", path)
		}
	}
}

func ptr(value string) *string { return &value }

func invokeText(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, stderr strings.Builder
	code := cli.Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &out, &stderr)
	return code, out.String(), stderr.String()
}

// noon next must agree with list's next_at and with the scheduler's skipping
// of a pending pause window, and previews must follow decision-5 DST rules.
func TestNextOccurrences(t *testing.T) {
	sandbox(t)
	manifest := "version: 1\ntimezone: America/Denver\njobs:\n  tick:\n    schedule: \"0 * * * *\"\n    splay: 10m\n    run: [\"true\"]\n"
	if err := os.WriteFile("noon.yaml", []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, result := invoke(t, "enable", "--json"); code != 0 {
		t.Fatalf("enable: %d %+v", code, result)
	}
	from := time.Now().Add(2 * time.Hour).Format(time.RFC3339)
	if code, result := invoke(t, "pause", "tick", "--from", from, "--for", "3h", "--json"); code != 0 {
		t.Fatalf("pause: %d %+v", code, result)
	}
	at := func(value any) time.Time {
		t.Helper()
		parsed, err := time.Parse(time.RFC3339Nano, value.(string))
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	_, list := invoke(t, "list", "--json")
	job := list["jobs"].([]any)[0].(map[string]any)
	start, end := at(job["pause_starts_at"]), at(job["pause_ends_at"])
	code, next := invoke(t, "next", "tick", "--json")
	occurrences := next["occurrences"].([]any)
	if code != 0 || len(occurrences) != 10 {
		t.Fatalf("next: %d %+v", code, next)
	}
	if first := occurrences[0].(map[string]any)["at"]; first != job["next_at"] {
		t.Fatalf("first occurrence %v, next_at %v", first, job["next_at"])
	}
	skipped := false
	for i, item := range occurrences {
		value := at(item.(map[string]any)["at"])
		if !value.Before(start) && value.Before(end) {
			t.Fatalf("occurrence %v inside pause window %v–%v", value, start, end)
		}
		if i > 0 && value.Sub(at(occurrences[i-1].(map[string]any)["at"])) > time.Hour {
			skipped = true
		}
	}
	if !skipped {
		t.Fatalf("pause window skipped no occurrence: %+v", occurrences)
	}

	denver, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Fatal(err)
	}
	preview := func(expr string) []time.Time {
		t.Helper()
		code, result := invoke(t, "next", "--schedule", expr, "--timezone", "America/Denver", "-n", "20", "--json")
		if code != 0 || result["timezone"] != "America/Denver" {
			t.Fatalf("preview %q: %d %+v", expr, code, result)
		}
		var times []time.Time
		for _, item := range result["occurrences"].([]any) {
			times = append(times, at(item.(map[string]any)["at"]).In(denver))
		}
		return times
	}
	// Sundays in March always include the spring-forward day, when 02:30 does
	// not exist and runs once right after the gap.
	gaps := 0
	for _, value := range preview("30 2 * 3 0") {
		if value.Hour() == 3 && value.Minute() == 0 {
			if _, offset := value.Zone(); offset != -6*3600 || value.Add(-time.Minute).Hour() != 1 {
				t.Fatalf("gap run %v is not the first instant after the gap", value)
			}
			gaps++
		} else if value.Hour() != 2 || value.Minute() != 30 {
			t.Fatalf("unexpected March run %v", value)
		}
	}
	// Sundays in November include fall-back day, when 01:30 repeats and runs
	// once, at its first (daylight) occurrence.
	repeats, days := 0, map[string]bool{}
	for _, value := range preview("30 1 * 11 0") {
		day := value.Format(time.DateOnly)
		if days[day] || value.Hour() != 1 || value.Minute() != 30 {
			t.Fatalf("unexpected November run %v", value)
		}
		days[day] = true
		if value.Add(time.Hour).Hour() == 1 {
			if _, offset := value.Zone(); offset != -6*3600 {
				t.Fatalf("repeated 01:30 ran at its second occurrence %v", value)
			}
			repeats++
		}
	}
	if gaps == 0 || repeats == 0 {
		t.Fatalf("previews crossed no DST change: gaps=%d repeats=%d", gaps, repeats)
	}
}

func TestEnableSharedTimezone(t *testing.T) {
	root := sandbox(t)
	manifest := filepath.Join(root, "noon.yaml")
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want map[string]string) {
		t.Helper()
		code, result := invoke(t, "list", "--json")
		if code != 0 {
			t.Fatalf("list: %d %+v", code, result)
		}
		got := map[string]string{}
		for _, value := range result["jobs"].([]any) {
			job := value.(map[string]any)
			got[job["name"].(string)] = job["approval"].(string)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("approvals=%v want=%v", got, want)
		}
	}
	jobs := "jobs:\n  scheduled:\n    run: 'true'\n    schedule: weekdays at 9am\n  manual:\n    run: 'true'\n"
	write(manifest, "timezone: America/Denver\n"+jobs)
	if code, _, stderr := invokeText(t, "enable"); code != 0 {
		t.Fatalf("enable: %d %s", code, stderr)
	}
	check(map[string]string{"scheduled": "approved", "manual": "approved"})

	// Personal .git/noon.yaml timezone override does not revoke shared approvals.
	write(filepath.Join(root, ".git", "noon.yaml"), "timezone: Europe/London\n")
	check(map[string]string{"scheduled": "approved", "manual": "approved"})

	// Editing timezone in noon.yaml transitions scheduled shared jobs to needs_approval.
	write(manifest, "timezone: Asia/Tokyo\n"+jobs)
	check(map[string]string{"scheduled": "needs_approval", "manual": "approved"})
}

func TestOneTimeJobCLI(t *testing.T) {
	root := sandbox(t)

	// Creation 8 days out writes no config file and populates once metadata.
	code, added := invoke(t, "add", "ping", "--once", "--in", "8d", "--sh", "true", "--key", "k1", "--json")
	if code != 0 || added["created"] != true {
		t.Fatalf("add --once: code=%d %+v", code, added)
	}
	job := added["job"].(map[string]any)
	if job["source"] != "temporary" || job["shared"] != false || job["approval"] != "not_required" || job["schedule"] != nil {
		t.Fatalf("unexpected job fields: %+v", job)
	}
	if _, hasUntil := job["until"]; hasUntil {
		t.Fatalf("one-time job must not have until: %+v", job)
	}
	once := job["once"].(map[string]any)
	if once["at"] != job["next_at"] || once["run_id"] == nil {
		t.Fatalf("unexpected once fields: %+v", once)
	}
	temp := job["temporary"].(map[string]any)
	if temp["requested_by"] != "cli" {
		t.Fatalf("unexpected requested_by: %+v", temp)
	}
	if _, hasRemoves := temp["removes_at"]; hasRemoves {
		t.Fatalf("pending one-time job must not have removes_at: %+v", temp)
	}
	for _, path := range []string{"noon.yaml", filepath.Join(".git", "noon.yaml")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("config file %s must not exist", path)
		}
	}

	// Keyed duplicate returns created=false, reason=duplicate.
	code, dup := invoke(t, "add", "ping", "--once", "--in", "8d", "--sh", "true", "--key", "k1", "--json")
	if code != 0 || dup["created"] != false || dup["reason"] != "duplicate" {
		t.Fatalf("duplicate add: code=%d %+v", code, dup)
	}

	// Human list shows once, YYYY-MM-DD date, and never; next includes ping.
	wantDate := time.Now().Add(8 * 24 * time.Hour).Format("2006-01-02")
	code, listOut, stderr := invokeText(t, "list")
	if code != 0 || !strings.Contains(listOut, "once") || !strings.Contains(listOut, "never") || !strings.Contains(listOut, wantDate) || !strings.Contains(listOut, "d)") {
		t.Fatalf("list: code=%d out=%q err=%q", code, listOut, stderr)
	}
	code, nextOut, stderr := invokeText(t, "next", "ping")
	if code != 0 || !strings.Contains(nextOut, "ping") {
		t.Fatalf("next ping: code=%d out=%q err=%q", code, nextOut, stderr)
	}

	// Usage errors exit 2.
	for _, args := range [][]string{
		{"add", "x", "every 1h", "--once", "--in", "1h", "--sh", "true"},
		{"add", "x", "--once", "--temporary", "--in", "1h", "--for", "2h", "--sh", "true"},
		{"add", "x", "--once", "--shared", "--in", "1h", "--sh", "true"},
		{"add", "x", "--once", "--in", "1h", "--for", "2h", "--sh", "true"},
		{"add", "x", "--once", "--sh", "true"},
		{"add", "x", "--once", "--in", "1h", "--at", "23:59", "--sh", "true"},
		{"add", "x", "--once", "--in", "366d", "--sh", "true"},
		{"add", "x", "--key", "k", "--sh", "true"},
		{"run", "ping", "--detach"},
		{"run", "ping", "--in", "1h"},
		{"run", "ping", "--schedule", "every 5m", "--for", "1h"},
	} {
		if code, _, stderr := invokeText(t, args...); code != 2 {
			t.Fatalf("%v: code=%d want 2 (stderr=%q)", args, code, stderr)
		}
	}

	// Collisions exit 1 with code exists.
	for _, args := range [][]string{
		{"add", "ping", "--once", "--in", "1h", "--sh", "true", "--json"},
		{"add", "ping", "--once", "--in", "1h", "--sh", "true", "--key", "k2", "--json"},
		{"add", "ping", "--sh", "true", "--json"},
	} {
		code, resp := invoke(t, args...)
		errObj, _ := resp["error"].(map[string]any)
		if code != 1 || errObj["code"] != "exists" {
			t.Fatalf("%v: code=%d resp=%+v want exit 1 exists", args, code, resp)
		}
	}

	// State-backed jobs run in the project root, not the caller's or scheduler's
	// directory, while stored definitions keep the portable default cwd.
	project, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "where", "--once", "--in", "1h", "--json", "--", "/bin/sh", "-c", "pwd"},
		{"add", "temp-where", "every 10m", "--temporary", "--for", "1h", "--json", "--", "/bin/sh", "-c", "pwd"},
	} {
		if code, resp := invoke(t, args...); code != 0 || resp["job"].(map[string]any)["cwd"] != project {
			t.Fatalf("%v: code=%d resp=%+v want cwd %q", args, code, resp, project)
		}
	}
	t.Chdir(t.TempDir())
	code, listed := invoke(t, "--project", root, "list", "--json")
	if code != 0 {
		t.Fatalf("list from elsewhere: %d %+v", code, listed)
	}
	seen := 0
	for _, item := range listed["jobs"].([]any) {
		entry := item.(map[string]any)
		if name := entry["name"]; name == "where" || name == "temp-where" {
			seen++
			if entry["cwd"] != project {
				t.Fatalf("list %s cwd = %v, want %q", name, entry["cwd"], project)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("list missing state-backed jobs: %+v", listed)
	}
	for _, name := range []string{"where", "temp-where"} {
		if code, out, stderr := invokeText(t, "--project", root, "run", name); code != 0 || strings.TrimSpace(out) != project {
			t.Fatalf("run %s from elsewhere: code=%d out=%q err=%q, want %q", name, code, out, stderr, project)
		}
	}
	cfg, err := config.Load(config.Input{CWD: root})
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.OpenExisting(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := state.TemporaryJobs(cfg.Project, time.Now())
	_ = state.Close()
	if err != nil || len(stored) < 2 {
		t.Fatalf("stored definitions: %d %v", len(stored), err)
	}
	for _, value := range stored {
		if strings.Contains(string(value.Definition), "cwd") || strings.Contains(string(value.Definition), project) {
			t.Fatalf("stored %s definition persisted cwd:\n%s", value.Name, value.Definition)
		}
	}
}

func TestAddSchedulerVersionMismatchWarning(t *testing.T) {
	root := sandbox(t)
	now := time.Now().UTC()
	stateDir := filepath.Join(root, "state", "noon")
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

	run := func(build config.BuildOpts, args ...string) (int, string, string) {
		t.Helper()
		var out, stderr bytes.Buffer
		code := cli.Run(t.Context(), append([]string{"noon"}, args...), build, &out, &stderr)
		return code, out.String(), stderr.String()
	}

	mismatchBuild := config.BuildOpts{Version: "0.23.0", Commit: "bbb2222"}

	// Human `noon add --once` prints mismatch warning on stderr.
	code, _, stderr := run(mismatchBuild, "add", "once-human", "--once", "--in", "2h", "--sh", "true")
	if code != 0 {
		t.Fatalf("add --once human: code=%d stderr=%q", code, stderr)
	}
	for _, want := range []string{"Warning:", "0.22.0", "0.23.0", "noon service install"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("add --once stderr missing %q:\n%s", want, stderr)
		}
	}

	// JSON `noon add --once --json` includes mismatch warning in warnings array.
	code, out, stderr := run(mismatchBuild, "add", "once-json", "--once", "--in", "2h", "--sh", "true", "--json")
	if code != 0 {
		t.Fatalf("add --once json: code=%d stderr=%q out=%q", code, stderr, out)
	}
	var onceResp struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(out), &onceResp); err != nil {
		t.Fatalf("parse once json: %v\n%s", err, out)
	}
	if len(onceResp.Warnings) == 0 || !strings.Contains(onceResp.Warnings[0], "0.22.0") || !strings.Contains(onceResp.Warnings[0], "noon service install") {
		t.Fatalf("add --once json warnings = %+v, want mismatch warning", onceResp.Warnings)
	}

	// Regular scheduled `noon add` also prints mismatch warning on stderr.
	code, _, stderr = run(mismatchBuild, "add", "regular-human", "every 1h", "--sh", "true")
	if code != 0 {
		t.Fatalf("add regular human: code=%d stderr=%q", code, stderr)
	}
	for _, want := range []string{"Warning:", "0.22.0", "0.23.0", "noon service install"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("add regular stderr missing %q:\n%s", want, stderr)
		}
	}

	// Dev/unknown builds must not false-warn.
	for _, devBuild := range []config.BuildOpts{
		{Version: "dev", Commit: "unknown"},
		{Version: "unknown", Commit: "unknown"},
	} {
		code, out, stderr := run(devBuild, "add", "once-dev-"+devBuild.Version, "--once", "--in", "2h", "--sh", "true", "--json")
		if code != 0 {
			t.Fatalf("add dev (%+v): code=%d stderr=%q", devBuild, code, stderr)
		}
		if strings.Contains(out, "differs from this CLI") || strings.Contains(stderr, "differs from this CLI") {
			t.Fatalf("dev build %+v false-warned: out=%q stderr=%q", devBuild, out, stderr)
		}
	}
}
