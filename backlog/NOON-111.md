---
id: NOON-111
title: Stream FollowLog incrementally from file offset instead of re-reading entire log
status: done
type: enhancement
priority: medium
labels: [store, http, cli]
refs:
  - docs/decisions/decision-6 - An-optional-web-viewer-is-an-authenticated-adapter-on-the-scheduler-listener.md
files:
  - internal/store/store.go
  - internal/store/store_test.go
  - internal/app/history.go
  - internal/app/history_test.go
  - internal/web/events_test.go
created: 2026-12-05T18:03:18Z
updated: 2026-12-05T19:52:54Z
---

Why: `FollowLog` (`internal/app/history.go`, used by `noon logs --follow` and by `internal/web/events.go` for up to 32 concurrent SSE log streams) polls every 250ms and calls `state.ReadRunLog(run)`—which invokes `os.ReadFile` on the entire log file from byte 0 on every tick just to emit `data[offset:end]`. Watching a 1 MiB active log across several browser tabs or CLI followers churns tens of MB/s of allocations and disk reads inside the scheduler process.

Outcome: `FollowLog` reads only newly appended bytes starting from `offset` while a run is active, eliminating repeated full-file reads while preserving exact byte offsets, timing-index alignment, the 1 MiB live-overflow marker, and final tail delivery on run completion.

Settled contract:
- Add an incremental read helper on `*store.Store` (e.g., `ReadRunLogRange(run Run, offset int64, maxBytes int64) (chunk []byte, totalSize int64, err error)`) using `os.Open`, `Stat()`, `Seek(offset, io.SeekStart)`, and bounded `io.ReadAll(io.LimitReader(...))`:
  - Returns `ErrLogUnavailable` if the log path is absent/missing (matching `ReadRunLog`).
  - While the run is active (`activeStoredRun(run)`):
    - If `offset >= maxFollowLogBytes` (1 MiB) and the overflow marker has already been shown, do not read log bytes at all until the run reaches a terminal status (only wait for status change!).
    - Otherwise read only bytes from `offset` up to `min(totalSize, maxFollowLogBytes)` (in bounded chunks, e.g., 64 KiB or up to the 1 MiB live cap).
    - Track the last emitted byte cleanly (so checking `lastByte != '\n'` before emitting the overflow marker doesn't require `data[offset-1]` from a full-file buffer!).
  - When the run finishes (transitions to terminal status or orphaned):
    - Remember that when a run exceeds 2 MiB, `runner`'s bounded head+tail writer rewrites/flushes the log file with the omission marker + tail on close! So on the final terminal read, handle both non-truncated logs (read remaining bytes from `offset` to EOF, including any hook section appended after the job log) and truncated/rewritten logs (after the 1 MiB overflow marker was emitted, read from `offset` to EOF so the omission marker, tail, and hook output are emitted faithfully—matching the exact existing behavior in `FollowLog` tests!).
  - Keep `timing` sidecar alignment exact when `withTimestamps` is true: only re-read the timing sidecar when new log bytes arrived or on completion (or incrementally if small).

Non-goals: Switching from polling to OS-specific `fsnotify`/`kqueue`/`inotify`; changing log retention or the 1+1 MiB head+tail capture format.

Dependencies: none.

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [x] `task cli:test PKG="./internal/store ./internal/app ./internal/web" -- -count=1` exits 0: unit tests prove `ReadRunLogRange` reads only bytes from `offset` (returning empty slice when `offset == size`, capping at `maxBytes`), and `FollowLog` tests verify (1) incremental streaming of multi-chunk live output, (2) exact 1 MiB overflow marker + post-completion tail + hook output parity, (3) timestamp alignment with `--timestamps`, and (4) web SSE log streaming continues passing unchanged.
  Evidence: task cli:test PKG="./internal/store ./internal/app ./internal/web" -- -count=1 exited 0 on final commit 98fcd3d (TestReadRunLogRange, TestFollowLogIncremental, TestEventStreamRunLog passed).
- [x] `task ci` exits 0 (including `-race`).
  Evidence: task ci exited 0 (security, govulncheck, gofmt, vet, staticcheck, go test ./..., go test -race ./..., build, smoke).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci passed (security, check, test, race, smoke).
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1 and AC#2 evidence recorded under criteria and in Implementation Notes.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: Diff strictly within modified-file contract: internal/store/store.go, internal/store/store_test.go, internal/app/history.go, internal/app/history_test.go, internal/web/events_test.go.
- [x] No test was deleted, skipped, or weakened
  Evidence: No test deleted, skipped, or weakened; added TestReadRunLogRange, TestFollowLogIncremental, and TestEventStreamRunLog.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: No user-facing CLI/doc/design contract changed; internal read path optimization only.

## Notes

AC#1: task cli:test PKG="./internal/store ./internal/app ./internal/web" -- -count=1 -> ok (store, app, web passed on commit 98fcd3d). AC#2: task ci -> exited 0 including -race and smoke. Commit: 98fcd3d (fast-forward merged to main; worktree noon-111 removed).

## Summary

Added store.ReadRunLogRange and store.ReadRunLogTiming, updated app.FollowLog to stream incrementally in 64 KiB chunks from offset without re-reading earlier bytes or polling past the 1 MiB overflow cap while active, and added unit tests in store, app, and web. Verified with focused tests and full task ci (-race); merged commit 98fcd3d to main and cleaned up worktree noon-111.
