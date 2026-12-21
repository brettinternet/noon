---
id: NOON-117
title: Keep runs queued for a future time through scheduler downtime
status: done
type: feature
priority: high
labels: [scheduler, store, cli, mcp, http]
refs:
  - docs/design.md
  - docs/cli.md
  - docs/agents.md
  - docs/decisions/decision-7 - One-time-jobs-are-state-backed-definitions-that-end-after-their-run.md
  - docs/decisions/decision-5 - Job-semantics-follow-cron-and-launchd-expectations.md
files:
  - internal/store/store.go
  - internal/store/queue.go
  - internal/store/scheduler.go
  - internal/store/store_test.go
  - internal/scheduler/plan.go
  - internal/scheduler/plan_test.go
  - internal/scheduler/serve.go
  - internal/scheduler/serve_test.go
  - internal/app/queue.go
  - internal/app/queue_test.go
  - internal/app/history.go
  - internal/cli/root.go
  - internal/cli/run.go
  - internal/cli/queue.go
  - internal/cli/queue_test.go
  - internal/cli/manage.go
  - internal/mcp/server.go
  - internal/mcp/server_test.go
  - internal/httpapi/api.go
  - internal/httpapi/api_test.go
  - internal/skill/SKILL.md
  - docs/design.md
  - docs/cli.md
  - docs/agents.md
  - docs/configuration.md
  - docs/webhooks.md
created: 2026-12-21T15:40:14Z
updated: 2026-12-21T16:18:02Z
---

Why: a run queued for a specific future time is dropped if the machine is asleep or the scheduler is down when that time passes. `internal/scheduler/plan.go` (`DispatchWithLimit`, `case now.Sub(run.DueAt) > time.Hour`) expires every queued run more than one hour overdue, and `docs/design.md` documents it. A recurring job in the same situation gets one catch-up run (decision-5 §2). "Run this Thursday at 9" must survive a laptop that wakes at 10:01. decision-7 §4 settles the rule; this task implements it for every job. One-time jobs (NOON-119) build on it.

Outcome:

```console
$ noon run report --at "2026-12-24 09:00"
Queued report as run 12 · due Thu 09:00 (in 3d)
# laptop asleep until Thu 13:30; on wake the scheduler starts run 12 (today: status expired)

$ noon run report --at "2026-12-24 09:00" --expire-after 2h
Queued report as run 13 · due Thu 09:00 (in 3d) · expires Thu 11:00
# on wake at 13:30 run 13 is recorded as expired
```

Settled contract (decision-7 §4):
- Every queued run gets its expiry rule when it is queued. The rule never changes afterwards, including when the job's `missed` setting later changes.
- Future-dated requests are those made with `in` or `at`: `noon run NAME --in/--at`, `noon add NAME --in/--at` (config and `--temporary`), MCP `run_job` with `in`/`at`, and `POST /v1/…` run requests with `in`/`at`.
  - Job `missed: run_once` (the default): the run never expires. It starts once when the scheduler is next able to start it, however late, with trigger `queued` as today.
  - Job `missed: skip`: unchanged, `expired` when more than one hour overdue.
- `--expire-after DURATION` (CLI `run` and `add`; MCP and HTTP field `expire_after`) overrides both: the run is `expired` once it is more than DURATION overdue. It is valid only with `in`/`at`, uses `schedule.ParseDuration`, and must be at least 1m. Otherwise it is a usage error (CLI exit 2, HTTP 400, MCP tool failure).
- Due-now requests are unchanged: `--detach`, MCP/HTTP requests without `in`/`at`, webhooks, Git and agent triggers, shell entry, scheduled occurrences, and temporary-schedule occurrences still expire when more than one hour overdue.
- Runs already queued before the migration keep the one-hour rule.
- Nothing else about dispatch changes. Cancellation still takes precedence over expiry; an overdue run of an inactive, removed, ended, paused, or unapproved job is still cancelled; concurrency, project exclusivity, `overlap`, the `requests: each` cap of 20, and "an already-due queued run suppresses a scheduled occurrence" all still apply. The `expired` status and its error text stay the same.
- Visibility: run objects (`run --json` queue result, `history --json`, `logs --json` run, MCP `get_run`/`run_job`, HTTP run responses) gain `expires_at` (RFC 3339, project timezone like other run times) exactly when the run has a finite expiry, and omit it when the run never expires. Human queue output appends ` · expires DAY HH:MM` only when `--expire-after` was given.

Implementation guidance (not binding where the contract above is met):
- Store: an append-only migration (next `PRAGMA user_version`; never edit an earlier one) adds a nullable column on `runs` that can express three cases: legacy/default one-hour rule, never, and an explicit instant. Write it in `QueueRun` (`internal/store/queue.go`), read it into `store.ScheduledRun` for the scheduler snapshot (`internal/store/scheduler.go`).
- Planner: `scheduler.Run` (`internal/scheduler/plan.go`) carries the expiry; `DispatchWithLimit` replaces the fixed `time.Hour` comparison with it. `plannerRuns` in `internal/scheduler/serve.go` maps it. Keep the planner pure.
- App: `app.QueueRun` (`internal/app/queue.go`) resolves the rule from the queue mode, the job's `Missed`, and the optional duration, so CLI, MCP, and HTTP share it (decision-4 §5). `app.QueueDueAt` already tells `in`/`at` from `detach`.
- Adapters: `internal/cli/root.go` (flag on `run` and `add`), `internal/cli/queue.go`/`run.go`/`manage.go`, `internal/mcp/server.go` (`expire_after` argument and schema text), `internal/httpapi/api.go` (`expire_after` beside `in`/`at`).

Scope: migration and store read/write, planner expiry, app rule, CLI/MCP/HTTP flag and field, run JSON field, docs: `docs/design.md` (the "A queued run more than one hour overdue expires" bullet, the state schema version list, run fields), `docs/cli.md` (queue flag table, run JSON), `docs/agents.md` (`run_job`, `get_run` fields), `docs/webhooks.md` or `docs/cli.md` remote API section if it lists run request fields, `docs/configuration.md` (`missed` row: now also governs future-dated queued runs), `internal/skill/SKILL.md` if it describes expiry.

Tests (critical only; name the failure each prevents):
- `internal/scheduler` planner table (extend `TestPlanDispatch`): a never-expiring run 3h overdue starts; an explicit expiry starts just before and expires just after its instant; a default run 61m overdue still expires; cancellation still wins over expiry. Prevents silently dropping or silently resurrecting work.
- `internal/scheduler` serve test with the fake clock and a real store: a run queued with `at`, then a scheduler that first ticks three hours after the due time, starts it exactly once. Prevents the laptop-asleep regression.
- `internal/store`: migrating an existing database leaves an already-queued run on the one-hour rule.
- `internal/app` or `internal/cli`: the rule resolution (run_once, skip, expire-after, due-now, invalid combinations).
- Extend existing MCP and HTTP tests for the new field; do not add new test files for it.

Non-goals: one-time jobs or any `noon add --once` flag (NOON-119); changing pause to hold queued runs; retries; changing the catch-up rules for scheduled occurrences; expiry for runs created by schedules or temporary schedules; a configurable default expiry; hooks for `expired` runs; job time windows (NOON-77).

Dependencies: none. Follows decision-7 §4 and decision-5 §2.

Modified-file contract: the files list plus this task record. Justify other paths in Implementation Notes before changing them.

## Acceptance criteria

- [x] After `task cli:build`, with HOME, XDG_CONFIG_HOME, XDG_STATE_HOME, and NOON_STATE_DIR under one `mktemp -d` (see docs/development.md#worktrees-and-backlog) and a temp Git repo whose `.git/noon.yaml` defines `a` (`run: ["true"]`) and `b` (`run: ["true"]`, `missed: skip`), after `bin/noon enable`: `bin/noon run a --in 1h --json` exits 0 and `.run` has no `expires_at`; `bin/noon run b --in 1h --json` exits 0 and `.run.expires_at` is exactly one hour after `.run.due_at`; `bin/noon run a --in 1h --expire-after 30m --json` exits 0 and `.run.expires_at` is exactly 30 minutes after `.run.due_at`; the same command with a different `--in` and without `--json` prints a line containing `expires`; `bin/noon run a --detach --json` exits 0 and `.run.expires_at` is exactly one hour after `.run.due_at`; `bin/noon history a --json` reports the same `expires_at` presence for each of those runs.
  Evidence: task cli:build + isolated temp Git repo & state dir: run a --in 1h omitted expires_at; run b --in 1h (missed: skip) set expires_at=due_at+1h; run a --in 1h --expire-after 30m set expires_at=due_at+30m; human output printed '· expires'; run a --detach set expires_at=due_at+1h; history a --json matched expires_at presence for all runs.

- [x] In the same environment each exits 2 and queues nothing: `bin/noon run a --detach --expire-after 30m`; `bin/noon run a --expire-after 30m`; `bin/noon run a --in 1h --expire-after 30s`; `bin/noon run a --in 1h --expire-after soon`; `bin/noon add c --expire-after 30m --sh true`.
  Evidence: In the same isolated environment all 5 invalid invocations exited 2 and queued nothing (history count unchanged: 4 -> 4).

- [x] `task cli:test PKG=./internal/scheduler -- -count=1` exits 0 and covers, in the pure planner: a never-expiring queued run 3h overdue is started; a run with an explicit expiry is started just before that instant and expired just after it; a default run 61m overdue is expired as before; a run of an inactive job is cancelled, not expired or started. And with the fake clock and a real store: a run queued with `at` whose scheduler first ticks three hours after the due time starts exactly once with trigger `queued`.
  Evidence: task cli:test PKG=./internal/scheduler -- -count=1 exited 0 (3.186s), passing TestPlanDispatch expiry/cancel cases and TestServeFutureQueuedRunSurvivesDowntime.

- [x] `task cli:test PKG=./internal/store -- -count=1` exits 0 and covers migrating an existing database in which a queued run already exists: it keeps the one-hour rule. `task cli:test PKG=./internal/mcp -- -count=1` and `task cli:test PKG=./internal/httpapi -- -count=1` exit 0 and cover `expire_after` accepted with `in` or `at` and refused without them.
  Evidence: task cli:test PKG=./internal/store, ./internal/mcp, and ./internal/httpapi -- -count=1 all exited 0, covering v21->v22 migration legacy 1h rule and MCP/HTTP expire_after acceptance/refusal.

- [x] `docs/design.md`, `docs/cli.md`, `docs/agents.md`, and `docs/configuration.md` describe the new rule and no longer state that every queued run expires after one hour; `bin/noon run --help` documents `--expire-after`. `task ci` exits 0.
  Evidence: docs/design.md, docs/cli.md, docs/agents.md, and docs/configuration.md updated to describe the new expiry rule; bin/noon run --help documents --expire-after; task ci exited 0 on rebased commit fd768a3.

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci exited 0 on final commit fd768a3 (security, cli:check, check, race, cli:build, smoke all passed).
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: Implementation Notes record AC#1-AC#5 evidence naming each command and result.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: All modified files are in the contract except internal/app/manage.go, justified in Implementation Notes for temporary job --expire-after.
- [x] No test was deleted, skipped, or weakened
  Evidence: No test was deleted, skipped, or weakened; only additive tests were added.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: docs/design.md, docs/cli.md, docs/agents.md, docs/configuration.md, and bin/noon run --help match the implemented contract.

## Notes

Commit: 0b20c37 (branch noon-117-future-queued-runs).

Modified-file contract deviation:
- internal/app/manage.go: added optional variadic expireAfter parameter to AddTemporaryJob so 'noon add NAME --temporary --in/--at --expire-after DURATION' honors --expire-after instead of silently dropping it.

Verification evidence:
- AC#1: task cli:build + isolated temp repo & state dir: 'bin/noon run a --in 1h --json' exited 0 with no expires_at; 'bin/noon run b --in 1h --json' exited 0 with expires_at exactly +1h after due_at; 'bin/noon run a --in 1h --expire-after 30m --json' exited 0 with expires_at exactly +30m after due_at; 'bin/noon run a --in 2h --expire-after 30m' printed 'Queued a as run 4 · due Mon 11:01 (in 1h) · expires Mon 11:31'; 'bin/noon run a --detach --json' exited 0 with expires_at exactly +1h after due_at; 'bin/noon history a --json' matched expires_at presence for all runs.
- AC#2: In the same isolated environment, all 5 invalid commands ('run a --detach --expire-after 30m', 'run a --expire-after 30m', 'run a --in 1h --expire-after 30s', 'run a --in 1h --expire-after soon', 'add c --expire-after 30m --sh true') exited 2 and queued 0 runs (runs_before=4, runs_after=4).
- AC#3: 'task cli:test PKG=./internal/scheduler -- -count=1' exited 0 (3.186s), covering TestPlanDispatch (never-expiring 3h overdue starts, explicit expiry boundary starts/expires, default 61m overdue expires, inactive job cancelled before expiry) and TestServeFutureQueuedRunSurvivesDowntime (fake clock + real store: run queued with at starts once with trigger queued when scheduler first ticks 3h after due time).
- AC#4: 'task cli:test PKG=./internal/store -- -count=1' exited 0 (4.271s, TestRunExpiryMigrationKeepsLegacyOneHourRule), 'task cli:test PKG=./internal/mcp -- -count=1' exited 0 (6.616s, expire_after with in/at and refused without), 'task cli:test PKG=./internal/httpapi -- -count=1' exited 0 (0.645s, TestAPIRunExpireAfter).
- AC#5 (partial - blocked on Go toolchain): Updated docs/design.md, docs/cli.md, docs/agents.md, docs/configuration.md; 'bin/noon run --help' documents --expire-after; 'task cli:check', 'task race', 'task smoke', and 'betterleaks' all exited 0. 'task ci' failed only in 'task security' -> 'govulncheck ./...' (exit 3) due to 6 pre-existing Go 1.27.4 stdlib CVEs fixed in go1.27.5 (GO-2026-7052, GO-2026-7051, GO-2026-7049, GO-2026-7039, GO-2026-7038, GO-2026-7037); mise.toml on main pins go = 1.27.4 (outside NOON-117 file contract).

Self-review pass: checked edge cases (empty --expire-after, coalesce vs future-dated dueAt mutation inside store.QueueRun tx, legacy v21->v22 migration NULL semantics, temporary job --expire-after forwarding, human output showing expires only when --expire-after given). No defects remaining.

Rebased onto main (dcbfe9f, Go 1.27.5) -> commit fd768a3.
- AC#5: Updated docs/design.md, docs/cli.md, docs/agents.md, docs/configuration.md; 'bin/noon run --help' documents --expire-after; 'task ci' exited 0 on commit fd768a3 (betterleaks 0 leaks, govulncheck 0 vulnerabilities, gofmt/vet/staticcheck/git-cliff clean, go test -race ./... all packages ok, scripts/smoke.sh ok).
