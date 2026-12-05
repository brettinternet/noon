---
id: NOON-105
title: Preserve explicit config_file when adding local, shared, or temporary jobs
status: done
type: bug
priority: high
labels: [store, cli]
refs:
  - docs/decisions/decision-2 - Repository-defined-jobs-run-unattended-only-after-approval-of-their-current-definition.md
files:
  - internal/store/temporary.go
  - internal/store/approval.go
  - internal/store/approval_test.go
  - internal/store/store_test.go
  - internal/app/manage.go
  - internal/cli/manage.go
  - internal/cli/manage_test.go
  - docs/cli.md
created: 2026-12-05T18:01:38Z
updated: 2026-12-05T19:34:24Z
---

Why: Two store write paths silently wipe `projects.config_file` on an already-enabled project:
1. `internal/store/temporary.go:148` (`CreateTemporaryJob`) executes:
   `UPDATE projects SET enabled=1, enabled_at=CASE WHEN enabled=0 THEN ? ELSE enabled_at END, config_file=NULL WHERE id=?`
2. `internal/store/approval.go:140` (`EnableAddedJob`) executes:
   `ON CONFLICT(path) DO UPDATE SET enabled=1, ..., config_file=excluded.config_file`

If a checkout was enabled with `noon --config ci/noon.yaml enable`, running `noon add ... --temporary` or `noon add ...` (without `--config`) silently overwrites `projects.config_file` with `NULL`, flipping the checkout out of explicit-config mode and unscheduling `ci/noon.yaml`'s jobs on the next scheduler tick.

Outcome: Explicit `config_file` enablement is never silently clobbered by `noon add` or `noon add --temporary`.

Settled contract:
- **Store layer (`internal/store/temporary.go`):**
  - `CreateTemporaryJob` must preserve an enabled project's `config_file`:
    `UPDATE projects SET enabled=1, enabled_at=CASE WHEN enabled=0 THEN ? ELSE enabled_at END, config_file=CASE WHEN enabled=0 THEN NULL ELSE config_file END WHERE id=?`
  - Preserving the `WHEN enabled=0 THEN NULL` branch keeps the existing intentional test in `internal/store/store_test.go:903-916` where reactivating a **disabled** project with an old `config_file` clears the stale `config_file`.
  - When enabling a disabled project via `--config FILE add --temporary`, record `FILE` as `config_file` (e.g., via an optional `ConfigFile *string` on `TemporaryJob` or parameter) rather than `NULL`.
- **Store layer (`internal/store/approval.go`):**
  - `EnableAddedJob` must check the existing row's `enabled` and `config_file` inside the transaction. If `wasEnabled` is true and the existing `config_file` differs from the passed `configFile` (e.g., existing non-NULL `config_file` when `configFile == nil`, or different path), return a typed sentinel error (e.g., `ErrConfigModeConflict`) instead of silently overwriting `config_file`.
- **App & CLI layer (`internal/app/manage.go`, `internal/cli/manage.go`):**
  - In `internal/cli/manage.go:53`, `setting(cmd, "config") != nil` currently rejects all `noon --config FILE add ...` invocations. Keep refusing file-editing `noon --config FILE add ...` (cannot edit explicit config file), **except** allow `noon --config FILE add NAME --temporary ...` because temporary jobs live in SQLite and never edit `FILE` (while still checking name collisions, timezone, and agents against `FILE`).
  - Before writing any YAML file in `addJob` (or inserting a temporary job in `app.AddTemporaryJob`), check the project's stored enablement via `store.OpenExisting` / `ApprovalForProject`:
    - If the project is currently `enabled=1` with a non-NULL `config_file`, and the user ran automatic `noon add` (no `--config`) or `noon --config OTHER add --temporary`: fail cleanly BEFORE writing `noon.yaml`/`.git/noon.yaml` or inserting the temporary job, naming the active explicit `config_file` and giving an actionable hint (`Edit <file> directly`, `Use --config <file>` for `--temporary`, or `Run noon enable to switch to automatic config`).
    - If the project is currently `enabled=1` with `config_file == NULL` (automatic) and the user ran `noon --config FILE add --temporary`: fail cleanly naming the mismatch.
- Update `docs/cli.md` to document `noon add --temporary` with `--config` and the conflict guard.

Non-goals: Editing explicit `--config` YAML files via `noon add`; changing `noon enable`'s explicit ability to switch config mode.

Dependencies: none.

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [x] `task cli:test PKG=./internal/store -- -count=1` exits 0: tests prove (1) `CreateTemporaryJob` preserves `projects.config_file` when `enabled=1`, (2) `CreateTemporaryJob` still clears a stale `config_file` when reactivating a disabled (`enabled=0`) project without explicit config (existing `store_test.go` test stays intact), and (3) `EnableAddedJob` refuses to overwrite a mismatched `config_file` when `enabled=1`.
  Evidence: task cli:test PKG=./internal/store -- -count=1 exited 0 (ok github.com/brettinternet/noon/internal/store 3.769s): verified CreateTemporaryJob preserves config_file when enabled=1, clears stale config_file when enabled=0 without ConfigFile, records ConfigFile when reactivating disabled project with explicit config, and EnableAddedJob returns ErrConfigModeConflict on mismatched config_file.
- [x] `task cli:test PKG=./internal/cli -- -run 'TestAdd' -count=1` exits 0: after `noon --config ci/noon.yaml enable`, (1) `noon add local "every 1h" -- true` fails without writing `.git/noon.yaml` or changing `projects.config_file`, (2) `noon add watch --temporary --for 1h -- true` without `--config` fails cleanly hinting `--config ci/noon.yaml` without clobbering `config_file`, and (3) `noon --config ci/noon.yaml add watch --temporary --for 1h -- true` succeeds, checks collisions against `ci/noon.yaml`, and keeps `projects.config_file` pointing at `ci/noon.yaml`.
  Evidence: task cli:test PKG=./internal/cli -- -run 'TestAdd' -count=1 exited 0 (ok github.com/brettinternet/noon/internal/cli 0.473s): verified after noon --config ci/noon.yaml enable that automatic add fails without writing .git/noon.yaml or clobbering config_file, temporary add without --config fails hinting --config ci/noon.yaml, and --config ci/noon.yaml add --temporary checks collisions against ci/noon.yaml, succeeds, and preserves config_file.
- [x] `docs/cli.md` accurately describes `--temporary` and explicit-config behavior. `task ci` exits 0.
  Evidence: docs/cli.md updated for --temporary with --config and explicit_config conflict guards; task ci exited 0 (security, check, test, race, build, smoke all passed).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci passed (security, gofmt, vet, staticcheck, git-cliff, go test ./..., go test -race ./..., build, smoke) and focused store/cli tests passed on rebased commit c9296af.
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1, AC#2, and AC#3 each recorded with command and observed result.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: Diff touches only the 8 files in the modified-file contract: docs/cli.md, internal/app/manage.go, internal/cli/manage.go, internal/cli/manage_test.go, internal/store/approval.go, internal/store/approval_test.go, internal/store/store_test.go, internal/store/temporary.go.
- [x] No test was deleted, skipped, or weakened
  Evidence: All existing tests preserved intact; added targeted regression tests only.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: docs/cli.md updated to match implemented --temporary and explicit_config behavior.

## Summary

Preserved projects.config_file in CreateTemporaryJob (with optional ConfigFile for explicit-config reactivation), added ErrConfigModeConflict guard in EnableAddedJob, added app.CheckAddConfigMode before YAML writes or temporary job insertion, allowed noon --config FILE add --temporary, updated docs/cli.md, and added store/CLI regression tests. Merged to main as c9296af and removed worktree noon-105.
