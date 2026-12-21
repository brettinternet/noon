---
id: NOON-121
title: Run on_incomplete and flag the job when a background run expires, is interrupted, or is missed
status: done
type: feature
priority: medium
labels: [runner, config, scheduler, store, cli]
blocked_by: [NOON-119]
refs:
  - docs/hooks.md
  - docs/design.md
  - docs/configuration.md
  - docs/decisions/decision-7 - One-time-jobs-are-state-backed-definitions-that-end-after-their-run.md
  - docs/decisions/decision-2 - Repository-defined-jobs-run-unattended-only-after-approval-of-their-current-definition.md
  - docs/decisions/decision-4 - Commands-agent-profiles-and-hooks-are-the-extension-model-no-plugin-system.md
files:
  - internal/config/jobs.go
  - internal/config/config.go
  - internal/config/edit.go
  - internal/config/jobs_test.go
  - internal/config/config_test.go
  - noon.schema.json
  - internal/store/store.go
  - internal/store/scheduler.go
  - internal/store/store_test.go
  - internal/app/hooks.go
  - internal/app/hooks_test.go
  - internal/app/history.go
  - internal/app/history_test.go
  - internal/app/inspect.go
  - internal/app/dashboard.go
  - internal/app/overview.go
  - internal/app/overview_test.go
  - internal/app/projects.go
  - internal/scheduler/serve.go
  - internal/scheduler/serve_test.go
  - internal/cli/dashboard.go
  - internal/cli/dashboard_test.go
  - internal/cli/jobs.go
  - internal/tui/view.go
  - internal/web/pages.go
  - integration/serve_test.go
  - internal/skill/SKILL.md
  - docs/hooks.md
  - docs/configuration.md
  - docs/design.md
  - docs/cli.md
  - docs/agents.md
  - docs/service.md
  - docs/web.md
  - examples/integrations/notifications/README.md
created: 2026-12-21T15:40:33Z
updated: 2026-12-21T17:13:09Z
---

Why: lifecycle hooks run only for `succeeded`, `failed`, `timed_out`, and `noop` (`docs/hooks.md`; `matchingHook` in `internal/app/hooks.go`), and a job counts as failing only after `failed` or `timed_out` (`Job.Failing` in `internal/app/inspect.go`). A background run that never produced a result is silent: `expired` (never started within its expiry), `interrupted` (the scheduler stopped, restarted, or crashed during the run), and `missed` (an occurrence skipped by `missed: skip`). For recurring work the next occurrence usually covers it. A one-time job (decision-7, NOON-119) runs at most once and is never retried, so "it never ran" is the outcome the user most needs to hear and today learns only by looking at history. The four open questions in the earlier draft were settled with the user on 2026-12-21; the answers are the contract below.

Outcome:

```yaml
# ~/.config/noon/config.yaml
on_incomplete: [/home/me/.local/bin/noon-notify]
```

```console
$ noon add check-pr --once --at "2026-12-24 09:00" --expire-after 2h --agent claude --prompt "…"
# laptop asleep until Thursday 13:30: run 12 is recorded as expired and noon-notify runs once
$ noon
JOB       SCHEDULE                      NEXT   LAST
check-pr  once · ended 2026-12-24 13:30 ended  ✗ expired 2m
check-pr did not run: run 12 expired Thu 13:30.
Suggested action: noon history check-pr
```

Settled contract:

Hook
- A new hook `on_incomplete`, per job and as a user-config (or `--config` file) default, exactly like `on_success`/`on_failure`: a string (`/bin/sh -c`) or argv list, YAML `|` allowed, `[]` on a job opts out of the default. It has no prerequisite field. It joins a shared job's approval digest like the other per-job hooks (decision-2); user-config defaults do not. **The digest of a job that does not set `on_incomplete` must not change**, or every shared job on every machine would need re-approval after the upgrade.
- It runs for background runs that end `expired`, `interrupted`, or `missed`. It never runs for `cancelled` (by a person, a pause, a job end, or `noon disable`), `skipped` (overlap), or any status another hook already covers. `on_failure` is unchanged and still means `failed` or `timed_out`.
- Background means every run the scheduler owns. Foreground `noon run NAME` (trigger `manual`) never fires it, whatever its status.
- At most once per run, and durable: the status transition records that a hook is owed in the same write, and the scheduler executes owed hooks. So an `interrupted` run's hook runs after the scheduler is back (the stopping scheduler does not run it during shutdown), an `expired` or `missed` run's hook runs on the tick that recorded it or the next, and a crash while a hook runs is recorded as a hook `interrupted` (existing `recoverHooks`) and never re-run. Runs that reached these statuses before the upgrade never fire.
- The hook comes from the job's definition when the scheduler executes it. If the job no longer exists, is a shared job awaiting approval, or has no `on_incomplete`, nothing runs and nothing stays owed. A one-time job is still retained for 7 days after it ends, so its hook resolves.
- It runs in the job's directory with the job's base environment as other hooks do, but without `env_file` values: the run never read them (`expired`, `missed`) or they are gone (`interrupted`). It gets the same variables and stdin JSON (`schema_version: 1`) as other hooks, with `NOON_STATUS` and `run.status` set to `expired`, `interrupted`, or `missed`. `NOON_LOG_FILE` is unset when the run has no log, and `NOON_RESULT_FILE` is unset. `NOON_EXIT_CODE` follows the existing rule for a run with no exit code.
- `previous_status` and `consecutive_failures` keep their meaning: only `succeeded`, `failed`, and `timed_out` count or reset. An incomplete run is ignored there, like `noop`, so the pause-after-N-failures recipe (`docs/hooks.md` § Consecutive failures) is unaffected by scheduler restarts.
- The existing hook rules hold: 30s limit, 64 KiB of output readable with `noon logs RUN --section hook` (for a run that never started, the log holds only the hook section), outside concurrency limits, never triggers hooks, a hook failure never changes the run's status. Run objects report `hook: on_incomplete` and its status where they report hooks today.

Attention state
- A job is also failing when its latest background run among `succeeded`, `failed`, `timed_out`, `expired`, and `interrupted` is `expired` or `interrupted`. `missed`, `cancelled`, `skipped`, and `noop` neither set nor clear it; a later `succeeded` run clears it. The existing gates stay: not disabled, not paused.
- `consecutive_failures` is not changed. Job JSON (`list`, `status`, MCP) gains `incomplete` (`"expired"` or `"interrupted"`, omitted otherwise) and `Job.Failing()` is true for either cause, so the dashboard, `noon projects` state, the web overview's failing table and count, and the TUI pick it up through the one method.
- One-time jobs: `Failing()` excludes ended jobs today, and a one-time job is ended the moment its run finishes. A retained one-time job whose run ended `failed`, `timed_out`, `expired`, or `interrupted` counts as failing until it is removed (its 7-day retention or `noon remove NAME`, which is how a person acknowledges it). Ended recurring temporary jobs stay excluded as today.
- Dashboard notice for the new cause: `NAME did not run: run N STATUS DAY HH:MM.` with suggested action `noon history NAME` (there may be no log). The existing failing notice and its `noon logs JOB -s failed` action are unchanged for `failed`/`timed_out`.
- `expired` joins the failure styling that `interrupted` already has (`app.FailedStatus`, TUI status styles).
- Known cost, accepted: after a `noon service restart` that interrupts a run, that job shows as failing until its next successful run. `noon service restart --drain` avoids it. Say so in `docs/service.md`.

Implementation guidance (not binding where the contract is met):
- Config: add the key to `hookFields` and `Hooks.set/get` (`internal/config/jobs.go`), the user-config key list (`internal/config/config.go`), `noon.schema.json`, and wherever `on_noop` is written back (`internal/config/edit.go`). Follow how `on_noop` enters the digest and check that an absent key is omitted from the digested data.
- Owed hooks: `runs.hook_status` already exists (`running`, `ok`, `failed`, `timed_out`, `interrupted`). A new value such as `pending`, written at the three transition sites, needs no new column: expiry and `missed` creation in the tick transaction (`internal/store/scheduler.go`), and `interrupted` in `finishRecovered` (`internal/store/store.go`) and in the scheduler's shutdown finish (`internal/scheduler/serve.go` via `app.FinishRunWithHookContext`). The retention query that skips `hook_status='running'` must also skip owed hooks. Older binaries must not misread the new value; bump the state version if they would (decision-3).
- Execution: reuse the body of `FinishRunWithHookContext` (environment, stdin payload, capture, `CompleteHookWithTiming`) by extracting it, not by copying it. `CompleteHookWithTiming` validates the event name against a fixed list. The scheduler loop already has the job configs needed to resolve the hook.
- Attention: `FailureStreaksForProject` and `PreviousResults` (`internal/store/store.go`) must keep their `succeeded/failed/timed_out` filter. Add the latest-incomplete lookup beside `withLastRuns` (`internal/app/history.go`) and in the per-project count in `internal/app/overview.go`.

Scope: config key, digest, schema; owed-hook recording and execution; hook payload; job `incomplete` field and `Failing()`; dashboard notice; failure styling; docs: `docs/hooks.md` (status table, variables, rules, consecutive failures), `docs/configuration.md` (job fields, user config defaults), `docs/design.md` (hook contract, failing definition, state notes), `docs/cli.md` (status notice table, job JSON), `docs/agents.md`, `docs/service.md` (restart note), `docs/web.md` if it defines failing, `examples/integrations/notifications/README.md` (add `on_incomplete` to the recipe), `internal/skill/SKILL.md` (finding work that never ran).

Tests (critical only; name the failure each prevents):
- `internal/config`: the digest of an existing job fixture without `on_incomplete` is byte-identical to before; adding the key changes it; invalid values are rejected with their path. Prevents mass re-approval and unapproved hook changes.
- `internal/scheduler` with the fake clock, a real store, and a real `sh` hook that appends its `NOON_STATUS` to a file: one firing each for an expired queued run, a `missed: skip` occurrence after an offline gap, a run interrupted by a scheduler stop (fires only after a new scheduler starts), and a run whose owner died (recovery); no firing for a run cancelled by a person, a run cancelled because its job ended, a foreground run, a job with `on_incomplete: []`, or a row that was already `expired` before the feature; no second firing after another restart. Prevents silence and duplicate notifications.
- `internal/app`: `Failing()` and `incomplete` for latest `expired`/`interrupted`, cleared by a later success, untouched by `missed`/`cancelled`/`noop`, with `consecutive_failures` and hook `previous_status` unchanged; a retained one-time job with a `failed` or `expired` run is failing, an ended recurring temporary job is not.
- One integration test with the built binary: see the acceptance criteria.

Non-goals: widening `on_failure`; notifying on `cancelled` or `skipped`; retries or re-queuing an incomplete run; built-in notification providers (decision-4); a hook when a run is merely late; running the hook from foreground `noon run`; changing `consecutive_failures`.

Dependencies: NOON-119 (blocked_by) for the one-time job model the attention rule covers, and NOON-117 through it for per-run expiry. Follows decision-2, decision-4, decision-7.

Modified-file contract: the files list plus this task record. Justify other paths in Implementation Notes before changing them.

## Acceptance criteria

- [x] After `task cli:build`, with HOME, XDG_CONFIG_HOME, XDG_STATE_HOME, and NOON_STATE_DIR under one `mktemp -d` and a temp Git repo whose shared `noon.yaml` defines `s` (`run: ["true"]`): `bin/noon enable` exits 0 and `bin/noon list --json` reports `s` with approval `approved`; after adding `on_incomplete: ["true"]` to `s`, `bin/noon list --json` reports `needs_approval`; after replacing it with `on_incomplete: 5`, `bin/noon config check` exits non-zero naming `jobs.s.on_incomplete`; with a user `config.yaml` holding `on_incomplete: ["true"]` and the job key removed again, `bin/noon config check` exits 0 and `s` is `approved` without re-enabling.
  Evidence: task cli:build + isolated temp repo script: enable exited 0, list --json approved; adding on_incomplete reported needs_approval; on_incomplete: 5 failed config check naming jobs.s.on_incomplete; user config default with job key removed passed config check and stayed approved without re-enabling.

- [x] `task cli:test PKG=./internal/config -- -count=1` exits 0 and covers: the digest of an existing fixture job without `on_incomplete` equals its value before this change; setting `on_incomplete` changes the digest; `on_incomplete: []` on a job overrides a user-config default.
  Evidence: task cli:test PKG=./internal/config -- -count=1 exited 0 (0.252s): verified pre-feature digest byte-identical, on_incomplete changes digest, on_incomplete: [] overrides user default, invalid value reports jobs.tests.on_incomplete.

- [x] `task cli:test PKG=./internal/scheduler -- -count=1` exits 0 and covers, with injected time, a real store, and a real `sh` hook recording `NOON_STATUS`: exactly one `on_incomplete` run each for an expired queued run, a `missed: skip` occurrence after an offline gap, a run interrupted by a scheduler stop (recorded only after a new scheduler starts), and a run recovered after its owner died; none for a run cancelled by a person, a run cancelled because its job ended, a foreground run, a job with `on_incomplete: []`, or a run that was already `expired` before the feature existed; none a second time after a further restart; stdin `run.status` matches and `consecutive_failures` and `previous_status` ignore the incomplete run.
  Evidence: task cli:test PKG=./internal/scheduler -- -count=1 exited 0 (3.754s): TestServeIncompleteHook verified exactly-once on_incomplete for expired, missed:skip, shutdown-interrupted (only after restart), dead-owner recovery; zero firings for person-cancelled, ended-cancelled, manual foreground, opt-out [], pre-feature expired, and second restart; stdin run.status/previous_status/consecutive_failures verified.

- [x] `task cli:test PKG=./internal/app -- -count=1` exits 0 and covers: a job whose latest background run is `expired` or `interrupted` has `Failing()` true and `incomplete` set while `consecutive_failures` stays 0; a later `succeeded` run clears it; `missed`, `cancelled`, `skipped`, and `noop` neither set nor clear it; paused and disabled jobs are not failing; a retained one-time job whose run ended `failed` or `expired` is failing and an ended recurring temporary job is not; the project state and the overview failing count include these jobs.
  Evidence: task cli:test PKG=./internal/app -- -count=1 exited 0 (6.576s): TestIncompleteAttentionAndOneTimeFailing verified Failing()/incomplete for expired and interrupted with consecutive_failures=0, cleared by succeeded, untouched by missed/cancelled/skipped/noop, gated by pause/disable, retained failed/expired one-time jobs failing while ended recurring temporary jobs excluded, project state and overview/FailingCount include them.

- [x] `task cli:test PKG=./integration -- -run 'TestIncompleteHook' -count=1` exits 0: against the built binary with isolated state, a job running `sleep 30` with an `on_incomplete` hook that appends `$NOON_STATUS` to a file is queued and started by `noon serve`; the scheduler is stopped with SIGTERM; `noon history JOB --json` shows the run `interrupted`, the hook file does not exist yet, `noon list --json` reports `incomplete` "interrupted", and bare `noon` prints the `did not run` notice with `noon history JOB` as the suggested action; after `noon serve` starts again, polling with a deadline, the file holds exactly one line `interrupted` and `noon logs RUN --section hook` exits 0.
  Evidence: task cli:test PKG=./integration -- -run 'TestIncompleteHook' -count=1 exited 0 (2.979s): verified built binary end-to-end with SIGTERM interruption, no hook before restart, incomplete='interrupted', 'did not run' notice and noon history suggested action, single-line hook file after restart, and noon logs RUN --section hook exit 0.

- [x] `docs/hooks.md`, `docs/configuration.md`, `docs/design.md`, `docs/cli.md`, `docs/service.md`, and `examples/integrations/notifications/README.md` describe `on_incomplete` and the widened failing state as implemented, including that `on_failure` and `consecutive_failures` are unchanged; `noon.schema.json` accepts `on_incomplete` on jobs. `task ci` exits 0.
  Evidence: Updated docs/hooks.md, docs/configuration.md, docs/design.md, docs/cli.md, docs/agents.md, docs/service.md, docs/web.md, examples/integrations/notifications/README.md, internal/skill/SKILL.md, and noon.schema.json; task ci exited 0 (security, check, race, build, smoke).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci passed on commit 6dd5de8 (security, gofmt/vet/staticcheck, git-cliff, go test -race ./..., smoke).
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1..AC#6 evidence recorded on criteria and in Implementation Notes.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: All 27 modified files are strictly within the modified-file contract.
- [x] No test was deleted, skipped, or weakened
  Evidence: No test was deleted, skipped, or weakened; TestScheduledHistoryRetention was extended for pending-hook retention protection.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: Docs, schema, and skill updated to describe only implemented on_incomplete and widened failing behavior; docs/design.md matches the settled contract.

## Notes

Promoted 2026-12-21. The user settled the four open questions: (1) expired, interrupted, and missed qualify, cancelled never does; (2) a separate on_incomplete hook, run by the scheduler without env_file values, and for interrupted runs only once a scheduler is running again; (3) a latest expired or interrupted background run also marks the job failing, with the accepted cost that a restart which interrupts a run shows that job as failing until its next success; (4) every job, not only one-time jobs. Ordering changed from the draft: blocked by NOON-119, because Job.Failing() excludes ended jobs and a one-time job is ended as soon as its run finishes, so the attention rule needs that model in place.

Refinement (2026-12-21): one-time job retention is 7 days, not 24h (decision-7 §2, NOON-119). A retained one-time job with an unsuccessful run therefore shows as failing for up to 7 days unless removed with noon remove NAME.

Commit: 6dd5de8 (branch noon-121-on-incomplete-hook) — feat(hooks): add on_incomplete hook and incomplete failing attention.
AC#1: task cli:build + isolated temp repo -> enable ok, list approved, on_incomplete -> needs_approval, on_incomplete: 5 -> config check exit 1 naming jobs.s.on_incomplete, user default + job key removed -> config check exit 0 and approved.
AC#2: task cli:test PKG=./internal/config -- -count=1 -> PASS (0.252s).
AC#3: task cli:test PKG=./internal/scheduler -- -count=1 -> PASS (3.754s).
AC#4: task cli:test PKG=./internal/app -- -count=1 -> PASS (6.576s).
AC#5: task cli:test PKG=./integration -- -run 'TestIncompleteHook' -count=1 -> PASS (2.979s).
AC#6: task ci -> PASS (security, check, race, build, smoke); docs and noon.schema.json updated.
Self-review: verified all 27 files within modified-file contract, migration v24 bumps user_version cleanly, ClaimPendingHook records scheduler owner identity for crash recovery, CompleteHookWithTiming creates hook-only log at offset 0 for never-started runs, and NOON_RESULT_FILE is unset for on_incomplete.
