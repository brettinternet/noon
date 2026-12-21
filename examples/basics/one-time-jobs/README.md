# One-time jobs, relative times, and incomplete-run alerts

**Level:** beginner → intermediate · **Shows:** `noon add --once`, weekday and relative-day times, `--expire-after`, `noon projects` cross-project list, `on_incomplete` hooks, and `$NOON_RESULT_FILE` in the TUI and web viewer

Schedule work once for a future time without editing `noon.yaml`, survive laptop sleep by default,
see every pending one-time job across projects, alert when a background run never finishes, and
read structured results in the TUI and web viewer.

## Try it in a scratch state directory

```sh
export NOON_STATE_DIR="$(mktemp -d)"
noon -C examples/basics/one-time-jobs enable
```

### 1. Schedule one-time jobs with relative-day and weekday times

`noon add --once` stores the definition in Noon's state database (never modifying `noon.yaml` or
`.git/noon.yaml`), enables the project, and queues one run. By default, future-dated runs wait
through scheduler downtime and run once the scheduler is back:

```sh
# Wait through sleep until tomorrow at 09:00 local time
noon -C examples/basics/one-time-jobs add check-staging --once --at "tomorrow 9am" \
  -- ./scripts/check-status.sh

# Expire if the scheduler is offline for more than 2 hours past Thursday 09:00
noon -C examples/basics/one-time-jobs add follow-up-pr --once --at "thu 9am" --expire-after 2h \
  --key pr-42 --agent claude \
  --prompt "Check PR 42 CI in this repo. Write a schema_version 1 JSON summary to \$NOON_RESULT_FILE."
```

Re-running with the same `--key pr-42` is a no-op (`duplicate`) while the job is active. Accepted
command-line time forms for `--at`, `--until`, and `--from` are `HH:MM`, `9am`,
`today|tomorrow|WEEKDAY TIME`, `YYYY-MM-DD HH:MM`, and RFC 3339. (YAML `until:` stays absolute.)

### 2. List pending one-time jobs across every project

`noon projects` appends a `One-time:` line whenever any enabled project (including `--user`) has a
pending one-time job, and `noon projects --json` exposes the full `once` array. The web overview
renders the same list in a **One-time** table linking to each project page:

```sh
noon projects
noon projects --json
```

### 3. Pause without cancelling, or remove early

Pausing a one-time job holds its queued run—even across its due time—until you resume it. Cancelling
the job or its run ends the job immediately; completed and cancelled one-time jobs stay visible for
7 days (or until `noon remove`), while run history is kept:

```sh
noon -C examples/basics/one-time-jobs pause check-staging --from "tomorrow 08:30" --until "tomorrow 10:00"
noon -C examples/basics/one-time-jobs resume check-staging
noon -C examples/basics/one-time-jobs cancel check-staging
noon -C examples/basics/one-time-jobs remove check-staging
```

### 4. Catch runs that never finished with `on_incomplete`

Set `on_incomplete` in `~/.config/noon/config.yaml` ([`user-config.yaml`](user-config.yaml)) so
one-time and recurring jobs alert when a background run ends `expired`, `interrupted` (once the
scheduler restarts), or `missed` (`missed: skip`). Jobs whose latest background run is `expired` or
`interrupted` also show a `did not run` notice on `noon` without incrementing `consecutive_failures`:

```sh
noon -C examples/basics/one-time-jobs run check-status --in 2h --expire-after 30m
noon -C examples/basics/one-time-jobs logs check-status --section hook
```

### 5. Inspect structured results in CLI, TUI, and web viewer

Run `check-status` to write a `schema_version: 1` JSON payload to `$NOON_RESULT_FILE`:

```sh
noon -C examples/basics/one-time-jobs run check-status
noon -C examples/basics/one-time-jobs history check-status --json
```

Open `noon tui` to see the summary and finding/artifact counts in the run detail and log header
(press `v` in the log view for the full result, `esc` to return), or open the run page in the
[web viewer](../../../docs/web.md) to read the **Result** section.
