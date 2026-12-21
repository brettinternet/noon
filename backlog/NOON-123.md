---
id: NOON-123
title: Exclude queued runs from LAST RUN in TUI and web project tables
status: done
type: bug
priority: medium
labels: [tui, http, store, delight]
refs:
  - docs/decisions/decision-7 - One-time-jobs-are-state-backed-definitions-that-end-after-their-run.md
files:
  - internal/store/store.go
  - internal/store/store_test.go
  - internal/app/history.go
  - internal/app/history_test.go
  - internal/tui/view.go
  - internal/tui/tui_test.go
  - internal/web/templates/project.html
  - internal/web/web_test.go
  - internal/cli/jobs.go
  - docs/cli.md
  - docs/web.md
created: 2026-12-21T17:39:29Z
updated: 2026-12-21T17:56:49Z
---

Why: creating a one-time job (`noon add --once`) inserts a `runs` row with `status = queued` and a future `due_at` (decision-7). `LatestRunsForProject` (`internal/store/store.go`) currently excludes only `noop`, so `job.LastRun` becomes that future queued run. While `noon list` (`internal/cli/jobs.go`) manually maps `queued` back to `never`, the TUI Jobs table (`internal/tui/view.go`) and web project Jobs table (`internal/web/templates/project.html`) render `LastRun` verbatim — showing `◌ queued  in 2d` under `LAST RUN` next to `NEXT = Thu 07:00`, inflating the top `◌ queued` counter for work scheduled days out, and hiding a recurring job's actual last finished run whenever a future `--at` run is queued on it.

Outcome:
- `LatestRunsForProject` (`internal/store/store.go`) excludes `status = 'queued'` alongside `noop`, so `job.LastRun` always represents the job's latest started or finished run (never an unstarted queued/scheduled row).
- In `noon tui` Jobs view, a pending one-time job renders `once`, its `NEXT` time (`Thu 07:00`), and `never` under `LAST RUN` (matching `noon list`). A recurring job with a future `--at` run keeps its actual last finished run under `LAST RUN`.
- `jobsSummary()` in `internal/tui/view.go` counts due-now queued runs from `m.dashboard.Queued` (`due_at == nil || !due_at.After(now)`), so genuinely waiting work still surfaces in the `◌ queued` header badge while future-scheduled runs do not.
- In the web viewer (`/projects/{id}`), the Jobs table's `Last` column shows `—` for a pending one-time job (and the actual last non-queued run for a recurring job with a future queued run). Queued runs remain visible in the TUI Runs view (`Enter`) and the web project Runs table / Overview tables.

Scope: `LatestRunsForProject` query and store tests, TUI `jobsSummary()` / `lastRunCells` and TUI tests, web project Jobs table tests (template already renders `—` when `LastRun == nil`), and any affected CLI/app tests.

Non-goals: renaming the `queued` run status in SQLite, JSON, or `noon history`; adding a new `scheduled` status; changing how due-now queued runs appear in `noon status` notices or the Runs view.

Modified-file contract: the files list plus this task record. Justify other paths in Implementation Notes before changing them.

## Acceptance criteria

- [x] task cli:test PKG=./internal/store -- -count=1 exits 0 and covers LatestRunsForProject ignoring queued runs so a pending one-time job has no LastRun and a recurring job with a future --at queued run retains its latest started/finished run.
  Evidence: task cli:test PKG=./internal/store -- -count=1 -> ok github.com/brettinternet/noon/internal/store (4.315s); covers TestLatestRunsForProjectIgnoresQueued and TestScheduledHistoryRetention
- [x] task cli:test PKG=./internal/tui -- -count=1 exits 0 and covers: a pending one-time job renders never under LAST RUN (not queued in 2d), does not increment the top queued summary badge while its due time is in the future, and a due-now queued run still increments queued.
  Evidence: task cli:test PKG=./internal/tui -- -count=1 -> ok github.com/brettinternet/noon/internal/tui (16.981s); covers TestOneTimeJobTUI (never under LAST RUN, no future queued badge, due-now increments queued) and TestTUIModel
- [x] task cli:test PKG=./internal/web -- -count=1 exits 0 and covers the /projects/{id} Jobs table showing — under Last for a pending one-time job (and keeping the last non-queued run for a recurring job with a future queued run) while still listing the queued run in the project Runs table.
  Evidence: task cli:test PKG=./internal/web -- -count=1 -> ok github.com/brettinternet/noon/internal/web (1.931s); covers TestWebOneTimeJobRow (Jobs table shows — for pending one-time job and keeps last non-queued run for recurring job, Runs table lists both queued runs)
- [x] task ci exits 0 and docs/cli.md / docs/web.md stay consistent with the implemented behavior.
  Evidence: task ci -> exit 0 (security, gofmt, vet, staticcheck, git-cliff, go test -race ./..., smoke); docs/cli.md updated to state LAST ignores noops and queued runs, docs/web.md verified consistent

## Definition of done

- [x] task ci passes on the final commit
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [x] No test was deleted, skipped, or weakened
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled

## Notes

AC#1: task cli:test PKG=./internal/store -- -count=1 exited 0 (ok, 4.315s); TestLatestRunsForProjectIgnoresQueued and TestScheduledHistoryRetention verify queued runs are excluded from LatestRunsForProject.
AC#2: task cli:test PKG=./internal/tui -- -count=1 exited 0 (ok, 16.981s); TestOneTimeJobTUI verifies pending one-time job renders never under LAST RUN, future queued runs do not increment top queued badge, recurring job retains last finished run, and due-now queued run increments queued.
AC#3: task cli:test PKG=./internal/web -- -count=1 exited 0 (ok, 1.931s); TestWebOneTimeJobRow verifies /projects/1 Jobs table shows — for pending one-time job and last non-queued run for recurring job while Runs table lists both queued runs.
AC#4: task ci exited 0 on final commit 38fe18a; docs/cli.md updated and docs/web.md checked consistent.
