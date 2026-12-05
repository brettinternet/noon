---
id: NOON-110
title: Reduce read-path SQLite opens and config reloads in Dashboard, Overview, EnabledProject, and TUI
status: todo
type: enhancement
priority: medium
labels: [store, config, tui, http]
blocked_by: [NOON-108]
refs:
  - docs/decisions/decision-3 - Runtime-state-lives-per-user-in-SQLite-not-in-the-repository.md
  - docs/decisions/decision-6 - An-optional-web-viewer-is-an-authenticated-adapter-on-the-scheduler-listener.md
files:
  - internal/config/config.go
  - internal/config/config_test.go
  - internal/app/dashboard.go
  - internal/app/approval.go
  - internal/app/history.go
  - internal/app/scheduler.go
  - internal/app/projects.go
  - internal/app/overview.go
  - internal/app/overview_test.go
  - internal/app/dashboard_test.go
  - internal/web/watch.go
  - internal/web/web_test.go
  - internal/tui/tui.go
  - internal/tui/tui_test.go
created: 2026-12-05T18:03:18Z
updated: 2026-12-05T18:03:18Z
---

Why: Inspection and UI read paths do redundant SQLite connection opens, YAML parsing, and N+1 project loads:
1. **`app.EnabledProject(id)` N+1 (`internal/app/overview.go:220`):** Every `GET /projects/{id}` request calls `enabledDashboards()`, which builds full dashboards for **all `P` enabled projects** and throws away `P - 1` of them.
2. **7 SQLite opens per `Dashboard()` call (`internal/app/dashboard.go:68-140`):** A single `Dashboard()` call opens and closes SQLite separately in `WithApprovals`, `WithLastRuns`, `WithScheduler`, `QueuedRuns`, `ActiveRuns`, and `SchedulerInfo` (plus `MergeTemporaryJobs`), adding overhead and cross-connection snapshot drift. On multi-project views (`ProjectStatuses`, `Overview`), `service.IsInstalled` also re-checks disk/PATH once per project.
3. **Double user-config YAML parse (`internal/config/config.go:164,210`):** `config.Load` validates `~/.config/noon/config.yaml` via `validateUserConfig`, then opens and parses the same file a second time in `applyFile(userFile, ...)`.
4. **Heavy `web/watch.go` publish (`internal/web/watch.go:75`):** Every state change calls full `app.Overview()` (loading every project's config, schedules, upcoming 24h runs, and recent runs) solely to compute `len(view.Failing)`.
5. **Unconditional 1s TUI full refresh (`internal/tui/tui.go:216`):** `refreshMsg` calls `m.refresh()` every 1s even when idle on the Projects or Jobs screen, opening SQLite dozens of times per second and reloading YAML configs when nothing changed.

Outcome: Read paths share one read-only `*store.Store` per operation, `EnabledProject` loads only the requested project, `config.Load` parses user config once, `web/watch.go` computes the failing count without building full Overview/Upcoming views, and idle TUI refreshes are gated on database/config changes.

Settled contract:
- **Fix `app.EnabledProject(id)`:** Look up only project `id` via `EnabledProjectInput` / single-project store read + single-project dashboard helper (shared with `enabledDashboards`) instead of loading every enabled project. Preserve exact not-found behavior for disabled/unknown IDs and `config_error` / `missing` states.
- **Share one read-only `*store.Store` inside `internal/app`:**
  - Introduce unexported store-taking helpers (e.g., `withApprovals(state, view)`, `withLastRuns(state, view)`, `withScheduler(state, view, now)`, `queuedRuns(state, project)`, `activeRuns(state, project)`, `dashboardWithStore(state, input, now, serviceInstalled)`) and reuse one `store.OpenExisting` handle across `Dashboard`, `Overview`, `ProjectStatuses`, and `EnabledProject` (opening once for the whole multi-project call, and still never creating a missing database when `ErrNoDatabase`).
  - Check `service.IsInstalled` at most once per `ProjectStatuses` / `Overview` call rather than once per project.
- **Deduplicate user config parsing in `internal/config/config.go`:**
  - Parse and validate `userFile` once in `config.Load` and apply its parsed settings (`Timezone`, `StateDir`, `DefaultAgent`, `Serve`, `Hooks`, `Agents`, `Sources`, `VarsFiles`) directly to `cfg` instead of calling `applyFile(userFile, ...)` a second time. Preserve exact precedence, error messages, `Sources` ordering, `VarsFiles`, and `override` behavior (including `LoadWithFileOverride` when editing user `config.yaml`).
- **Lightweight `web/watch.go` failing count:**
  - Add a focused `app.FailingCount(input, now)` (or share the lightweight single-store project check using NOON-108's unified `job.Failing()` semantics without computing 24h `Upcoming` or 20 `Recent` runs per project) and use it in `watcher.publish()`.
- **Gate TUI periodic reload (`internal/tui/tui.go`):**
  - Keep a read-only `*store.Store` handle (closed on quit / reopened lazily if DB appears) or compare `DataVersion()` + `ChangeStamp()` plus cheap `os.Stat` stamps on the active project's config files on `refreshMsg`.
  - When neither DB state nor config files changed (and no active run needs elapsed/log refresh), skip reloading configs/dashboards on the 1s tick and only re-render elapsed time. Explicit user actions (`r`, `p`, `c`, navigation, etc.) still force an immediate refresh.

Non-goals: Caching across CLI invocations; holding a write lock or creating a database on read-only commands; changing any JSON schema or CLI/Web/TUI output format.

Dependencies: NOON-108 (unified `job.Failing()` semantics so `FailingCount` matches Overview/CLI/TUI).

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [ ] `task cli:test PKG=./internal/app -- -count=1` exits 0: tests prove (1) `EnabledProject(id)` succeeds for an enabled project even when another unrelated enabled project has a broken/unreadable config or large job set (proving it does not load other projects), (2) `Dashboard`, `Overview`, and `ProjectStatuses` produce identical results with a shared store handle and still never create a missing database, and (3) `FailingCount` matches `len(Overview.Failing)` across failing, paused, interrupted, and noop cases.
- [ ] `task cli:test PKG=./internal/config -- -count=1` exits 0: all config precedence, `Sources`, `VarsFiles`, `Serve`, `Agents`, `Hooks`, and `LoadWithFileOverride` tests pass with single-pass user config loading.
- [ ] `task cli:test PKG="./internal/tui ./internal/web" -- -count=1` exits 0: TUI skips redundant reload work when DB `ChangeStamp` and config stamps are unchanged, yet immediately reflects external DB/config changes and user actions.
- [ ] `task ci` exits 0.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
