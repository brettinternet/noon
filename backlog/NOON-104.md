---
id: NOON-104
title: Include shared-file timezone in job approval digests
status: done
type: bug
priority: high
labels: [security, config]
refs:
  - docs/decisions/decision-2 - Repository-defined-jobs-run-unattended-only-after-approval-of-their-current-definition.md
files:
  - internal/config/config.go
  - internal/config/jobs.go
  - internal/config/jobs_test.go
  - internal/config/edit.go
  - internal/config/edit_test.go
  - internal/config/config_test.go
  - docs/configuration.md
  - docs/design.md
created: 2026-12-05T18:01:37Z
updated: 2026-12-05T19:35:01Z
---

Why: ADR-2 (`docs/decisions/decision-2`) requires approval digests to pin *"every field that affects what runs or when."* Currently, `noon.yaml` or an explicit `--config` file can set top-level `timezone:` (`internal/config/config.go:457`), and `resolveJobs()` (`internal/config/jobs.go:434`) uses `cfg.Timezone` only to convert `until` to UTC—never hashing `timezone` into `job.Digest`. A repository commit changing `timezone: America/Denver` to `timezone: Asia/Tokyo` silently shifts all approved calendar/cron jobs by up to 24 hours without triggering `needs_approval`.

Outcome: When an approval-gated file (`noon.yaml` or explicit `--config`) specifies top-level `timezone:`, that timezone participates in the approval digest of shared jobs that have a `schedule`, so changing or adding/removing a shared `timezone:` revokes approval and surfaces `needs_approval`. Personal timezone overrides (user config `config.yaml`, `.git/noon.yaml`, or `--timezone`) do not alter shared-job digests, and existing shared jobs in files without a shared `timezone:` keep their exact pre-change digests.

Settled contract:
- Track the approval-gated file's explicit `timezone` value on `Config` (e.g., an unexported `sharedTimezone string` set in `applyFile` when `kind == "shared" || kind == "explicit"` and `values["timezone"]` is present).
- For any shared/explicit job with a schedule (`job.Schedule != nil`), if `sharedTimezone != ""`, include `"timezone": sharedTimezone` in the job's canonical digested execution map before computing `job.Digest`.
  - Do NOT include `"timezone"` when no approval-gated file sets `timezone:` (e.g. default `"Local"` or user/local/CLI override only), so existing approved shared jobs without a repo `timezone:` keep their exact existing digests (preserving backward compatibility and legacy hash assertions in `TestJobDigest`).
  - Manual-only shared jobs without `schedule` (and without `until`) are unaffected by timezone (already true for `until`, which converts to UTC in `resolveJobs`).
  - Verify `until` + shared `timezone` behaves consistently across `config.Load`, `config.LoadWithFileOverride`, `config.JobFromSource`, and `config.DigestJobDefinition` (`internal/config/edit.go`).
- Keep `noon add --shared` edit verification (`internal/cli/manage.go`) passing when `noon.yaml` has a top-level `timezone:`: inspect `JobFromSource` and `DigestJobDefinition` call sites in `internal/cli/manage.go` so adding a shared scheduled job to a `noon.yaml` that declares `timezone: UTC` verifies cleanly without spurious digest mismatch.
- Update `docs/configuration.md` and `docs/design.md` digest field lists to mention shared-file `timezone`.

Non-goals: Hashing personal user-config or `.git/noon.yaml` `timezone` into shared-job digests; changing approval behavior for private jobs.

Dependencies: none. Directly implements decision-2 item 3.

Modified-file contract: the files list plus this task record (and internal/cli/manage.go + internal/cli/manage_test.go if `noon add --shared` digest parity needs updating; justify in Notes).

## Acceptance criteria

- [x] `task cli:test PKG=./internal/config -- -count=1` exits 0: tests prove (1) changing `timezone:` in `noon.yaml` or `--config` changes `job.Digest` for scheduled shared jobs, (2) adding or removing `timezone:` in `noon.yaml` changes `job.Digest`, (3) setting or changing `timezone:` in user config, `.git/noon.yaml`, or `--timezone` does NOT change a shared job's `Digest`, and (4) existing shared jobs without a shared `timezone:` retain their exact pre-feature digest (`TestJobDigest` stays intact and unweakened).
  Evidence: AC#1: task cli:test PKG=./internal/config -- -count=1 exited 0 (ok github.com/brettinternet/noon/internal/config 0.196s); TestJobDigest legacy hashes intact and new subtest verifies noon.yaml/--config timezone changes, add/remove, personal override isolation, and Load/LoadWithFileOverride/JobFromSource/DigestJobDefinition parity.
- [x] `task cli:test PKG=./internal/cli -- -run 'TestAdd|TestEnable' -count=1` exits 0: `noon add --shared` in a repo whose `noon.yaml` sets `timezone: UTC` succeeds and approves the newly added job, and editing `timezone:` in `noon.yaml` after `noon enable` transitions scheduled jobs to `needs_approval`.
  Evidence: AC#2: task cli:test PKG=./internal/cli -- -run "TestAdd|TestEnable" -count=1 exited 0 (ok github.com/brettinternet/noon/internal/cli 0.672s); TestAddJobs shared-add with timezone: UTC approves the added job and TestEnableSharedTimezone verifies editing noon.yaml timezone transitions scheduled jobs to needs_approval.
- [x] `docs/configuration.md` and `docs/design.md` document shared-file `timezone` in the approval digest contract. `task ci` exits 0.
  Evidence: AC#3: docs/configuration.md and docs/design.md updated with shared-file timezone digest contract; task ci exited 0 (security, check, test, race, build, smoke all green).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci exited 0 (betterleaks, govulncheck, gofmt, go vet, staticcheck, git-cliff, go test ./..., go test -race ./..., smoke).
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1, AC#2, AC#3 evidence recorded via bl ac check.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: Diff stays within allowed files plus internal/cli/manage.go and internal/cli/manage_test.go (justified in Notes).
- [x] No test was deleted, skipped, or weakened
  Evidence: No test deleted, skipped, or weakened; TestJobDigest pre-feature hashes preserved.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: docs/configuration.md and docs/design.md updated to match implemented shared-file timezone digest behavior.

## Notes

Commit: 0c00e6003afd2ac783d76eb1677bdf3ae05662b4 (merged to main from worktree noon-104, worktree removed). Modified-file justification: updated internal/cli/manage.go and internal/cli/manage_test.go as anticipated in the contract so noon add --shared passes candidate.SharedTimezone() to DigestJobDefinition and verifies cleanly when noon.yaml declares timezone:. Review: single pass confirmed job.execution is cloned before adding timezone so YAML encoding is never polluted, and until+timezone parity holds across Load, LoadWithFileOverride, JobFromSource, and DigestJobDefinition.

## Summary

Tracked explicit shared/explicit-file timezone on Config (sharedTimezone / SharedTimezone()) and included it in scheduled shared job approval digests without polluting job.execution or affecting personal timezone overrides or files without a shared timezone. Updated JobFromSource, DigestJobDefinition, noon add --shared verification, tests, and docs/configuration.md + docs/design.md. Merged to main at 0c00e60.
