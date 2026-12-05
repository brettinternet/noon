package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/store"
)

func TestQueueAndScheduleUseExplicitCallerEnv(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "state")
	userConfigDir := filepath.Join(root, "user-config")
	if err := os.MkdirAll(userConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte("jobs:\n  probe:\n    run: 'true'\n  other:\n    run: 'true'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	cfg, err := config.Load(config.Input{CWD: root, UserConfigDir: userConfigDir, StateDirDefault: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := Enable(cfg, now); err != nil {
		t.Fatal(err)
	}

	t.Run("nil CallerEnv ignores process NOON_DEPTH and self-trigger vars", func(t *testing.T) {
		t.Setenv("NOON_DEPTH", "3")
		t.Setenv("NOON_PROJECT", root)
		t.Setenv("NOON_JOB", "probe")

		queued, err := QueueRun(cfg, "probe", "remote-1", now, now, nil, false, "api:127.0.0.1", QueueOptions{EventSource: "api"})
		if err != nil {
			t.Fatalf("QueueRun with nil CallerEnv failed: %v", err)
		}
		state, err := store.OpenExisting(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		run, err := state.RunByID(queued.Run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Depth != 0 {
			t.Fatalf("run.Depth = %d, want 0", run.Depth)
		}

		if _, err := ScheduleTemporary(cfg, "probe", "every 1m", "10m", "", "remote-sched", "mcp:http", "mcp", nil, now, nil); err != nil {
			t.Fatalf("ScheduleTemporary with nil callerEnv failed: %v", err)
		}
	})

	t.Run("explicit os.Environ rejects max-depth recursion", func(t *testing.T) {
		t.Setenv("NOON_DEPTH", "3")
		t.Setenv("NOON_PROJECT", root)
		t.Setenv("NOON_JOB", "other")

		_, err := QueueRun(cfg, "probe", "local-depth", now, now, nil, false, "cli", QueueOptions{EventSource: "cli", CallerEnv: os.Environ()})
		var appErr *Error
		if !errors.As(err, &appErr) || appErr.Code != "recursion" {
			t.Fatalf("QueueRun max-depth err = %v, want recursion", err)
		}
		_, err = ScheduleTemporary(cfg, "other", "every 1m", "10m", "", "local-depth-sched", "cli", "cli", nil, now, os.Environ())
		if !errors.As(err, &appErr) || appErr.Code != "recursion" {
			t.Fatalf("ScheduleTemporary max-depth err = %v, want recursion", err)
		}
	})

	t.Run("explicit os.Environ rejects self-trigger and propagates depth", func(t *testing.T) {
		t.Setenv("NOON_DEPTH", "1")
		t.Setenv("NOON_PROJECT", root)
		t.Setenv("NOON_JOB", "probe")

		_, err := QueueRun(cfg, "probe", "local-self", now, now, nil, false, "cli", QueueOptions{EventSource: "cli", CallerEnv: os.Environ()})
		var appErr *Error
		if !errors.As(err, &appErr) || appErr.Code != "recursion" {
			t.Fatalf("QueueRun self-trigger err = %v, want recursion", err)
		}
		_, err = ScheduleTemporary(cfg, "probe", "every 1m", "10m", "", "local-self-sched", "cli", "cli", nil, now, os.Environ())
		if !errors.As(err, &appErr) || appErr.Code != "recursion" {
			t.Fatalf("ScheduleTemporary self-trigger err = %v, want recursion", err)
		}

		queued, err := QueueRun(cfg, "other", "local-child", now, now, nil, false, "cli", QueueOptions{EventSource: "cli", CallerEnv: os.Environ()})
		if err != nil {
			t.Fatalf("QueueRun child job failed: %v", err)
		}
		state, err := store.OpenExisting(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		run, err := state.RunByID(queued.Run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Depth != 1 {
			t.Fatalf("run.Depth = %d, want 1", run.Depth)
		}
	})
}

func TestJobInputsValidationAndGuards(t *testing.T) {
	root := t.TempDir()
	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte(
		"jobs:\n  review:\n    run: 'true'\n    inputs:\n      - name: pr\n        pattern: '[0-9]+'\n      - name: note\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Input{CWD: root, StateDir: &stateDir})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	if _, _, err := Enable(cfg, now); err != nil {
		t.Fatal(err)
	}
	job := cfg.Jobs["review"]

	validated, err := ValidateJobInputs(job, map[string]string{"pr": "123", "note": "check"})
	if err != nil || validated["pr"] != "123" || validated["note"] != "check" {
		t.Fatalf("ValidateJobInputs valid = %v, %v", validated, err)
	}
	for _, tc := range []struct {
		name string
		in   map[string]string
		want string
	}{
		{"missing", map[string]string{"pr": "123"}, "missing required input"},
		{"invalid pattern", map[string]string{"pr": "abc", "note": "ok"}, "does not match pattern"},
		{"partial pattern", map[string]string{"pr": "123abc", "note": "ok"}, "does not match pattern"},
		{"unknown", map[string]string{"pr": "123", "note": "ok", "extra": "x"}, "unknown input"},
		{"empty non-pattern", map[string]string{"pr": "123", "note": ""}, "must not be empty"},
		{"nul byte", map[string]string{"pr": "123", "note": "a\x00b"}, "NUL"},
		{"too large", map[string]string{"pr": "123", "note": strings.Repeat("a", 4097)}, "4096"},
	} {
		if _, err := ValidateJobInputs(job, tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}

	// Inherited NOON_INPUT_* must be stripped by JobEnvironment.
	env := JobEnvironment(root, job, []string{"PATH=/usr/bin", "NOON_INPUT_STALE=leak", "NOON_INPUT_PR=999"})
	for _, entry := range env {
		if strings.HasPrefix(entry, "NOON_INPUT_") {
			t.Fatalf("JobEnvironment leaked %q", entry)
		}
	}
	env = ApplyInputEnv(env, validated)
	var hasPR, hasNote bool
	for _, entry := range env {
		if entry == "NOON_INPUT_PR=123" {
			hasPR = true
		}
		if entry == "NOON_INPUT_NOTE=check" {
			hasNote = true
		}
	}
	if !hasPR || !hasNote {
		t.Fatalf("ApplyInputEnv missing expected vars: %v", env)
	}

	// Temporary schedule targeting an inputs job is rejected.
	if _, err := ScheduleTemporary(cfg, "review", "every 10m", "1h", "", "", "cli", "cli", nil, now, nil); err == nil || !strings.Contains(err.Error(), "inputs") {
		t.Fatalf("ScheduleTemporary on inputs job = %v, want inputs error", err)
	}
}
