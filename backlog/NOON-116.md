---
id: NOON-116
title: Support Program Resume Protocol (OSC 7577) for terminal relaunch
status: done
type: feature
priority: medium
labels: [tui, cli, security, delight]
files:
  - go.mod
  - go.sum
  - internal/tui/tui.go
  - internal/tui/view.go
  - internal/tui/tui_test.go
  - internal/cli/resume.go
  - internal/cli/resume_test.go
  - internal/cli/tui.go
  - internal/cli/serve.go
  - internal/cli/serve_test.go
  - internal/cli/history.go
  - internal/scheduler/serve.go
  - internal/scheduler/serve_test.go
  - internal/app/run.go
  - internal/app/hooks.go
  - internal/app/run_test.go
  - docs/cli.md
  - docs/design.md
created: 2026-12-06T19:49:58Z
updated: 2026-12-06T19:59:04Z
---

Why: Supporting terminals (such as Rex) implement the Program Resume Protocol (OSC 7577) so interactive and long-running foreground terminal programs can be relaunched automatically after a terminal restart, update, or reboot. Today `noon` does not emit OSC 7577 reports and inherits `OSC7577_TOKEN` into child job/hook environments.

Outcome: `noon` implements OSC 7577 wherever safe and meaningful (`noon tui`/`ui`, foreground `noon serve`, and active `noon logs --follow`) and scrubs `OSC7577_TOKEN` from all spawned job, hook, and scheduler child environments.

Scope:
- Upgrade `charm.land/bubbletea/v2` to v2.2.0 and `github.com/charmbracelet/x/ansi` to v0.12.0 (existing direct dependencies; zero new modules; verify `CGO_ENABLED=0` builds).
- Report `View.ProgramResume` in `noon tui` carrying resolved target/flags (`--user`, `-C`, `--config`, `--timezone`, `--state-dir`) and absolute launch cwd; update automatically on project switches; clear on explicit user quit (`q` / `ctrl+c`); keep on terminal-exit signals (`SIGTERM`/`SIGHUP`/context cancel).
- Add OSC 7577 reporting for foreground `noon serve` (once ready, carrying explicit `--state-dir`, `--listen`, `--api-token-file`, `--web-token-file`) and active `noon logs --follow` (carrying resolved flags and targets) when `OSC7577_TOKEN` is set and attached to a terminal; re-report on `SIGCONT`; clear on normal exit / `SIGINT`; preserve on `SIGTERM` / `SIGHUP`.
- Resolve `argv[0]` safely: preserve bare command names (e.g. `noon`) and absolute paths; resolve relative paths (e.g. `./bin/noon`) to an absolute path so reports always satisfy OSC 7577 rules.
- Strip `OSC7577_TOKEN` from child environments in `app.JobEnvironment`, `app.FinishRunWithHookContext`, and `scheduler.Serve` so jobs and hooks cannot spoof resume records.
- Document behavior in `docs/cli.md` and `docs/design.md`.

Non-goals:
- Reporting OSC 7577 for side-effecting one-shot commands (`noon run`, `add`, `remove`, etc.) or stdio protocol adapters (`noon mcp`).
- Persisting external TUI screen/scroll state files for resume.

Dependencies: none.

Modified-file contract: go.mod, go.sum, internal/tui/tui.go, internal/tui/view.go, internal/tui/tui_test.go, internal/cli/resume.go, internal/cli/resume_test.go, internal/cli/tui.go, internal/cli/serve.go, internal/cli/serve_test.go, internal/cli/history.go, internal/scheduler/serve.go, internal/scheduler/serve_test.go, internal/app/run.go, internal/app/hooks.go, internal/app/run_test.go, docs/cli.md, docs/design.md, plus this task record.

## Acceptance criteria

- [x] go.mod uses charm.land/bubbletea/v2 v2.2.0 and github.com/charmbracelet/x/ansi v0.12.0 and CGO_ENABLED=0 build succeeds (`CGO_ENABLED=0 mise exec go -- go build ./cmd/noon`).
  Evidence: go.mod upgraded charm.land/bubbletea/v2 to v2.2.0 and github.com/charmbracelet/x/ansi to v0.12.0; CGO_ENABLED=0 mise exec go -- go build -o /dev/null ./cmd/noon exited 0.
- [x] `task cli:test PKG=./internal/tui -- -count=1` exits 0: tests prove `noon tui` sets `View.ProgramResume` with resolved command/flags/cwd, updates it when switching projects, clears it on explicit quit (`q`/`ctrl+c`), preserves it on context cancellation (terminal close), and emits nothing when `OSC7577_TOKEN` is unset.
  Evidence: task cli:test PKG=./internal/tui -- -count=1 exited 0; TestProgramResume verified View.ProgramResume flags/cwd, project switching, explicit quit clear, context cancel preservation, and silent no-op without OSC7577_TOKEN.
- [x] `task cli:test PKG=./internal/cli -- -count=1` exits 0: tests prove OSC 7577 reporting for `noon serve` (after startup) and `noon logs --follow` (for active runs) emits valid SHA-256-signed reports only when `OSC7577_TOKEN` is set on a TTY, re-reports on `SIGCONT`, clears on normal/SIGINT exit, preserves on `SIGTERM`/`SIGHUP`, and resolves bare vs absolute vs relative executable paths safely.
  Evidence: task cli:test PKG=./internal/cli -- -count=1 exited 0; TestResolveResumeExecutable, TestResumeSessionLifecycle, and TestServeAndLogsFollowResumeCommands verified SHA-256 MAC reports, SIGCONT re-report, normal/SIGINT clear, SIGTERM/SIGHUP preservation, and TTY/token gating.
- [x] `task cli:test PKG="./internal/app ./internal/scheduler" -- -count=1` exits 0: tests prove `OSC7577_TOKEN` is stripped from job, hook, and scheduler child process environments.
  Evidence: task cli:test PKG="./internal/app ./internal/scheduler" -- -count=1 exited 0; TestJobEnvironmentAndHooksStripOSC7577Token and TestServeOnReadyAndStripsOSC7577Token verified OSC7577_TOKEN scrubbing and OnReady lock gating.
- [x] `docs/cli.md` and `docs/design.md` document OSC 7577 support and token hygiene, and `task ci` exits 0.
  Evidence: Updated docs/cli.md and docs/design.md; task ci exited 0 (betterleaks, govulncheck, gofmt, go vet, staticcheck, git-cliff, go test -race ./..., smoke).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci exited 0 on commit 2f37f4c (security, check, race, smoke).
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1-AC#5 evidence lines recorded on each criterion and in Implementation Notes.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: Diff touches 17 files within the 18-file contract (internal/cli/serve_test.go not needed; serve coverage lives in internal/cli/resume_test.go and internal/scheduler/serve_test.go).
- [x] No test was deleted, skipped, or weakened
  Evidence: No test was deleted, skipped, or weakened.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: docs/cli.md and docs/design.md describe only implemented OSC 7577 behavior and token hygiene.

## Notes

Commit: 2f37f4c (feat(cli): add Program Resume Protocol (OSC 7577) support).\nDependencies: upgraded existing direct dependencies charm.land/bubbletea/v2 (v2.1.1 -> v2.2.0) and github.com/charmbracelet/x/ansi (v0.11.9 -> v0.12.0) for official OSC 7577 support; zero new Go modules added; CGO_ENABLED=0 build verified.\nAC#1: CGO_ENABLED=0 mise exec go -- go build -o /dev/null ./cmd/noon exited 0 with bubbletea/v2 v2.2.0 and x/ansi v0.12.0.\nAC#2: task cli:test PKG=./internal/tui -- -count=1 exited 0 (ok github.com/brettinternet/noon/internal/tui); TestProgramResume verified View.ProgramResume, project switching, explicit quit clear, context cancel preservation, and no-token silence.\nAC#3: task cli:test PKG=./internal/cli -- -count=1 exited 0 (ok github.com/brettinternet/noon/internal/cli); TestResolveResumeExecutable, TestResumeSessionLifecycle, and TestServeAndLogsFollowResumeCommands passed.\nAC#4: task cli:test PKG="./internal/app ./internal/scheduler" -- -count=1 exited 0 (ok internal/app and internal/scheduler); TestJobEnvironmentAndHooksStripOSC7577Token and TestServeOnReadyAndStripsOSC7577Token passed.\nAC#5: docs/cli.md and docs/design.md updated; task ci exited 0 (security, check, race, smoke).

## Summary

Implemented Program Resume Protocol (OSC 7577) for noon tui (via Bubble Tea v2.2.0 View.ProgramResume), foreground noon serve (post-lock OnReady), and active noon logs --follow, plus OSC7577_TOKEN scrubbing from job, hook, and scheduler child environments and documentation in docs/cli.md and docs/design.md. Committed at 2f37f4c; task ci exited 0.
