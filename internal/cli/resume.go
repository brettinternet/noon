package cli

import (
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/config"
	"github.com/charmbracelet/x/ansi"
	urfave "github.com/urfave/cli/v3"
)

// resolveResumeExecutable returns a bare command name or an absolute path
// suitable for OSC 7577 argv[0]. Bare names (like "noon") stay bare so
// resumed sessions survive binary upgrades on PATH; relative paths resolve
// to an absolute path because OSC 7577 forbids relative paths.
func resolveResumeExecutable(argv0 string) string {
	if argv0 != "" && argv0[0] != '-' && !strings.ContainsAny(argv0, `/\`) {
		return argv0
	}
	if filepath.IsAbs(argv0) {
		return filepath.Clean(argv0)
	}
	if strings.ContainsAny(argv0, `/\`) {
		if abs, err := filepath.Abs(argv0); err == nil {
			return abs
		}
		if exe, err := os.Executable(); err == nil && filepath.IsAbs(exe) {
			return filepath.Clean(exe)
		}
	}
	return "noon"
}

func absResumePath(base, target string) string {
	if target == "" {
		return ""
	}
	if filepath.IsAbs(target) {
		return filepath.Clean(target)
	}
	if base != "" {
		target = filepath.Join(base, target)
	}
	if abs, err := filepath.Abs(target); err == nil {
		return abs
	}
	return ""
}

// resumeTerminalWriter returns the first writer attached to a terminal, or nil.
// Non-TTY streams (pipes, files, test buffers) never receive OSC 7577 sequences.
func resumeTerminalWriter(writers ...io.Writer) io.Writer {
	for _, w := range writers {
		if terminalWriter(w) {
			return w
		}
	}
	return nil
}

// resumeSession manages OSC 7577 Program Resume reports for a foreground CLI
// command. It emits an initial report, re-reports on SIGCONT, preserves the
// record on SIGTERM/SIGHUP (terminal closing), and clears it on normal exit
// or SIGINT (user ended the program).
type resumeSession struct {
	out         io.Writer
	token       string
	pid         int
	now         func() time.Time
	resume      ansi.ProgramResume
	mu          sync.Mutex
	preserve    atomic.Bool
	preserveSig chan os.Signal
	contSig     chan os.Signal
	done        chan struct{}
	wg          sync.WaitGroup
	finishOnce  sync.Once
}

func startProgramResume(out io.Writer, pr ansi.ProgramResume) *resumeSession {
	if out == nil {
		return nil
	}
	token := os.Getenv(ansi.ProgramResumeTokenEnv)
	if token == "" {
		return nil
	}
	return startResumeSession(out, token, os.Getpid(), time.Now, pr, true)
}

func startResumeSession(out io.Writer, token string, pid int, now func() time.Time, pr ansi.ProgramResume, watchSignals bool) *resumeSession {
	if out == nil || token == "" {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	cloned := ansi.ProgramResume{Args: slices.Clone(pr.Args), Dir: pr.Dir}
	seq := ansi.SetProgramResume(token, pid, now(), cloned)
	if seq == "" {
		return nil
	}
	s := &resumeSession{
		out:         out,
		token:       token,
		pid:         pid,
		now:         now,
		resume:      cloned,
		preserveSig: make(chan os.Signal, 2),
		contSig:     make(chan os.Signal, 1),
		done:        make(chan struct{}),
	}
	s.write(seq)
	if watchSignals {
		signal.Notify(s.preserveSig, syscall.SIGTERM, syscall.SIGHUP)
		signal.Notify(s.contSig, syscall.SIGCONT)
	}
	s.wg.Add(1)
	go s.loop()
	return s
}

func (s *resumeSession) loop() {
	defer s.wg.Done()
	for {
		select {
		case <-s.done:
			return
		case <-s.preserveSig:
			s.preserve.Store(true)
		case <-s.contSig:
			if seq := ansi.SetProgramResume(s.token, s.pid, s.now(), s.resume); seq != "" {
				s.write(seq)
			}
		}
	}
}

func (s *resumeSession) write(seq string) {
	if seq == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = io.WriteString(s.out, seq)
}

// Finish stops signal handling and clears the resume record unless the process
// received SIGTERM or SIGHUP.
func (s *resumeSession) Finish() {
	if s == nil {
		return
	}
	s.finishOnce.Do(func() {
		select {
		case <-s.preserveSig:
			s.preserve.Store(true)
		default:
		}
		signal.Stop(s.preserveSig)
		signal.Stop(s.contSig)
		close(s.done)
		s.wg.Wait()
		if !s.preserve.Load() {
			s.write(ansi.ClearProgramResume(s.token, s.pid, s.now()))
		}
	})
}

func serveResumeCommand(cmd *urfave.Command, values config.Input, stateDir string) ansi.ProgramResume {
	args := []string{resolveResumeExecutable(os.Args[0])}
	if values.StateDir != nil && stateDir != "" {
		args = append(args, "--state-dir", stateDir)
	}
	args = append(args, "serve")
	if cmd.IsSet("listen") {
		args = append(args, "--listen", cmd.String("listen"))
	}
	if cmd.IsSet("api-token-file") {
		if path := absResumePath(values.CWD, cmd.String("api-token-file")); path != "" {
			args = append(args, "--api-token-file", path)
		}
	}
	if cmd.IsSet("web-token-file") {
		if path := absResumePath(values.CWD, cmd.String("web-token-file")); path != "" {
			args = append(args, "--web-token-file", path)
		}
	}
	return ansi.ProgramResume{Args: args, Dir: absResumePath("", values.CWD)}
}

func logsFollowResumeCommand(cmd *urfave.Command, values config.Input, cfg config.Config, targets, statuses []string, statusSet bool, tail *int, after *int64, timestamps bool) ansi.ProgramResume {
	args := []string{resolveResumeExecutable(os.Args[0])}
	if values.User {
		args = append(args, "--user")
	} else {
		if values.Project != nil {
			args = append(args, "-C", cfg.Project)
		}
		if values.File != nil {
			if path := absResumePath(values.CWD, *values.File); path != "" {
				args = append(args, "--config", path)
			}
		}
	}
	if values.Timezone != nil {
		args = append(args, "--timezone", *values.Timezone)
	}
	if values.StateDir != nil && cfg.StateDir != "" {
		args = append(args, "--state-dir", cfg.StateDir)
	}
	if cmd.IsSet("color") && cmd.String("color") != "auto" {
		args = append(args, "--color", cmd.String("color"))
	}
	args = append(args, "logs", "--follow")
	if timestamps {
		args = append(args, "--timestamps")
	}
	if tail != nil {
		args = append(args, "--tail", strconv.Itoa(*tail))
	}
	if after != nil {
		args = append(args, "--after-cursor", strconv.FormatInt(*after, 10))
	}
	if statusSet {
		for _, status := range statuses {
			args = append(args, "--status", status)
		}
	}
	args = append(args, targets...)
	return ansi.ProgramResume{Args: args, Dir: absResumePath("", values.CWD)}
}

func runIsActive(run app.Run) bool {
	return run.Status == "running" || run.Status == "queued" || (run.Hook != nil && run.Hook.Status == "running")
}
