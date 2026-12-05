---
id: NOON-115
title: Consolidate duplicated environment-mutation helpers into one shared internal/app helper
status: done
type: chore
priority: low
labels: [runner, cli, scheduler]
files:
  - internal/app/run.go
  - internal/app/hooks.go
  - internal/app/doctor.go
  - internal/cli/run.go
  - internal/scheduler/serve.go
created: 2026-12-05T18:03:19Z
updated: 2026-12-05T20:13:35Z
---

Why: Four byte-for-byte identical environment mutation helpers currently exist across three packages:
- `internal/app/run.go:140` (`setEnvironment`)
- `internal/app/hooks.go:183` (`setHookEnvironment`)
- `internal/cli/run.go:429` (`setRunEnv`)
- `internal/scheduler/serve.go:1137` (`setEnvironment`)

Each removes any existing `KEY=...` entries and appends `KEY=VALUE` only when `VALUE != ""` (so empty strings unset inherited variables). Keeping four identical copies creates drift risk as new `NOON_*` variables (e.g., `NOON_RESULT_FILE`, `NOON_INPUT_*`) are added.

Outcome: One exported helper `app.SetEnv(env []string, name, value string) []string` in `internal/app/run.go` replaces all four duplicates, with zero behavior change.

Settled contract:
- Export `SetEnv(env []string, name, value string) []string` in `internal/app/run.go` with the exact current semantics (strip all entries matching `name=`, append `name+"="+value` iff `value != ""`, returning a fresh slice without mutating the caller's slice).
- Replace calls in `internal/app/hooks.go`, `internal/app/doctor.go`, `internal/cli/run.go`, and `internal/scheduler/serve.go` with `app.SetEnv` and delete the three redundant private copies.

Non-goals: Changing environment variable semantics, adding new environment variables, or refactoring unrelated helpers.

Dependencies: none.

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [x] `rg 'func set.*Env' internal/` returns no matches, and `rg 'SetEnv\(' internal/app internal/cli internal/scheduler` shows all call sites using the single shared helper.
  Evidence: rg 'func set.*Env' internal/ exited 1 (no matches); rg 'SetEnv\(' internal/app internal/cli internal/scheduler exited 0 showing all call sites using SetEnv/app.SetEnv.
- [x] `task ci` exits 0 with zero behavioral changes.
  Evidence: mise exec -- task ci exited 0 on commit 62a63ef with zero behavioral changes.

## Definition of done

- [x] task ci passes on the final commit
  Evidence: mise exec -- task ci exited 0 on final commit 62a63ef.
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1 and AC#2 evidence recorded in both criteria and Implementation Notes.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: git diff --stat on 62a63ef touched only the 5 contract files (internal/app/{run,hooks,doctor}.go, internal/cli/run.go, internal/scheduler/serve.go).
- [x] No test was deleted, skipped, or weakened
  Evidence: No tests were modified, deleted, skipped, or weakened.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: Internal refactor only; no doc or contract changes required.

## Notes

AC#1: rg 'func set.*Env' internal/ exited 1 (0 matches); rg 'SetEnv\(' internal/app internal/cli internal/scheduler exited 0 with all call sites in internal/app/{run,hooks,doctor}.go, internal/cli/run.go, and internal/scheduler/serve.go using SetEnv/app.SetEnv.
AC#2: mise exec -- task ci exited 0 on final commit 62a63ef.
Review: single pass confirmed exact semantic parity, unused strings import removed from internal/app/hooks.go, diff strictly within the 5-file contract. Merged fast-forward to main as 62a63ef and removed worktree/branch noon-115.

## Summary

Exported app.SetEnv in internal/app/run.go and replaced all call sites in internal/app/hooks.go, internal/app/doctor.go, internal/cli/run.go, and internal/scheduler/serve.go, deleting the three redundant private helpers. Verified with rg and task ci; committed and fast-forward merged to main as 62a63ef; removed worktree and branch noon-115.
