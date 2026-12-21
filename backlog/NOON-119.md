---
id: NOON-119
title: Add one-time jobs with noon add --once
status: done
type: feature
priority: high
labels: [scheduler, store, cli, tui, mcp]
blocked_by: [NOON-117]
refs:
  - docs/design.md
  - docs/cli.md
  - docs/agents.md
  - docs/hooks.md
  - docs/decisions/decision-7 - One-time-jobs-are-state-backed-definitions-that-end-after-their-run.md
  - docs/decisions/decision-2 - Repository-defined-jobs-run-unattended-only-after-approval-of-their-current-definition.md
  - docs/decisions/decision-3 - Runtime-state-lives-per-user-in-SQLite-not-in-the-repository.md
  - docs/decisions/decision-5 - Job-semantics-follow-cron-and-launchd-expectations.md
  - docs/decisions/decision-6 - An-optional-web-viewer-is-an-authenticated-adapter-on-the-scheduler-listener.md
files:
  - internal/store/store.go
  - internal/store/temporary.go
  - internal/store/queue.go
  - internal/store/cancel.go
  - internal/store/approval.go
  - internal/store/scheduler.go
  - internal/store/store_test.go
  - internal/config/jobs.go
  - internal/app/manage.go
  - internal/app/inspect.go
  - internal/app/scheduler.go
  - internal/app/queue.go
  - internal/app/explain.go
  - internal/app/dashboard.go
  - internal/app/overview.go
  - internal/app/actions.go
  - internal/scheduler/plan.go
  - internal/scheduler/plan_test.go
  - internal/scheduler/serve.go
  - internal/scheduler/serve_test.go
  - internal/cli/root.go
  - internal/cli/manage.go
  - internal/cli/manage_test.go
  - internal/cli/jobs.go
  - internal/cli/run.go
  - internal/cli/queue.go
  - internal/cli/cancel.go
  - internal/cli/dashboard.go
  - internal/tui/view.go
  - internal/tui/tui_test.go
  - internal/web/pages.go
  - internal/web/templates/project.html
  - internal/web/web_test.go
  - internal/mcp/server.go
  - internal/mcp/server_test.go
  - internal/skill/SKILL.md
  - integration/serve_test.go
  - README.md
  - docs/cli.md
  - docs/configuration.md
  - docs/agents.md
  - docs/design.md
  - docs/web.md
  - docs/hooks.md
  - internal/tui/tui.go
  - internal/web/templates/run.html
created: 2026-12-21T15:40:32Z
updated: 2026-12-21T16:44:38Z
---

Why: people and agents want to hand Noon a task for later and walk away: "on Thursday, check this", then close the agent session. Noon's scheduler is the durable part, but the only shape for it today is a temporary job (a definition with a clock lifetime) plus a separately queued run, and it reads badly. Measured on 2026-12-21: creation needs two times (`--at` and `--for`/`--until`); anything more than 7 days out is refused; `noon list` shows `manual · temporary …` with NEXT `-`; `noon next` prints `No upcoming runs.`; `noon projects` shows NEXT `-`; and pausing the job cancels its run. decision-7 settles the model: a one-time job is a state-backed job whose end is its run, not a clock time. Read decision-7 in full before starting; this task implements §1, §2, §3, §5, §7, §8, and §9.

Outcome:

```console
$ noon add check-pr --once --at "2026-12-24 09:00" --agent claude --prompt "Check PR 42 CI on branch fix/login; fix failures and push"
Added one-time job check-pr · runs Thu 09:00 (in 3d)
$ noon list
JOB       SCHEDULE            NEXT               LAST   COMMAND
tests     every day at 02:00  Tue 02:00 (in 17h) ✓ 6h   go test ./...
check-pr  once                Thu 09:00 (in 3d)  never  claude: Check PR 42 CI on branch fix/login; …
$ noon next
Tue 2026-12-22 02:00  tests
Wed 2026-12-23 02:00  tests
Thu 2026-12-24 02:00  tests
Thu 2026-12-24 09:00  check-pr
# Thursday, after the run:
$ noon list
check-pr  once · ended 2026-12-24 09:06  ended  ✓ 2m  claude: Check PR 42 CI on branch fix/login; …
$ noon logs check-pr        # result; the definition disappears 7 days after it ended, history stays
```

Settled contract:

Creation
- `noon add NAME --once` with exactly one of `--in DURATION` or `--at TIME`, plus the existing add action flags (argv after `--`, `--sh`, `--agent`, `--prompt`, `--prompt-file`, `--description`, `--timeout`), optional `--key K`, and optional `--expire-after DURATION` (NOON-117). `--user` targets the user project. `--config FILE` behaves as it does for `--temporary`.
- Usage errors (exit 2): `--once` with a SCHEDULE argument, `--temporary`, `--shared`, `--for`, or `--until`; `--once` without `--in`/`--at`; both `--in` and `--at`; a run time more than 365 days away. `--key` is now valid with `--temporary` or `--once`.
- It writes no config file. It is private (`shared` false, approval `not_required`), creation enables the project, and `requested_by` is `cli`. Name ownership, keyed duplicates (`created` false, `reason` `duplicate`), `exists` collisions, replacement of an ended retained name, and "a hand-added config job with the same name wins and deletes it" are exactly the temporary-job rules (`docs/design.md` § Temporary jobs).
- The definition and its queued run are created atomically: there is never an active one-time job without its run, including after a crash between the two writes and under 10 concurrent creations of one name.
- Creation works with the scheduler offline and says so, as queued runs do today.
- Human output: `Added one-time job NAME · runs DAY HH:MM (in …)`, or `Already added one-time job …` for a keyed duplicate. JSON is the temporary-job creation shape: `{schema_version:1, job:<list job>, created, reason?, scheduler}`.

Lifetime
- The job ends when its one run reaches any terminal status (`succeeded`, `noop`, `failed`, `timed_out`, `cancelled`, `interrupted`, `expired`). `ended_at` is that run's finish time. It is then retained for 7 days and purged: a new fixed constant for one-time jobs, not configurable. Recurring temporary jobs keep the 24h `store.TemporaryJobGrace`. The longer window exists because the TUI and web viewer reach a run only through its job row, and the person who asked for the task on Monday may not look until days after it ran. History and logs follow normal retention and stay readable by name after removal.
- At most once: no retry on any outcome. To run it again, add it again.
- There is no `until` and no 7-day limit. The only clock bound is the optional `--expire-after`, which belongs to the run.
- `noon cancel NAME` ends it and cancels the run. `noon cancel RUN_ID` of its run also ends it, because the run was its only occurrence. `noon remove NAME` deletes it at once. `noon disable` cancels the run, which ends it.
- Pause holds it (decision-7 §5): pausing a one-time job, by name or with `--all`, from the CLI or the web viewer, does not cancel its queued run. While paused the run does not start; when the pause ends it starts if it is due and has not expired. NEXT shows the normal pause text. A running run is unaffected, as today.
- Foreground `noon run NAME` works while the definition is retained and does not consume or end the job. `noon run NAME --detach/--in/--at` and MCP/HTTP queue requests are refused while it is pending (usage error: a one-time job has exactly one run; remove and add it again) and refused with `ended` afterwards. `noon run NAME --schedule` is refused as for temporary jobs.
- Missed time: with NOON-117 in place the run never expires unless `--expire-after` is set, so a scheduler that was offline at the due time starts it once when it returns.

Visibility (decision-7 §7)
- List JSON and MCP `list_jobs`: `source` stays `"temporary"` (it names where the definition lives) with the existing `temporary` object; add `once: {at, run_id, expires_at?}`. `schedule` is null, `until` is absent, `next_at` is `once.at` while the run is queued and the job is not paused, and `temporary.removes_at` is present only once the job has ended. Existing fields for recurring temporary jobs are unchanged.
- Human `noon list` and bare `noon`: SCHEDULE `once`, or `once · ended YYYY-MM-DD HH:MM` after it ends; NEXT is the run time, or `ended`. LAST is `never` until the run has started: a queued run is not a result (today it renders `✗ queued · —`; fix that for every job, not only one-time jobs).
- NEXT for any job 7 or more days away shows the date (`2027-02-05 09:00 (in 46d)`) and relative hints of 48h or more use days, so a time months out is not mistaken for this week.
- `noon next` (no names and `noon next NAME`) includes a pending one-time job's single occurrence. Its help and `docs/cli.md` currently say queued runs are not included; one-time jobs are the exception, ordinary `--in`/`--at` runs of other jobs stay excluded.
- `noon projects` NEXT, the web viewer's project and overview NEXT and its 24h upcoming list, and the TUI NEXT cell follow automatically from `next_at`; verify each and fix any that read the schedule instead.
- TUI: SCHEDULE cell `once`; ended rows faint with NEXT `ended` like temporary jobs; detail rows show the run time, expiry if any, and removal time once ended. Web project page: SCHEDULE `once`. Neither gains any creation or edit action (decision-6 §4).
- `noon status NAME` explains it: schedule line `once at DAY HH:MM`, queue mode refused while pending, dispatch blockers as for any job.
- Queue actions: the TUI and the web viewer do not offer to queue a one-time job. In the TUI, `r` on that row is not listed in the key hints and, if pressed, reports the same refusal as the CLI without queuing. The web project page omits the Run and Queue In/At forms for that row, and the run page's "Run again" is disabled with the reason through the existing `Block` mechanism. Pause, resume, and cancel stay available.
- The existing `temporary_job` dashboard notice stays for recurring temporary jobs only. One-time jobs need no extra notice: they are rows with a NEXT time.
- `noon add` with no arguments prints examples; replace the `check-ci --in 2h` example with the `--once` form. The symlinked-config refusal hint mentions `--once` or `--temporary`.

Agents
- `internal/skill/SKILL.md` and `docs/agents.md` tell shell agents: for "do X later, once" use `noon add NAME --once --at/--in … --agent A --prompt "…" --key K`, report the echoed absolute time to the user, and write a self-contained prompt, because the run starts a fresh agent session with no memory of the current conversation (decision-7 §9): name the repository state, branch, PR or issue numbers, what to check, and what to do with the result. The prompt should also ask the agent to finish by writing a short structured result to `$NOON_RESULT_FILE` (`docs/agents.md` § Structured job results: a `summary`, optional `findings` and `artifacts`), so the reader gets a `Result:` line instead of only a transcript; the skill gives one example sentence to paste into a prompt. Results are read with `noon history NAME` and `noon logs NAME`, which also prints the `Resume:` command for reopening that agent session; a user-config `on_success`/`on_failure` hook (docs/hooks.md) delivers them, since temporary and one-time jobs inherit hook defaults.
- MCP gains no creation tool. `list_jobs`, `status`, and `cancel_run` by job work for one-time jobs.

Implementation guidance (not binding where the contract is met):
- Storage: reuse `temporary_jobs` and `temporary_job_names` (`internal/store/temporary.go`). An append-only migration adds what a run-bound end needs, for example a nullable run ID on the row. `until_at` is `NOT NULL` today: either rebuild the table in the migration or keep a value there that no reader ever exposes; no sentinel may reach any output, JSON, or the scheduler's `Until`. Existing rows must read back unchanged.
- Retention: `store.TemporaryJobGrace` is used in three places that must agree per kind of job: the read filter in `Store.TemporaryJobs`, the purge in `PurgeTemporaryJobs`, and `RemovesAt` in `app.MergeTemporaryRows`.
- Prefer deriving "ended" from the linked run's status (not `queued`/`running`) in the reader and recording `ended_at` in `PurgeTemporaryJobs`, over updating the row at every terminal transition (`FinishRun`, cancel, expire, recover, disable); there are many such sites and missing one leaves an immortal job.
- Create the row and the queued run in one transaction. Today `app.AddTemporaryJob` calls `CreateTemporaryJob` and then `QueueRun` separately.
- Resolution: `app.MergeTemporaryRows` (`internal/app/manage.go`) is the one merge point for every surface; attach the `once` data there (`config.TemporaryJob` in `internal/config/jobs.go`). `app.WithScheduler` (`internal/app/scheduler.go`) sets `NextAt`; `app.Upcoming` (`internal/app/inspect.go`) and `upcomingDay` (`internal/app/overview.go`) build occurrence lists from schedules and need the one-time occurrence added.
- Pause hold: `store.PauseJobs` (`internal/store/approval.go`) cancels queued runs when a pause starts, and `scheduler.DispatchWithLimit` cancels queued runs of inactive jobs, where `jobInputs` in `internal/scheduler/serve.go` folds "paused" into `Active`. A paused one-time job must be held, not cancelled, in both places; removed, disabled, and unresolvable ones are still cancelled.
- CLI: flags in `internal/cli/root.go`; `addJob` in `internal/cli/manage.go`; list rendering in `internal/cli/jobs.go`; queue refusal in `internal/cli/run.go`/`internal/app/queue.go`.

Scope: migration and store operations; app creation, merge, inspection, upcoming, explain; scheduler hold and end handling; CLI add/list/next/status/run/cancel/remove output; TUI cells and detail rows; web SCHEDULE cell; MCP list visibility; skill text; docs: README (quick-start table row for one-time jobs, the bounded follow-ups section, the commands table, the `noon add` examples block), `docs/cli.md` (new "One-time jobs" section before "Temporary jobs", `noon next`, pause), `docs/configuration.md`, `docs/agents.md`, `docs/design.md` (new "One-time jobs" contract beside "Temporary jobs", the security table row for state-backed definitions, the pause bullet, the state schema version list, the later-once job to be done), `docs/web.md` and `docs/hooks.md` only if they state something this changes.

Tests (critical only; name the failure each prevents):
- `internal/scheduler` with the fake clock and a real store (extend `TestServeTemporaryJobs` or add one sibling): created while the scheduler runs, it starts at its time without a config change, ends when the run finishes, stays listed as ended for 7 days, then the row is gone while history remains; a scheduler that first ticks three hours after the due time starts it exactly once; paused across its due time it is held and starts after resume; `--expire-after` exceeded records `expired` and ends it; a restart does not start it twice. Prevents lost or doubled one-time work.
- `internal/store`: migration of a database with an existing recurring temporary job; 10 concurrent creations of one name leave one row and one queued run; a definition whose run was cancelled by ID reads as ended.
- `internal/cli` via `cli.Run`: the usage errors, keyed duplicate, 8-day and 366-day times, list/next rendering, queue refusal while pending.
- Extend existing MCP, TUI, and web tests for the `once` field and cell, and for the absent queue actions on a one-time job row; no new files for those.

Non-goals: creation over MCP, the JSON API, or the web viewer (NOON-86 and a further decision); retries or run-until-success; recurring-with-count ("run 3 times"); editing in place or promoting to config; carrying or resuming agent session context (NOON-82); a new hook or notification for runs that never started; a cross-project list of pending one-time jobs (NOON-120); changing what `noon add NAME --in/--at` without `--once` does; removing or renaming `--temporary`; the weekday and `tomorrow` time forms (NOON-118; use absolute times in tests here).

Dependencies: NOON-117 (blocked_by) for "never expires" and `--expire-after`. Follows decision-7, decision-2, decision-3, decision-5, decision-6.

Modified-file contract: the files list plus this task record. Justify other paths in Implementation Notes before changing them.

## Acceptance criteria

- [x] After `task cli:build`, with HOME, XDG_CONFIG_HOME, XDG_STATE_HOME, and NOON_STATE_DIR under one `mktemp -d` and a temp Git repo with no Noon config: `bin/noon add ping --once --in 8d --sh true --key k1 --json` exits 0 with `created` true, `job.source` "temporary", `job.shared` false, `job.approval` "not_required", `job.schedule` null, no `job.until`, `job.once.at` 8 days out, `job.once.run_id` set, `job.next_at` equal to `job.once.at`, `job.temporary.requested_by` "cli", and no `job.temporary.removes_at`; neither `noon.yaml` nor `.git/noon.yaml` exists; the project is enabled; repeating the command exits 0 with `created` false and `reason` "duplicate", and `bin/noon history ping --json` holds exactly one run, status `queued`. Human `bin/noon list` shows SCHEDULE `once`, a NEXT containing the `YYYY-MM-DD` date, and LAST `never`; `bin/noon next` and `bin/noon next ping` list `ping` at that time; `bin/noon projects` shows that NEXT; `bin/noon status ping` exits 0 and names the run time.
  Evidence: Isolated bin/noon add ping --once --in 8d --sh true --key k1 --json exited 0 with created=true, source=temporary, shared=false, approval=not_required, schedule=null, no until, once.at=2026-12-29T09:34:20.124-07:00, once.run_id=1, next_at==once.at, requested_by=cli, no removes_at, no config files, project enabled; duplicate returned created=false reason=duplicate; history has 1 queued run; list showed once / 2026-12-29 09:34 (in 7d) / never; next, next ping, projects, and status ping all showed ping and its run time.

- [x] In the same environment each exits 2: `bin/noon add x "every 1h" --once --in 1h --sh true`; `bin/noon add x --once --temporary --in 1h --for 2h --sh true`; `bin/noon add x --once --shared --in 1h --sh true`; `bin/noon add x --once --in 1h --for 2h --sh true`; `bin/noon add x --once --sh true`; `bin/noon add x --once --in 1h --at 23:59 --sh true`; `bin/noon add x --once --in 366d --sh true`; `bin/noon add x --key k --sh true`; `bin/noon run ping --detach`; `bin/noon run ping --in 1h`; `bin/noon run ping --schedule "every 5m" --for 1h`. Each exits 1 with code `exists`: `bin/noon add ping --once --in 1h --sh true`; `bin/noon add ping --once --in 1h --sh true --key k2`; `bin/noon add ping --sh true`.
  Evidence: Isolated bin/noon verified all 11 usage-error commands exited 2 (schedule/--temporary/--shared/--for/missing time/both --in and --at/366d/--key alone/run --detach/run --in/run --schedule) and all 3 collision commands exited 1 with code exists.

- [x] In the same environment: `bin/noon pause ping` exits 0, after which `bin/noon history ping --json` still shows the run `queued` and `bin/noon list --json` shows `paused` true with no `next_at`; `bin/noon resume ping` restores `next_at`. `bin/noon cancel RUN` with the run's ID exits 0; `bin/noon list --json` then reports `ended` true, `temporary.ended_at` set, and `temporary.removes_at` exactly 7 days after it; human list shows `once · ended` in SCHEDULE and NEXT `ended`; `bin/noon run ping --detach` exits 1 with code `ended`; `bin/noon add ping --once --in 1h --sh true` exits 0 (replaces the ended job); `bin/noon remove ping` exits 0, after which list omits `ping` and `bin/noon history ping` exits 0.
  Evidence: Isolated bin/noon pause ping exited 0 leaving run 1 queued and paused=true with no next_at; resume ping restored next_at; cancel 1 exited 0 with ended=true and removes_at exactly 7d after ended_at; human list showed 'once · ended' and NEXT 'ended'; run ping --detach exited 1 with code ended; add ping --once --in 1h --sh true replaced it (exit 0); remove ping exited 0, list omitted ping, history ping exited 0.

- [x] `task cli:test PKG=./integration -- -run 'TestOneTimeJob' -count=1` exits 0: against the built binary with isolated state and a real `noon serve`, `noon add once-hi --once --in 1s --sh 'echo hi'` is started by the scheduler; polling with a deadline, `noon history once-hi --json` reaches one `succeeded` run, `noon list --json` reports `once-hi` with `ended` true and `temporary.removes_at` 7 days after `temporary.ended_at`, and `noon logs once-hi` prints `hi`.
  Evidence: task cli:test PKG=./integration -- -run 'TestOneTimeJob' -count=1 exited 0 (2.947s): real noon serve ran once-hi, history reached 1 succeeded run, list reported ended=true with removes_at 7d after ended_at, logs printed hi.

- [x] `task cli:test PKG=./internal/scheduler -- -count=1` exits 0 and covers, with injected time and a real store: a one-time job created while the scheduler runs starts at its time with no config change; a scheduler that first ticks three hours after the due time starts it exactly once; paused across its due time it stays queued and starts after resume; with `--expire-after` exceeded it records `expired` and the job reads as ended; the ended definition is listed until 7 days after its run finished, then its row is gone while its run remains in history, while an ended recurring temporary job is still removed after 24h; a scheduler restart never starts it twice.
  Evidence: task cli:test PKG=./internal/scheduler -- -count=1 exited 0 (3.357s): TestServeOneTimeJobs verified live creation with no config change, 3h-late first tick starts once, pause hold across due time then start after resume, --expire-after expiry ending the job, 7d retention vs 24h recurring temporary job with history preserved, and restart safety.

- [x] `task cli:test PKG=./internal/store -- -count=1` exits 0 and covers migrating a database that holds a recurring temporary job (it reads back unchanged and still ends at its `until`), and 10 concurrent creations of one name with distinct keys leaving exactly one definition and one queued run. `task cli:test PKG=./internal/mcp -- -count=1`, `task cli:test PKG=./internal/tui -- -count=1`, and `task cli:test PKG=./internal/web -- -count=1` exit 0 and cover `list_jobs` returning the `once` object with no creation tool, the TUI `once` cell with a faint ended row and `r` not queuing a one-time job, and the web project page `once` cell with no Run or Queue forms on that row.
  Evidence: task cli:test PKG=./internal/store -- -count=1 (4.436s), ./internal/mcp (6.612s), ./internal/tui (15.850s), ./internal/web (1.497s) all exited 0: verified v22->v23 migration preserving recurring temporary jobs, 10 concurrent creations serializing to 1 definition + 1 queued run, cancel-by-ID ending, MCP list_jobs once object with no creation tool, TUI once cell + faint ended row + r refusal without queueing, and web project page once cell with no Run/Queue forms.

- [x] README, `docs/cli.md`, `docs/configuration.md`, `docs/agents.md`, `docs/design.md`, and `internal/skill/SKILL.md` describe one-time jobs as implemented, including the self-contained prompt guidance, the `$NOON_RESULT_FILE` sentence to put in a prompt, the 7-day retention, and that pause holds while disable and cancel end; `bin/noon add` with no arguments prints a `--once` example; no doc still says pausing cancels a one-time job's run or that state-backed definitions always end within 7 days. `task ci` exits 0.
  Evidence: Updated README.md, docs/cli.md, docs/configuration.md, docs/agents.md, docs/design.md, docs/web.md, internal/skill/SKILL.md, and noon add no-arg example; task ci exited 0 (security, govulncheck, gofmt/vet/staticcheck, git-cliff, go test -race ./..., smoke).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci passed cleanly on rebased final commit e115f40 (security, govulncheck, gofmt/vet/staticcheck, git-cliff, go test -race ./..., smoke); independent verifier reported Verify: PASS @ e74f2d5.
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1..AC#7 evidence lines recorded in Implementation Notes naming each command and observed result, re-verified by Verify: PASS @ e74f2d5 and task ci @ e115f40.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: All 36 modified files on e115f40 are within the NOON-119 modified-file contract with zero deviations.
- [x] No test was deleted, skipped, or weakened
  Evidence: No existing test was deleted, skipped, or weakened; rebase preserved both NOON-122 TestWebRunResultSection and NOON-119 TestWebOneTimeJobRow.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: README.md, docs/cli.md, docs/configuration.md, docs/agents.md, docs/design.md, docs/web.md, internal/skill/SKILL.md, and CLI help match implemented behavior and decision-7.

## Notes

Refinement (2026-12-21, with the user): ended one-time jobs are retained for 7 days instead of 24h (decision-7 §2 updated) so the result stays reachable from the TUI and web viewer; recurring temporary jobs keep 24h. Added: the TUI and web viewer offer no queue action on a one-time job row, and the agent guidance asks prompts to write a structured result to NOON_RESULT_FILE. Showing that result in the TUI and web viewer is NOON-122.

Commit: e74f2d5 on branch noon-119-one-time-jobs (36 files, all within modified-file contract).
AC#1: task cli:build + isolated bin/noon add ping --once --in 8d --sh true --key k1 --json -> exit 0, created=true, source=temporary, shared=false, approval=not_required, schedule=null, no until, once.at=2026-12-29T09:34:20.124-07:00, once.run_id=1, next_at==once.at, requested_by=cli, no removes_at, no config files, enabled=true; repeat -> created=false reason=duplicate; history -> 1 queued run; list -> once / 2026-12-29 09:34 (in 7d) / never; next, next ping, projects, status ping all exit 0 and show ping/time.
AC#2: Isolated bin/noon verified all 11 invalid flag/queue commands exited 2 and all 3 active-name collisions exited 1 with code exists.
AC#3: Isolated bin/noon pause ping (exit 0, run 1 still queued, paused=true, no next_at) -> resume ping (restored next_at) -> cancel 1 (exit 0, ended=true, removes_at = ended_at + 7d, list shows 'once · ended' and NEXT 'ended') -> run ping --detach (exit 1 code ended) -> add ping --once --in 1h --sh true (exit 0, replaced) -> remove ping (exit 0, list omits ping, history ping exit 0).
AC#4: task cli:test PKG=./integration -- -run 'TestOneTimeJob' -count=1 -> PASS (2.947s).
AC#5: task cli:test PKG=./internal/scheduler -- -count=1 -> PASS (3.357s).
AC#6: task cli:test PKG=./internal/store -- -count=1 (4.436s), ./internal/mcp (6.612s), ./internal/tui (15.850s), ./internal/web (1.497s) -> all PASS.
AC#7: Updated README.md, docs/cli.md, docs/configuration.md, docs/agents.md, docs/design.md, docs/web.md, internal/skill/SKILL.md, and bin/noon add no-arg example; task ci -> PASS (security, govulncheck, cli:check, git-cliff, go test -race ./..., smoke).
