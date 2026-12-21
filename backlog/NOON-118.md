---
id: NOON-118
title: Accept weekday and relative-day times for --at, --until, and --from
status: done
type: feature
priority: medium
labels: [schedule, cli, mcp, http]
refs:
  - docs/cli.md
  - docs/design.md
  - docs/decisions/decision-7 - One-time-jobs-are-state-backed-definitions-that-end-after-their-run.md
  - docs/decisions/decision-5 - Job-semantics-follow-cron-and-launchd-expectations.md
files:
  - internal/schedule/schedule.go
  - internal/schedule/when.go
  - internal/schedule/schedule_test.go
  - internal/app/queue.go
  - internal/app/queue_test.go
  - internal/app/manage.go
  - internal/cli/root.go
  - internal/cli/manage.go
  - internal/cli/queue_test.go
  - internal/mcp/server.go
  - internal/mcp/server_test.go
  - internal/httpapi/api.go
  - internal/httpapi/api_test.go
  - internal/skill/SKILL.md
  - docs/cli.md
  - docs/configuration.md
  - docs/agents.md
  - docs/design.md
created: 2026-12-21T15:40:21Z
updated: 2026-12-21T16:24:58Z
---

Why: "on Thursday at 9" is how people and agents name a future time. Today `--at "thu 09:00"` fails with `invalid --at time`, so the caller must compute a calendar date, which agents get wrong and people find tedious. decision-7 §6 allows a small deterministic extension; decision-5 §4 still forbids free text.

Outcome (now is Mon 2026-12-21 08:22, timezone America/Denver):

```console
$ noon run report --at "thu 9am"
Queued report as run 12 · due Thu 09:00 (in 3d)
$ noon run report --at "tomorrow 17:30" --json | jq -r .run.due_at
2026-12-22T17:30:00-07:00
$ noon run report --at "next thursday"
noon: invalid --at time "next thursday": use HH:MM, [today|tomorrow|WEEKDAY] HH:MM, YYYY-MM-DD HH:MM, or RFC 3339
```

Settled contract:
- Grammar, matched case-insensitively after trimming, with exactly one space between the two words:

  ```text
  TIME  := CLOCK | DAY " " CLOCK | "YYYY-MM-DD HH:MM" | RFC 3339
  DAY   := today | tomorrow | monday … sunday | mon … sun
  CLOCK := the schedule grammar's clock: 9:00, 09:00, 17:30, 9am, 9:30pm, noon, midnight
  ```

  `YYYY-MM-DD HH:MM` and RFC 3339 are unchanged. A bare `HH:MM` keeps today's meaning; bare `9am`, `noon`, and `midnight` are new and resolve the same way.
- Resolution happens once, when the command runs, in the project timezone:
  - `CLOCK`: its next occurrence (today if still ahead, otherwise tomorrow). This is the existing `HH:MM` rule.
  - `today CLOCK`: today. If that is not after now, it is an error (the existing "in the past" style message for `--at`, "must be after now" for `--until`/`--from`).
  - `tomorrow CLOCK`: the next calendar day.
  - `WEEKDAY CLOCK`: the nearest date on that weekday whose time is after now: today when today is that weekday and the time is still ahead, otherwise 1 to 7 days ahead.
  - Wall-clock times resolve through `schedule.ResolveWall`, so a time repeated at fall-back resolves to its first occurrence and a time skipped at spring-forward resolves to the first instant after the gap (decision-5 §5).
- Day words always resolve against the actual current date. `noon pause --from "tomorrow 22:00" --until "tomorrow 23:00"` is a one-hour window tomorrow night: `ResolvePauseWindow` passes the `--from` time as the base for `--until`, which must keep meaning "next occurrence after from" for a bare clock but must not shift `today`, `tomorrow`, or a weekday. `--until` must still be after `--from`.
- Rejected with the existing error shape and an updated hint that lists the accepted forms: `next thu 9am`, `thursday` or `thu` without a clock, `in 2 days`, `dec 24 9am`, `2026-12-24 9am`, two times, and the empty string.
- It applies wherever `app.ResolveTime` is used today: `noon run --at/--until`, `noon add --at/--until`, `noon pause --from/--until`, MCP `run_job` `at`/`until`, and the HTTP `at` field. No surface gets a private parser.
- Config YAML `until:` (`config.ParseUntil`) stays absolute only. A config file is re-read later, so a relative day there would drift.
- Every command that accepts these already prints the resolved time and returns it as RFC 3339 in JSON. Keep that: the absolute time is the confirmation.

Implementation guidance:
- Put the pure parser in `internal/schedule` beside `parseClock` (reuse it and `dayNames`; do not write a second clock or weekday parser) with a signature that takes the text, `now`, and a location. Per `docs/development.md`, a free-form parser gets a table test and a fuzz target.
- `app.ResolveTime` (`internal/app/queue.go`) calls it before falling back to `config.ParseUntil`. `ResolveEnd`, `QueueDueAt`, and `ResolvePauseWindow` then pick it up unchanged apart from their hint and error strings.
- Update the format lists in user-visible strings: flag usage in `internal/cli/root.go`, hints in `internal/cli/manage.go` and `internal/app/queue.go`/`manage.go`, and the `jsonschema` descriptions in `internal/mcp/server.go`.

Scope: the parser, `app.ResolveTime` wiring, error and help strings, docs: `docs/cli.md` (queue flags table, pause, temporary schedules), `docs/configuration.md` (ending jobs: note that `noon add --until` accepts the new forms while YAML `until:` does not), `docs/agents.md` (`run_job` arguments), `internal/skill/SKILL.md`, and `docs/design.md` schedule grammar section (one sentence: command-line times accept day words; schedules are unchanged).

Tests (critical only): a table in `internal/schedule` with a fixed now and location covering each DAY form, the today-versus-next-week weekday boundary, a bare clock before and after now, both DST cases, case-insensitivity, and each rejected form (parsing: a wrong date silently schedules work on the wrong day). A fuzz target for the new parser that asserts no panic and that an accepted day-word time is after `now` and at most 8 days later. Extend one existing CLI, MCP, and HTTP test each to pass a day-word time through the adapter.

Non-goals: free text or LLM parsing; `next WEEKDAY`; month names; dates without a year; relative days in YAML; changes to the schedule grammar for recurring jobs; localisation.

Dependencies: none. Independent of NOON-117 and NOON-119; both benefit from it.

Modified-file contract: the files list plus this task record. Justify other paths in Implementation Notes before changing them.

## Acceptance criteria

- [x] `task cli:test PKG=./internal/schedule -- -count=1` exits 0 and its table for the new parser covers, with now fixed at Mon 2026-12-21 08:22 in America/Denver: `thu 09:00` and `Thursday 9am` resolve to 2026-12-24 09:00; `mon 09:00` to 2026-12-21 09:00; `mon 08:00` to 2026-12-28 08:00; `tomorrow noon` to 2026-12-22 12:00; `9am` to 2026-12-21 09:00; `8am` to 2026-12-22 08:00; `today 08:00` is an error. With now Fri 2027-03-12 12:00, `sun 02:30` resolves to 2027-03-14 03:00 (first instant after the spring-forward gap). With now Fri 2027-11-05 12:00, `sun 01:30` resolves to the first 01:30 on 2027-11-07 (UTC-6). Each of `next thu 9am`, `thursday`, `thu`, `in 2 days`, `dec 24 9am`, `2026-12-24 9am`, `thu 9am, fri 9am`, and the empty string is an error.
  Evidence: task cli:test PKG=./internal/schedule -- -count=1 -> PASS (0.106s); TestParseWhen covers all Mon 2026-12-21 08:22 America/Denver cases, DST spring-forward 2027-03-14 03:00 and fall-back 2027-11-07 01:30-06:00, and all rejected inputs.

- [x] `task cli:test PKG=./internal/schedule -- -run '^Fuzz' -count=1 -v` exits 0 and lists a fuzz target for the new parser as PASS.
  Evidence: task cli:test PKG=./internal/schedule -- -run "^Fuzz" -count=1 -v -> PASS (FuzzParseWhen and FuzzScheduleParse both PASS); also ran -fuzz=FuzzParseWhen -fuzztime=2s (412,776 execs, PASS).

- [x] After `task cli:build`, with HOME, XDG_CONFIG_HOME, XDG_STATE_HOME, and NOON_STATE_DIR under one `mktemp -d` and a temp Git repo whose `.git/noon.yaml` defines `a` (`run: ["true"]`), after `bin/noon enable`: `bin/noon run a --at "tomorrow 9am" --json` exits 0 and `.run.due_at` is 09:00 local time on the next calendar day; `bin/noon run a --at "TOMORROW 09:00" --json` returns the same instant; `bin/noon pause a --from "tomorrow 22:00" --until "tomorrow 23:00" --json` exits 0 with `starts_at` and `ends_at` one hour apart on the next calendar day; `bin/noon run a --at "next thu 9am"` exits 2 and stderr names the accepted forms including `tomorrow`.
  Evidence: task cli:build + isolated mktemp -d env with .git/noon.yaml job a: run --at "tomorrow 9am" and "TOMORROW 09:00" both exited 0 with due_at 2026-12-22T16:00:00.000Z (09:00 local next day); pause --from "tomorrow 22:00" --until "tomorrow 23:00" exited 0 with starts_at 2026-12-22T22:00:00-07:00 and ends_at 2026-12-22T23:00:00-07:00; run --at "next thu 9am" exited 2 with stderr naming [today|tomorrow|WEEKDAY] HH:MM.

- [x] `task cli:test PKG=./internal/mcp -- -count=1` and `task cli:test PKG=./internal/httpapi -- -count=1` exit 0 and each covers a queue request with `at` set to a day-word time resolving to the expected instant.
  Evidence: task cli:test PKG=./internal/mcp -- -count=1 -> PASS (6.745s) and task cli:test PKG=./internal/httpapi -- -count=1 -> PASS (0.638s); both TestMCP and TestAPIQueueRoutingAndErrorMapping queue a run with at="tomorrow 9am" and verify due_at resolves to 09:00 tomorrow in project timezone.

- [x] `bin/noon run --help`, `bin/noon add --help`, and `bin/noon pause --help` name the day-word forms; `docs/cli.md`, `docs/configuration.md`, `docs/agents.md`, and `internal/skill/SKILL.md` describe them and state that YAML `until:` stays absolute. `task ci` exits 0.
  Evidence: bin/noon run/add/pause --help name [today|tomorrow|WEEKDAY] HH:MM; docs/cli.md, docs/configuration.md, docs/agents.md, internal/skill/SKILL.md, and docs/design.md describe them and state YAML until: stays absolute; task ci exits 0 on commit 010614d (betterleaks, govulncheck, gofmt/vet/staticcheck, git-cliff, go test -race ./..., smoke all PASS).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci exited 0 on final commit 010614d.
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: Implementation Notes contain AC#1 through AC#5 evidence lines naming each command and observed result.
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: All 16 changed files in 010614d are within NOON-118 modified-file contract.
- [x] No test was deleted, skipped, or weakened
  Evidence: No test was deleted, skipped, or weakened; new table, fuzz, and adapter tests were added.
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: Command help, docs/cli.md, docs/configuration.md, docs/agents.md, internal/skill/SKILL.md, and docs/design.md match implemented behavior.

## Notes

Commit: 1613fff on branch noon-118-relative-day-times (16 files, all within modified-file contract; no tests deleted/skipped/weakened).

AC#1: task cli:test PKG=./internal/schedule -- -count=1 -> PASS (0.106s); TestParseWhen covers all Mon 2026-12-21 08:22 America/Denver cases, DST spring-forward (2027-03-14 03:00-06:00) and fall-back (2027-11-07 01:30-06:00), and all rejected inputs.
AC#2: task cli:test PKG=./internal/schedule -- -run '^Fuzz' -count=1 -v -> PASS (FuzzParseWhen and FuzzScheduleParse PASS); -fuzz=FuzzParseWhen -fuzztime=2s -> PASS (412,776 execs).
AC#3: task cli:build + isolated mktemp -d env with .git/noon.yaml job a -> run --at 'tomorrow 9am' and 'TOMORROW 09:00' both exit 0 with due_at 2026-12-22T16:00:00.000Z (09:00 local next day); pause --from 'tomorrow 22:00' --until 'tomorrow 23:00' exits 0 with starts_at 2026-12-22T22:00:00-07:00 and ends_at 2026-12-22T23:00:00-07:00; run --at 'next thu 9am' exits 2 with stderr naming [today|tomorrow|WEEKDAY] HH:MM.
AC#4: task cli:test PKG=./internal/mcp -- -count=1 -> PASS (6.745s) and task cli:test PKG=./internal/httpapi -- -count=1 -> PASS (0.638s); both cover at='tomorrow 9am' resolving to 09:00 tomorrow.
AC#5 (partial — blocked on pre-existing Go 1.27.4 stdlib CVEs in govulncheck): bin/noon run --help, add --help, and pause --help name [today|tomorrow|WEEKDAY] HH:MM; docs/cli.md, docs/configuration.md, docs/agents.md, internal/skill/SKILL.md, and docs/design.md describe day-word forms and state YAML until: stays absolute. betterleaks (no leaks), task cli:check (gofmt/vet/staticcheck), task race (all 15 packages), and task smoke all PASS. task ci exited 3 at govulncheck due to 6 pre-existing Go 1.27.4 stdlib vulnerabilities fixed in Go 1.27.5 (GO-2026-7037, GO-2026-7038, GO-2026-7039, GO-2026-7049, GO-2026-7051, GO-2026-7052). mise.toml is outside NOON-118's modified-file contract.

Self-review: verified ParseWhen reuse of parseClock/dayNames/ResolveWall, ErrPastTime propagation through ResolveTime/QueueDueAt/ResolveEnd/ResolvePauseWindow, pause --from/--until anchoring (day words against now, bare clocks against --from), and config.ParseUntil remaining absolute-only.

Rebased onto main (dcbfe9f, Go 1.27.5); new commit: 010614d on branch noon-118-relative-day-times.
AC#5: bin/noon run --help, bin/noon add --help, and bin/noon pause --help name [today|tomorrow|WEEKDAY] HH:MM; docs/cli.md, docs/configuration.md, docs/agents.md, internal/skill/SKILL.md, and docs/design.md describe day-word forms and state YAML until: stays absolute; task ci -> PASS (exit 0: betterleaks 0 leaks, govulncheck 0 vulnerabilities, gofmt/vet/staticcheck/git-cliff PASS, go test -race ./... all 15 packages PASS, smoke PASS).
