---
id: NOON-127
title: Resolve cwd against project root in config.JobFromSource for one-time and temporary jobs
status: todo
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
updated: 2026-12-24T19:48:44Z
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

- [ ] task cli:test PKG=./internal/config -- -count=1 exits 0 and covers config.JobFromSource resolving default ".", relative, and absolute cwd against project, matching config.Load and DigestJobDefinition digests, and not serializing the resolved absolute cwd when passed back through config.AddJob.
- [ ] task cli:test PKG=./internal/cli -- -run "TestTemporaryJobs|TestOneTimeJobCLI" -count=1 exits 0 and covers creating a one-time and temporary job in a temp project, loading/listing and running from a different working directory, asserting cwd equals the canonical project path, executed pwd equals the project path, and stored definition YAML does not persist the absolute path.
- [ ] After task cli:build, running bin/noon --project "$noon_ac_proj" from /tmp in an isolated temp HOME and NOON_STATE_DIR: add t --once --in 1h --json -- /bin/sh -c pwd, list --json, and run t all exit 0; list --json reports cwd equal to the canonical project path (not "."); and run t outputs the canonical project path.
- [ ] task ci exits 0.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
