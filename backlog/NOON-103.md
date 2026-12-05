---
id: NOON-103
title: Contain vars_file and prompt_file within project root for shared configs
status: done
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
updated: 2026-12-05T19:35:03Z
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

- [x] `task cli:test PKG=./internal/config -- -count=1` exits 0: tests prove shared `noon.yaml` and explicit `--config` reject absolute `vars_file`, `../` escaping `vars_file`, and symlink-escaping `vars_file` (even for absent targets via escaping symlink parent) without leaking file contents; `VarsFilePaths` does not return escaped shared paths; private `.git/noon.yaml`, `.git/noon.d/*.yaml`, and user `config.yaml` still allow external and `~` `vars_file` paths.
  Evidence: AC#1: task cli:test PKG=./internal/config -- -count=1 exited 0; TestVarsFileContainment verifies shared noon.yaml and explicit --config reject absolute, ../, nested ../, symlink, dangling symlink, and escaping-symlink-dir vars_file without leaking contents; VarsFilePaths skips escaped shared paths; private .git/noon.yaml, .git/noon.d/*.yaml, and user config.yaml retain external and ~ paths.
- [x] `task cli:test PKG=./internal/config -- -count=1` exits 0: tests prove shared `noon.yaml` and `--config` reject `../` traversal and symlink-escaping `prompt_file` paths while keeping in-repo relative `prompt_file` and private external/`~` `prompt_file` working.
  Evidence: AC#2: task cli:test PKG=./internal/config -- -count=1 exited 0; TestPromptFileContainment verifies shared noon.yaml, explicit --config, and JobFromSource reject absolute, ../, symlink, dangling symlink, and escaping-symlink-dir prompt_file while keeping in-repo relative/symlink/absent prompt_file and private external/~ prompt_file working.
- [x] Isolated CLI smoke with `bin/noon` on a temp repo containing a `noon.yaml` with `vars_file: /etc/hosts` or `vars_file: ../outside.env` (`env -i PATH="$PATH" HOME="$tmp" bin/noon --project "$repo" list`) exits non-zero with a containment error and never echoes contents from `outside.env`.
  Evidence: AC#3: Isolated bin/noon smoke (env -i PATH=/Users/brett/.pi/agent/bin:/Users/brett/.local/share/mise/installs/aqua-fish-shell-fish-shell/4.9.3/fish.pkg/Payload/usr/local/bin:/Users/brett/.local/share/mise/installs/github-brettinternet-worklease/latest/bin:/Users/brett/.local/share/mise/installs/github-brettinternet-display-panel/latest:/Users/brett/.local/share/mise/installs/github-brettinternet-hum/latest:/Users/brett/.local/share/mise/installs/github-brettinternet-noon/latest:/Users/brett/.local/share/mise/installs/github-brettinternet-tell/latest:/Users/brett/.local/share/mise/installs/github-brettinternet-backlog/latest:/Users/brett/.local/share/mise/installs/go/1.27.4/bin:/Users/brett/.local/share/mise/installs/bun/latest/bin:/Users/brett/.local/share/mise/installs/k9s/latest:/Users/brett/.local/share/mise/installs/hunk/latest:/Users/brett/.local/share/mise/installs/gh/latest/gh_2.106.1_macOS_arm64/bin:/Users/brett/.local/share/mise/installs/biome/latest:/Users/brett/.local/share/mise/installs/vfox-jdx-vfox-eza/latest:/Users/brett/.local/share/mise/installs/ast-grep/latest:/Users/brett/.local/share/mise/installs/go-golang-org-x-tools-gopls/latest/bin:/Users/brett/.local/share/mise/installs/npm-pyright/latest/bin:/Users/brett/.local/share/mise/installs/npm-typescript/7/bin:/Users/brett/.local/share/mise/installs/npm-typescript-language-server/latest/bin:/Users/brett/.local/share/mise/installs/npm-bash-language-server/latest/node_modules/.bin:/Users/brett/.local/share/mise/installs/npm-bash-language-server/latest/bin:/Users/brett/.local/share/mise/installs/npm-yaml-language-server/latest/node_modules/.bin:/Users/brett/.local/share/mise/installs/npm-yaml-language-server/latest/bin:/Users/brett/.local/share/mise/installs/npm-vscode-langservers-extracted/latest/node_modules/.bin:/Users/brett/.local/share/mise/installs/npm-vscode-langservers-extracted/latest/bin:/Users/brett/.local/share/mise/installs/erlang/latest/bin:/Users/brett/.local/share/mise/installs/elixir/1.20.5-otp-29/bin:/Users/brett/.local/share/mise/installs/elixir/1.20.5-otp-29/.mix/escripts:/Users/brett/.local/share/mise/installs/github-elixir-lsp-elixir-ls/latest:/Users/brett/.local/share/mise/installs/lima/latest/bin:/Users/brett/.local/share/mise/installs/colima/latest:/Users/brett/.local/share/mise/installs/docker-cli/latest/docker:/Users/brett/.local/share/mise/installs/docker-compose/latest:/Users/brett/.local/share/mise/installs/github-dicklesworthstone-destructive-command-guard/latest:/Users/brett/.local/share/mise/installs/npm-earendil-works-pi-coding-agent/latest/node_modules/.bin:/Users/brett/.local/share/mise/installs/npm-earendil-works-pi-coding-agent/latest/bin:/Users/brett/.local/share/mise/installs/npm-anthropic-ai-claude-code/latest/bin:/Users/brett/.local/share/mise/installs/codex/latest/bin:/Users/brett/.local/share/mise/installs/task/latest:/Users/brett/.local/share/mise/installs/tmux/latest:/Users/brett/.local/share/mise/installs/neovim/latest/bin:/Users/brett/.local/share/mise/installs/tree-sitter/latest:/Users/brett/.local/share/mise/installs/sops/latest:/Users/brett/.local/share/mise/installs/lazygit/latest:/Users/brett/.local/share/mise/installs/yazi/latest/yazi-aarch64-apple-darwin:/Users/brett/.local/share/mise/installs/delta/latest/delta-0.23.0-aarch64-apple-darwin:/Users/brett/.local/share/mise/installs/slsa-verifier/latest:/Users/brett/.local/share/mise/installs/cosign/latest:/Users/brett/.local/share/mise/installs/gdu/latest:/Users/brett/.local/share/mise/installs/herdr/latest:/Users/brett/.local/share/mise/installs/github-max-sixty-worktrunk/latest:/Users/brett/.local/share/mise/installs/python/latest/bin:/Users/brett/.local/share/mise/installs/uv/latest/uv-aarch64-apple-darwin:/Users/brett/.local/share/mise/installs/pypi-apprise/latest/bin:/Users/brett/.local/share/mise/installs/node/latest/bin:/Users/brett/.local/share/mise/installs/aqua-nushell-nushell/latest/nu-0.117.0-aarch64-apple-darwin:/Users/brett/.local/share/mise/installs/atuin/latest/atuin-aarch64-apple-darwin:/Users/brett/.local/share/mise/installs/direnv/latest:/Users/brett/.local/share/mise/installs/usage/latest/.mise-bins:/Users/brett/.local/share/mise/installs/bat/latest/bat-v0.27.0-aarch64-apple-darwin:/Users/brett/.local/share/mise/installs/fd/latest/fd-v10.5.2-aarch64-apple-darwin:/Users/brett/.local/share/mise/installs/fzf/latest:/Users/brett/.local/share/mise/installs/rg/latest/ripgrep-16.0.0-aarch64-apple-darwin:/Users/brett/.local/share/mise/installs/zoxide/latest:/Users/brett/.local/share/mise/installs/yq/latest:/Users/brett/.local/share/mise/installs/jq/latest:/Users/brett/.local/share/mise/installs/lua-language-server/latest/bin:/Users/brett/.local/share/mise/installs/marksman/latest:/Users/brett/.local/share/mise/installs/ruff/latest/ruff-aarch64-apple-darwin:/Users/brett/.local/share/mise/installs/taplo/latest:/Users/brett/.local/share/mise/shims:/Users/brett/.zinit/plugins/mise/mise/bin:/Users/brett/.zinit/plugins/usage:/Users/brett/.zinit/plugins/atuinsh---atuin/atuin-aarch64-apple-darwin:/Users/brett/.zinit/plugins/direnv---direnv:/Users/brett/.bun/bin:/Users/brett/.npm-global/bin:/Users/brett/.local/bin:/Users/brett/.go/bin:/Users/brett/.cargo/bin:/Users/brett/.bin:/opt/bin:/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/System/Cryptexes/App/usr/bin:/usr/bin:/bin:/usr/sbin:/sbin:/var/run/com.apple.security.cryptexd/codex.system/bootstrap/usr/local/bin:/var/run/com.apple.security.cryptexd/codex.system/bootstrap/usr/bin:/var/run/com.apple.security.cryptexd/codex.system/bootstrap/usr/appleinternal/bin:/pkg/env/global/bin:/Library/Apple/usr/bin:/usr/local/MacGPG2/bin:/Users/brett/.zinit/plugins/mise:/Users/brett/.zinit/plugins/atuinsh---atuin:/Users/brett/.zinit/polaris/bin:/Applications/Ghostty.app/Contents/MacOS:/Users/brett/.config/emacs/bin HOME=/tmp/noon-ac3-home bin/noon --project /tmp/noon-ac3-smoke/repo list) exited 1 for vars_file: /etc/hosts ('vars_file: must be a relative path within the project root') and exited 1 for vars_file: ../outside.env ('vars_file: must stay within the project root') without echoing outside.env contents.
- [x] `docs/configuration.md` and `docs/design.md` document the project-root containment rule for shared `vars_file` and `prompt_file`. `task ci` exits 0.
  Evidence: AC#4: docs/configuration.md and docs/design.md document project-root containment for shared vars_file and prompt_file; task ci exited 0 (security, check, test, race, smoke all green).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci passed on commit 9814e94 (rebased cleanly onto main as 8e8ba9d; focused internal/config and internal/app tests re-verified green after rebase).
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1-AC#4 evidence lines recorded under each criterion with commands and observed results.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: Diff matches modified-file contract; internal/app/run.go and internal/app/run_test.go justified in Implementation Notes for runtime shared prompt_file containment.
- [x] No test was deleted, skipped, or weakened
  Evidence: No test was deleted, skipped, or weakened; added TestVarsFileContainment, TestPromptFileContainment, and TestRunSpecSharedPromptFileContainment.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: docs/configuration.md and docs/design.md match the implemented containment rules.

## Notes

Implemented project-root containment (config.ContainProjectPath) for shared noon.yaml and explicit --config vars_file and prompt_file (commit 8e8ba9d, merged ff-only to main). Also added runtime shared prompt_file containment in internal/app/run.go with regression test in internal/app/run_test.go as permitted by the modified-file contract so post-load symlink swaps are rejected. Single review pass found no defects.

## Summary

Added config.ContainProjectPath to enforce project-root lexical and symlink containment for shared noon.yaml and explicit --config vars_file and prompt_file (load time, VarsFilePaths, JobFromSource, and runtime app.RunSpec), while preserving external and ~ paths for private configs. Committed as 8e8ba9d, merged to main, and removed worktree noon-103.
