---
id: NOON-103
title: Contain vars_file and prompt_file within project root for shared configs
status: todo
type: bug
priority: high
labels: [security, config]
refs:
  - docs/decisions/decision-2 - Repository-defined-jobs-run-unattended-only-after-approval-of-their-current-definition.md
files:
  - internal/config/config.go
  - internal/config/vars.go
  - internal/config/vars_test.go
  - internal/config/jobs.go
  - internal/config/jobs_test.go
  - internal/config/edit.go
  - internal/config/config_test.go
  - docs/configuration.md
  - docs/design.md
created: 2026-12-05T17:56:16Z
updated: 2026-12-05T18:01:37Z
---

Why: Untrusted repository configs (`noon.yaml` or `--config`) can currently read arbitrary host `.env`-formatted files during read-only inspection before `noon enable`.
- In `internal/config/vars.go`, `resolveDocumentVars` / `readVarsFile` accepts absolute paths and `../` traversal for `vars_file` with no containment check. Because `expandDocument` runs during `config.Load`, read-only commands (`noon`, `noon list --json`, `noon status`, `noon doctor`, stdio MCP `list_jobs`) open any readable host file and interpolate its values into `cwd`, `schedule`, `env_file`, `prompt_file`, `timeout`, etc., which then appear in CLI/JSON/MCP output or parse errors.
- Similarly, `prompt_file` in `internal/config/jobs.go` (`parseJob`, around line 582) only rejects `filepath.IsAbs(text)` for shared files, allowing `../../` traversal or symlinks escaping the repository root.
- `config.VarsFilePaths` (`internal/config/vars.go`) also resolves shared `vars_file` paths without checking containment, letting the scheduler `stat()` arbitrary host files.

Outcome: Shared configuration files (`noon.yaml` and explicit `--config`) can only reference `vars_file` and `prompt_file` paths that are relative to the project root and resolve strictly within the canonical project root (after resolving symlinks). Private configuration files (`.git/noon.yaml`, `.git/noon.d/*.yaml`, and user `config.yaml`) continue to allow external and `~`-expanded paths.

Settled contract:
- Shared/explicit `vars_file` (`!private` in `expandDocument` / `resolveDocumentVars` and `shared[configPath]` in `VarsFilePaths`):
  1. Reject absolute paths (`filepath.IsAbs`) and paths traversing outside the project root (`..` segments escaping `project`) before opening or stat-ing the file.
  2. Resolve symlinks along the path (using canonicalized `project` and `canonicalPath` / `filepath.EvalSymlinks` on the candidate path and its existing ancestors, matching `within()` in `internal/config/config.go`) and reject any symlink target resolving outside `project`.
  3. Missing optional `vars_file` whose lexical and ancestor-resolved path stays within `project` still behaves as absent (`Present: false`, empty vars map), while an escaping path or symlink escaping `project` fails load with a clear diagnostic referencing `vars_file`.
  4. `VarsFilePaths` ignores/skips any shared `vars_file` that escapes `project` so the scheduler never stats files outside the repo.
- Shared/explicit `prompt_file` (`!private` in `parseJob` / `resolveJobs`):
  1. Reject absolute paths, `../` escapes outside `project`, and symlinks whose target (or existing ancestor) resolves outside canonical `project`.
  2. Keep `prompt_file` validation working when `JobFromSource` (`internal/config/edit.go`) validates shared job snippets with `project` passed in.
  3. Note: an absent `prompt_file` within the project root remains allowed at config-load time (prompts are read at run time), provided no existing parent symlink escapes `project`; at run time (`internal/app/run.go` or runner), if a shared `prompt_file` becomes a symlink escaping `project` after load, check or document clearly whether load-time + runtime validation applies (prefer checking containment in both config load and `readPromptFile` when the job is shared).
- Private files (`.git/noon.yaml`, `.git/noon.d/*.yaml`, user `config.yaml`) retain existing `~` expansion and external path support.
- Update `docs/configuration.md` and `docs/design.md` security/config boundary descriptions to state this containment rule clearly.

Non-goals: Changing `env_file` or `cwd` runtime rules beyond existing documentation; sandboxing executed job commands; reading `prompt_file` contents into approval digests (decision-2 item 4).

Dependencies: none. Aligns with decision-2.

Modified-file contract: internal/config/config.go, internal/config/vars.go, internal/config/vars_test.go, internal/config/jobs.go, internal/config/jobs_test.go, internal/config/edit.go, internal/config/config_test.go, docs/configuration.md, docs/design.md (plus internal/app/run.go and its test if runtime shared prompt_file containment is added; justify in Notes), plus this task record.

## Acceptance criteria

- [ ] `task cli:test PKG=./internal/config -- -count=1` exits 0: tests prove shared `noon.yaml` and explicit `--config` reject absolute `vars_file`, `../` escaping `vars_file`, and symlink-escaping `vars_file` (even for absent targets via escaping symlink parent) without leaking file contents; `VarsFilePaths` does not return escaped shared paths; private `.git/noon.yaml`, `.git/noon.d/*.yaml`, and user `config.yaml` still allow external and `~` `vars_file` paths.
- [ ] `task cli:test PKG=./internal/config -- -count=1` exits 0: tests prove shared `noon.yaml` and `--config` reject `../` traversal and symlink-escaping `prompt_file` paths while keeping in-repo relative `prompt_file` and private external/`~` `prompt_file` working.
- [ ] Isolated CLI smoke with `bin/noon` on a temp repo containing a `noon.yaml` with `vars_file: /etc/hosts` or `vars_file: ../outside.env` (`env -i PATH="$PATH" HOME="$tmp" bin/noon --project "$repo" list`) exits non-zero with a containment error and never echoes contents from `outside.env`.
- [ ] `docs/configuration.md` and `docs/design.md` document the project-root containment rule for shared `vars_file` and `prompt_file`. `task ci` exits 0.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
