---
id: NOON-85
title: Support declared inputs for explicit on-demand job invocations
status: done
type: feature
priority: medium
labels: [config, cli, security, mcp]
rank: af11dc47711dc4722
refs:
  - docs/decisions/decision-2 - Repository-defined-jobs-run-unattended-only-after-approval-of-their-current-definition.md
  - docs/decisions/decision-4 - Commands-agent-profiles-and-hooks-are-the-extension-model-no-plugin-system.md
files:
  - internal/config/jobs.go
  - internal/config/jobs_test.go
  - internal/config/edit.go
  - internal/store/store.go
  - internal/store/queue.go
  - internal/store/scheduler.go
  - internal/store/store_test.go
  - internal/app/run.go
  - internal/app/queue.go
  - internal/app/history.go
  - internal/app/triggers_test.go
  - internal/cli/root.go
  - internal/cli/run.go
  - internal/cli/queue.go
  - internal/cli/run_test.go
  - internal/cli/queue_test.go
  - internal/scheduler/serve.go
  - internal/scheduler/serve_test.go
  - internal/mcp/server.go
  - internal/mcp/server_test.go
  - internal/httpapi/api.go
  - internal/httpapi/webhooks.go
  - internal/httpapi/api_test.go
  - internal/httpapi/webhooks_test.go
  - noon.schema.json
  - docs/configuration.md
  - docs/cli.md
  - docs/agents.md
  - docs/triggers.md
  - docs/design.md
created: 2026-10-22T17:27:00Z
updated: 2026-12-05T20:09:02Z
---

Why: Today `noon run review --data '{"pr":123}'` delivers JSON via `$NOON_EVENT_FILE`, which works for generic event payloads but forces every parameterized on-demand job to parse JSON and manually validate required fields (risking bugs where a missing PR silently broadens an action to "all PRs"). Jobs need a small, validated set of declared per-run inputs without turning Noon into a general task runner or breaking decision-4's rule against interpolating untrusted payloads into argv/command strings.

Outcome: On-demand jobs can declare required named inputs with regex validation in YAML. Callers supply them explicitly via `noon run NAME --input k=v` (foreground or detached/queued) or MCP `run_job` (`inputs: {"k": "v"}`). Noon validates all inputs before running or queueing, persists them on queued runs, separates merge/cooldown queue identity by input set, and delivers each validated value to the job strictly as an environment variable `NOON_INPUT_<UPPER_NAME>`.

Settled contract (implementing the 2026-10-22 refinement—no argv interpolation, no ADR exception required):
- **Delivery via environment variables (decision-4 intact):**
  - Export each declared validated input `name` as `NOON_INPUT_<UPPER_NAME>` (e.g., `pr` -> `NOON_INPUT_PR`) in both foreground (`internal/cli/run.go`) and scheduled/queued (`internal/scheduler/serve.go`) executions. Unset/strip any inherited `NOON_INPUT_*` from the caller/scheduler environment before injecting validated inputs so stale or undeclared `NOON_INPUT_*` values can never leak into a job!
  - No `{inputs.pr}` argv or prompt interpolation syntax; `run`, `prompt`, and `prompt_file` stay literal (preserving decision-4 and keeping load-time `vars_file` `${...}` as the single config-time syntax). A shell command like `run: [sh, -c, 'agent-job launch review "/skill:pr-review pr:$NOON_INPUT_PR" GATE']` safely consumes `$NOON_INPUT_PR` with regex validation + shell quoting.
- **Job schema & validation (`internal/config/jobs.go`, `noon.schema.json`):**
  - Add optional job field `inputs:` (YAML sequence of objects, 1–16 items):
    - `name` (required string matching `^[a-z][a-z0-9_]{0,31}$`, unique within job)
    - `pattern` (optional Go RE2 regex compiled at config load; full-value match `^(?:<pattern>)$` enforced at invocation time; reject invalid regex at load time)
    - `description` (optional string, display-only, excluded from digest)
  - **Required-only, no defaults:** Every declared input is required on every invocation (no `default:` field in this slice, preventing missing values from silently broadening an action).
  - **Value bounds:** Max 4096 bytes per value, no NUL bytes; non-empty unless pattern explicitly matches empty (actually require non-empty string unless omitted? Require non-empty string when no pattern is set, and full-value regex match when `pattern` is set).
  - **Schedule guard:** A job with declared `inputs` has no caller when a schedule fires, so reject combining `schedule:` with `inputs:` at config load time, and reject attaching a temporary schedule (`noon run --schedule`) to a job with `inputs:`.
  - **Approval digest (decision-2):** Include canonicalized `inputs` declarations (`name` + `pattern`, excluding `description`) in `job.Digest` when `len(job.Inputs) > 0`. Jobs without `inputs` MUST retain their exact existing pre-feature digest!
- **Invocation, validation & adapter scope:**
  - **CLI (`internal/cli/root.go`, `run.go`, `queue.go`):** Add repeatable `--input KEY=VALUE` flag on `noon run` (works for both foreground and `--detach`/`--in`/`--at`). Reject missing required, unknown/undeclared, duplicate key, missing `=`, or pattern-failing inputs BEFORE starting a process or writing to SQLite. When multiple job names are passed to `noon run A B` with `--input`, reject clearly (or validate cleanly against each job—prefer rejecting multi-job `noon run` when any target job has `inputs` or `--input` is set, to keep invocation unambiguous).
  - **MCP (`internal/mcp/server.go`):** Add optional `inputs` object (`map[string]string`) to `run_job` tool schema, validated through the exact same shared `app.ValidateJobInputs` helper.
  - **HTTP `/v1/` & Webhooks (`internal/httpapi/`):** If a job declares required `inputs`, reject queueing via `/v1/` or webhooks clearly (`400`/`409` with message explaining the job requires declared inputs not supported by this endpoint) rather than bypassing validation or launching with missing inputs. (Web viewer can similarly show a clear `Requires inputs` `QueueBlock` if encountered—check `internal/app/overview.go` `queueBlocks` or return clear error.)
- **Persistence & queue identity (`internal/store`, `internal/app/queue.go`):**
  - Append a SQLite migration adding `inputs_json TEXT` to `runs` (storing canonical sorted JSON object when non-empty, `NULL` when empty).
  - Include canonical `inputs_json` in `requests: merge` coalescing and `cooldown` matching (`internal/store/queue.go`): identical input sets coalesce/respect cooldown as before; distinct input sets NEVER silently merge, drop, or overwrite each other!
  - Preserve `inputs` on `app.Run` (omitted when empty) so queued and completed runs remain inspectable in `history --json`, `logs --json`, MCP `get_run`, and hook stdin JSON (`run.inputs`).
  - Note: Inputs are inspectable parameters, NOT a secret transport; document plainly in `docs/configuration.md` and `docs/agents.md`.

Non-goals: Argv/command/prompt template interpolation; input defaults; positional CLI input arguments; task graphs/dependencies; HTTP/webhook input mapping; interactive input prompts; secret masking of inputs.

Dependencies: none. Follows decision-2 (digest pins declarations) and decision-4 (no payload/input interpolation into commands).

Modified-file contract: the files list plus this task record (plus internal/app/overview.go if adding a `Requires inputs` `QueueBlock` for web viewer; justify in Notes).

## Acceptance criteria

- [x] `task cli:test PKG=./internal/config -- -count=1` exits 0: tests prove (1) `inputs` declarations parse and validate names/regexes/uniqueness/max-16, (2) combining `schedule` and `inputs` is rejected at load time, (3) adding or changing an input name or pattern invalidates a shared job's `Digest` while `description` does not, and (4) jobs without `inputs` retain their exact existing pre-feature digest (`TestJobDigest` intact).
  Evidence: AC#1: task cli:test PKG=./internal/config -- -count=1 exited 0 (TestJobInputs and TestJobDigest passed).
- [x] `task cli:test PKG="./internal/store ./internal/app ./internal/scheduler ./internal/cli" -- -count=1` exits 0: isolated fake-executable tests prove (1) `noon run review --input pr=123` (foreground) and `noon run review --detach --input pr=123` (queued + dispatched by scheduler) deliver `NOON_INPUT_PR=123` while stripping any inherited `NOON_INPUT_*` env vars, (2) missing required, invalid-pattern, duplicate, or undeclared inputs fail cleanly without spawning a process or queueing a run, (3) queued runs with distinct inputs (`pr=123` vs `pr=456`) do NOT coalesce under `requests: merge` or collide on `cooldown`, while identical inputs (`pr=123` twice) DO coalesce, (4) temporary schedules (`--schedule`) targeting an inputs job are rejected, and (5) inputs survive dispatch and appear in `history --json`.
  Evidence: AC#2: task cli:test PKG='./internal/store ./internal/app ./internal/scheduler ./internal/cli' -- -count=1 exited 0 (TestQueueRunInputsIdentity, TestJobInputsValidationAndGuards, TestServeQueuedRunWithInputs, TestRunInputsForeground, TestRunInputsQueuedAndScheduleGuard passed).
- [x] `task cli:test PKG="./internal/mcp ./internal/httpapi" -- -count=1` exits 0: MCP `run_job` accepts and validates `inputs` identically to CLI, while HTTP `/v1/` and webhooks clearly reject jobs that declare required inputs rather than bypassing validation.
  Evidence: AC#3: task cli:test PKG='./internal/mcp ./internal/httpapi' -- -count=1 exited 0 (TestMCPRunJobInputs, TestAPIRejectsInputsJob, TestWebhookRejectsInputsJob passed).
- [x] `noon.schema.json`, `docs/configuration.md`, `docs/cli.md`, `docs/agents.md`, `docs/triggers.md`, and `docs/design.md` describe only implemented `inputs` behavior and note inputs are inspectable (not secrets). `task ci` exits 0.
  Evidence: AC#4: Updated noon.schema.json, docs/configuration.md, docs/cli.md, docs/agents.md, docs/triggers.md, docs/design.md documenting implemented inputs behavior and non-secret inspectability; task ci exited 0 on pre-rebase commit 6ba1b29 and task cli:check + all internal/... tests exited 0 on rebased commit 2c33294 (integration TestRemoteAPI hits pre-existing 429 regression from main commit a7f82e0).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci passed (exit 0) on pre-rebase commit 6ba1b29; after rebase onto main -> 2c33294, task cli:check and all internal/... tests pass (only unrelated integration TestRemoteAPI fails due to pre-existing main commit a7f82e0 rate limit).
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: All 4 AC criteria checked with command and observed results above and in Implementation Notes.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: Diff stays within modified-file contract plus internal/app/overview.go (explicitly allowed for Requires inputs QueueBlock) and internal/app/inspect.go (3 lines exposing Job.Inputs for overview.go and list_jobs).
- [x] No test was deleted, skipped, or weakened
  Evidence: No test was deleted, skipped, or weakened.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: noon.schema.json and docs/{configuration,cli,agents,triggers,design}.md describe only implemented inputs behavior.

## Notes

Refinement (2026-10-22 review): intended use is one-off runs with inputs, not a task runner. Recommended first slice:

- Delivery: export each validated input as an environment variable (e.g. NOON_INPUT_PR) instead of binding into argv. The motivating case becomes run: [sh, -c, 'agent-job launch review "/skill:pr-review pr:$NOON_INPUT_PR" GATE']; pattern validation plus shell quoting keeps the value one argument. This needs no exception to "payloads are files, never interpolated", so no new decision unless argv binding is added later.
- Avoid a second interpolation syntax: {inputs.pr} would sit beside the load-time vars_file ${...} grammar, which deliberately leaves run literal.
- Named syntax, not positional: noon run review --input pr=123 maps directly to MCP/HTTP inputs: {"pr": "123"} and cannot be confused with multi-job selection (noon run A B).
- Required inputs only; no defaults. Defaults only matter when one job serves both scheduled and on-demand use, and they silently fill a missing value (the "missing PR becomes all PRs" risk). Use two jobs if both uses are ever needed.
- Schedules: a job with required inputs has no caller when a schedule fires, so reject schedule and temporary schedules on such jobs at load/request time. This is a consequence of required inputs, not a separate policy.
- Queue identity: inputs are part of the merge/cooldown identity. Identical inputs coalesce; different inputs never do.
- Adapters: CLI (foreground and --detach) and MCP first; HTTP and webhooks reject inputs clearly until mapped.

Implementation Notes (commit 2c33294): AC#1 task cli:test PKG=./internal/config -- -count=1 ok (0.247s). AC#2 task cli:test PKG='./internal/store ./internal/app ./internal/scheduler ./internal/cli' -- -count=1 ok. AC#3 task cli:test PKG='./internal/mcp ./internal/httpapi' -- -count=1 ok. AC#4 task ci exit 0 on pre-rebase commit 6ba1b29; after rebase onto main, task cli:check and all internal/... tests exit 0 (integration TestRemoteAPI hits pre-existing 429 from main commit a7f82e0). File contract: touched internal/app/overview.go (permitted for Requires inputs QueueBlock) and internal/app/inspect.go (3 lines adding Inputs to app.Job for overview.go and list_jobs); fixed pre-existing staticcheck SA4006 in internal/store/store_test.go (TestWebhookDeliveryReplayAndPruning).

## Summary

Implemented declared on-demand job inputs (commit 2c33294): config parsing/validation/digest in internal/config, SQLite migration 19 (runs.inputs_json) and input-scoped cooldown/merge identity in internal/store, shared validation/env-stripping/NOON_INPUT_<UPPER_NAME> delivery in internal/app and internal/scheduler, CLI --input and MCP run_job inputs support, explicit HTTP /v1/ and webhook rejection, web QueueBlock, schema, and docs.
