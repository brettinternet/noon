---
id: NOON-115
title: Consolidate duplicated environment-mutation helpers into one shared internal/app helper
status: todo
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
updated: 2026-12-05T18:03:20Z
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

- [ ] `rg 'func set.*Env' internal/` returns no matches, and `rg 'SetEnv\(' internal/app internal/cli internal/scheduler` shows all call sites using the single shared helper.
- [ ] `task ci` exits 0 with zero behavioral changes.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
