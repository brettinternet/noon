---
id: NOON-114
title: Add opt-in graceful drain mode for noon serve and noon service restart --drain
status: todo
type: feature
priority: medium
labels: [scheduler, cli, ops]
blocked_by: [NOON-106]
refs:
  - docs/decisions/decision-1 - One-per-user-foreground-scheduler-supervised-by-the-OS-or-container.md
  - docs/decisions/decision-3 - Runtime-state-lives-per-user-in-SQLite-not-in-the-repository.md
files:
  - internal/store/store.go
  - internal/store/scheduler.go
  - internal/store/store_test.go
  - internal/scheduler/serve.go
  - internal/scheduler/serve_test.go
  - internal/app/service.go
  - internal/app/dashboard.go
  - internal/cli/root.go
  - internal/cli/service.go
  - internal/cli/service_test.go
  - internal/cli/dashboard.go
  - docs/cli.md
  - docs/service.md
  - docs/design.md
created: 2026-12-05T18:03:19Z
updated: 2026-12-05T18:03:19Z
---

Why: By default, `noon service restart` and `SIGTERM` interrupt all active runs immediately (`docs/decisions/decision-1`: *"Restart interrupts active jobs rather than draining them"*). While immediate interrupt is the right fast default, operators upgrading Noon or restarting the service during long 10–30 minute coding-agent runs need an explicit opt-in way to let in-flight runs finish cleanly without starting new ones.

Outcome: Operators can opt into graceful draining via `noon service restart --drain [--drain-timeout DURATION]` (and `SIGUSR1` on a foreground `noon serve`). Default `noon service restart` and `SIGTERM`/`SIGINT` remain immediate-interrupt, preserving decision-1's default contract.

Settled contract:
- **Decision-1 alignment:** Default `noon service restart`, `noon service install` reconciliation restarts, and `SIGTERM`/`SIGINT` keep interrupting active jobs immediately (no change to existing default behavior). Add a brief note in `docs/design.md` (and record any nuance in Notes) distinguishing default immediate restart from opt-in `--drain`.
- **SQLite drain coordination (no IPC socket, per decision-1 & decision-3):**
  - Append a new SQLite migration adding `ALTER TABLE scheduler ADD COLUMN drain_requested_at TEXT;` (and handle older DBs cleanly on read-only paths).
  - Add store methods `RequestSchedulerDrain(pid int, identity string, now time.Time) (bool, error)` (sets `drain_requested_at` on the live scheduler row) and `ClearSchedulerDrain(pid int, identity string) error` (clears it on timeout/abort), and include `DrainRequestedAt` in `SchedulerRecord` / `SchedulerInfo`.
- **Scheduler drain behavior (`internal/scheduler/serve.go`):**
  - On each tick, check if `drain_requested_at` is set for this scheduler instance (or if `SIGUSR1` was received when `!options.IgnoreSignals`; on `SIGUSR1`, set `drain_requested_at` in SQLite too so `status`/`service` show draining).
  - While draining:
    - Stop dispatching new runs (skip `Dispatch` starts—queued runs stay safely queued in SQLite for the restarted scheduler; scheduled runs remain eligible after restart; cancellation checks for already-running runs still work!).
    - Keep HTTP `/healthz` reporting unhealthy/draining (`SetHealthy(false)`) while still keeping active runs and their completion hooks running to completion.
    - Keep updating heartbeat while waiting for active runs to finish.
    - When `len(running) == 0`: exit cleanly (`goto shutdown` with no interrupted runs, clearing the scheduler row and returning `nil`).
  - If `SIGTERM`/`SIGINT` arrives while draining, immediately switch to normal shutdown (interrupting remaining active runs as before).
- **CLI `noon service restart --drain` (`internal/cli/root.go`, `internal/cli/service.go`, `internal/app/service.go`):**
  - Add `--drain` (bool) and `--drain-timeout` (duration, default `10m`, requires `--drain`, minimum `1s`) to `noon service restart`.
  - When `--drain` is set:
    1. Verify the service is installed (fail with `service_not_installed` if not, matching existing `restart`).
    2. If a live scheduler is running, call `RequestSchedulerDrain` on its `(pid, start_identity)` and poll until either no runs remain active / the scheduler exits cleanly, OR `--drain-timeout` (or `ctx`) expires.
    3. If the timeout expires while runs are still active: call `ClearSchedulerDrain` so the running scheduler resumes normal dispatch, do NOT restart/interrupt the active runs, and exit non-zero with a clear error listing how many runs are still active and hinting `noon service restart` (without `--drain`) to interrupt immediately.
    4. Once drained (or if no scheduler was running), execute the normal service manager restart (`service.Restart`) and report `restarted: true, drained: true` in JSON / human output.
- **Visibility:** Show `draining` clearly in `noon service` (human + JSON) and `noon status` when `DrainRequestedAt` is set on a live scheduler.
- Update `docs/cli.md`, `docs/service.md`, and `docs/design.md`.

Non-goals: Changing default `noon service restart` or `SIGTERM` away from immediate interrupt; draining inside `noon service install`; adding an IPC socket.

Dependencies: NOON-106 (resilient tick loop and cancellable shutdown hooks).

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [ ] `task cli:test PKG=./internal/store -- -count=1` exits 0: migration adds `scheduler.drain_requested_at` cleanly from prior schema versions, and `RequestSchedulerDrain`/`ClearSchedulerDrain` update only the matching `(pid, start_identity)` row.
- [ ] `task cli:test PKG=./internal/scheduler -- -count=1` exits 0: tests prove (1) when drain is requested while a job is running and another job is queued, the running job finishes cleanly (status `succeeded`, not `interrupted`), the queued job is NOT dispatched, and `Serve` exits `nil` as soon as the active run completes, (2) clearing drain resumes normal dispatch, and (3) `SIGTERM`/context cancel during drain still interrupts immediately.
- [ ] `task cli:test PKG="./internal/app ./internal/cli" -- -count=1` exits 0: tests prove `noon service restart --drain --drain-timeout 500ms` (1) waits for an active run to finish then restarts via the fake runner, (2) on timeout clears `drain_requested_at`, does not call restart, and returns a clear non-zero error, and (3) plain `noon service restart` still restarts immediately without draining.
- [ ] `docs/cli.md`, `docs/service.md`, and `docs/design.md` accurately describe `--drain` and preserve default immediate-interrupt documentation. `task ci` exits 0.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
