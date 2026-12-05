---
id: NOON-107
title: Pass caller environment explicitly to CheckRecursion instead of reading noon serve environment
status: done
type: bug
priority: high
labels: [security, http, mcp]
refs:
  - docs/decisions/decision-4 - Commands-agent-profiles-and-hooks-are-the-extension-model-no-plugin-system.md
  - docs/decisions/decision-6 - An-optional-web-viewer-is-an-authenticated-adapter-on-the-scheduler-listener.md
files:
  - internal/app/queue.go
  - internal/app/actions.go
  - internal/app/shell.go
  - internal/app/triggers_test.go
  - internal/cli/run.go
  - internal/cli/queue.go
  - internal/cli/manage.go
  - internal/tui/tui.go
  - internal/mcp/server.go
  - internal/mcp/server_test.go
  - internal/httpapi/api.go
  - internal/httpapi/webhooks.go
  - internal/httpapi/api_test.go
  - internal/web/web_test.go
created: 2026-12-05T18:01:38Z
updated: 2026-12-05T19:35:34Z
---

Why: `internal/app/queue.go:70-75` (`QueueRun`) skips `CheckRecursion(cfg.Project, name, os.Environ())` and `RequestDepth(os.Environ())` only when `options.Trigger == "webhook"`, and `ScheduleTemporary` (`internal/app/queue.go:244`) always inspects `os.Environ()`. When requests arrive via the HTTP JSON API (`/v1/`), HTTP MCP (`/mcp`), or the web viewer (`POST /projects/{id}/jobs/{name}/run`), they execute inside `noon serve` with `Trigger == ""`, so they erroneously read `noon serve`'s own process environment for `NOON_DEPTH`, `NOON_JOB`, and `NOON_PROJECT`. If `noon serve` itself inherited `NOON_*` env vars (for example in tests or nested environments), remote API/Web/MCP requests can be falsely rejected for recursion or stamped with the wrong depth.

Outcome: Recursion checks and request depth come only from an explicitly supplied caller environment, never implicitly from `os.Environ()` inside shared `internal/app` queueing operations.

Settled contract:
- Add `CallerEnv []string` to `app.QueueOptions` (and accept caller environment explicitly in `app.ScheduleTemporary`).
- In `app.QueueRun` and `app.ScheduleTemporary`: only call `CheckRecursion(cfg.Project, name, options.CallerEnv)` and `RequestDepth(options.CallerEnv)` when `len(options.CallerEnv) > 0`. Remove all implicit `os.Environ()` calls from `internal/app/queue.go`.
- Call-site mapping:
  - **Pass `os.Environ()` (local caller owns process env):**
    - `internal/cli/run.go` (`noon run --detach/--in/--at`, `noon run --schedule`)
    - `internal/cli/queue.go`
    - `internal/cli/manage.go` (`noon add --in/--at`)
    - `internal/app/shell.go` (local CLI shell-hook subprocess)
    - `internal/tui/tui.go` (local interactive TUI)
    - `internal/mcp/server.go` **only in stdio transport mode** (stdio MCP is spawned directly by the local caller/job; HTTP MCP executes inside `noon serve` and must pass `nil`). Add an explicit field/option on the MCP server/handler constructor so stdio passes process env and HTTP leaves it nil.
  - **Pass `nil` (remote caller inside `noon serve`):**
    - `internal/httpapi/api.go`
    - `internal/httpapi/webhooks.go`
    - HTTP MCP handler construction in `internal/scheduler/serve.go`
    - `internal/app/actions.go` (used by web viewer; if TUI also calls `app.QueueAction`, thread `CallerEnv` through `QueueAction` so TUI passes `os.Environ()` and Web passes `nil`).

Non-goals: Propagating `NOON_DEPTH` over HTTP headers; changing recursion depth limits or self-trigger rules for local CLI/stdio MCP jobs.

Dependencies: none.

Modified-file contract: the files list plus this task record (and internal/scheduler/serve.go if HTTP MCP handler constructor signature changes; justify in Notes).

## Acceptance criteria

- [x] `rg 'os\.Environ' internal/app/queue.go` returns no matches.
  Evidence: rg "os\.Environ" internal/app/queue.go returned no matches (exit 1).
- [x] `task cli:test PKG="./internal/app ./internal/httpapi ./internal/mcp ./internal/web" -- -count=1` exits 0: regression tests set `NOON_DEPTH=3` (and matching `NOON_PROJECT`/`NOON_JOB`) in the process environment via `t.Setenv`, and prove (1) HTTP `/v1/` queueing, HTTP `/mcp` `run_job`, and web viewer queueing succeed with `depth == 0`, while (2) stdio MCP `run_job` and local CLI `QueueRun` with `CallerEnv: os.Environ()` still reject self-triggers and max-depth recursion.
  Evidence: task cli:test PKG="./internal/app ./internal/httpapi ./internal/mcp ./internal/web" -- -count=1 exited 0; regression tests in triggers_test.go, api_test.go, server_test.go, and web_test.go verified HTTP /v1/, HTTP /mcp, and web viewer queue with depth 0 while stdio MCP and local CallerEnv reject max-depth and self-triggers.
- [x] `task ci` exits 0.
  Evidence: task ci exited 0 (betterleaks, govulncheck, gofmt, go vet, staticcheck, git-cliff, go test ./..., go test -race ./..., and smoke).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci passed on commit 9ecca54.
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1, AC#2, and AC#3 evidence lines recorded in Implementation Notes.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: All edits within modified-file contract plus justified 1-line test caller update in internal/scheduler/serve_test.go.
- [x] No test was deleted, skipped, or weakened
  Evidence: No tests deleted, skipped, or weakened; added 4 regression test suites.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: No CLI/doc surface changes; behavior matches settled contract.

## Notes

Deviation: updated 1 existing test caller in internal/scheduler/serve_test.go for the explicit callerEnv parameter added to app.ScheduleTemporary.
AC#1: rg "os\.Environ" internal/app/queue.go -> no matches (exit 1).
AC#2: task cli:test PKG="./internal/app ./internal/httpapi ./internal/mcp ./internal/web" -- -count=1 -> ok (all 4 packages passed with NOON_DEPTH=3 and NOON_PROJECT/NOON_JOB set via t.Setenv).
AC#3: task ci -> exited 0 (security, check, test, race, smoke all passed).
Commit: 9ecca54 (merged ff-only into main; worktree noon-107 removed).

## Summary

Added explicit CallerEnv to app.QueueOptions and callerEnv to app.ScheduleTemporary, removing implicit os.Environ() reads from internal/app/queue.go. Local callers (CLI, shell hook, TUI, stdio MCP) pass os.Environ(); remote callers inside noon serve (HTTP API, webhooks, HTTP MCP, web viewer) pass nil. Merged to main as 9ecca54 and verified with task ci.
