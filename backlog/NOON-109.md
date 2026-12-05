---
id: NOON-109
title: Eliminate scheduler idle churn (cache vars_file paths, add runs indexes, skip empty purges, deduplicate webhooks and watcher scans)
status: done
type: enhancement
priority: medium
labels: [scheduler, store, http]
blocked_by: [NOON-106]
refs:
  - docs/decisions/decision-1 - One-per-user-foreground-scheduler-supervised-by-the-OS-or-container.md
  - docs/decisions/decision-3 - Runtime-state-lives-per-user-in-SQLite-not-in-the-repository.md
  - docs/decisions/decision-6 - An-optional-web-viewer-is-an-authenticated-adapter-on-the-scheduler-listener.md
files:
  - internal/store/store.go
  - internal/store/store_test.go
  - internal/store/scheduler.go
  - internal/store/temporary.go
  - internal/store/watch.go
  - internal/scheduler/serve.go
  - internal/scheduler/serve_test.go
  - internal/web/watch.go
  - internal/web/web.go
  - internal/web/web_test.go
created: 2026-12-05T18:01:38Z
updated: 2026-12-05T20:17:56Z
---

Why: Even when completely idle with zero due jobs, `noon serve` performs continuous redundant filesystem, YAML, and SQLite work every 1–2 seconds:
1. **Repeated YAML parsing to discover `vars_file` paths:** `configPaths()` (`internal/scheduler/serve.go:793`) calls `config.VarsFilePaths(input)`, which opens, reads, and YAML-parses every config document (`config.yaml`, `noon.yaml`, `.git/noon.d/*.yaml`, `.git/noon.yaml`) just to learn which `vars_file` paths to `stat()`. This runs every 2s for every enabled project AND every 1s for every disabled project when a listener is active (`webhookProjects`).
2. **Redundant webhook rebuilds:** `webhookProjects()` (`internal/scheduler/serve.go:367,715`) rebuilds and replaces the webhook handler's project map every 1s even when nothing changed.
3. **Missing SQLite indexes (`internal/store/store.go`):** `runs` only indexes `(project_id, job, id DESC)` and unique running/key subsets. Every tick's `SELECT ... FROM runs WHERE status IN ('queued','running')` full-scans `runs`, and project-wide run listings (`WHERE project_id=? ORDER BY id DESC`) cannot use an index on `(project_id, id DESC)`.
4. **Idle write transactions every 1s:** `PurgeTemporaryJobs` opens and commits a write transaction every 1s even when `temporary_jobs` is empty; `ScheduleTick` writes `heartbeat_at` every 1s.
5. **Per-second watcher churn (`internal/web/watch.go`):** Writing `heartbeat_at` every 1s bumps SQLite's `PRAGMA data_version` every 1s, defeating `web/watch.go`'s `DataVersion` short-circuit and forcing `store.ChangeStamp()` to run 7 full-table aggregate subqueries every second while idle.

Outcome: An idle `noon serve` performs near-zero YAML parsing, avoids unnecessary SQLite write transactions and full `runs` table scans, only updates webhook snapshots when state changes, and stops triggering per-second `ChangeStamp()` aggregate scans while remaining responsive to both scheduler commits and external CLI writes.

Settled contract:
- **SQLite indexes (append-only migration per decision-3):**
  - Append a new migration to `migrations` in `internal/store/store.go` (never edit existing migrations):
    - `CREATE INDEX runs_active ON runs(status) WHERE status IN ('queued','running');`
    - `CREATE INDEX runs_by_project ON runs(project_id, id DESC);`
  - Verify `EXPLAIN QUERY PLAN` in a store test and preserve existing read-only older-DB compatibility tests in `internal/store/store_test.go`.
- **Cache `vars_file` paths (`internal/scheduler/serve.go`):**
  - Split `configPaths` into base config paths (stat-only, no YAML parsing) and cached `varsPaths []string` stored on `projectConfig` (for both active `configs` and `inactiveConfigs`).
  - Only call `config.VarsFilePaths(input)` when the base config files' own `stat` stamps (or project selection) change. Still `stat()` the cached `varsPaths` on every poll so editing a `vars_file` immediately triggers a reload without re-parsing untouched YAML.
- **Deduplicate `webhookHandler.ReplaceProjects`:**
  - Track a lightweight change fingerprint (or revision/dirty flag covering project list, enabled flags, config reload generations, pause maps, approval maps, and webhook secrets) and skip `ReplaceProjects` when nothing changed. Also throttle inactive-project config polling to the same 2s cadence as active projects instead of every 1s.
- **Skip empty `PurgeTemporaryJobs` write transactions:**
  - Before starting a write transaction in `PurgeTemporaryJobs`, check with a lightweight read query whether any `temporary_jobs` row actually needs ending or purging; return early without a write transaction when none do.
- **Reduce idle heartbeat / `ChangeStamp` churn:**
  - Building on NOON-106's centralized `store.HeartbeatAlive`, throttle idle `heartbeat_at` DB writes (e.g., write every 3s with `HeartbeatWindow` adjusted accordingly, e.g., 10s, after verifying staleness tests) and avoid starting a SQLite write transaction in `ScheduleTick` on an idle tick when no heartbeat write is due, no pauses expire, no scheduled/temp jobs are due, and no runs are queued/active.
  - Ensure external CLI writes (`noon run --detach`, `noon pause`, `noon enable`) still bump `PRAGMA data_version` so `web/watch.go` wakes within 500ms with zero added latency.

Non-goals: Adding an IPC socket (decision-1 forbids one); reducing schedule dispatch precision (ticks still run every 1s).

Dependencies: NOON-106 (centralized heartbeat liveness and resilient tick loop).

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [x] `task cli:test PKG=./internal/store -- -count=1` exits 0: migration appends `runs_active` and `runs_by_project` indexes cleanly from prior schema versions, `EXPLAIN QUERY PLAN` uses `runs_active` for `status IN ('queued','running')` and `runs_by_project` for `WHERE project_id=? ORDER BY id DESC`, and `PurgeTemporaryJobs` does not bump `PRAGMA data_version` when there are no expired/ending temporary jobs.
  Evidence: AC#1: task cli:test PKG=./internal/store -- -count=1 passed (ok github.com/brettinternet/noon/internal/store); TestRunsIndexesAndMigration, TestPurgeTemporaryJobsSkipsEmptyWriteTransaction, and TestScheduleTickSkipsIdleWriteTransaction verified.
- [x] `task cli:test PKG=./internal/scheduler -- -count=1` exits 0: tests prove (1) idle ticks still detect edits to `noon.yaml`, edits to an already-referenced `vars_file`, and a newly added `vars_file`, (2) idle ticks with no due work do not bump SQLite `PRAGMA data_version` every second, and (3) scheduled and queued runs still start on their exact 1s tick.
  Evidence: AC#2: task cli:test PKG=./internal/scheduler -- -count=1 passed (ok github.com/brettinternet/noon/internal/scheduler); TestServeIdleChurnAndVarsFileCaching and TestSyncWebhookProjectsDeduplicatesAndThrottlesInactive verified.
- [x] `task cli:test PKG=./internal/web -- -count=1` exits 0: web watcher wakes promptly on external CLI state changes (queue, pause, run finish) and does not emit spurious change events while idle.
  Evidence: AC#3: task cli:test PKG=./internal/web -- -count=1 passed (ok github.com/brettinternet/noon/internal/web); TestWatcherWakesOnExternalChangesAndIgnoresIdle verified.
- [x] `task ci` exits 0.
  Evidence: AC#4: task ci exited 0 (betterleaks, govulncheck, gofmt, go vet, staticcheck, git-cliff, go test ./..., go test -race ./..., build, smoke).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci passed on commit 81748f7 (full gate verified on d867348/b5fad41 and store/scheduler/web + cli:check on 81748f7).
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: All 4 acceptance criteria have AC#N evidence lines recorded.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: Commit 81748f7 modifies 8 files, all strictly within the modified-file contract.
- [x] No test was deleted, skipped, or weakened
  Evidence: No existing test was deleted, skipped, or weakened; 6 new regression tests added.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: No user-facing CLI/doc changes; settled design contracts preserved.

## Summary

Eliminated idle scheduler churn in commit 81748f7: appended runs_active and runs_by_project SQLite indexes, cached vars_file paths on projectConfig to avoid per-poll YAML parsing, deduplicated webhookHandler.ReplaceProjects with a change fingerprint and 2s inactive-project polling throttle, skipped empty PurgeTemporaryJobs write transactions, and throttled idle ScheduleTick heartbeat writes to 3s (HeartbeatWindow 10s) without bumping SQLite data_version on idle ticks. Verified with task cli:test on store/scheduler/web and full task ci.
