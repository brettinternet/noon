---
id: decision-7
title: One-time jobs are state-backed definitions that end after their run
date: '2026-12-21 12:00'
status: accepted
---
## Context

`docs/design.md` lists later-once work ("in 2h, check CI and fix failures") as a job to be done.
With coding agents it is now a main use: "on Thursday, check this", after which the agent
schedules the work and the session closes. Noon's scheduler is the durable part (decision-1), but
the only shape for such work today is a temporary job (a definition with a clock lifetime) plus a
separately queued run. Measured against the built binary on 2026-12-21:

- One task needs two times: `--at` for the run and `--for`/`--until` for the definition.
- `--at` accepts only `HH:MM`, `YYYY-MM-DD HH:MM`, or RFC 3339. `thu 09:00` is rejected.
- Temporary definitions must end within 7 days, while `noon run JOB --at` on a config job accepts
  any date. The cap exists to bound unattended recurrence kept outside config, not a single run.
- `noon add NAME --in 2h …` without `--temporary` leaves a permanent `manual` job in config.
- `noon list` shows `manual · temporary …` with NEXT `-`, `noon next` prints `No upcoming runs.`,
  and `noon projects` shows NEXT `-`. The requested time appears only in the dashboard's queued
  notice.
- A queued run more than one hour overdue becomes `expired` (`internal/scheduler/plan.go`). A
  laptop asleep from 09:00 to 10:01 drops the task, while a recurring job gets a catch-up run
  (decision-5).
- Pausing a job cancels its queued runs, so `noon pause -a --for 8h` overnight would delete every
  pending one-time task.
- No hook runs for `expired`, `interrupted`, or `cancelled`, so a task that never ran is silent.

Options considered:

- A general task queue (pueue). Refused in `docs/design.md`, and it needs a second definition path
  for inline commands on runs.
- A one-occurrence schedule (`schedule: at 2026-12-24 09:00`). It reuses planning and catch-up,
  but schedule state resets on enable, resume, and definition or default changes, so the single
  occurrence can be lost without a trace.
- A dedicated verb (`noon at`). It adds a command for something `noon add` already almost does.
- A temporary job whose end is its run, not a clock time. Chosen.

## Decision

1. A one-time job is a complete private job kept in Noon state, created only by the CLI:
   `noon add NAME --once --in DURATION|--at TIME` plus the normal add action flags. It has no
   schedule and takes no `--for`/`--until`. It reuses the temporary-job storage, name ownership,
   keyed creation, trust (private, approval-free, creation enables the project; decision-2), and
   state location (decision-3). `--temporary` remains for bounded recurring work.
2. Its lifetime is its run. Creation queues exactly one run. The job ends when that run reaches
   any terminal status, stays visible for 7 days, then is removed; history and logs follow normal
   retention. Recurring temporary jobs keep their 24h grace: a one-time job's result is usually
   read days after it was requested, and the TUI and web viewer reach a run only through its job.
   The 7-day creation limit does not apply. The run must be due within 365 days.
3. It runs at most once. A failed, timed-out, interrupted, cancelled, or expired run is never
   retried. Re-adding is the retry.
4. A run queued for a specific future time (`--in`/`--at`, on any job and any surface that already
   accepts them) is a commitment like a scheduled occurrence and follows the job's `missed` policy
   (decision-5): with `run_once` it no longer expires and starts once when the scheduler is next
   able, however late; with `skip` it keeps the one-hour expiry. `--expire-after DURATION` sets an
   explicit bound. Due-now requests (`--detach`, MCP, webhooks, triggers) keep the one-hour expiry.
5. Pausing a one-time job holds its run instead of cancelling it; the run starts when the pause
   ends unless it expired. `noon disable`, `noon cancel`, and `noon remove` still end it.
6. Times stay deterministic (decision-5 §4). `--at`, `--until`, and `--from` additionally accept
   `today`, `tomorrow`, or a weekday name followed by a clock time, resolved once in the project
   timezone when the command runs, and always echoed as an absolute time. No free text, no "next
   thursday", no dates without a year.
7. Every view that shows a next run shows a one-time job as `once` with its time: `noon`,
   `noon list`, `noon next`, `noon projects`, the TUI, the web viewer, and MCP `list_jobs`.
8. Authority is unchanged. Only the CLI creates definitions. MCP, the JSON API, and the web viewer
   cannot create, edit, or approve one-time jobs (decision-2, decision-6). An agent with shell
   access uses the CLI, as it already can for temporary jobs. Letting shell-less MCP agents
   propose one-time jobs for human approval is NOON-86 and needs its own decision.
9. A one-time prompt job starts a fresh agent session with no memory of the conversation that
   created it. Noon does not carry context: the prompt must be self-contained. Continuing a
   session is NOON-82.

## Consequences

- This supersedes three rules in `docs/design.md`: the 7-day limit for state-backed definitions
  (kept for recurring temporary jobs and temporary schedules), the unconditional one-hour expiry
  of queued runs, and "pausing cancels queued runs" for one-time jobs. The implementing tasks
  update that document.
- State now holds definitions that may wait for months. They are private and CLI-created, and
  visibility (item 7) is what keeps them from being forgotten.
- A stale task can run long after its time, as a 9am job can run at 11pm after a day asleep
  (decision-5). Time-sensitive tasks set `--expire-after`.
- At-most-once means a scheduler restart during the run loses the task. Hooks do not report
  `expired` or `interrupted` runs today; reporting them is tracked separately and is not required
  for this decision.
- `noon add NAME --in/--at` without `--once` keeps writing a permanent manual job to config and
  queuing a first run. Docs and examples point later-once work at `--once`.
- The store gains a per-run expiry and a run-bound end for state-backed jobs (append-only
  migrations, decision-3).
