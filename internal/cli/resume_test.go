package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/config"
	"github.com/charmbracelet/x/ansi"
	urfave "github.com/urfave/cli/v3"
)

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

type parsedResumeReport struct {
	pid   int
	time  int64
	argv  []string
	cwd   string
	clear bool
}

func parseOSC7577Reports(t *testing.T, raw, token string) []parsedResumeReport {
	t.Helper()
	parts := strings.Split(raw, "\x1b]7577;")
	var reports []parsedResumeReport
	for _, part := range parts[1:] {
		seq, _, ok := strings.Cut(part, "\x07")
		if !ok {
			t.Fatalf("unterminated OSC 7577 sequence: %q", part)
		}
		body, mac, ok := strings.Cut(seq, ":mac=")
		if !ok {
			t.Fatalf("missing mac in %q", seq)
		}
		sum := sha256.Sum256([]byte(body + ":" + token))
		if mac != hex.EncodeToString(sum[:]) {
			t.Fatalf("bad mac in %q: got %s, want %s", seq, mac, hex.EncodeToString(sum[:]))
		}
		var rep parsedResumeReport
		for _, pair := range strings.Split(body, ":") {
			k, v, ok := strings.Cut(pair, "=")
			if !ok {
				t.Fatalf("malformed pair %q", pair)
			}
			switch k {
			case "pid":
				n, err := strconv.Atoi(v)
				if err != nil {
					t.Fatalf("bad pid %q: %v", v, err)
				}
				rep.pid = n
			case "time":
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil {
					t.Fatalf("bad time %q: %v", v, err)
				}
				rep.time = n
			case "argv":
				for _, elem := range strings.Split(v, ",") {
					b, err := base64.StdEncoding.DecodeString(elem)
					if err != nil {
						t.Fatalf("bad argv base64 %q: %v", elem, err)
					}
					rep.argv = append(rep.argv, string(b))
				}
			case "cwd":
				b, err := base64.StdEncoding.DecodeString(v)
				if err != nil {
					t.Fatalf("bad cwd base64 %q: %v", v, err)
				}
				rep.cwd = string(b)
			case "clear":
				rep.clear = v == "1"
			}
		}
		reports = append(reports, rep)
	}
	return reports
}

// Relative argv[0] values are rejected by OSC 7577 terminals; bare command names
// must stay bare so upgrades on PATH keep working.
func TestResolveResumeExecutable(t *testing.T) {
	if got := resolveResumeExecutable("noon"); got != "noon" {
		t.Fatalf("bare name = %q, want noon", got)
	}
	if got := resolveResumeExecutable("/opt/homebrew/bin/noon"); got != "/opt/homebrew/bin/noon" {
		t.Fatalf("absolute path = %q, want /opt/homebrew/bin/noon", got)
	}
	rel := resolveResumeExecutable("./bin/noon")
	if !filepath.IsAbs(rel) || !strings.HasSuffix(rel, filepath.Join("bin", "noon")) {
		t.Fatalf("relative path = %q, want absolute path ending in bin/noon", rel)
	}
	for _, bad := range []string{"", "-noon"} {
		if got := resolveResumeExecutable(bad); got != "noon" {
			t.Fatalf("resolveResumeExecutable(%q) = %q, want noon", bad, got)
		}
	}
}

// resumeSession must sign reports with OSC7577_TOKEN, re-report with a fresh
// timestamp on SIGCONT, clear on normal/SIGINT exit, preserve on SIGTERM/SIGHUP,
// and emit nothing without a token or on non-TTY writers.
func TestResumeSessionLifecycle(t *testing.T) {
	const token = "dummy-token-replace-me-012345"
	pr := ansi.ProgramResume{Args: []string{"noon", "serve"}, Dir: "/tmp/work"}

	t.Run("normal exit emits report then clear", func(t *testing.T) {
		var out syncBuffer
		now := time.Unix(1795543200, 0)
		s := startResumeSession(&out, token, 74877, func() time.Time { return now }, pr, false)
		if s == nil {
			t.Fatal("expected non-nil session")
		}
		now = now.Add(5 * time.Second)
		s.Finish()
		s.Finish() // idempotent

		reports := parseOSC7577Reports(t, out.String(), token)
		if len(reports) != 2 {
			t.Fatalf("got %d reports, want 2: %+v", len(reports), reports)
		}
		if reports[0].pid != 74877 || reports[0].time != 1795543200 || !slices.Equal(reports[0].argv, pr.Args) || reports[0].cwd != pr.Dir || reports[0].clear {
			t.Fatalf("initial report = %+v", reports[0])
		}
		if reports[1].pid != 74877 || reports[1].time != 1795543205 || !reports[1].clear {
			t.Fatalf("clear report = %+v", reports[1])
		}
	})

	t.Run("SIGTERM and SIGHUP preserve record without clear", func(t *testing.T) {
		for _, sig := range []os.Signal{syscall.SIGTERM, syscall.SIGHUP} {
			var out syncBuffer
			s := startResumeSession(&out, token, 74877, func() time.Time { return time.Unix(1795543200, 0) }, pr, false)
			s.preserveSig <- sig
			s.Finish()
			reports := parseOSC7577Reports(t, out.String(), token)
			if len(reports) != 1 || reports[0].clear {
				t.Fatalf("after %v, got %+v, want only initial argv report with no clear", sig, reports)
			}
		}
	})

	t.Run("SIGCONT re-reports with updated timestamp", func(t *testing.T) {
		var out syncBuffer
		var mu sync.Mutex
		ts := int64(1795543200)
		now := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return time.Unix(ts, 0)
		}
		s := startResumeSession(&out, token, 74877, now, pr, false)
		mu.Lock()
		ts = 1795543242
		mu.Unlock()
		s.contSig <- syscall.SIGCONT

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if len(parseOSC7577Reports(t, out.String(), token)) >= 2 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		s.Finish()

		reports := parseOSC7577Reports(t, out.String(), token)
		if len(reports) != 3 {
			t.Fatalf("got %d reports, want 3 (initial, SIGCONT, clear): %+v", len(reports), reports)
		}
		if reports[1].time != 1795543242 || !slices.Equal(reports[1].argv, pr.Args) {
			t.Fatalf("SIGCONT report = %+v, want time=1795543242 argv=%v", reports[1], pr.Args)
		}
		if !reports[2].clear {
			t.Fatalf("final report = %+v, want clear=1", reports[2])
		}
	})

	t.Run("missing token or non-TTY writer emits nothing", func(t *testing.T) {
		var buf bytes.Buffer
		if s := startResumeSession(&buf, "", 74877, time.Now, pr, false); s != nil || buf.Len() != 0 {
			t.Fatalf("empty token: session=%v buf=%q", s, buf.String())
		}
		if w := resumeTerminalWriter(&buf); w != nil {
			t.Fatalf("non-TTY buffer returned %v, want nil", w)
		}
	})
}

// serveResumeCommand and logsFollowResumeCommand must carry explicit flags and
// resolve relative file paths to absolute paths for fresh-environment resume.
func TestServeAndLogsFollowResumeCommands(t *testing.T) {
	cwd := t.TempDir()
	stateDir := filepath.Join(cwd, "state")
	projectDir := filepath.Join(cwd, "proj")
	oldArgs0 := os.Args[0]
	os.Args[0] = "noon"
	t.Cleanup(func() { os.Args[0] = oldArgs0 })

	var servePR ansi.ProgramResume
	root := NewRootCommand(config.BuildOpts{}, &bytes.Buffer{}, &bytes.Buffer{})
	for _, sub := range root.Commands {
		if sub.Name == "serve" {
			sub.Action = func(_ context.Context, cmd *urfave.Command) error {
				values := config.Input{CWD: cwd, StateDir: &stateDir}
				servePR = serveResumeCommand(cmd, values, stateDir)
				return nil
			}
		}
	}
	if err := root.Run(context.Background(), []string{
		"noon", "--state-dir", stateDir, "serve",
		"--listen", "127.0.0.1:8788",
		"--api-token-file", "api.tok",
		"--web-token-file", "web.tok",
	}); err != nil {
		t.Fatal(err)
	}
	wantServe := []string{
		"noon", "--state-dir", stateDir, "serve",
		"--listen", "127.0.0.1:8788",
		"--api-token-file", filepath.Join(cwd, "api.tok"),
		"--web-token-file", filepath.Join(cwd, "web.tok"),
	}
	if !slices.Equal(servePR.Args, wantServe) || servePR.Dir != cwd {
		t.Fatalf("serveResumeCommand = %+v, want Args=%v Dir=%q", servePR, wantServe, cwd)
	}

	var logsPR ansi.ProgramResume
	root = NewRootCommand(config.BuildOpts{}, &bytes.Buffer{}, &bytes.Buffer{})
	for _, sub := range root.Commands {
		if sub.Name == "logs" {
			sub.Action = func(_ context.Context, cmd *urfave.Command) error {
				relCfg := "alt.yaml"
				tz := "UTC"
				tail := 25
				values := config.Input{CWD: cwd, Project: &projectDir, File: &relCfg, Timezone: &tz, StateDir: &stateDir}
				cfg := config.Config{Project: projectDir, StateDir: stateDir}
				logsPR = logsFollowResumeCommand(cmd, values, cfg, []string{"tests", "lint"}, []string{"failed"}, true, &tail, nil, true)
				return nil
			}
		}
	}
	if err := root.Run(context.Background(), []string{
		"noon", "--color", "always", "logs", "--follow", "-t", "-n", "25", "-s", "failed", "tests", "lint",
	}); err != nil {
		t.Fatal(err)
	}
	wantLogs := []string{
		"noon", "-C", projectDir, "--config", filepath.Join(cwd, "alt.yaml"),
		"--timezone", "UTC", "--state-dir", stateDir, "--color", "always",
		"logs", "--follow", "--timestamps", "--tail", "25", "--status", "failed",
		"tests", "lint",
	}
	if !slices.Equal(logsPR.Args, wantLogs) || logsPR.Dir != cwd {
		t.Fatalf("logsFollowResumeCommand = %+v, want Args=%v Dir=%q", logsPR, wantLogs, cwd)
	}
}
