| `serve.public_url` | | Absolute `http` or `https` URL without a query or fragment; needs `serve.web_token_file`; see [notification links](web.md#notification-links) |
# Configuration

## Files

For repository projects, later sources override earlier ones, one setting at a time:

1. Built-in defaults
2. User settings: `$XDG_CONFIG_HOME/noon/config.yaml`, else `~/.config/noon/config.yaml`
3. `noon.yaml` in the project (shared, committed)
4. `.git/noon.d/*.yaml` fragments, in name order (private)
5. `.git/noon.yaml` in the project's Git directory (private, can't be committed)
6. Environment variables
7. CLI flags

User config contributes settings, not jobs; its `jobs:` belong to the separate
[user project](#user-project).

```console
$ noon config
Project:       /home/me/app
Timezone:      Local
State dir:     /home/me/.local/state/noon
Default agent: (none)
Files (low → high precedence):
  /home/me/app/noon.yaml
  /home/me/app/.git/noon.yaml
Agents:
  claude: "claude" "-p" "--permission-prompts" "none" (stdin, session_id_flag=--session-id)
  codex: "codex" "exec" (stdin, prompt_args=["-"])
CLI flags override environment variables; both override files.
```

`noon config check` validates without printing. Neither checks that commands or agent CLIs exist;
`noon doctor` does.

```sh
NOON_TIMEZONE=UTC noon config
noon -C ../other-repo list                 # select another project
noon --config ./deploy.yaml config check   # replace the config files, e.g. for CI
```

`--config FILE` (or `NOON_CONFIG`) must exist and replaces the config files above; defaults,
environment, and flags still apply. It doesn't select the project.

`noon init` creates `noon.yaml`; `noon init --local` creates `.git/noon.yaml` (mode 0600). Neither
overwrites.

### Private config

Private jobs run unattended without approval, so they must live where repository content can't
reach: `noon.yaml` inside the Git directory. Git refuses to commit or check out paths there.

| Checkout | Private file |
| --- | --- |
| Normal clone | `.git/noon.yaml` |
| Linked worktree | The main checkout's `.git/noon.yaml`, shared by all worktrees (each still needs `noon enable`) |
| No `.git` | None; `init --local`, private `add`, and `import --write` refuse |

Noon reads `.git` and `commondir` itself; it never runs `git`. An in-tree `.noon.yaml` is ignored,
even untracked, because a commit could supply it.

### Fragments

Each `*.yaml` file in `.git/noon.d/` adds private jobs, so you can link reusable jobs from dotfiles
into the repositories that want them. `.git/noon.yaml` is optional.

```sh
mkdir -p .git/noon.d
ln -s ~/dotfiles/noon/review.yaml .git/noon.d/review.yaml
```

```yaml
# ~/dotfiles/noon/review.yaml
vars_file: .noon.vars            # per repository, from the project root
jobs:
  review:
    schedule: ${REVIEW_SCHEDULE:-weekdays at 9am}
    agent: claude
    prompt_file: ~/dotfiles/noon/prompts/review.md
```

- Fragments load in name order, after `noon.yaml` and before `.git/noon.yaml`. Names starting with
  `.` and other extensions (including `.yml`) are skipped.
- A fragment may define `version`, `vars_file`, `definitions`, and `jobs`. Put `timezone` and
  `default_agent` in `.git/noon.yaml`.
- A fragment job replaces a shared job of the same name, like a [local override](#local-overrides).
  Two private files defining one name is an error naming both.
- Linked worktrees share the main checkout's `noon.d`.
- A fragment, the `noon.d` directory, or `.git/noon.yaml` that resolves into the working tree is
  an error, so a link can't turn repository content into private config.
- `noon serve` picks up added, removed, and edited fragments and link targets.
- `add` never writes a fragment or reuses its job names. `remove` refuses fragment jobs; turn one
  off with the toggle in `.git/noon.yaml` instead.

## Editor schema

The [JSON Schema](../noon.schema.json) gives editors completion and structural checks for shared
`noon.yaml`:

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/brettinternet/noon/main/noon.schema.json
version: 1
```

Replace `main` with a commit SHA to pin it. Use the comment, not a `$schema` key (an unknown field).
The schema doesn't cover user config, `.git/noon.yaml`, or `--config` files, nor schedule grammar,
timezones, or agent resolution; run `noon config check` for those.

## Where keys are allowed

| Key | User config | `noon.yaml` | `.git/noon.d/*.yaml` | `.git/noon.yaml` |
| --- | --- | --- | --- | --- |
| `version`, `vars_file`, `jobs` | yes | yes | yes | yes |
| `timezone` | yes | yes | no | yes |
| `default_agent` | yes | no | no | yes |
| `state_dir`, `agents`, `on_success`, `on_failure`, `on_noop`, `on_incomplete` | yes | no | no | no |
| `serve` | yes | no | no | no |

A `--config` file accepts every key except `serve`. A key in the wrong file is an error naming the
right one.

## Settings

| Setting | Default | Environment | Flag |
| --- | --- | --- | --- |
| `timezone` | `Local` | `NOON_TIMEZONE` | `--timezone` |
| `state_dir` | `$XDG_STATE_HOME/noon`, else `~/.local/state/noon` | `NOON_STATE_DIR` | `--state-dir` |
| Project | discovery | `NOON_PROJECT` | `-C`, `--project` |
| Config file | the config files above | `NOON_CONFIG` | `--config` |

Timezones are `Local`, `UTC`, or IANA names like `America/Chicago`; data is built in. An empty
`NOON_*` variable is an error; unset it instead.

| Path in | Relative to |
| --- | --- |
| A YAML setting (`state_dir`, `serve.api_token_file`) | That file's directory |
| Job `cwd`, `env_file`, `prompt_file`; `vars_file` | Project root, even in private files |
| A flag or environment variable | Where you ran the command |

Private files (user config, fragments, `.git/noon.yaml`) expand a leading `~` or `~/` in those job
paths and `vars_file`, after config-time variables; `~user` stays literal, and external paths are
allowed. Shared `noon.yaml` and `--config` files never expand `~`, and their `vars_file` and
`prompt_file` paths must be relative and resolve within the project root after following symlinks.
YAML keeps `$` literal outside the
[config-time variable](#config-time-variables) fields. `$XDG_CONFIG_HOME` and `$XDG_STATE_HOME`
must be absolute.

### Listener

`serve` in user config configures scheduler concurrency and optionally starts the HTTP listener
whenever `noon serve` runs, including under [`noon service install`](service.md#background-listener):

```yaml
# ~/.config/noon/config.yaml
serve:
  max_concurrent_runs: 4                   # global concurrent-run cap (1-64, default 4)
  listen: 127.0.0.1:8787                   # signed webhooks; --listen overrides
  api_token_file: ~/.config/noon/api-token # remote API and MCP; --api-token-file overrides
  web_token_file: ~/.config/noon/web-token # web viewer; --web-token-file overrides
  public_url: https://noon.example.com     # viewer base for hook links
```

| Key | Flag | Notes |
| --- | --- | --- |
| `serve.max_concurrent_runs` | — | Integer `1`–`64` (default `4`); global concurrent-run cap across all enabled projects; does not require `serve.listen` |
| `serve.listen` | `--listen` | `HOST:PORT` |
| `serve.api_token_file` | `--api-token-file` | Needs a listen address; a leading `~` expands |
| `serve.web_token_file` | `--web-token-file` | Needs a listen address; must differ from the API token; see [web viewer](web.md) |

Only user config may set `serve`, so a cloned or pulled repository can never open a port or raise
host concurrency. There are no environment variables. `noon serve` reads the settings once at
startup; restart it (or `noon service restart`) to apply changes. Create each token of at least 32
bytes:

```sh
(umask 077; openssl rand -base64 32 > ~/.config/noon/api-token)
```

`noon config` shows `Listener: ADDR`, with `(API)`, `(web)`, or `(API, web)` for the token files
set, or `Listener: off`. It shows `Public URL: URL` when `serve.public_url` is set. `noon doctor` fails when a token file is unreadable or too short, or when
the two tokens match, and warns when one is readable by group or others or the address isn't
loopback. Tokens are never printed.

## User project

`noon --user` selects personal jobs from `config.yaml` in `$XDG_CONFIG_HOME/noon` (else
`~/.config/noon`). That directory is the project root and default `cwd`:

```yaml
# ~/.config/noon/config.yaml
jobs:
  disk-space:
    schedule: every 2h
    run: [./bin/disk-space.sh, "90"]   # ~/.config/noon/bin/disk-space.sh
```

```sh
noon --user add fetch "every 1h" -- ./bin/repos-fetch.sh   # creates the dir (0700) and file (0600)
noon --user enable                                          # or implied by a scheduled add
```

- Jobs are private (`shared: false`): no approval. The normal service runs them.
- Only `config.yaml` is read; never a `noon.yaml` or `.git/noon.yaml` in or above the directory.
- `-C ~/.config/noon` selects the same project.
- `--user` conflicts with `-C`, `--config`, `NOON_PROJECT`, and `NOON_CONFIG`; `serve`,
  `service`, `init`, and `shell` reject it. `add` rejects `--shared` and `--local`.
- Repository loads validate user jobs but never include them.

[examples/local-dev/housekeeping](../examples/local-dev/housekeeping/) is a complete setup.

## Project discovery

Noon walks up from the current directory to the nearest `noon.yaml` or `.git` (directory or
worktree file) and stops. It never reads above a Git boundary. With no marker, the current
directory is the project; a nested `noon.yaml` is a nested project. Discovery runs nothing.

## Jobs

```yaml
jobs:
  tests:
    description: Weekday test suite
    schedule: weekdays at 9am
    run: [go, test, ./...]
    env:
      GOFLAGS: "-count=1"
    timeout: 10m
```

Each job needs exactly one of `run`, `prompt`, or `prompt_file`. Names match
`^[a-z][a-z0-9_-]{0,63}$`, so a bare number on the command line is always a run ID.
[`examples/jobs.yaml`](../examples/jobs.yaml) uses every field.

| Field | Default | Values |
| --- | --- | --- |
| `description` | — | Shown by `list`, the TUI, and MCP |
| `schedule` | manual only | Cron, macro, calendar phrase, or interval ([grammar](design.md#schedules)) |
| `until` | — | Exclusive end for unattended runs: local `YYYY-MM-DD HH:MM` or RFC 3339 ([Ending jobs](#ending-jobs)) |
| `splay` | — | Stable forward offset window, `1s`–`1h` ([Splay and jitter](#splay-and-jitter)) |
| `jitter` | — | Per-occurrence forward offset window ([Splay and jitter](#splay-and-jitter)) |
| `run` | — | String runs with `/bin/sh -c`; list is exact argv |
| `noop_exit_code` | — | Integer 1–124: record a normally exited run with this code as `noop` |
| `prompt` | — | Inline agent prompt, ≤ 64 KiB |
| `prompt_file` | — | Prompt read when the run starts, ≤ 64 KiB |
| `agent` | `default_agent` | Agent profile for prompt jobs |
| `agent_args` | — | Non-empty literal argv list for a prompt job; requires an explicit `agent` |
| `cwd` | project root | Absolute or project-relative; checked by `doctor`, not validation |
| `env_file` | — | Path or list of paths loaded at each run start ([Env files](#env-files)) |
| `env` | — | String values (quote numbers). `NOON_*` is reserved. Values are never printed |
| `timeout` | `1h` | `30s`, `10m`, `1h30m`, `2d` (≥ 1s), or `none` |
| `overlap` | `skip` | `skip` or `queue` (at most one pending) |
| `parallel` | `false` | `true` lets background runs share the project with other jobs ([Concurrency](design.md#missed-runs-overlap-and-concurrency)) |
| `requests` | `merge` | `merge` due-now requests or queue `each` as a separate run ([Triggers](triggers.md)) |
| `missed` | `run_once` | `run_once` or `skip`: what to do after sleep or downtime for scheduled occurrences and future-dated (`--in`/`--at`) queued runs (`run_once` never expires future queued runs; `skip` expires them 1h overdue) |
| `enabled` | `true` | `false` disables the job |
| `os` | — | Non-empty list from `darwin`, `linux` |
| `arch` | — | Non-empty list from `amd64`, `arm64` |
| `inputs` | — | 1–16 required on-demand inputs exported as `NOON_INPUT_<UPPER_NAME>` ([Declared inputs](#declared-inputs)) |
| `cooldown` | — | Minimum gap between queued requests; incompatible with `requests: each` ([Triggers](triggers.md)) |
| `on_success`, `on_failure`, `on_noop`, `on_incomplete` | user default | Hook command; `[]` disables the default; `on_noop` requires `noop_exit_code` ([Hooks](hooks.md)) |
| `webhook` | — | `{secret_env: NAME}` ([Webhooks](webhooks.md)) |

`os` and `arch` use exact Go values; `macos`, `x86_64`, and `aarch64` are rejected with a
suggestion. A job for another platform stays visible as `other platform` but never runs:

```yaml
jobs:
  brew-update:
    os: [darwin]
    run: [brew, update]
```

## Declared inputs

On-demand jobs can declare 1–16 required inputs:

```yaml
jobs:
  review:
    run: [sh, -c, 'echo "Reviewing PR $NOON_INPUT_PR"']
    inputs:
      - name: pr
        pattern: '^[0-9]+$'
        description: Pull request number
```

- Each item requires `name` matching `^[a-z][a-z0-9_]{0,31}$` (unique within the job).
- Optional `pattern` is a Go RE2 regex compiled at load time and enforced as a full-value match (`^(?:<pattern>)$`). Without `pattern`, any non-empty value is accepted. Values are at most 4096 bytes and may not contain NUL bytes.
- Every declared input is required on every invocation (no defaults). Jobs with `inputs` cannot declare `schedule` or receive temporary schedules (`--schedule`).
- Validated values are exported strictly as `NOON_INPUT_<UPPER_NAME>` environment variables (never interpolated into `run`, `prompt`, or `prompt_file`). Inherited `NOON_INPUT_*` variables are stripped before injection.
- Changing an input's `name` or `pattern` invalidates a shared job's approval digest; `description` is display-only and excluded from the digest.
- **Inspectable, not secrets:** Input values are stored in SQLite and appear in `history --json`, `logs --json`, MCP `get_run`, and lifecycle hook payloads. Do not pass secrets as inputs; use `env_file` instead.

Errors name the file, line, and YAML path:

```console
$ noon list
noon: config /home/me/app/noon.yaml:5: jobs.lint.run: must be a string (quote numbers)
```

Unknown fields, duplicate keys, nulls, wrong types, multiple documents, whitespace-only files, and
files over 1 MiB are errors. A missing file, an empty file, and `{}` are fine. A broken file is an
error even when a later file overrides it.

Cron schedules may omit trailing fields, which default to `*`: `"*/15"` runs every quarter-hour,
`"*/15 1-5"` runs every quarter-hour from 01:00 through 05:45, and `"0 2"` runs daily at 02:00.
The same shorthand works in `noon add` and `noon run --schedule`; output shows all five fields.
Quote cron schedules in YAML, including bare numbers (`"5"` means minute 5 of every hour).

### Ending jobs

Set an absolute `until` on any job, including manual-only jobs:

```yaml
jobs:
  watch-ci:
    schedule: every 10m
    until: 2026-10-20 17:00
    agent: claude
    prompt: Check CI and fix failures.
```

`YYYY-MM-DD HH:MM` uses the effective project timezone; RFC 3339 includes its own offset.
A repeated local time resolves to its first occurrence; a skipped time resolves to the first
instant after the gap. YAML `until:` stays absolute only — durations, bare clocks, and relative day
words (`today`, `tomorrow`, weekday) are not valid in config because a config file is re-read later.
Past end times are valid and never make `config check` fail.

For a relative lifetime, use `noon add watch-ci "every 10m" --for 2h --agent claude --prompt "Check CI"`.
`--for` requires at least 1m and rounds up to the next whole minute. Alternatively, `noon add --until`
accepts a bare clock (`HH:MM`, `9am`, `noon`, `midnight` as its next occurrence), a day word plus
clock (`[today|tomorrow|WEEKDAY] CLOCK`, such as `tomorrow 9am` or `thu 17:00`), a local
`YYYY-MM-DD HH:MM`, or RFC 3339. These flags are mutually
exclusive, resolve once when written, must end after now, and store RFC 3339 with the project offset.

At `now >= until`, the job is ended: schedules stop without catch-up and queued runs are cancelled.
Scheduled starts after splay and jitter must be strictly before the end. Already-running work
finishes normally, bounded by its timeout. Queued requests are refused if the job has ended or
their due time is at or after the end. Foreground `noon run NAME` still works.
Noon keeps the definition and never edits config to expire it; use `noon remove NAME` to clean up.

`list` appends `until YYYY-MM-DD HH:MM` to the schedule and shows `ended` in NEXT after other
inactive states. If no occurrence starts before the end, NEXT is `-`. JSON and MCP expose
`until` (RFC 3339 in the project timezone, omitted when unset), `ended`, and omit `next_at`
when there is no eligible next occurrence. Changing `until` requires shared-job approval again;
`noon enable` can approve ended jobs too.

### One-time and temporary jobs

`noon add NAME --once --in DURATION|--at TIME` keeps a complete private one-time job in the
per-user state database instead of any config file. It has no schedule or `until` (its run must be
due within 365 days), runs at most once, is held by `noon pause` (and ended by `noon cancel` or
`noon disable`), and stays visible for 7 days after its run finishes before being removed. History
and logs keep normal retention.

`noon add NAME [SCHEDULE] --temporary --for DURATION` keeps a complete private recurring job in
state instead of config. It works without config and with a symlinked `.git/noon.yaml`. Recurring
temporary jobs require an end within 7 days, and a schedule or first run via `--in`/`--at`.
Creation enables the project and requires no approval. Only the CLI creates state-backed
definitions; MCP and the HTTP API can inspect and cancel them (and queue recurring temporary jobs),
not create them.

The same execution and [ending rules](#ending-jobs) apply to recurring temporary jobs. Pause/resume
and project disable never extend the end. Cancel by job ends it immediately and cancels active
runs; expiry lets running work finish. An ended recurring temporary definition remains visible for
24h, then disappears even from offline reads. `noon remove NAME` deletes either definition
immediately; history and logs keep normal retention. A config definition with the same name wins
and deletes the state-backed definition.

See [CLI one-time jobs](cli.md#one-time-jobs) and [CLI temporary jobs](cli.md#temporary-jobs) for
flags, keyed retries, and output.

### Splay and jitter

Both push scheduled starts forward, never earlier:

```yaml
jobs:
  fetch:
    schedule: every day at 7am
    splay: 10m    # same offset every day, somewhere in 07:00:00–07:09:59
    run: ./fetch
  standup:
    schedule: weekdays at 8:50am
    jitter: 20m   # new offset each weekday, 08:50:00–09:09:59 (centered on 9am)
    run: ./standup
```

```console
$ noon list --wide
JOB      SCHEDULE                  NEXT                LAST   COMMAND
fetch    every day at 07:00 +1m8s  Wed 07:01 (in 12h)  never  ./fetch
standup  weekdays at 08:50 ~20m    Wed 08:54 (in 14h)  never  ./standup
```

| | `splay` | `jitter` |
| --- | --- | --- |
| Offset | One per job: hash of project path and job name | One per occurrence: hash of project path, job name, and nominal time |
| Range | `1s`–`1h` | ≥ `1s`, ≤ half the shortest gap (`*/15 * * * *` → `7m30s`; `every 1h` → `30m`) |
| Schedules | cron, macro, calendar | any, including intervals |

Offsets are deterministic whole seconds, so restarts and inspection agree; moving the checkout or
renaming the job changes them. Only scheduled occurrences move, not manual, queued, or triggered
runs. `NOON_SCHEDULED_AT` stays nominal, so lateness checks must allow for the offset. See
[Design](design.md#schedules) for the math.

### Config-time variables

A top-level `vars_file` fills `${...}` in a few job fields at load time, for machine-specific
schedules and paths:

```yaml
vars_file: .noon.vars # optional; gitignore it
jobs:
  sync:
    schedule: ${SYNC_SCHEDULE:-every 1h}
    cwd: ${SYNC_DIRECTORY:-.}
    run: ./sync.sh
```

```dotenv
# .noon.vars
SYNC_SCHEDULE=weekdays at 9am
```

| Syntax | Result |
| --- | --- |
| `${NAME}` | Value from the vars file; an error if absent (empty is allowed) |
| `${NAME:-default}` | Literal default when absent or empty, or when there is no vars file |
| `$$` | Literal `$` |
| `$NAME`, lone `$` | Unchanged |

| Expands | Stays literal |
| --- | --- |
| `schedule`, `cwd`, `env_file` paths, `prompt_file`, `timeout`, `cooldown`, `splay`, `jitter` | `run`, `prompt`, `env`, hooks, `agent_args`, everything else |

- The vars file is the only source: never the process environment, `env`, or `env_file`.
- Expansion is single-pass; nesting and other operators are errors.
- The file uses the [env-file format](#env-files), resolves from the project root, and applies only
  to jobs in the same config file. Its own path is literal. In shared `noon.yaml` and `--config`
  files, `vars_file` must stay within the project root (absolute paths, `..` escapes, and symlinks
  resolving outside the project are rejected before opening or stat-ing).
- A missing file supplies nothing (so `:-` defaults work on a fresh clone); `doctor` warns. A
  malformed file fails loading, naming the line but never values.
- It's reread on every load; `noon serve` picks up changes without a restart.
- **Not secret, not exported.** Values appear in inspection and errors. To give them to the job,
  also list the file in `env_file`.
- Approval uses resolved values: only a changed effective value needs re-approval.
- `noon add` stores `SCHEDULE`, `--timeout`, and `--prompt-file` verbatim and checks them against
  the target file's `vars_file`. A new `.git/noon.yaml` has none, so use `:-` defaults or `--shared`.

[`examples/basics/env-files`](../examples/basics/env-files/) runs both files side by side.

### Env files

`env_file` loads environment from files at each run start, for values from a script or secret
manager:

```yaml
jobs:
  sync:
    run: ./sync.sh
    env_file: [.env, /home/me/.config/secrets/sync.env] # or a single path
    env:
      LOG_LEVEL: debug
```

Precedence: inherited environment < files in list order < job `env:` < `NOON_*` metadata.

- Relative paths resolve from the project root, so `.env` in `.git/noon.yaml` means each worktree's
  own `.env`. Use an absolute path to share one file.
- Files are reread at every run start; rotation needs no restart. Hooks reuse that run's values.
- Every file must exist, be regular, and be ≤ 64 KiB. A bad file fails the run with exit 125 and an
  error naming the path and line, never content.
- `config check` validates paths; `doctor` reads the files.
- **Approval pins paths and order, not contents.** Only enable jobs whose files you trust.
- Inspection shows `env_file` paths and `env:` keys, never values. Noon doesn't redact what a job
  prints.

The format is a strict, single-line, non-interpolating subset of
[Compose's env-file syntax](https://docs.docker.com/compose/how-tos/environment-variables/variable-interpolation/#env-file-syntax):

```dotenv
# Comments and blank lines are ignored; CRLF is fine.
export API_URL=https://api.example.com  # optional export; a comment needs a space before #
PAGE=docs#intro                         # no space, so # is part of the value
WINDOWS=C:\temp                         # unquoted: backslashes literal, trailing space trimmed
TOKEN="abc\tdef"                        # double quotes decode only \n \r \t \" \\
LITERAL='$NOT_EXPANDED'                 # single quotes are literal; only \' is decoded
EMPTY=
```

Keys match `^[A-Za-z_][A-Za-z0-9_]*$`, spaces around `=` are ignored, and the last duplicate wins.
Errors: `NOON_*` keys, `$` outside single quotes, other escapes, text after a closing quote,
multiline or unterminated values, `KEY: value`, bare `KEY`, and NUL.

### YAML composition

Anchors, aliases, and merges (`<<`) work within one file. Put reusable data under `definitions`:

```yaml
version: 1
definitions:
  command: &command [go, test, ./...]
  defaults: &defaults
    timeout: 10m
    env: {CI: "true"}
jobs:
  tests:
    <<: *defaults
    run: *command
  quick:
    <<: *defaults
    run: [go, test, -short, ./...]
    timeout: 2m                      # explicit keys win
```

Merges are shallow: an explicit `env` replaces the inherited one. With `<<: [*a, *b]`, `a` wins.
Approval digests see the resolved job, so refactoring into anchors doesn't need re-approval.
Cycles, custom tags, includes, and cross-file references are unsupported. `add`, `remove`, and
crontab import refuse to edit files that use anchors; edit those by hand.

### Local overrides

A job in `.git/noon.yaml` or a fragment replaces the shared job of the same name entirely; fields
don't merge. The exception turns a shared or fragment job off without copying it:

```yaml
# .git/noon.yaml
jobs:
  tests: {enabled: false}
```

`noon list` counts both as overrides. The toggle needs a job to turn off; alone it's an error.

### Working hours

Use a cron hour range, plus `missed: skip` so a run missed during sleep doesn't fire at night:

```yaml
jobs:
  triage:
    schedule: "*/15 8-16 * * 1-5"   # every 15 minutes, 08:00–16:45, Monday–Friday
    missed: skip
    run: ./scripts/triage
```

Splay and jitter push the window's edges later. Intervals (`every 15m`) can't be windowed.

Queued runs (`--detach`, MCP, webhooks) ignore the schedule. To window them too, check the time and
exit with `noop_exit_code`. Jobs don't inherit the project timezone, so set `TZ`:

```yaml
jobs:
  triage:
    schedule: "*/15 8-16 * * 1-5"
    missed: skip
    noop_exit_code: 78
    env:
      TZ: America/Denver
    run: |
      h=$(date +%H)
      [ "$h" -ge 8 ] && [ "$h" -lt 17 ] || exit 78   # outside hours → noop
      ./scripts/triage
```

## Agent profiles

Prompt jobs pipe the prompt to an agent CLI. Profiles are machine choices, so they live in user
config. Define a built-in's name to replace it wholesale:

```yaml
# ~/.config/noon/config.yaml
default_agent: claude
agents:
  claude:
    command: [claude, -p, --permission-prompts, none, --permission-mode, acceptEdits]
    session_id_flag: --session-id   # overrides don't inherit built-in fields
    resume_flag: --resume
  reviewer:
    command: [my-agent]
    prompt: argument
    prompt_args: [--quiet]
```

| Built-in | Command | Prompt delivery | `prompt_args` | Session ID flag | Resume flag |
| --- | --- | --- | --- | --- | --- |
| `claude` | `claude -p --permission-prompts none` | stdin | — | `--session-id` | `--resume` |
| `codex` | `codex exec` | stdin | `-` | — | — |
| `gemini` | `gemini` | Final argument | `-p` | — | — |
| `opencode` | `opencode run` | Final argument | `--` | — | — |
| `pi` | `pi --print` | stdin | — | `--session-id` | `--session-id` |

| Field | Effect |
| --- | --- |
| `command` | Argv prefix |
| `prompt` | `stdin` (default) or `argument` (appended last); bytes are never templated or trimmed |
| `session_id_flag` | Pass a fresh UUID per run as `FLAG UUID` and set `NOON_AGENT_SESSION_ID` |
| `resume_flag` | Print `Resume: [cd DIR && ]EXE FLAG UUID` after foreground `noon run` and `noon logs`; not part of approval |
| `prompt_args` | Trailing arguments placed after the job's `agent_args` |

`agent_args` is literal argv, never expanded, and needs an explicit `agent`:

```yaml
jobs:
  quick-review:
    prompt_file: prompts/review.md
    agent: claude
    agent_args: [--model, haiku, --effort, low]
```

The argv is assembled in this order (the prompt goes to stdin here):

```text
command  [session_id_flag UUID]  job agent_args  prompt_args  [prompt, if argument]
claude -p --permission-prompts none --session-id UUID --model haiku --effort low
```

If a custom profile's `command` ends in `--` or a value-taking flag, move that tail to
`prompt_args` before jobs use `agent_args`, or the job's flags land in the wrong place.

`agent_args` is part of the approval digest. Approval is not a sandbox: arguments can widen
permissions just as `run` can. Install and authenticate the CLI yourself, and configure it to deny
or pre-approve permissions, since unattended runs can't answer prompts. Pi print mode emits only
the final response.

A missing, unreadable, or oversized prompt file fails before the agent starts (exit 125). Prompt
runs get `NOON_AGENT=NAME`.

## Editing jobs

```sh
noon add tests "every day at 2am" -- go test ./...     # argv
noon add lint "every 30m" --sh 'golangci-lint run'     # shell string
noon add review "weekdays at 9am" --agent claude --prompt "Review open PRs"
noon add notes --agent claude --prompt-file prompts/notes.md
noon add check-ci --in 2h --agent claude --prompt "Check CI"  # queue a first run
noon remove tests                                      # alias rm; history stays
noon pause tests                                       # stop background runs
noon resume tests                                      # restart from now, no catch-up
noon pause -a --for 8h                                 # resume automatically
```

`add` writes `.git/noon.yaml` by default, editing in place and keeping comments. It enables the
project when the job is scheduled or queued, and approves only that job. `add`, `remove`, and
`import --write` refuse `--config` files, symlinked config files, and unusual `jobs` layouts;
edit a link's target by hand. Paused jobs still run with `noon run`; see
[Pausing jobs](cli.md#pausing-jobs) for timed windows.

## Listing jobs

```console
$ noon list
Scheduler offline
JOB    SCHEDULE           NEXT                LAST   COMMAND
hello  manual             -                   never  echo hello from $NOON_JOB
tests  weekdays at 09:00  Mon 09:00 (in 64h)  never  "go" "version"
2 jobs · 0 overrides
```

Times use the project timezone. Intervals preview `now + interval` until the scheduler records
their phase. `--json` adds `source`, `shared`, `overrides`, `digest`, `approval` (`not_required`,
`approved`, `needs_approval`), `env_file`, `env_keys`, `agent_args`, `os`, `arch`,
`platform_supported`, `webhook_path`, `paused`, and, for timed pauses, `pause_starts_at` and
`pause_ends_at`. Environment values are never printed, but keep secrets
out of commands and descriptions.

## Approval

Shared jobs (from `noon.yaml` or `--config`) run in the background only while their digest matches
the one `noon enable` approved. Private jobs need no approval; a local `{enabled: false}` doesn't
change that.

| In the digest | Not in the digest |
| --- | --- |
| schedule, shared-file `timezone` (for scheduled jobs), action, agent, `agent_args`, cwd, env, `env_file` paths and order, timeout, `noop_exit_code`, splay, jitter, until, overlap, parallel, missed, cooldown, hooks, webhook, `os`, `arch`, `requests` (only when set) | description; contents of scripts, prompt files, env files, and vars files; built-in and user-config profiles and hook defaults; user-config, `.git/noon.yaml`, and `--timezone` overrides |

A profile defined in the same `--config` file is digested with its jobs.

`noon enable` records the canonical path and config selection, then approves every current shared
job; re-running keeps existing approval times. `noon disable` revokes everything without reading
project files, so a broken edit can't block it (pass `--state-dir` if user config is broken too).

`noon serve` reloads config every two seconds. A broken edit keeps the last valid jobs running and
shows the error in `noon status`.
