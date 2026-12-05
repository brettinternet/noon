---
id: NOON-79
title: Expose bounded structured job results alongside run logs
status: done
type: feature
priority: medium
labels: [runner, store, cli, mcp, http]
rank: adf417d05f417d016
refs:
  - docs/decisions/decision-3 - Runtime-state-lives-per-user-in-SQLite-not-in-the-repository.md
  - docs/decisions/decision-4 - Commands-agent-profiles-and-hooks-are-the-extension-model-no-plugin-system.md
files:
  - internal/store/store.go
  - internal/store/results.go
  - internal/store/store_test.go
  - internal/app/run.go
  - internal/app/hooks.go
  - internal/app/hooks_test.go
  - internal/app/history.go
  - internal/app/history_test.go
  - internal/cli/run.go
  - internal/cli/history.go
  - internal/cli/history_test.go
  - internal/scheduler/serve.go
  - internal/scheduler/serve_test.go
  - internal/mcp/server.go
  - internal/mcp/server_test.go
  - internal/httpapi/api.go
  - internal/httpapi/api_test.go
  - docs/cli.md
  - docs/hooks.md
  - docs/agents.md
  - docs/design.md
  - examples/integrations/notifications/README.md
created: 2026-10-18T16:09:00Z
updated: 2026-12-05T19:47:48Z
---

Why: Exit codes and logs describe process execution, and prompt-job logs are long agent transcripts. Agents and notification hooks asking "what did last night's review find?" currently have to scrape prose log tails. A small, optional, job-authored structured result tied to each run gives humans, hooks, and agents one stable, bounded answer per run.

Outcome: Every run receives a per-run `$NOON_RESULT_FILE` path beside its log file. If the job writes a valid bounded JSON result to it, Noon validates and retains it alongside the run log and exposes it through `history --json`, `logs`, MCP `get_run`/`list_runs`, HTTP `/v1/runs/{id}`, and lifecycle hooks (`NOON_RESULT_FILE` + `run.result` on stdin).

Settled contract (incorporating the 2026-10-22 refinement):
- **Delivery (`$NOON_RESULT_FILE`):**
  - Allocate a per-run result file path in state dir (e.g., `<state_dir>/results/<run_id>.json`, dir mode `0700`, file validated/chmod `0600`, refusing symlinks via `Lstat`/`O_NOFOLLOW`) and export `NOON_RESULT_FILE=<path>` into both foreground (`internal/cli/run.go`) and scheduled (`internal/scheduler/serve.go`) job environments.
  - On hooks (`on_success`, `on_failure`, `on_noop`): export `NOON_RESULT_FILE=<path>` ONLY when a valid result file exists (otherwise unset `NOON_RESULT_FILE`, matching `NOON_EVENT_FILE`), and include `run.result` (and `run.result_status` / `run.result_error` if invalid) in the hook stdin JSON payload.
- **Result schema & bounds (max 16 KiB):**
  - Strict JSON object (reject unknown fields or trailing garbage, max `16384` bytes):
    - `schema_version` (required int, must be `1`)
    - `summary` (required non-empty UTF-8 string, max 1000 bytes/chars)
    - `findings` (optional array, max 50 items; each `{severity?: "info"|"warn"|"error", title: string (required, <=200), detail?: string (<=1000), location?: string (<=300)}`)
    - `artifacts` (optional array, max 20 items; each `{label: string (required, <=200), path?: string (<=500), url?: string (<=500)}`)
  - **Untrusted claim guardrail:** Results are the job's own claims and NEVER alter run status, exit code, noop classification, or failure streak (a `"summary": "all passed"` result on exit 1 stays `failed`; `noop` stays `noop`). Noon NEVER reads, copies, opens, or dereferences `artifacts[].path` or `artifacts[].url`.
- **Validation, failure, and absence semantics:**
  - After the job process exits (and BEFORE running hooks / calling `FinishRun`), inspect `$NOON_RESULT_FILE`:
    - **Absent (ENOENT):** omit result fields (zero change for jobs that don't write results).
    - **Valid:** persist `result_path` and `result_status = "ok"` (keeping file chmod `0600`).
    - **Invalid / oversized / symlink / unreadable:** remove the untrusted file (never serve unvalidated bytes), record `result_status = "invalid"` (or `"oversized"`) and a short sanitized `result_error` (never quoting raw file contents/secrets), and leave the job's own run status unchanged.
    - **Cancelled/interrupted before finish:** if a valid file exists it may still be inspected or omitted consistently; document and test the chosen behavior clearly (prefer validating whatever complete JSON exists on exit and recording invalid/partial JSON honestly as `invalid`).
- **Store & retention (append-only migration per decision-3):**
  - Append a migration adding `result_path TEXT`, `result_status TEXT`, `result_error TEXT` to `runs`.
  - Prune result files alongside run logs/events under decision-3's fixed retention (keep newest 10 retained logs/results per job; when pruned, clear `result_path` and report `result_status = "pruned"` or `result_available: false` honestly so clients distinguish "never wrote a result" from "result pruned").
- **Surfaces:**
  - `app.Run` includes optional `Result *JobResult`, `ResultStatus string`, `ResultError string` (populated cleanly when present/pruned/invalid; omitted when absent).
  - Exposed consistently in `noon history --json`, `noon logs --json`, `noon logs` human output (compact summary header when present, not breaking raw piping when absent), MCP `get_run` / `list_runs`, and HTTP `/v1/runs/{id}` / `/v1/projects/{id}/runs`.
  - Update `docs/cli.md`, `docs/hooks.md`, `docs/agents.md`, `docs/design.md`, and `examples/integrations/notifications/README.md` (showing how a notification hook can read `NOON_RESULT_FILE` / `run.result.summary`).

Non-goals: Provider SDKs; built-in notification senders; artifact hosting or copying referenced files; dereferencing job-supplied paths/URLs; changing run status taxonomy; web UI rendering (can follow separately if desired).

Dependencies: none. Follows decision-3 (fixed retention) and decision-4 (command-based hooks, no plugins).

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [x] `task cli:test PKG=./internal/store -- -count=1` exits 0: append-only migration adds result columns cleanly from prior versions, retention prunes result files alongside logs past 10 per job while preserving older run rows and marking pruned results honestly.
  Evidence: AC#1: task cli:test PKG=./internal/store -- -count=1 exited 0 (ok internal/store 3.756s). Verified v16->v17 append-only migration, read-only open on v16, strict validation/symlink rejection/0600 chmod, and 10-per-job retention pruning result files with result_status=pruned while preserving absent runs as NULL.
- [x] `task cli:test PKG="./internal/app ./internal/scheduler ./internal/cli" -- -count=1` exits 0: tests with real fake-shell fixtures prove (1) a job writing valid schema_version=1 JSON to `$NOON_RESULT_FILE` exposes its summary/findings/artifacts in `history --json`, `logs --json`, and `on_success`/`on_failure`/`on_noop` hook stdin + `NOON_RESULT_FILE`, (2) absent result files preserve existing output with no result fields, (3) malformed, oversized (>16 KiB), or symlinked `$NOON_RESULT_FILE` records explicit `invalid`/`oversized` status without leaking file contents or altering run status, and (4) a result written by a failing (`exit 1`) or `noop` job cannot change run status to `succeeded`.
  Evidence: AC#2: task cli:test PKG="./internal/app ./internal/scheduler ./internal/cli" -- -count=1 exited 0 (app 0.238s, scheduler 2.689s, cli 53.078s). Verified valid schema_version=1 results in run/history/logs JSON, logs stderr header with raw stdout, on_success/on_failure/on_noop hooks (NOON_RESULT_FILE + run.result), absent omission, malformed/oversized/symlinked rejection without leaks, and exit 1/noop status preservation.
- [x] `task cli:test PKG="./internal/mcp ./internal/httpapi" -- -count=1` exits 0: MCP `get_run` and HTTP `/v1/runs/{id}` return the structured result (or honest invalid/pruned status) for runs in enabled projects without dereferencing artifact paths.
  Evidence: AC#3: task cli:test PKG="./internal/mcp ./internal/httpapi" -- -count=1 exited 0 (mcp 6.703s, httpapi 0.592s). Verified MCP get_run/list_runs and HTTP /v1/runs/{id} + /v1/projects/{id}/runs expose valid/invalid/oversized/pruned results without dereferencing artifact paths.
- [x] `docs/cli.md`, `docs/hooks.md`, `docs/agents.md`, `docs/design.md`, and `examples/integrations/notifications/README.md` describe only implemented behavior. `task ci` exits 0.
  Evidence: AC#4: Updated docs/cli.md, docs/hooks.md, docs/agents.md, docs/design.md, and examples/integrations/notifications/README.md to match implemented behavior; task ci exited 0 on final commit c980174.

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci exited 0 on final commit c980174 (security, gofmt/vet/staticcheck, git-cliff, go test ./..., go test -race ./..., cli:build, smoke).
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1..AC#4 evidence recorded under each criterion.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: All 21 changed files are strictly within NOON-79 modified-file contract (git diff --stat on c980174).
- [x] No test was deleted, skipped, or weakened
  Evidence: No existing tests were deleted, skipped, or weakened; added focused tests for store, app, scheduler, cli, mcp, and httpapi.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: Updated docs/cli.md, docs/hooks.md, docs/agents.md, docs/design.md, and examples/integrations/notifications/README.md to document only implemented behavior.

## Notes

Refinement (2026-10-22 review):

Summary: a job may write a small, versioned, size-capped result (summary plus a few finding or artifact references) tied to its run, readable through history/logs, MCP, HTTP, and hooks. Value: exit codes and logs describe execution, and prompt-job logs are long transcripts. Agents asking "what did last night's review find?" scrape prose, and notification hooks can only send the log tail. A structured result gives humans, hooks, and agents one stable answer per run; it is the main missing piece for agents consuming other runs' output.

Settle delivery: $NOON_RESULT_FILE, a per-run path the job writes JSON to, stored beside the run log and mirroring NOON_EVENT_FILE. Expose the same path to on_success/on_failure hooks so notification examples (examples/integrations/notifications) can send the summary; that gives the first concrete consumer. Candidate second consumer: examples/ai/pr-review or daily-standup.

Guardrails unchanged: the result is the job's own claim and never changes run status (a "success" result with exit 1 is still failed; noop stays noop); Noon never follows paths or URLs in it.

Ordering: rank this ahead of NOON-78 within the smart-repo proposals; it has a clearer consumer and smaller contract.

## Summary

Implemented bounded structured job results via NOON_RESULT_FILE (commit c980174, merged to main). Added store migration v17 (result_path, result_status, result_error), strict <=16 KiB schema_version=1 validation with Lstat/O_NOFOLLOW symlink refusal and sanitized errors, 10-per-job retention pruning to result_status=pruned, foreground/scheduled execution wiring, hook NOON_RESULT_FILE + stdin run.result, CLI/MCP/HTTP exposure, tests, and docs. Verified with task ci (exit 0).
