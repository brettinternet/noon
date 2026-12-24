# Scheduler service

`noon service install` runs `noon serve` as a per-user service: launchd on macOS, a systemd user
unit on Linux. It starts at login and restarts after failures. Nothing else installs a service, and
Noon never backgrounds itself.

```sh
noon service install          # install or update, then start
noon service restart          # explicitly restart; interrupts active jobs
noon service restart --drain  # wait for active runs to finish, then restart
noon service                  # unit, manager state, scheduler heartbeat and build
noon service install --print  # show the unit; writes and starts nothing
noon service uninstall        # stop and remove the unit; keep state and history
```

## What the unit contains

| Captured | From |
| --- | --- |
| Executable | `noon` on `PATH` if it's the running binary (keeps Homebrew's stable symlink), else the running binary |
| `--state-dir` | `--state-dir`, `NOON_STATE_DIR`, user `state_dir`, or the default; made absolute and created 0700 |
| `PATH`, `XDG_CONFIG_HOME` | Your current shell; nothing else, so secrets aren't copied |

Re-run `noon service install` after changing any of these. An unchanged unit isn't rewritten.

## Background listener

The unit has no listener flags. To serve webhooks, the remote API, or the [web viewer](web.md) in the background, set
[`serve`](configuration.md#listener) in user config; `noon serve` reads it at startup, so it
survives reinstalls and upgrades. Run `noon service restart` after changing it.

## Job environment

Scheduled runs inherit the scheduler's environment, not your shell's: the captured `PATH` and
`XDG_CONFIG_HOME` plus whatever launchd or systemd adds. Noon never sources shell rc files, so
`TERM`, `SHELL`, and your exports are usually unset. Stdin is `/dev/null`. Set what a job needs:

```yaml
jobs:
  report:
    run: ./report.sh
    env_file: .env          # gitignored secrets, read at each run
    env:
      TERM: xterm-256color  # beats .env
```

The unit's `PATH` is fixed at install, so a tool installed later, or found only through an
interactive shell's `PATH` (mise, nvm), is missing on schedule. `noon add` warns and `noon doctor`
fails when a job's command isn't on the installed unit's `PATH`; re-run `noon service install` from a
shell where it resolves, or set `PATH` in the job's `env`.

When a job works in your shell but fails on schedule, run it inside the scheduler:

```sh
noon run report --detach
noon logs <run-id> --follow
env -i PATH="$PATH" HOME="$HOME" noon run report   # rough local approximation
```

## Logs

```sh
# macOS
tail -f ~/.local/state/noon/scheduler.log
launchctl print "gui/$(id -u)/io.github.brettinternet.noon"

# Linux
systemctl --user status noon.service
journalctl --user -u noon.service -f
```

```text
2026-10-16 16:54:17 scheduler started state_dir="/home/me/.local/state/noon" projects=1
2026-10-16 16:54:18 run started project="/home/me/app" job="tests" run=1 trigger=queued
2026-10-16 16:54:18 run finished project="/home/me/app" job="tests" run=1 status=succeeded
```

`scheduler.log` isn't rotated. Job output goes to each run's own log.

## Upgrades

Replacing the binary doesn't restart the scheduler. Reconcile explicitly:

```sh
brew upgrade noon
noon service install
```

**Default restarts interrupt active jobs; they don't drain.** Any job whose run is interrupted by a
restart shows as failing (and runs `on_incomplete` once the new scheduler is up) until its next
successful run. To let long in-flight runs finish before restarting and avoid interrupting them,
pass `--drain` (with optional `--drain-timeout`, default `10m`):

```sh
noon service restart --drain --drain-timeout 30m
```

While draining, the scheduler stops dispatching new runs (leaving queued runs in SQLite for the
restarted scheduler), reports `/healthz` unhealthy, and exits cleanly once active runs finish.
`noon service` and `noon status` show the scheduler as `draining`. If `--drain-timeout` expires
while runs are still active, Noon clears the drain flag so dispatch resumes and does not restart;
run `noon service restart` without `--drain` to interrupt immediately. Foreground `noon serve`
also enters drain mode on `SIGUSR1`, while `SIGTERM`/`SIGINT` always interrupts immediately.

| Situation | `service install` does |
| --- | --- |
| Unit settings changed (executable path, `PATH`, `XDG_CONFIG_HOME`) | Rewrites the unit and restarts |
| Same unit, running scheduler reports a different version or commit | Restarts it |
| Same unit, same build | Nothing |
| Same unit, build metadata unknown (e.g. dev builds) | Tells you to run `noon service restart` |

Install only restarts a scheduler the service manager owns, with a verified process identity and a
fresh heartbeat. `noon doctor`, `noon` / `noon status`, and `noon add` warn when a live scheduler
reports a different known version or commit than the invoking CLI: `noon` / `noon status` includes
a `scheduler_version_mismatch` notice suggesting `noon service install`, and `noon add` prints a
mismatch warning (and includes it in JSON `warnings`). Unknown/dev build metadata does not trigger
a mismatch warning. `noon status` and `noon service` also show the running build. Rebuilt binaries
with the same version and commit look identical.

Config edits (including `vars_file`) reload every two seconds, and `env_file` is read at each run.
Neither needs a restart. Restarting never approves changed shared jobs; run `noon enable`.

An older binary facing a newer database exits 75, and the manager keeps retrying until you install
the newer binary. An already-running scheduler also checks `PRAGMA user_version` before mutating
state on each tick: if a newer CLI migrates the database in-place while an older scheduler is still
running, the older scheduler performs zero writes, logs the newer database version with a
restart/reconcile hint, and exits 75 so it never mutates a newer schema.

### macOS privacy permissions

macOS charges a scheduled job's access to protected files (Full Disk Access) and Apple Events
(Automation) to the scheduler launchd started, not to the job. Grant access to the `noon` binary the
unit runs; the grant covers every job it runs, and can't be limited to one job.

Release binaries are signed with a Developer ID, so a grant persists across upgrades from the first
signed release. After upgrading, run `noon service install` so the scheduler runs the new binary. A
grant made to an earlier unsigned binary must be made once more, followed by
`noon service restart`. Binaries built from source aren't signed this way.

### Switching installation methods

Run the new executable's `service install` with the same state directory, `HOME`, and
`XDG_CONFIG_HOME`:

```sh
/path/to/new/noon --state-dir /existing/noon-state service install
```

Projects, approvals, queued work, and history stay in the state directory; nothing is copied.
Remove the old installation only after the installed unit points to the new executable.

## Linux lingering

A systemd user service runs only while your user manager is active. If `loginctl` reports
`Linger=no`, install prints a hint. To run without a login session:

```sh
loginctl enable-linger
```

Noon never changes this for you. Without launchd or systemd, supervise `noon serve` yourself, for
example as a container's foreground process.

## Testing

Automated tests use fake `launchctl` and `systemctl`. To check real integration, use a disposable
user account: install, inspect with the commands above, then uninstall.
