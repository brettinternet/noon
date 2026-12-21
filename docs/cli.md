# Command reference

Run `noon COMMAND --help` for every flag. This page covers behavior the help text doesn't.

## Global flags

These work before or after the subcommand.

| Flag | Environment | Effect |
| --- | --- | --- |
| `--user` | — | Select personal jobs from `~/.config/noon/config.yaml` ([user project](configuration.md#user-project)) |
| `-C DIR`, `--project DIR` | `NOON_PROJECT` | Use this project instead of discovery |
| `--config FILE` | `NOON_CONFIG` | Read only this config file |
| `--timezone TZ` | `NOON_TIMEZONE` | Override the timezone |
| `--state-dir DIR` | `NOON_STATE_DIR` | Override the per-user state directory |
| `-j`, `--json` | — | One JSON object on stdout |
| `--color auto\|always\|never` | `NO_COLOR`, `TERM` (auto mode) | Style human output; default `auto` |

`--user` conflicts with `-C`, `--config`, and their environment variables, and is rejected by
`serve`, `service`, `init`, and `shell`.

`noon serve` accepts only `--state-dir`, `--listen ADDR` (signed webhooks),
`--api-token-file FILE` (remote API and MCP), and `--web-token-file FILE` (the
[web viewer](web.md)); both token files need a listen address. Each project uses the config
selection recorded by `noon enable`. No listener starts unless `--listen` or
[`serve.listen`](configuration.md#listener) in user config sets one; each flag overrides its
setting. [`serve.max_concurrent_runs`](configuration.md#listener) in user config sets the global
concurrent-run limit (`1`–`64`, default `4`) without requiring `serve.listen`. Settings are read at
startup.

## Remote API and MCP over HTTP

```sh
noon serve --listen 127.0.0.1:8787 --api-token-file /run/secrets/noon-api-token
```

The token file must hold at least 32 bytes (a trailing newline is dropped) and is read once. Every
`/v1/` and `/mcp` request needs `Authorization: Bearer TOKEN`; failures get an empty `401` with
`WWW-Authenticate: Bearer`. `/healthz` is open, webhooks keep HMAC signatures, and the token is
never logged, stored, or passed to jobs. Put a TLS reverse proxy in front; Noon has no TLS or CORS.
The [web viewer](web.md)'s token is never accepted here.

| Method and route | Operation |
| --- | --- |
| `GET /v1/projects` | List enabled projects as `{id,name,path}` |
| `GET /v1/projects/{id}` | Project status (`noon status --json` shape) |
| `GET /v1/projects/{id}/jobs` | Jobs (`noon list --json` shape) |
| `GET /v1/projects/{id}/runs?job=&status=&limit=` | Recent project runs |
| `POST /v1/projects/{id}/jobs/{name}/runs` | Queue an approved job; optional body `{key,in,at,expire_after,data}` |
| `GET /v1/runs/{id}?wait_seconds=&log_bytes=&after=&tail=&match=&context=&section=&timestamps=` | Run and bounded log |
| `POST /v1/runs/{id}/cancel` | Cancel a queued or running run |

```console
$ curl -s -X POST -H "Authorization: Bearer $TOKEN" localhost:8787/v1/projects/12/jobs/tests/runs
{"schema_version":1,"run":{"id":7,…,"job":"tests","status":"queued",…},"created":true,"scheduler":"running"}
```

Responses match MCP and CLI JSON. Queueing returns `202` for a new run, `200` for an existing one.
Limits: body 512 KiB, `data` 256 KiB, `wait_seconds` 0–60, `log_bytes` 0–65536. API runs record
`requested_by: api:REMOTE_ADDR`.

| Status | Meaning |
| --- | --- |
| 400 | Invalid arguments or query |
| 401 | Missing or invalid bearer token |
| 404 | Unknown route, project, or run; disabled projects and their runs are also hidden |
| 405 | Wrong method; `Allow` names the supported method |
| 409 | Project/job disabled, ended, paused, needs approval, unsupported platform, or recursion refused |
| 413 | Request body exceeds 512 KiB |
| 429 | Per-job queue is full |
| 500 | Other operational error |

There are no add, edit, enable, disable, approve, pause, or resume endpoints, and routes take
project IDs, not paths. `/mcp` serves the stdio tools plus `list_projects`, with no default
project. See [Agents](agents.md#remote-mcp-and-json-api) for client setup.

## Short flags

| Command | Short forms |
| --- | --- |
| All commands | `-C DIR` = `--project DIR`, `-j` = `--json`, `-h` = `--help` |
| Root | `-v` = `--version` |
| `history` | `-n N` = `--limit N`, `-s STATUS` = `--status STATUS` |
| `next` | `-n N` = `--limit N` |
| `logs` | `-f` = `--follow`, `-t` = `--timestamps`, `-s` = `--status`, `-n` = `--tail`, `-c` = `--after-cursor`, `-m` = `--match`, `-b` = `--limit-bytes` |
| `run` | `-d` = `--detach` |
| `pause`, `resume` | `-a` = `--all` |
| `add` | `-a NAME` = `--agent NAME`, `-p TEXT` = `--prompt TEXT`, `-t DURATION` = `--timeout DURATION` |

Don't bundle short flags. `-p=-j` keeps `-j` as prompt text; everything after `add ... --` is
literal argv. Options with scope or side effects (`--config`, `--in`, `--at`, `--data`, `--input`, `--key`,
`--shared`, `--write`, `--listen`, …) are deliberately long-only.

## Command checks

`noon add` and `noon doctor` resolve each job's executable against the environment scheduled runs
inherit: your current environment, with the installed service unit's `PATH` in place of yours (job
`env` and `env_file` `PATH` still win). Shell-string jobs check only the shell.

```console
$ noon add sync "every 1h" -- gti pull
Added sync to .git/noon.yaml (private) · every 1h · next Tue 15:00
Warning: gti not found on the scheduler's PATH. Suggested action: fix the command, or set PATH in the job's env.
```

`add` still writes the job and exits 0; the warning goes to stderr, says `PATH` instead of `the
scheduler's PATH` without an installed unit, and appears in `--json` as `warnings`. Doctor fails
the `job NAME command` check instead.

## Ending jobs

```sh
noon add watch-ci "every 10m" --for 2h --agent claude --prompt "Check CI and fix failures"
noon add watch-ci "every 10m" --until "2026-10-20 17:00" --sh './check-ci'
```

`--for DURATION` (at least 1m) and `--until TIME` are mutually exclusive. Both resolve at write
time and store an absolute RFC 3339 end in the project timezone. `--for` rounds up to a whole
minute; `--until` accepts a clock (`HH:MM`, `9am`, `noon`, `midnight`) as its next occurrence,
`[today|tomorrow|WEEKDAY] CLOCK` (such as `tomorrow 9am` or `thu 17:00`), `YYYY-MM-DD HH:MM`, or
RFC 3339. Config YAML `until:` stays absolute (`YYYY-MM-DD HH:MM` or RFC 3339) because config files
are re-read later.
An end not after now is a usage error (exit 2), with no definition written.
See [Ending jobs](configuration.md#ending-jobs) for expiry and DST behavior.

Queued `run` requests fail with code `ended` (exit 1, HTTP 409) if the job has ended or the
requested due time is at or after its end. The message names the end time and the hint names the
config source to edit, or re-adding for a temporary job. This applies to detach, delayed requests, MCP, API, webhooks, and triggers.
Foreground `noon run NAME` remains available after the end.

## Declared inputs

Pass required inputs to on-demand jobs with repeatable `--input KEY=VALUE` on `noon run` (foreground or `--detach`/`--in`/`--at`):

```sh
noon run review --input pr=123
noon run review --detach --input pr=123
```

Noon validates all inputs before spawning a process or queueing a run, rejecting missing required, duplicate, undeclared, malformed, or pattern-failing values. Multi-job `noon run A B` rejects `--input` and any job that declares `inputs`; `--schedule` also rejects jobs with `inputs`. Validated values are exported as `NOON_INPUT_<UPPER_NAME>` (after stripping inherited `NOON_INPUT_*`) and appear under `inputs` in `history --json` and `logs --json`. Inputs are inspectable parameters, not secrets.

## One-time jobs

```sh
noon add check-pr --once --at "2026-12-24 09:00" --agent claude --prompt "Check PR 42 CI on branch fix/login; fix failures and push"
noon add check-ci --once --in 2h --expire-after 30m --sh './check-ci' --key ci-42
noon cancel check-pr
noon remove check-ci
```

`--once` keeps a complete private job in state instead of any config file (including symlinked
`.git/noon.yaml` or `--config FILE`). `--user` selects the user project. It takes exactly one of
`--in DURATION` or `--at TIME` (within 365 days), the normal add action flags, description,
timeout, optional `--key`, and optional `--expire-after DURATION`. Combining `--once` with a
schedule, `--temporary`, `--shared`, `--for`, or `--until`, omitting `--in`/`--at`, passing both
`--in` and `--at`, or scheduling more than 365 days out exits 2.

Creation atomically writes the definition and its single queued run, enables the project, and sets
`shared: false`, `approval: "not_required"`, and `requested_by: "cli"`. Name ownership, keyed
duplicates (`created: false`, `reason: "duplicate"`), `exists` collisions, replacement of an ended
retained name, and hand-added config precedence match [Temporary jobs](#temporary-jobs). Creation
works with the scheduler offline and prints the offline notice.

A one-time job runs at most once with no retry. Without `--expire-after`, its run never expires
across scheduler downtime and starts once when the scheduler returns. Pausing a one-time job (by
name, with `--all`, or from the web viewer) holds its queued run instead of cancelling it; the run
starts after resume unless it expired. `noon cancel NAME`, `noon cancel RUN_ID`, and
`noon disable` cancel the run and end the job; `noon remove NAME` deletes it immediately.

When its single run reaches any terminal status (`succeeded`, `noop`, `failed`, `timed_out`,
`cancelled`, `interrupted`, `expired`), the job ends (`ended: true`, `temporary.ended_at` set to
the run's finish time) and stays visible for 7 days (`temporary.removes_at`, omitted while
pending), then is removed while history and logs remain readable by name. Foreground `noon run
NAME` works while retained without consuming the job. `noon run NAME --detach/--in/--at` and
MCP/HTTP queue requests refuse while pending (exit 2) and refuse with `ended` afterwards;
`noon run NAME --schedule` is refused (exit 2).

List JSON and MCP `list_jobs` report `source: "temporary"`, `schedule: null`, no `until`,
`once: {at, run_id, expires_at?}`, and `next_at` equal to `once.at` while queued and unpaused.
Human `noon list` and bare `noon` show SCHEDULE `once` (or `once · ended YYYY-MM-DD HH:MM`), NEXT
with the run time (showing `YYYY-MM-DD HH:MM` when 7+ days away and days when 48h+ away) or
`ended`, and LAST `never` until the run starts. `noon next`, `noon projects`, `noon status NAME`,
the TUI, and the web viewer all show pending one-time jobs; the TUI and web viewer omit queue
actions on one-time job rows. For agent prompts, write self-contained instructions and ask the
agent to write a structured result to `$NOON_RESULT_FILE` (see [Agents](agents.md#one-time-jobs)).

## Temporary jobs

```sh
noon add watch-pr-42 "every 2h" --temporary --for 3d --agent claude --prompt "Check PR 42 CI; fix failures" --key pr-42
noon add check-ci --temporary --in 2h --for 3h --sh './check-ci'
noon cancel watch-pr-42
noon remove check-ci
```

`--temporary` writes no config file, including when `.git/noon.yaml` is a symlink or when
`--config FILE` is set. `--user` selects the user project. It accepts the normal add actions,
description, timeout, and a first run via `--in` or `--at`. Exactly one of `--for`/`--until` is
required, after now and within 7 days including minute rounding. A schedule or queued first run
must occur before the end. `--shared`, a missing end or occurrence, and `--key` without
`--temporary` are usage errors (exit 2). Intervals retain their phase; use cron for wall-clock
alignment.

Creation enables the project (recording `FILE` when enabling a disabled project with
`--config FILE`). If the project is already enabled with a different config mode — for example,
enabled with `noon --config FILE enable` while adding without `--config`, or enabled with
automatic config while passing `--config FILE` — `noon add` and `noon add --temporary` fail with
`explicit_config` (exit 1) without writing config files or changing the active config mode. Use
`noon --config FILE add NAME --temporary ...` to add a temporary job alongside an explicit
config file (checking collisions, timezone, and agents against `FILE`), or run `noon enable` to
switch config mode. The definition is private (`shared: false`, `approval:
"not_required"`), with `requested_by: "cli"`. A config name collision or an active temporary
job with a different/missing key fails with `exists` (exit 1). The same nonempty `--key` returns
the existing job with `created: false`, `reason: "duplicate"`; an ended definition is replaced.
A normal config add refuses any retained temporary name, suggesting `noon remove NAME`.
A later hand-written config definition wins and deletes the temporary definition. If a config
edit leaves a definition unresolvable, such as removing its agent, job commands fail with a hint to
run `noon remove NAME`; `cancel` and `remove` still work.

JSON creation returns `schema_version`, `job` (the list job object), `created`, optional `reason`,
and `scheduler` (`running`/`offline`). Human output warns when the scheduler is offline.
List JSON and MCP `list_jobs` use `source: "temporary"`, `until`, `ended`, and `temporary` with
`created_at`, `requested_by`, optional `key`/`ended_at`, and `removes_at`. List SCHEDULE marks
`temporary until YYYY-MM-DD HH:MM` or `temporary, ended YYYY-MM-DD HH:MM`; NEXT is `ended`
after ending. The dashboard and MCP status list active temporary jobs in one notice. TUI rows
mark temporary jobs, render ended ones faint, and show end/removal times in the selected detail.

At the exclusive end queued work is cancelled; running work finishes within its timeout. Pause,
resume, and project disable never extend the lifetime. Cancel by name ends it and cancels active
work, with `ended_temporary_jobs` in JSON. Ended definitions remain for 24h from `ended_at`
(or `until` on natural expiry), then are removed; reads exclude expired rows without a scheduler.
`remove` deletes immediately, retaining normal run/log history. Foreground `run` works while
the definition is retained; queued requests after the end fail with `ended`. `run --schedule`
refuses temporary jobs (exit 2). To edit one, remove and add again. MCP and the HTTP API never
create temporary definitions.

## Pausing jobs

```sh
noon pause lint tests   # atomically pause both
noon pause -a           # every job currently in this project
noon resume -a          # also resumes individually paused jobs
noon pause -a --for 8h  # resume automatically
noon pause tests --from "tomorrow 22:00" --until "tomorrow 23:00"
```

Pausing cancels queued runs of recurring and manual jobs, holds queued runs of one-time jobs until
resumed, and leaves running ones alone. Jobs added later aren't paused; use
`noon disable` for that. Resuming starts schedules from now, with no catch-up. Without names or
`--all`, both commands only list candidates.

`--for DURATION` (at least 1m, rounded up to a whole minute) and `--until TIME` (same resolution
as `noon add --until`, in the project timezone: clock, `[today|tomorrow|WEEKDAY] CLOCK`,
`YYYY-MM-DD HH:MM`, or RFC 3339) are mutually exclusive and end the pause. `--from TIME` starts it
later and requires one of them; `--for` then counts from the start, and a bare clock `--until`
resolves to its next occurrence after `--from` while day words (`today`, `tomorrow`, weekday) always
resolve against the current date. The start and end must be after now, and the end after the start;
otherwise exit 2 with nothing changed.

A job is paused while `start <= now < end`. A window that hasn't started has no effect on queued
or running work, but `run --schedule` refuses until it ends. When a window ends, the job resumes
as with `noon resume`; occurrences inside the window never run or catch up, and later ones missed
while the scheduler was offline follow `missed`. Foreground `noon run` always works.

An open-ended pause is never shortened by a timed one (`changed` is 0). A timed pause replaces a
timed or pending one, plain `noon pause` makes any pause open-ended, and `noon resume` ends any
pause. Human NEXT shows `paused until DAY HH:MM` or `paused`; `next_at` skips occurrences inside a
pending window.

JSON has sorted `jobs` (or one `job`), `paused`, `changed`, and, when a timed pause changed,
`starts_at` and `ends_at`. `list --json`, `status --json`, and MCP add `pause_starts_at` and `pause_ends_at` to jobs
with a timed or pending pause, and `paused_by` (`cli`, or `web:ADDRESS` from the web viewer) to
any paused job; `paused` is true only while the window is active.

## Multiple targets

`pause`, `resume`, `remove`, `history`, and queued `run` accept several job names; `cancel` and
`logs --follow` also accept run IDs. Duplicates are processed once. Foreground `run` and non-follow
`logs` take one target.

Targets are validated before anything changes. After that, cancel, queue, and remove continue past
failures, report them, and exit 1; completed work isn't undone. Multi-target JSON:

| Command | Fields |
| --- | --- |
| `pause` / `resume` | `jobs`, `paused`, `changed`, optional `starts_at` / `ends_at` |
| `history` | `runs`, merged newest-first under one `--limit` |
| `cancel` | `runs`, `pending`, optional `ended_temporary_schedules` / `ended_temporary_jobs`, `errors` |
| queued `run` | `results` (`run`, `created`, `scheduler`, optional `reason` / `cooldown_until`), `errors` |
| `remove` | `removed` (`removed`, `file`), `errors` |

Each `errors` entry is `{target, error}`; the array is empty on success.

## Output and exit codes

### Terminal styling

Names, headers, and suggested commands are bold. Failures are red; attention states (needs
approval, paused, disabled, offline, orphaned) yellow; running cyan; success green; noops dim.
Colors come from your terminal's ANSI palette, and every label reads the same without color.

| Mode | Styles |
| --- | --- |
| `--color=auto` | Each stream that is a terminal, unless `NO_COLOR` is set or `TERM=dumb` |
| `--color=always` | Always |
| `--color=never`, `--json` | Never |

Job output and log bytes are never recolored or stripped; multi-target `logs --follow` cycles ANSI
colors across target prefixes when color is enabled. Tables escape control characters and align
before styling.

### Errors and exits

Human errors are one stderr line, optionally followed by a hint:

```console
$ noon add tests "every day" -- go test ./...
noon: every day needs a time: try every day at 9am, daily (midnight), or every 24h
Hint: Try every day at 9am
```

With `--json`, errors are one object on stdout:

```console
$ noon --json run nope
{"error":{"code":"not_found","message":"job \"nope\" not found","hint":"Run noon run to list jobs"},"schema_version":1}
```

Every finishing command prints exactly one `schema_version: 1` object with `--json`. `--help`,
`--version`, and completion stay text. `serve`, `mcp`, `tui`, and `logs --follow` reject `--json`.
A foreground `run --json` sends job output to stderr. Typos get a suggestion, never autocorrection.

| Exit | Meaning |
| --- | --- |
| 0 | Success, including empty results and guidance |
| 1 | Operational error |
| 2 | Usage error |
| 75 | `noon serve`: the database is newer than this binary |

`noon run NAME` exits with the job's code instead (0 when `noop_exit_code` matches):

| Exit | Meaning |
| --- | --- |
| 124 | Timed out |
| 130 | Cancelled |
| 128+N | Killed by signal N |
| 127 / 126 / 125 | Command not found / not executable / other start failure |

A job whose `os` or `arch` doesn't match fails with exit 1 and code `unsupported_platform`.

### No target, no action

Without a target, commands inspect instead of acting, exit 0, and create no state:

| Command | Prints |
| --- | --- |
| `run`, `remove`, `pause`, `resume` | Candidate jobs (never auto-selects the only one) |
| `cancel` | Active runs |
| `add`, `import crontab` | Examples |
| `service` | Service status |
| `shell init` | Sourcing commands per shell |
| `logs` | The latest run's log |

Suggested commands keep your explicit `-C`, `--config`, `--state-dir`, and `--timezone` (including
from the environment) as absolute, quoted paths.

### Remove

```sh
noon remove tests           # history stays: noon history tests
noon remove tests --shared  # pick noon.yaml when both files define tests
```

`--shared` selects `noon.yaml`, `--local` `.git/noon.yaml`. Jobs from `.git/noon.d` fragments are
refused; remove the fragment or add `NAME: {enabled: false}` to `.git/noon.yaml`. Everything is
checked before any file is written. JSON is `{removed, file}`.

### Disable

`noon disable` revokes approvals, cancels queued runs, ends temporary schedules, and keeps history.
A moved or deleted checkout is disabled by its old path:

```console
$ mv ~/src/app ~/src/app-old
$ noon -C ~/src/app disable
Disabled /Users/me/src/app · history kept
```

A missing path must match an enabled project's recorded path exactly; otherwise it fails as any
missing directory does.

## Run now

`noon run NAME` runs in the foreground with no scheduler or approval. Job stdout and stderr pass
through; Noon's status lines go to stderr.

```sh
noon run report > report.md
noon run tests --json 2>/dev/null   # job output → stderr; run summary → stdout
```

One run per job per project at a time. SIGINT, SIGTERM, or SIGHUP sends TERM to the process
group, then KILL after 10 seconds; a second signal kills immediately.

## Queue for later

Queued runs need `noon enable` and a running scheduler:

```console
$ noon run tests --detach
Queued tests as run 2 · due now
Follow it: noon logs 2 --follow
The scheduler isn't running, so nothing runs until it starts.
Suggested action: noon service install
```

| Flag | Effect |
| --- | --- |
| `-d`, `--detach` | Due now. Merges into a run of the same job that is already due |
| `--in 2h` | Separate one-shot after a duration (survives downtime unless `missed: skip` or `--expire-after`) |
| `--at 17:00` | Separate one-shot at a clock (`17:00`, `9am`, `noon`), `[today|tomorrow|WEEKDAY] CLOCK` (such as `thu 9am`), `YYYY-MM-DD HH:MM`, or RFC 3339 (same expiry rule as `--in`) |
| `--expire-after 30m` | Expire an `--in`/`--at` run if still unstarted `DURATION` (≥ 1m) after due time; prints `expires` in human output |
| `--key KEY` | Return the existing run if this project/job already used `KEY` |
| `--data JSON` | Payload as JSON, `@FILE`, or `-` for stdin; up to 256 KiB |

Expiry is fixed at queue time: due-now requests (`--detach`), scheduled occurrences, and `--in`/`--at`
runs of `missed: skip` jobs expire 1h after `due_at`; `--in`/`--at` runs of `missed: run_once` jobs
(the default) never expire unless `--expire-after` sets a bound (≥ 1m, valid only with `--in` or
`--at` on `noon run` and `noon add`). Run JSON (`run --json`, `history --json`, `logs --json`)
includes `expires_at` when the run has a finite expiry and omits it when the run never expires.

`noon run lint tests --detach` gives each job the same timing, key, and payload; keys are per job.
Keys are remembered for the newest 50 finished runs. The payload is written to a file the job reads
from `NOON_EVENT_FILE`. `cooldown` applies only to queued requests. See [Triggers](triggers.md).

## Temporary schedules for existing jobs

```sh
noon run watch-ci --schedule "*/10 * * * *" --for 2h
noon run standup --schedule "weekdays at 9am" --until "2026-10-23 10:00"
noon cancel watch-ci
```

This attaches recurring requests to an existing enabled, unpaused, platform-supported job in an
enabled project. Shared jobs need approval. It writes state, not config; it grants no authority
to create or edit jobs. The scheduler must be running to execute occurrences.

Use the same schedule grammar as config, with exactly one end: `--for DURATION` (at least 1m,
rounded up to a whole minute) or `--until TIME` (same resolution as `noon add`: clock,
`[today|tomorrow|WEEKDAY] CLOCK`, `YYYY-MM-DD HH:MM`, or RFC 3339). The end must be
after now, within 7 days including rounding, and after at least one occurrence. Don't combine
`--schedule` with `--detach`, `--in`, or `--at`. Several names get the same schedule and end.

Only one temporary schedule per job is allowed. A repeated nonempty `--key` returns it unchanged
with `created: false` and `reason: "duplicate"`; otherwise a second request fails with
`already_scheduled` and hint `noon cancel NAME`. Optional `--data` is copied to a fresh event
file for each queued occurrence. Cooldown and `requests: each` don't apply.

Intervals retain their creation phase across restarts; cron forms align to the project clock.
The job's missed and overlap policies apply, shared with its config schedule. Coinciding
occurrences produce one queued run and one skipped record. Temporary schedules have no splay or
jitter. No occurrence starts at or after the temporary end or the job's own `until`; if the
first occurrence would, creation fails with `ended`.

Expiry, cancellation by job, pause, project disable, `noon remove`, and job end delete the
temporary schedule. The running scheduler also deletes it when it sees the job disabled, its
digest changed, or its platform unsupported; an edit reverted while no scheduler runs goes unseen. Resume, re-enable,
and re-approval never restore it. Already-created runs follow the ordinary queue/running rules.

Creation JSON is `{schema_version:1,temporary_schedule:{schedule,until,next_at,requested_by,created_at,key?},created,scheduler,reason?}`,
with times in the project timezone.
`scheduler` is `running` or `offline`; offline human output prints the same warning as queueing.
`list --json` includes the optional `temporary_schedule` on each job; job `next_at` and human
NEXT select the earlier config or temporary occurrence. The dashboard adds a temporary-schedule
notice. There are no temporary-schedule JSON API `/v1/` routes; MCP over HTTP supports them.

## Cancel

```sh
noon cancel                # list active runs; changes nothing
noon cancel 12             # cancel run 12, even another terminal's foreground run
noon cancel tests          # end its temporary job/schedule and cancel every active run
noon cancel tests lint 42  # jobs and run IDs together
```

Queued runs cancel immediately; running ones get TERM then KILL. An `orphaned` run (owner gone) is
recorded cancelled, and only an identity-matched process group is signaled. `noon disable` also
cancels queued runs and ends temporary schedules and one-time jobs. Cancelling a run ID alone
leaves a temporary schedule or recurring temporary job intact, but ends a one-time job whose single
run was cancelled. Cancelling a job prints `Ended temporary schedule for NAME.` when one existed,
and JSON lists those jobs in `ended_temporary_schedules`. For a temporary or one-time job
definition, it prints `Ended temporary job NAME.` and lists `ended_temporary_jobs`; the retention
window (7 days for one-time jobs, 24h for recurring temporary jobs) starts now.

## Next run times

```console
$ noon next
Tue 2026-11-17 14:00  sync
Tue 2026-11-17 15:00  sync
Wed 2026-11-18 02:00  tests
$ noon next tests -n 3
Wed 2026-11-18 02:00  tests
Thu 2026-11-19 02:00  tests
Fri 2026-11-20 02:00  tests
$ noon next --schedule "weekdays at 9am" -n 2
Wed 2026-11-18 09:00
Thu 2026-11-19 09:00
```

`noon next` is read-only and creates no state. Without names it lists the next N runs (`-n`,
1–100, default 10) across scheduled and pending one-time jobs in time order, ties by name; with
names, the next N of each (a pending one-time job has one occurrence). An unknown or unscheduled
name exits 2. Each job's first time is its `noon list` `next_at`; later times follow splay, jitter,
a pending pause window, and `until`. Paused, ended, disabled, unapproved, and other-platform jobs
show nothing. Temporary schedules and ordinary queued (`--in`/`--at`) runs of other jobs are not
included.

`--schedule EXPR` previews EXPR without splay or jitter in the project timezone (or `--timezone`),
and works outside a project. It rejects job names, and an invalid EXPR exits 2 with the same error
as `noon add`. JSON is `{schema_version: 1, timezone, occurrences: [{job, at}]}` with RFC 3339
times; previews omit `job`.

## History

```sh
noon history                     # newest 20 runs
noon history tests lint -n 50    # newest 50 across both jobs
noon history -s failed,timed_out # repeat or comma-separate statuses
noon history -s noop             # only no-op polls
```

Statuses: `queued`, `running`, `succeeded`, `noop`, `failed`, `timed_out`, `cancelled`,
`interrupted`, `skipped`, `missed`, `expired`. A noop is neither success nor failure and runs only
`on_noop`. An orphaned run shows as `orphaned` but stays `running` in JSON, with `orphaned: true`.
History and logs work after a job is removed.

When a job writes a bounded `schema_version: 1` JSON object (up to 16 KiB) to `$NOON_RESULT_FILE`,
`history --json`, `logs --json`, and `run --json` include `result` (`summary`, optional `findings`,
optional `artifacts`) and `result_status: "ok"`. Malformed, oversized, or symlinked files are
removed and recorded with `result_status: "invalid"` or `"oversized"` and a sanitized `result_error`
without changing run status. Pruned results report `result_status: "pruned"`; runs that never wrote
a result omit all three fields.

## Logs

```sh
noon logs                         # latest started run in this project
noon logs tests --status failed   # latest failure of tests
noon logs 12 -f                   # wait for run 12, then stream it
noon logs tests lint -f           # stream multiple runs with padded prefixes
noon logs 12 -n 50                # last 50 lines
noon logs 12 -t                   # prefix local receipt times
noon logs 12 -m 'panic|FAIL' --context 3
noon logs 12 --section job        # without hook output
noon logs 12 -b 4096 -c 0         # first 4 KiB page
noon logs 12 --path               # absolute log file path
```

| Flag | Effect |
| --- | --- |
| `--section all\|job\|hook` | Whole log (default), job output, or hook output |
| `-n`, `--tail N` | Last 1–10000 lines |
| `-m`, `--match RE` | Lines matching a case-sensitive Go RE2 expression; `(?i)` ignores case |
| `--context N` | Up to 50 lines around matches; needs `--match` |
| `-c`, `--after-cursor B` | Read forward from absolute byte offset `B` |
| `-b`, `--limit-bytes N` | Cap output, keeping whole lines |
| `-s`, `--status S` | Pick the latest run with these statuses |
| `-t`, `--timestamps` | Prefix lines with local receipt time; JSON adds `line_times` |

Bounded reads print a resume command to stderr that pins the run and cursor:

```console
$ noon logs check --match FAIL --context 1 -t
2026-10-19T09:15:30.125-06:00 2-ok 2
2026-10-19T09:15:30.125-06:00 3:FAIL widget
2026-10-19T09:15:30.126-06:00 4-ok 3
Continue: noon logs 1 --after-cursor 27 --timestamps
```

JSON returns `log`, `next`, `size`, `truncated`, `matched_lines`, and `resume`. `log` is never
prefixed; `--timestamps` adds `line_times` ([format](agents.md#timestamps)). Unknown times display
as 29 dashes. Timestamps mark when Noon received output, not when the child wrote it. When the run
recorded a structured result (or an invalid/oversized/pruned result status), human `noon logs`
prints a compact `Result: ...` summary header to stderr while keeping stdout raw for piping.

- Only `--status` can select a queued or never-started run, and it can't be combined with a run ID.
- `--follow` accepts only `--tail` and (for a single target) `--after-cursor`; `--path` accepts nothing.
- Multiple targets require `--follow` and reject `--json`, `--after-cursor`, `--section`, `--match`,
  `--context`, `--limit-bytes`, and `--path`. Targets and resolved run IDs are deduplicated in
  argument order; each line is prefixed with padded `target | ` (followed by `--timestamps` when
  set), partial lines are buffered per run until newline or completion so concurrent output never
  tears mid-line, `--tail` applies per run, and streaming ends once every selected run and its hook
  finish.
- Bounded reads omit an active run's unfinished last line; unflagged reads include it.
- If a run's owner dies, `--follow` prints what's left and exits 1 with code `orphaned`, naming
  each orphaned run with a `noon cancel` hint.
- Retention: see [limits](agents.md#limits-and-safety).

## Status and doctor

Bare `noon` and `noon status` show jobs, scheduler state, queued work, up to three priority notices
plus a temporary-schedule summary when present, and one `Suggested action:`. Both follow this priority:

| Notice | Suggested action |
| --- | --- |
| Config error | `noon config check` |
| Scheduled but not enabled / pending approval | `noon enable` |
| Scheduler offline | `noon service install` (or `noon serve` if installed) |
| Orphaned run (blocks background runs) | `noon cancel ID` |
| Failing job (latest result failed or timed out, or latest background run expired or interrupted; not disabled, paused, or ended recurring) | `noon logs JOB -s failed` (or `noon history JOB` when incomplete) for the first one |
| Queued work / otherwise | Run an unpaused job (`noon tui` at a terminal), or `noon add` |

The suggestion is a command, not the next scheduled run; that's the `NEXT` column. JSON has
`project`, `scheduler`, `service`, `jobs`, `queued`, `notices`, and `next`.

`noon status NAME` (and `noon --json status NAME`) explains one job's run eligibility without
executing work or creating state. Bare `noon NAME` still rejects unknown positional arguments; an
unknown job exits non-zero with `not_found`. It separates three modes:

- **Foreground (`noon run NAME`)**: checks platform support, enabled state, and an active or
  orphaned lock for the same job; foreground runs do not require project enablement, approval, a
  running scheduler, or unpaused state.
- **Queue (`noon run NAME --detach`)**: checks project enablement, shared-job approval, enabled
  state, platform support, `until`/temporary expiry, queue capacity (`queue_full`), `requests`
  coalescing (`merge_coalesced`), and cooldown (`cooldown_active` with `cooldown_until`); warns when
  paused or when the scheduler is offline.
- **Dispatch (scheduler)**: checks all queue gates plus recorded config errors, pause windows
  (`pause_ends_at`), scheduler liveness, orphaned runs, same-job running locks, project concurrency
  (`project_busy`, respecting `parallel: true`), and global concurrency (`global_concurrency_full`),
  alongside schedule state (`no_schedule`, `next_at`, `temporary_schedule`).

JSON (`schema_version: 1`) returns `project`, `scheduler`, `job`, `foreground`, `queue`, `dispatch`,
and `next`, with deterministic blocker ordering (`code`, `message`, optional `command`) and no
environment or secret values.

`noon list` adds commands. Its `LAST` column ignores noops and queued runs. Columns shrink to the terminal (80 when
redirected) but job names never truncate; `--wide` shows everything. Environment values are never
shown.

List, status, and MCP job JSON add `consecutive_failures`, the failed and timed-out runs since the
last success (noops, cancellations, skips, missed, expired, and interrupted runs don't count;
omitted when 0), `failing_since`, the oldest of those runs' finish time in the project timezone, and
`incomplete` (`"expired"` or `"interrupted"` when the latest background run among
`succeeded`/`failed`/`timed_out`/`expired`/`interrupted` did not complete; omitted otherwise).
Retained one-time jobs whose run ended `failed`, `timed_out`, `expired`, or `interrupted` remain
failing until removed.

```console
$ noon doctor
ok config: Configuration valid
ok approvals: No approvals pending
warn scheduler: Scheduler heartbeat is absent or stale — noon service install, or noon serve
warn service: Per-user service is not installed — noon service install
ok job tests command: go
```

Warnings exit 0; failures exit 1. JSON has `ok` and `checks` (`name`, `status`, `message`,
`hint`). Doctor never fixes, runs, migrates, or creates anything.

## Projects

`noon projects` lists every enabled project the scheduler serves, sorted by path. It ignores `-C`,
takes no arguments, and creates no state; with none it prints `No enabled projects.`

```console
$ noon projects
PROJECT  PATH        STATE             NEXT
app      ~/src/app   tests failing     Tue 02:00
site     ~/src/site  ok                Tue 09:00
old      ~/src/old   missing checkout  -
Suggested action: noon -C ~/src/old disable
```

STATE is the first that applies: `missing checkout`, `config error`, `JOB failing` or
`N jobs failing`, `ok`. It matches what `noon -C PATH` shows. NEXT is the earliest next run.
When any enabled project has pending (queued, unended) one-time jobs, a `One-time:` line follows
the table in run-time, project, job order (`PROJECT/JOB TIME`, with `YYYY-MM-DD HH:MM` at 7+ days
and `(paused)` when paused); otherwise it is omitted.

| Condition | Suggested action |
| --- | --- |
| Missing checkout | `noon -C PATH disable` |
| Config error | `noon -C PATH config check` |
| Scheduler offline | `noon service install` (or `noon serve` if installed) |
| Failing job | `noon -C PATH logs JOB -s failed` |

The config check and logs suggestions add `--config FILE` when the project was enabled with one.

JSON has `projects` (`id`, `name`, `path`, `state` of `ok`, `missing`, `config_error`, or
`failing`, optional `config_error`, `failing` job names, and `next_at`), `once` (always present,
empty array when none; entries have `project_id`, `project`, `job`, `at`, optional `expires_at`,
and `paused`), and `next` when there is a suggestion. It exits 0 whenever state can be read.

## Service restart and upgrades

```sh
noon service install                                  # after an upgrade or a changed PATH/XDG_CONFIG_HOME
noon service restart                                  # same unit, fresh process; interrupts active jobs
noon service restart --drain                          # wait up to 10m for active runs, then restart
noon service restart --drain --drain-timeout 30m      # wait up to 30m for active runs, then restart
```

By default, `install` reconciliation restarts and `restart` interrupt active jobs immediately.
`restart --drain` requests a graceful drain through SQLite (`drain_requested_at`): the scheduler
stops dispatching new runs, keeps active runs and their completion hooks running, reports
`/healthz` unhealthy, and exits cleanly once no runs remain active. If `--drain-timeout` (default
`10m`, requires `--drain`) expires while runs are still active, Noon clears `drain_requested_at`
so the running scheduler resumes normal dispatch, skips the restart, and exits non-zero with
`drain_timeout`.

`restart` fails with `service_not_installed` if there's no unit; JSON returns `restarted` and
`unit_path` (plus `drained: true` when `--drain` is used). While draining, `noon service` and
`noon status` report scheduler state `draining`. Sending `SIGUSR1` to a foreground `noon serve`
requests the same graceful drain; `SIGTERM` or `SIGINT` during drain still interrupts active jobs
immediately. Config and `env_file` changes never need a restart, and a restart never approves jobs.

When a live scheduler heartbeat reports a different known version or commit than the invoking CLI,
`noon` / `noon status` includes a `scheduler_version_mismatch` notice suggesting
`noon service install`, and `noon add` prints a mismatch warning to stderr (and includes it in JSON
`warnings`); dev/unknown builds do not false-warn. If a newer CLI migrates the SQLite schema while
an older scheduler is still running, the scheduler checks `PRAGMA user_version` before mutating
state on each tick, logs the newer database version, performs no writes, and exits 75.
See [service upgrades](service.md#upgrades).

## TUI

`noon tui` (alias `noon ui`) refreshes every second and never edits jobs or enables projects.

It opens the current project (or `-C` / `--user`). `esc` from jobs lists every enabled project,
as `noon projects` does, with the open one marked; `enter` opens another. The header always names
the open project, and every action and suggested command targets it, adding `-C PATH` when it
isn't the project the TUI started in. Started outside any project, the TUI opens on the list.

| Key | Action |
| --- | --- |
| `j` / `k`, arrows | Move |
| `enter` | Open a project, or runs for a job |
| `l` | Open a log |
| `f` | Cycle run status filter |
| `/`, `n` / `N` | Search the log (RE2, three lines of context), next / previous match |
| `s` | Cycle job / hook / all log sections |
| `v` | Toggle the full structured result view in a run's log |
| `t` | Toggle log timestamps (shown by default) |
| `w` | Toggle line wrapping |
| `g` / `G` | Top / bottom of log |
| `r` | Queue the selected job now |
| `p` | Pause or resume the selected job |
| `c` | Cancel a run (asks first) |
| `esc`, `?`, `q` | Back (jobs → projects), help, quit |

## Terminal resume (OSC 7577)

In terminal emulators that support the Program Resume Protocol (setting `OSC7577_TOKEN`), Noon
reports signed OSC 7577 resume commands for interactive and foreground streaming commands:

- `noon tui` / `noon ui`: reports the active project target (updating when you switch projects)
  and explicit selector overrides (`--user`, `-C`, `--config`, `--timezone`, `--state-dir`).
- `noon serve`: reports after acquiring the scheduler lock and starting, carrying explicit
  `--state-dir`, `--listen`, `--api-token-file`, and `--web-token-file` flags.
- `noon logs --follow`: reports while following an active run on a terminal, carrying targets and
  follow flags.

Quitting explicitly (`q`, `Ctrl+C`, or a followed run finishing) clears the record. Exiting on
`SIGTERM` or `SIGHUP` leaves it intact so the terminal can relaunch Noon after a restart. Continuing
from suspend (`SIGCONT`) re-reports with a fresh timestamp. Side-effecting one-shot commands
(`noon run`, `add`, `remove`, etc.) and `noon mcp` never report, and `OSC7577_TOKEN` is stripped
from all spawned job and hook environments.
