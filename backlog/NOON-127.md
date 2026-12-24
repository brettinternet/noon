---
id: NOON-127
title: Resolve cwd against project root in config.JobFromSource for one-time and temporary jobs
status: done
type: bug
priority: high
labels: [config, cli, scheduler]
refs:
  - docs/decisions/decision-7 - One-time-jobs-are-state-backed-definitions-that-end-after-their-run.md
files:
  - internal/config/edit.go
  - internal/config/edit_test.go
  - internal/config/jobs_test.go
  - internal/cli/manage_test.go
created: 2026-12-24T19:48:40Z
updated: 2026-12-24T19:58:15Z
---

Why: Validated empirically against HEAD (b0eeafc): creating a one-time or temporary job (e.g. `noon --project "$proj" add t --once --in 1h -- /bin/sh -c pwd`) reports `"cwd": "."` in both `noon add --json` and `noon list --json`. When executed by the background scheduler service or via `noon --project "$proj" run t` from outside the project directory, the job runs in the scheduler/caller process working directory instead of the project root, causing relative paths (such as scripts or `.git/noon.d/prompt.md`) to fail with "No such file or directory". Foreground `noon run` from inside the repo and `noon doctor` (`os.Stat(".")` at `internal/app/doctor.go:156`) hide the bug.

Root cause: `(*Config).applyJobs` (`internal/config/jobs.go:340`) resolves `job.CWD = resolvePath(cfg.Project, job.CWD)` after `parseJob`, but `config.JobFromSource` (`internal/config/edit.go:194`) calls `parseJob` (which defaults `job.CWD = "."` at `internal/config/jobs.go:566`) without resolving `parsed.CWD` against `project`. Every caller inherits the unresolved `"."` (or relative `cwd`): `app.MergeTemporaryRows` (`internal/app/manage.go:76`), `app.AddTemporaryJob` (`internal/app/manage.go:165`), `app.AddOneTimeJob` (`internal/app/manage.go:272`), `cli/manage.go:380,385` (including `app.MissingCommand` at line 438), and `cli/verify.go:28,32`. `app.RunSpec` (`internal/app/run.go:39`) and `app.RunHook` (`internal/app/hooks.go:187`) pass `Dir: job.CWD` straight through to the runner.

Outcome:
- `config.JobFromSource` resolves `parsed.CWD = resolvePath(project, parsed.CWD)` right after `parseJob` succeeds, matching `(*Config).applyJobs` (and keeping `resolvePath("", ".") == "."` when `project` is empty).
- Stored SQLite definitions (`temporary_jobs.definition`) and approval/job digests do not change: resolution updates only the in-memory `Job.CWD` after `parseJob` records raw fields in `job.execution`, so existing rows are fixed at load time without migration.
- Round-tripping a `Job` returned by `JobFromSource` through `config.AddJob` / `jobFields` (`internal/config/edit.go:296-322`) does not persist the resolved absolute `cwd` into YAML.
- `noon list --json` and `noon add --once/--temporary --json` report an absolute project `cwd`, and one-time/temporary jobs execute in the project root regardless of scheduler or caller working directory.

Scope: `config.JobFromSource` cwd resolution in `internal/config/edit.go` plus focused regression tests in `internal/config` and `internal/cli`.

Non-goals: Changing stored `temporary_jobs.definition` YAML or job digests; migrating existing SQLite rows; adding a `--cwd` flag to `noon add`.

Modified-file contract: `internal/config/edit.go`, `internal/config/edit_test.go`, `internal/config/jobs_test.go`, `internal/cli/manage_test.go`, plus this task record. Justify other paths in Implementation Notes before changing them.

Dependencies: none.

## Acceptance criteria

- [x] task cli:test PKG=./internal/config -- -count=1 exits 0 and covers config.JobFromSource resolving default ".", relative, and absolute cwd against project, matching config.Load and DigestJobDefinition digests, and not serializing the resolved absolute cwd when passed back through config.AddJob.
  Evidence: task cli:test PKG=./internal/config -- -count=1 -> exit 0 (ok internal/config); new TestJobFromSourceResolvesCWD covers default ".", relative, absolute cwd vs config.Load, digest parity with Load and DigestJobDefinition, and AddJob round-trip not serializing the absolute cwd; fails on pre-fix code (source=".")
- [x] task cli:test PKG=./internal/cli -- -run "TestTemporaryJobs|TestOneTimeJobCLI" -count=1 exits 0 and covers creating a one-time and temporary job in a temp project, loading/listing and running from a different working directory, asserting cwd equals the canonical project path, executed pwd equals the project path, and stored definition YAML does not persist the absolute path.
  Evidence: task cli:test PKG=./internal/cli -- -run "TestTemporaryJobs|TestOneTimeJobCLI" -count=1 -> exit 0; TestOneTimeJobCLI now adds --once and --temporary jobs, asserts add/list cwd == canonical project, runs both via --project from another dir with pwd output == project, and stored temporary_jobs.definition contains no cwd/abs path; fails on pre-fix code (cwd:.)
- [x] After task cli:build, running bin/noon --project "$noon_ac_proj" from /tmp in an isolated temp HOME and NOON_STATE_DIR: add t --once --in 1h --json -- /bin/sh -c pwd, list --json, and run t all exit 0; list --json reports cwd equal to the canonical project path (not "."); and run t outputs the canonical project path.
  Evidence: task cli:build then bin/noon --project $noon_ac_proj from /tmp with temp HOME/NOON_STATE_DIR: add t --once --in 1h --json -- /bin/sh -c pwd exit 0, list --json exit 0 with cwd=/private/tmp/noon-127-ac3.T8PcLT/proj (canonical), run t exit 0 printing /private/tmp/noon-127-ac3.T8PcLT/proj
- [x] task ci exits 0.
  Evidence: task ci -> exit 0 (fmt, vet, staticcheck, tests, govulncheck, build, smoke) on tree committed as ea4f06c

## Definition of done

- [x] task ci passes on the final commit
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [x] No test was deleted, skipped, or weakened
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled

## Notes

Implemented in ea4f06c: config.JobFromSource sets parsed.CWD = resolvePath(project, parsed.CWD) after parseJob, matching applyJobs. job.execution keeps the raw cwd, so digests and stored definitions are unchanged. Diff stays within contract (edit.go, jobs_test.go, manage_test.go; edit_test.go untouched). No tests removed/weakened; no docs change needed (behavior now matches documented project-relative cwd). Env note: mise binary absent from PATH in this pane; ran task targets via a local shim forwarding 'mise exec TOOLS -- CMD' to pinned mise install bins.
AC#1: task cli:test PKG=./internal/config -- -count=1 -> exit 0 (ok internal/config); new TestJobFromSourceResolvesCWD covers default ".", relative, absolute cwd vs config.Load, digest parity with Load and DigestJobDefinition, and AddJob round-trip not serializing the absolute cwd; fails on pre-fix code (source=".")
AC#2: task cli:test PKG=./internal/cli -- -run "TestTemporaryJobs|TestOneTimeJobCLI" -count=1 -> exit 0; TestOneTimeJobCLI now adds --once and --temporary jobs, asserts add/list cwd == canonical project, runs both via --project from another dir with pwd output == project, and stored temporary_jobs.definition contains no cwd/abs path; fails on pre-fix code (cwd:.)
AC#3: task cli:build then bin/noon --project $noon_ac_proj from /tmp with temp HOME/NOON_STATE_DIR: add t --once --in 1h --json -- /bin/sh -c pwd exit 0, list --json exit 0 with cwd=/private/tmp/noon-127-ac3.T8PcLT/proj (canonical), run t exit 0 printing /private/tmp/noon-127-ac3.T8PcLT/proj
AC#4: task ci -> exit 0 (fmt, vet, staticcheck, tests, govulncheck, build, smoke) on tree committed as ea4f06c
