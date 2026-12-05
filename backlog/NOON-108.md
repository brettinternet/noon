---
id: NOON-108
title: Unify failing-job semantics across CLI, TUI, and Web using job.Failing()
status: todo
type: bug
priority: medium
labels: [cli, tui, http]
refs:
  - docs/decisions/decision-6 - An-optional-web-viewer-is-an-authenticated-adapter-on-the-scheduler-listener.md
files:
  - internal/store/store.go
  - internal/store/store_test.go
  - internal/app/history.go
  - internal/app/inspect.go
  - internal/app/overview.go
  - internal/app/overview_test.go
  - internal/web/pages.go
  - internal/web/web_test.go
  - docs/web.md
created: 2026-12-05T18:01:38Z
updated: 2026-12-05T18:01:38Z
---

Why: CLI (`noon`, `noon status`, `noon projects`), TUI, and `docs/design.md` define a failing job via `job.Failing()` (`internal/app/inspect.go:163`): `job.ConsecutiveFailures > 0 && job.Enabled && !job.Paused && !job.Ended`—where `FailureStreaksForProject` (`internal/store/store.go:1192`) counts trailing `failed`/`timed_out` runs and ignores `cancelled`, `interrupted`, `noop`, and `skipped`.
In contrast, `app.Overview` (`internal/app/overview.go:94`) checks `job.LastRun != nil && FailedStatus(job.LastRun.Status)` (where `FailedStatus` returns true for `failed`, `timed_out`, and `interrupted`). This split-brain causes the web viewer's Overview "Failing" table, `✗ N` tab title badge, and failing favicon to disagree with CLI/TUI whenever:
- a job was `interrupted` by a scheduler restart (Web says failing, CLI/TUI say ok),
- a failing job is paused, disabled, or ended (Web still counts it as failing, CLI/TUI do not), or
- a failing job subsequently has a `cancelled` or `noop` run (Web clears failing, CLI/TUI still report the active failure streak).

Outcome: CLI, TUI, and Web use the exact same `job.Failing()` definition for whether a job is failing and for the host-wide failing count.

Settled contract:
- Extend `store.FailureStreak` (`internal/store/store.go:1192`) to also record the latest failing run's ID (e.g., `LatestRunID int64`—it is already the first row scanned per job in `ORDER BY job, finished_at DESC, id DESC`), and store it on `app.Job` (unexported or JSON-omitted if internal-only).
- Update `app.Overview` (`internal/app/overview.go`) to select failing jobs via `job.Failing()` (not `FailedStatus(job.LastRun.Status)`):
  - If `job.LastRun` matches `LatestFailureRunID` (the common case), reuse `*job.LastRun` without an extra query; otherwise fetch that run by ID so `FailingJob.Run` always points to the actual failing (`failed`/`timed_out`) run rather than a subsequent `noop` or `cancelled` run.
  - `OverviewProject.State == "failing"` (already computed from `job.Failing()` in `internal/app/projects.go:258`) will now match `OverviewView.Failing` 1-to-1.
- Keep `app.FailedStatus` strictly for visual run-row badge styling (e.g., coloring an `interrupted` run row bad in `internal/web/pages.go`) and clarify its doc comment (plus `FailingJob`'s doc comment in `overview.go`) so run badge styling and job-failing status are never conflated.
- Update `docs/web.md` if it describes Overview's Failing section in terms of latest run rather than active failure streaks.

Non-goals: Changing `FailureStreaksForProject` semantics (`interrupted` and `noop` remain outside the failure streak per existing design); changing how individual run badges render on project/run pages.

Dependencies: none. Follows decision-6 (shared rules live in `internal/app`).

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [ ] `task cli:test PKG="./internal/store ./internal/app ./internal/web" -- -count=1` exits 0: tests prove (1) an `interrupted` latest run does NOT appear in `OverviewView.Failing` or increment web `Failing` count, (2) a paused, disabled, or ended job with a failed last run does NOT appear in `OverviewView.Failing`, and (3) an enabled active job with a `failed` run followed by a `noop` or `cancelled` run DOES appear in `OverviewView.Failing` linking to the failed run, matching `Dashboard` and `ProjectStatuses`.
- [ ] `docs/web.md` matches the unified failing-job definition. `task ci` exits 0.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
