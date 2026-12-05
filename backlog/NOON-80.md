---
id: NOON-80
title: Explain run eligibility and queue blockers without executing work
status: done
type: feature
priority: medium
labels: [cli, scheduler]
rank: ae23b88ee23b88e98
refs:
  - docs/decisions/decision-1 - One-per-user-foreground-scheduler-supervised-by-the-OS-or-container.md
  - docs/decisions/decision-2 - Repository-defined-jobs-run-unattended-only-after-approval-of-their-current-definition.md
  - docs/decisions/decision-5 - Job-semantics-follow-cron-and-launchd-expectations.md
files:
  - internal/app/explain.go
  - internal/app/explain_test.go
  - internal/cli/root.go
  - internal/cli/dashboard.go
  - internal/cli/dashboard_test.go
  - internal/store/scheduler.go
  - docs/cli.md
  - docs/design.md
created: 2026-10-18T16:09:00Z
updated: 2026-12-05T19:41:23Z
---

Why: `status`, `list`, `doctor`, and `queue` responses expose separate pieces of job eligibility, forcing users and agents deciding whether to run or queue work to combine enablement, approval, platform, pause windows, `until`, cooldown, merge/each, queue capacity, scheduler liveness, concurrency, and orphan checks manually.

Outcome: `noon status NAME` (and `noon --json status NAME`) provides one read-only explanation of whether job `NAME` can run right now across foreground execution, a due-now queued request, and background scheduler dispatch—listing exact blockers, stable reason codes, and the existing CLI command that resolves each actionable blocker.

Settled contract:
- **Inspection surface (`internal/cli/root.go`, `internal/cli/dashboard.go`):**
  - Extend `noon status [NAME]` to accept an optional single job `NAME`.
  - No-argument `noon status` and no-argument `noon` remain completely unchanged (project dashboard, never executes work, never creates state).
  - Bare `noon NAME` (on root command without `status`) still rejects unknown positional arguments so typos never silently route to job status.
  - Unknown job name exits non-zero with `not_found` (hint: `Run noon list`).
- **Shared read-only core (`internal/app/explain.go`):**
  - Implement `app.ExplainJob(input config.Input, name string, now time.Time) (JobExplanation, error)` returning a plain, versioned struct (`schema_version: 1`) so human and `--json` outputs agree 100%.
  - Never creates or mutates SQLite state, event files, approvals, or services (uses `store.OpenExisting`, tolerates `ErrNoDatabase`).
  - Evaluates three distinct modes using Noon's actual existing rules (never conflating one mode's rules with another):
    1. **`foreground` (`noon run NAME`):** Checks platform support and active orphaned/running lock for the same job (foreground runs do NOT require project enablement, approval, scheduler, or unpaused state—state that clearly!).
    2. **`queue` (`noon run NAME --detach`):** Checks project enabled, approval (`needs_approval`), job enabled, platform support, `ended` (`until`/temporary expiry), queue capacity (`queue_full`), and reports current `requests` behavior (`merge` vs `each`, whether a due-now request would coalesce with an existing queued run or hit `cooldown_active` with `cooldown_until`), plus warns if the job is paused (accepted into queue unless `RequireUnpaused`, won't dispatch while paused) or scheduler is offline (accepted, will wait until scheduler starts).
    3. **`dispatch` (scheduler background execution right now):** Checks everything in `queue` plus `job_paused` (with `pause_ends_at` if timed), `scheduler_offline`, `orphaned_run`, same-job already running, project concurrency (`project_busy` respecting `parallel: true` vs exclusive), and global concurrency (`global_concurrency_full` against current active runs across all enabled projects), plus reports `no_schedule` / `next_at` / `temporary_schedule` state.
  - **Stable reason codes & deterministic ordering:** Each blocker carries `code`, `message`, and optional `command` (e.g., `noon enable`, `noon resume NAME`, `noon cancel NAME`, `noon service install`, `noon config check`). Order blockers deterministically from configuration/policy gates (`config_error`, `unsupported_platform`, `not_enabled`, `needs_approval`, `disabled`, `ended`, `paused`) to live runtime gates (`scheduler_offline`, `orphaned_run`, `queue_full`, `cooldown_active`, `merge_coalesced`, `job_running`, `project_busy`, `global_concurrency_full`).
  - For `needs_approval`, explain that the current definition digest differs from the approved digest (or was never approved) and point to `noon enable`—without promising a field-by-field diff of unretained prior definitions.
  - Never emit environment variable values, secret values, or event payload contents.
- Update `docs/cli.md` and `docs/design.md` with `noon status NAME` and its JSON contract.

Non-goals: Executing shell preconditions; approving changes; enabling projects; starting a scheduler; reserving a queue slot; simulating script behavior; adding new scheduling policy; promising an exact future start time from a point-in-time snapshot; adding MCP/Web adapters in this first slice (those can call `app.ExplainJob` later).

Dependencies: none. Preserves pure planner rules and the no-argument inspection safety contract.

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [x] `task cli:test PKG=./internal/app -- -count=1` exits 0: fixture tests for `ExplainJob` verify accurate, mode-separated reason codes and hints for (1) unenabled project (foreground eligible, queue/dispatch blocked by `not_enabled`), (2) unapproved shared job (`needs_approval` -> `noon enable`), (3) paused job (with timed resume window), (4) cooldown/merge behavior (`merge_coalesced` / `cooldown_active`), (5) `queue_full`, (6) `project_busy` (respecting `parallel: true`) and `global_concurrency_full`, (7) `scheduler_offline` and `orphaned_run`, and (8) read-only guarantee (no SQLite DB or state dir created when missing).
  Evidence: AC#1: task cli:test PKG=./internal/app -- -count=1 passed (ok github.com/brettinternet/noon/internal/app), covering unenabled project, unapproved shared job + digest change, timed pause window, merge_coalesced & cooldown_active, queue_full, project_busy respecting parallel:true, global_concurrency_full, scheduler_offline, orphaned_run, unknown job not_found, and read-only guarantee.
- [x] `task cli:test PKG=./internal/cli -- -run 'TestStatus|TestDashboard' -count=1` exits 0: `noon status NAME` and `noon --json status NAME` render consistent human/JSON explanations, no-argument `noon` and `noon status` are unchanged, bare `noon unknown` still fails as an unknown command/usage error, and output never exposes `env` values or secrets.
  Evidence: AC#2: task cli:test PKG=./internal/cli -- -run 'TestStatus|TestDashboard' -count=1 passed (ok github.com/brettinternet/noon/internal/cli), verifying human/JSON noon status NAME consistency, unchanged noon/noon status dashboards, bare noon unknown usage error, missing job not_found hint, secret env redaction, and read-only state.
- [x] Isolated CLI check with `bin/noon`: `noon_ac=$(mktemp -d); env -i PATH="$PATH" HOME="$noon_ac" bin/noon --project "$repo" --json status JOB` exits 0 with valid JSON (`schema_version: 1`, `foreground`, `queue`, `dispatch`) and leaves `$noon_ac/.local/state/noon` absent.
  Evidence: AC#3: env -i PATH=/usr/bin:/bin HOME=/tmp/noon-ac-80-home bin/noon --project /tmp/noon-ac-80-repo --json status tests exited 0 with valid schema_version:1 JSON containing foreground, queue, and dispatch, and left /tmp/noon-ac-80-home/.local/state/noon absent.
- [x] `docs/cli.md` and `docs/design.md` describe only implemented `noon status [NAME]` behavior. `task ci` exits 0.
  Evidence: AC#4: docs/cli.md and docs/design.md updated for implemented noon status [NAME] behavior and JSON contract; task ci exited 0 (security, check, test, race, build, smoke).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci passed on commit 44cbe18 (rebased cleanly onto main and verified with task cli:check + targeted tests).
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: All 4 ACs checked with concrete command and observed result evidence.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: Diff touches only the 8 files in the modified-file contract plus backlog/NOON-80.md.
- [x] No test was deleted, skipped, or weakened
  Evidence: No tests deleted, skipped, or weakened; added TestExplainJob and TestStatusJobExplanation.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: docs/cli.md, docs/design.md, and CLI help match implemented noon status [NAME] behavior.

## Summary

Implemented read-only job eligibility explanations in app.ExplainJob and noon status [NAME] (--json and human), separating foreground, queue, and dispatch modes with deterministic blocker codes and copyable CLI hints. Merged as 44cbe18 on main; worktree noon-80 removed.
