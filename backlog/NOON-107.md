---
id: NOON-107
title: Pass caller environment explicitly to CheckRecursion instead of reading noon serve environment
status: todo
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
updated: 2026-12-05T18:01:38Z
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

- [ ] `rg 'os\.Environ' internal/app/queue.go` returns no matches.
- [ ] `task cli:test PKG="./internal/app ./internal/httpapi ./internal/mcp ./internal/web" -- -count=1` exits 0: regression tests set `NOON_DEPTH=3` (and matching `NOON_PROJECT`/`NOON_JOB`) in the process environment via `t.Setenv`, and prove (1) HTTP `/v1/` queueing, HTTP `/mcp` `run_job`, and web viewer queueing succeed with `depth == 0`, while (2) stdio MCP `run_job` and local CLI `QueueRun` with `CallerEnv: os.Environ()` still reject self-triggers and max-depth recursion.
- [ ] `task ci` exits 0.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
