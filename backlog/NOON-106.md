---
id: NOON-106
title: Make scheduler tick resilient to transient errors, cancel hooks on shutdown, and centralize heartbeat liveness
status: done
type: bug
priority: high
labels: [scheduler, runner, store]
refs:
  - docs/decisions/decision-1 - One-per-user-foreground-scheduler-supervised-by-the-OS-or-container.md
files:
  - internal/scheduler/serve.go
  - internal/scheduler/serve_test.go
  - internal/app/hooks.go
  - internal/app/hooks_test.go
  - internal/app/scheduler.go
  - internal/app/approval.go
  - internal/app/service.go
  - internal/app/run.go
  - internal/cli/run.go
  - internal/store/scheduler.go
  - internal/store/queue.go
  - internal/store/store_test.go
created: 2026-12-05T18:01:38Z
updated: 2026-12-05T19:39:07Z
---

Why: Three reliability bugs in the scheduler lifecycle and liveness path can unexpectedly kill active jobs or stall shutdown:
1. **Fatal tick aborts (`internal/scheduler/serve.go:281-433`):** Any single transient error in `PurgeTemporaryJobs`, `ReadSchedulerSnapshot`, `SetProjectConfigError`, `CancellationRequested`, `webhookProjects`, or post-commit `pruneRuns` inside `ScheduleTick` returns directly out of `Serve()`. The `defer` immediately terminates **every running job across all projects** as `interrupted` and exits the daemon. Worse, if `ScheduleTick` commits `started` runs and then `pruneRuns` returns an error, `Serve()` spawns their goroutines (lines 418-429) and immediately kills them on `if err != nil { return err }` (line 430).
2. **Hooks ignore shutdown (`internal/app/hooks.go:124`):** `FinishRunWithHook` executes hooks with `context.Background()` and no `ForceKill` channel. A hook launched right before `SIGTERM` or `noon service restart` can block scheduler shutdown for up to 35s (30s timeout + 5s kill grace), risking `SIGKILL` from launchd/systemd before cleanup completes.
3. **Brittle duplicated heartbeat checks:** Four separate places (`internal/store/queue.go:260`, `internal/app/scheduler.go:27`, `internal/app/approval.go:37`, `internal/app/service.go:86,160`) hardcode `now.Sub(heartbeat) >= 0 && now.Sub(heartbeat) < 5*time.Second`. Any tiny negative NTP slew (`< 0`) or one slow >5s tick falsely reports `scheduler: offline`.

Outcome: The scheduler keeps running jobs alive across transient tick/DB/retention errors, cancels in-flight hooks promptly during shutdown, and all liveness readers share one clock-skew-tolerant helper.

Settled contract:
- **Transient vs fatal tick errors (`internal/scheduler/serve.go`, `internal/store/scheduler.go`):**
  - Export typed sentinel errors in `internal/store` for truly fatal scheduler conditions: `ErrOwnershipLost` (when `UPDATE scheduler ... WHERE id=1 AND pid=? AND start_identity=?` affects 0 rows) and keep `ErrSchemaNewer` fatal (exit 75). HTTP listener server failure (`httpErrors`) remains fatal.
  - Treat transient errors during a tick (`PurgeTemporaryJobs`, `ReadSchedulerSnapshot`, `reloadProject` DB errors, `webhookProjects`, `CancellationRequested`, transient `ScheduleTick` SQLite busy/I/O errors, or post-commit `pruneRuns` errors) as recoverable: log the error (deduplicated while identical so logs don't flood every second), mark `webhookHandler.SetHealthy(false)` while degraded, and continue the serve loop without tearing down active `running` jobs. Restore healthy status on the next clean tick.
  - If `ScheduleTick` returned `started` runs alongside a post-commit pruning error, still start and track those committed runs (they are already marked `running` in SQLite!), log the prune error, and continue serving—never kill them.
- **Hook shutdown cancellation (`internal/app/hooks.go`, `internal/scheduler/serve.go`, `internal/cli/run.go`):**
  - Thread a shutdown `context.Context`, `KillGrace`, and `ForceKill <-chan struct{}` into `FinishRunWithHook` (via a `HookOptions` struct or `FinishRunWithHookContext`).
  - When `ctx` is cancelled while a hook is running, `runner.Run` terminates the hook's process group cleanly using `KillGrace` / `ForceKill`. Check `internal/store/store.go`'s `CompleteHookWithTiming` allowed hook statuses (`ok`, `failed`, `timed_out`) so cancelled hooks always persist a valid status (e.g., `failed` with non-zero exit code) without failing store validation.
  - Do NOT cancel a hook just because a single job's run context was cancelled via `noon cancel`; cancel hooks only on scheduler shutdown (`serveContext`/`ctx`) and second-signal `forceKill` (and CLI signal context/forceKill for foreground runs).
- **Centralized heartbeat liveness (`internal/store/scheduler.go`):**
  - Define one shared helper `store.HeartbeatAlive(heartbeat, now time.Time) bool` (and `HeartbeatWindow = 5 * time.Second`, `HeartbeatFutureSkew = 2 * time.Second`) returning `age >= -HeartbeatFutureSkew && age < HeartbeatWindow`.
  - Replace all 4 duplicated checks in `internal/store/queue.go`, `internal/app/scheduler.go`, `internal/app/approval.go`, and `internal/app/service.go` with the shared helper.

Non-goals: Changing retry policy for jobs; changing graceful drain semantics (separate task); changing hook status JSON schema.

Dependencies: none.

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [x] `task cli:test PKG=./internal/scheduler -- -count=1` exits 0: tests prove (1) a transient tick error (including a post-commit prune error or transient DB error) logs without interrupting already-running jobs and recovers on the next tick, (2) scheduler ownership loss still stops cleanly as fatal, and (3) cancelling `Serve` while a slow hook (`sleep 30`) is executing cancels the hook promptly within `KillGrace` instead of blocking for 30s.
  Evidence: AC#1: task cli:test PKG=./internal/scheduler -- -count=1 exited 0 (ok github.com/brettinternet/noon/internal/scheduler 2.887s; TestServeTickTransientErrorRecovery, TestServeOwnershipLossIsFatal, TestServeShutdownCancelsSlowHook passed).
- [x] `task cli:test PKG="./internal/store ./internal/app" -- -count=1` exits 0: tests prove `store.HeartbeatAlive` treats a slight negative skew (heartbeat 1s ahead of `now`) as alive, rejects far-future (>2s ahead) and stale heartbeats, and all 4 liveness call sites (`store/queue.go`, `app/scheduler.go`, `app/approval.go`, `app/service.go`) use the single shared helper.
  Evidence: AC#2: task cli:test PKG="./internal/store ./internal/app" -- -count=1 exited 0 (ok internal/store 4.664s, ok internal/app 0.430s; TestHeartbeatAlive, TestHeartbeatLivenessSharedHelper, TestFinishRunWithHookContextCancelsSlowHook passed).
- [x] `task ci` exits 0 (including `-race`).
  Evidence: AC#3: task ci exited 0 (security, govulncheck, gofmt/vet/staticcheck, git-cliff, go test ./..., go test -race ./..., build, smoke all passed; rebased commit 52bffd9 verified with go vet ./... and go test -race -count=1 ./internal/scheduler ./internal/store ./internal/app).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci passed (and go vet + go test -race passed on rebased commit 52bffd9).
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1, AC#2, and AC#3 evidence recorded under each criterion.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: All 11 modified files are within the modified-file contract.
- [x] No test was deleted, skipped, or weakened
  Evidence: No test was deleted, skipped, or weakened; 6 new regression tests added.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: Verified docs/design.md and README.md remain consistent with HeartbeatWindow=5s and implemented behavior.

## Summary

Implemented transient tick error recovery with deduplicated logging and webhook health updates in internal/scheduler/serve.go while keeping store.ErrOwnershipLost and *store.StateTooNewError fatal; threaded shutdown context, KillGrace, and ForceKill into FinishRunWithHookContext in internal/app/hooks.go, internal/scheduler/serve.go, and internal/cli/run.go; centralized skew-tolerant heartbeat liveness in store.HeartbeatAlive across all 4 call sites. Committed and fast-forward merged to main at 52bffd9; worktree noon-106 removed.
