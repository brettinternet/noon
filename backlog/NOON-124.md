---
id: NOON-124
title: Stop running scheduler on newer DB schema and warn CLI on scheduler build mismatch
status: done
type: bug
priority: high
labels: [scheduler, store, cli]
refs:
  - docs/decisions/decision-3 - State-lives-in-a-per-user-SQLite-database-with-filesystem-logs.md
  - docs/decisions/decision-7 - One-time-jobs-are-state-backed-definitions-that-end-after-their-run.md
files:
  - internal/store/store.go
  - internal/store/store_test.go
  - internal/scheduler/serve.go
  - internal/scheduler/serve_test.go
  - internal/app/dashboard.go
  - internal/app/manage.go
  - internal/app/service.go
  - internal/app/doctor.go
  - internal/app/overview_test.go
  - internal/cli/dashboard.go
  - internal/cli/dashboard_test.go
  - internal/cli/manage.go
  - internal/cli/manage_test.go
  - internal/cli/root.go
  - docs/service.md
  - docs/cli.md
  - docs/design.md
created: 2026-12-21T17:41:00Z
updated: 2026-12-21T18:05:00Z
---

Why: PRAGMA user_version is only checked once at store.Open startup (internal/store/store.go). When a user installs a newer Noon binary while an older scheduler process is still running, running a CLI command (such as noon add --once) migrates SQLite in-place to a newer user_version; on the next 1s tick, the old scheduler keeps mutating the newer database with outdated SQL. Between v0.22.0 and v0.23.0 this caused a live v0.22.0 scheduler to misread v23 one-time rows (until_at = empty string), immediately cancel the run with "temporary job ended before start", and hard-delete the job row. Meanwhile, only noon doctor checks compareSchedulerBuild; noon, noon status, and noon add never warn that the running scheduler is an older build.

Outcome:
- Store & scheduler runtime schema guard: expose a schema-version check (for example Store.CheckSchemaVersion() checking PRAGMA user_version > len(migrations) -> *StateTooNewError) and call it inside internal/scheduler/serve.go before mutating state on each tick (and/or inside mutating tick/purge transactions). When StateTooNewError occurs, the running scheduler performs zero writes, logs a clear message naming the newer database version and telling the user to restart/reconcile the scheduler, and exits cleanly with a non-zero error instead of continuing to tick against an unknown schema.
- CLI build-mismatch warning: reuse compareSchedulerBuild (internal/app/service.go) in Dashboard (internal/app/dashboard.go) and Add/Manage responses (internal/app/manage.go, internal/cli/manage.go, internal/cli/dashboard.go) so whenever a live scheduler heartbeat reports a different known version or commit than the invoking CLI, bare noon / noon status includes a scheduler_version_mismatch notice (with suggested action noon service install or restart) and noon add prints a warning on stderr/output (and surfaces it in JSON) instead of silently accepting work that an older scheduler cannot handle.
- Unknown/dev build metadata (dev/unknown) continues not to produce false mismatch warnings, matching compareSchedulerBuild.

Scope: Store schema-version guard, scheduler tick guard and shutdown behavior, dashboard and noon add CLI mismatch warning, docs/service.md and docs/cli.md updates, and critical unit/integration tests.

Non-goals: automatic self-restart of the scheduler binary; backward-compatible downgrades of SQLite state (decision-3); refusing read-only inspection commands when versions differ.

Modified-file contract: the files list plus this task record. Justify other paths in Implementation Notes before changing them.

## Acceptance criteria

- [x] task cli:test PKG=./internal/store -- -count=1 exits 0 and covers CheckSchemaVersion returning *StateTooNewError when PRAGMA user_version is bumped above len(migrations) on an already-open Store.
  Evidence: task cli:test PKG=./internal/store -- -count=1 exited 0 (4.470s); TestCheckSchemaVersionDetectsRuntimeBump passed.
- [x] task cli:test PKG=./internal/scheduler -- -count=1 exits 0 and covers a running Serve loop whose open DB has PRAGMA user_version bumped mid-run: the scheduler exits with a StateTooNewError without cancelling queued runs or deleting temporary_jobs rows.
  Evidence: task cli:test PKG=./internal/scheduler -- -count=1 exited 0 (3.883s); TestServeStopsOnRuntimeSchemaBumpWithoutMutatingState passed.
- [x] task cli:test PKG=./internal/app -- -count=1 and task cli:test PKG=./internal/cli -- -count=1 exit 0 and cover: when scheduler_heartbeat has a live record with version 0.22.0 and the invoking CLI build is 0.23.0, noon / noon status reports a scheduler_version_mismatch notice suggesting noon service install and noon add prints a mismatch warning; dev/unknown builds do not false-warn.
  Evidence: task cli:test PKG=./internal/app -- -count=1 (6.644s) and task cli:test PKG=./internal/cli -- -count=1 (49.681s) exited 0; TestDashboardAndAddSchedulerVersionMismatch, TestDashboardSchedulerVersionMismatch, and TestAddSchedulerVersionMismatchWarning passed.
- [x] docs/service.md and docs/cli.md describe the runtime schema guard and CLI mismatch warning as implemented. task ci exits 0.
  Evidence: docs/service.md, docs/cli.md, and docs/design.md updated; task ci exited 0 (security, govulncheck, cli:check, race, build, smoke).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci exited 0 on final commit cfe7ce2.
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1-AC#4 evidence lines recorded in Implementation Notes.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: All 15 changed files are within the modified-file contract.
- [x] No test was deleted, skipped, or weakened
  Evidence: Only additive regression tests; no test deleted, skipped, or weakened.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: docs/service.md, docs/cli.md, and docs/design.md match implemented runtime schema guard and CLI mismatch warning.

## Notes

Commit: cfe7ce2a57e265a76ef3e7221ef487e7223d9703 on branch noon-124-schema-guard-mismatch.
AC#1: task cli:test PKG=./internal/store -- -count=1 -> PASS (4.470s), covering TestCheckSchemaVersionDetectsRuntimeBump.
AC#2: task cli:test PKG=./internal/scheduler -- -count=1 -> PASS (3.883s), covering TestServeStopsOnRuntimeSchemaBumpWithoutMutatingState (zero writes, queued run and temporary_jobs preserved, exits *store.StateTooNewError).
AC#3: task cli:test PKG=./internal/app -- -count=1 (6.644s) and task cli:test PKG=./internal/cli -- -count=1 (49.681s) -> PASS, covering TestDashboardAndAddSchedulerVersionMismatch, TestDashboardSchedulerVersionMismatch, and TestAddSchedulerVersionMismatchWarning (including dev/unknown no-false-warn).
AC#4: docs/service.md, docs/cli.md, and docs/design.md updated to match implemented behavior; task ci -> PASS (betterleaks, govulncheck, gofmt/vet/staticcheck, git-cliff, go test -race ./..., build, smoke).
Review: One diff review pass confirmed all 15 modified files are within the modified-file contract, no tests were weakened/deleted, and zero SQLite writes occur on StateTooNewError (including skipping ClearScheduler).
