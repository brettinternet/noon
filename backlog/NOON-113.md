---
id: NOON-113
title: Make global concurrent-run limit configurable in user config
status: todo
type: feature
priority: medium
labels: [config, scheduler, ops]
refs:
  - docs/decisions/decision-1 - One-per-user-foreground-scheduler-supervised-by-the-OS-or-container.md
  - docs/decisions/decision-6 - An-optional-web-viewer-is-an-authenticated-adapter-on-the-scheduler-listener.md
files:
  - internal/config/serve.go
  - internal/config/config_test.go
  - internal/scheduler/plan.go
  - internal/scheduler/plan_test.go
  - internal/scheduler/serve.go
  - internal/scheduler/serve_test.go
  - internal/cli/serve.go
  - internal/cli/serve_test.go
  - noon.schema.json
  - docs/configuration.md
  - docs/cli.md
  - docs/design.md
created: 2026-12-05T18:03:19Z
updated: 2026-12-05T18:03:19Z
---

Why: `internal/scheduler/plan.go:179,182,186` hardcodes a global ceiling of `4` concurrent runs across all enabled projects (`running < 4`). Coding-agent jobs routinely run 10–30 minutes; users running Noon across 5+ repositories (or using `parallel: true` jobs) hit silent global starvation behind 4 slots and risk hitting the 1-hour queue expiry with no way to tune host capacity.

Outcome: Users can configure `serve.max_concurrent_runs` in user config (`~/.config/noon/config.yaml`, default `4`, valid range `1..64`), and `noon serve` passes that limit to the pure dispatch planner.

Settled contract:
- **User config (`internal/config/serve.go`, `noon.schema.json`):**
  - Add `MaxConcurrentRuns int` to `config.Serve` (YAML key `serve.max_concurrent_runs`).
  - Default when omitted: `4` (preserving exact existing behavior; expose a constant e.g. `config.DefaultMaxConcurrentRuns = 4` and `MaxMaxConcurrentRuns = 64`).
  - Validation: must be a YAML integer between `1` and `64` inclusive; reject strings, booleans, 0, negative values, or values `> 64` with a clear YAML-path diagnostic (`serve.max_concurrent_runs`).
  - Allowed ONLY in user config (`~/.config/noon/config.yaml`), rejected in `noon.yaml`, `.git/noon.yaml`, `.git/noon.d/*.yaml`, and `--config` files (already enforced by the `serve:` guard in `internal/config/config.go:484`), so a repository commit can never raise host concurrency.
  - Importantly: `serve.max_concurrent_runs` does **NOT** require `serve.listen`! Update `applyServe` so setting `serve: { max_concurrent_runs: 8 }` without `serve.listen` is valid (only `api_token_file` and `web_token_file` require `serve.listen`).
  - Update `noon.schema.json` with `serve.max_concurrent_runs` (`type: integer, minimum: 1, maximum: 64`).
- **Scheduler planner & loop (`internal/scheduler/plan.go`, `serve.go`, `internal/cli/serve.go`):**
  - Keep `Dispatch` pure! Either add `DispatchWithLimit(now time.Time, jobs []JobInput, runs []Run, maxConcurrent int)` (having `Dispatch` delegate with `4` so existing tests stay clean) or pass a limit/options parameter, defaulting `<= 0` to `4`.
  - Add `MaxConcurrentRuns int` to `scheduler.ServeOptions`, populated in `internal/cli/serve.go` from user config `cfg.Serve.MaxConcurrentRuns`, and log it on startup (`scheduler started state_dir=... projects=... max_concurrent_runs=...`).
  - Note: Like other `serve.*` settings (decision-6), changes take effect on `noon serve` start / `noon service restart`.
- Update `docs/configuration.md`, `docs/cli.md`, and `docs/design.md` to document `serve.max_concurrent_runs`.

Non-goals: Per-project concurrency overrides; hot-reloading `serve.*` settings without restart; changing the 1-hour queue expiry or per-project exclusive barrier rules; adding a CLI flag unless needed (keep user config as the single source of truth, or document clearly if not adding a flag).

Dependencies: none.

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [ ] `task cli:test PKG=./internal/config -- -count=1` exits 0: tests prove `serve.max_concurrent_runs` parses integers `1..64` in user config without requiring `serve.listen`, defaults to `4` when omitted, rejects `0`, `-1`, `65`, and non-integers, and is rejected in `noon.yaml`/`.git/noon.yaml`/`--config`; schema validation in `internal/config` accepts valid values and rejects out-of-range values.
- [ ] `task cli:test PKG="./internal/scheduler ./internal/cli" -- -count=1` exits 0: planner tests prove `Dispatch` respects configured limits (`1`, `4`, `8`) across multiple projects and parallel jobs, and a `Serve` test with `MaxConcurrentRuns: 2` runs at most 2 concurrent jobs when 4 projects are due simultaneously.
- [ ] `noon.schema.json`, `docs/configuration.md`, `docs/cli.md`, and `docs/design.md` document `serve.max_concurrent_runs`. `task ci` exits 0.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
