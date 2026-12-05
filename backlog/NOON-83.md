---
id: NOON-83
title: Follow logs for multiple jobs in one stream
status: done
type: feature
priority: low
labels: [cli]
blocked_by: [NOON-61, NOON-111]
rank: aeb29aca6b29aca1e
refs: ['https://docs.docker.com/reference/cli/docker/compose/logs/']
files:
  - internal/app/history.go
  - internal/app/history_test.go
  - internal/cli/root.go
  - internal/cli/history.go
  - internal/cli/history_test.go
  - docs/cli.md
  - docs/design.md
  - internal/skill/SKILL.md
created: 2026-10-19T18:59:00Z
updated: 2026-12-05T20:27:43Z
---

Why: Users monitoring two or three concurrent runs from a terminal currently need separate panes because `noon logs` accepts only one target. A bounded multi-target `--follow` streams several active runs in one terminal—like `docker compose logs -f`—without inventing a merged historical timeline or composite cursor schema.

Outcome: `noon logs TARGET1 TARGET2... --follow` streams whole lines from two or more job names or run IDs in read order, prefixed with each padded target label, exiting once every selected run (and its hook) reaches a terminal state.

Settled contract:
- **Targets & lifecycle:**
  - `noon logs A B --follow` accepts two or more targets (job names or run IDs), deduplicated in argument order (matching `noon cancel`).
  - Each job name selects its latest started (or queued, awaited as in single-target follow) run, honoring `--status` per target name.
  - Following ends once every selected run (including its lifecycle hook) reaches a terminal status. It does **not** stay open watching for new future runs that start later.
  - Exit `1` if any selected run is orphaned (naming each orphaned run with the existing `noon cancel` hint); otherwise exit `0`.
- **Formatting & line framing:**
  - Every emitted line is prefixed with `<target><padding> | ` padded to the longest target label. When `--timestamps` / `-t` is set, the NOON-61 receipt timestamp follows `| `.
  - When color output is enabled (`--color` / `NO_COLOR` rules already used in `internal/cli`), cycle a small ANSI palette across target prefixes; with color disabled or piped, emit plain ASCII prefixes.
  - Output whole lines only: buffer partial lines per run until `\n` or EOF/run completion so concurrent runs never interleave mid-line (single-target `--follow` keeps streaming partial bytes unchanged).
  - `--tail N` applies per run before streaming new lines; without `--tail`, each run starts from byte 0.
- **Strict single-target boundaries:**
  - Multi-target invocation WITHOUT `--follow` is a usage error with a clear hint (`Pass --follow to stream multiple targets, or pass a single target`).
  - Combining multiple targets with `--json`, `--after-cursor`, `--section`, `--match`, `--context`, `--limit-bytes`, or `--path` returns a clear usage error naming the single-target limit.
  - Single-target `noon logs` behavior, output, JSON, and cursors remain completely unchanged.
- **Efficiency:** Build on NOON-111's incremental `FollowLog` reader so following `N` runs reads only newly appended bytes rather than `N` full-file reads every 250ms.
- Update `docs/cli.md`, `docs/design.md`, and `internal/skill/SKILL.md`.

Non-goals: Multi-target non-follow reads; composite cursors; JSON/MCP/HTTP/TUI multi-run streams; sorting by stored timestamps; staying open indefinitely for runs started after `noon logs` began.

Dependencies: NOON-61 (done), NOON-111 (incremental `FollowLog`).

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [x] `task cli:test PKG="./internal/app ./internal/cli" -- -count=1` exits 0: tests cover target deduplication, padded `target | ` prefixes, whole-line interleaving with partial lines held per run until newline/EOF, per-run `--tail`, `--timestamps` placed after the prefix, colorized vs `--color=never` prefixes, awaiting a queued run, exiting once all runs and hooks finish, exit 1 naming orphaned runs, usage errors for multi-target without `--follow` or with `--json`/`--after-cursor`/`--section`/`--match`/`--context`/`--limit-bytes`/`--path`, and unchanged single-target output.
  Evidence: task cli:test PKG="./internal/app ./internal/cli" -- -count=1 exited 0 (app 6.493s, cli 51.507s)
- [x] Isolated CLI check with `bin/noon` following two local fake-shell jobs writing interleaved split chunks (`env -i PATH="$PATH" HOME="$tmp" bin/noon --project "$repo" logs a b --follow --timestamps`) outputs clean whole prefixed lines with no mid-line tearing and exits 0 after both finish; exact commands and output recorded in Notes.
  Evidence: Isolated bin/noon logs a b --follow --timestamps emitted 4 clean whole prefixed timestamped lines with no mid-line tearing and exited 0
- [x] `docs/cli.md`, `docs/design.md`, and `internal/skill/SKILL.md` describe only implemented multi-target follow behavior and limits. `task ci` exits 0.
  Evidence: Updated docs/cli.md, docs/design.md, internal/skill/SKILL.md; task ci exited 0 on d7ff8b0

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci passed on final commit d7ff8b0 (security, check, test, race, smoke)
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1, AC#2, and AC#3 evidence recorded in Notes
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: Diff touches only the 8 files in the modified-file contract plus backlog/NOON-83.md
- [x] No test was deleted, skipped, or weakened
  Evidence: No existing tests deleted, skipped, or weakened
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: CLI help, docs/cli.md, docs/design.md, and internal/skill/SKILL.md updated to match settled contract

## Notes

Commit: d7ff8b0 (feat(logs): follow multiple targets in one stream), merged fast-forward into main and cleaned up worktree .worktrees/noon-83.

Review: single pass over diff and LSP diagnostics (all 5 Go files clean); verified strict 8-file contract, no mid-line tearing, single-target path untouched.

AC#1: `task cli:test PKG="./internal/app ./internal/cli" -- -count=1` exited 0 (internal/app 6.493s, internal/cli 51.507s), covering target deduplication, padded prefixes, whole-line interleaving with partial buffering until newline/EOF, per-run --tail, --timestamps after prefix, colorized vs --color=never, awaiting queued runs, waiting for hooks, exit 1 naming orphaned runs, multi-target usage errors, and unchanged single-target output.

AC#2: Isolated check with `bin/noon` running two concurrent fake-shell jobs writing split chunks (`a`: printf 'a-part1-'; sleep 0.4; printf 'end1\n'; sleep 0.3; printf 'a-part2-'; sleep 0.3; printf 'end2' and `b`: sleep 0.15; printf 'b-part1-'; sleep 0.35; printf 'end1\n'; sleep 0.25; printf 'b-part2-'; sleep 0.3; printf 'end2\n'`) followed by `env -i PATH="$PATH" HOME=/tmp/noon-ac2-83-2 bin/noon --project /tmp/noon-ac2-83-2/repo logs a b --follow --timestamps` exited 0 with output:
  a | 2026-12-05T13:20:19.224-07:00 a-part1-end1
  b | 2026-12-05T13:20:19.379-07:00 b-part1-end1
  a | 2026-12-05T13:20:19.933-07:00 a-part2-end2
  b | 2026-12-05T13:20:19.992-07:00 b-part2-end2

AC#3: Updated docs/cli.md, docs/design.md, and internal/skill/SKILL.md to document implemented multi-target follow behavior and limits; `task ci` exited 0 (security, check, test, race, smoke all green).

## Summary

Implemented multi-target `noon logs TARGET1 TARGET2... --follow` via incremental `app.FollowLogs` with whole-line per-run buffering, padded (optionally ANSI-colored) `target | ` prefixes, post-prefix `--timestamps`, per-run `--tail`, queued run awaiting, hook completion waiting, orphaned run exit-1 reporting, strict single-target flag boundaries, and updated CLI help and docs. Merged at d7ff8b0; `task ci` green.
