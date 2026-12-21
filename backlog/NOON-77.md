---
id: NOON-77
title: Gate job starts to a time window
status: draft
type: feature
priority: low
labels: [scheduler, config]
rank: ad94d653594d65312
created: 2026-10-18T06:29:00Z
updated: 2026-12-21T15:41:17Z
---

Draft, not ready work. Promote only when a real event-driven job (webhook, Git/agent hook, MCP, or `--detach`) must never start outside a time window and the `docs/configuration.md#working-hours` recipe (cron hour range, `missed: skip`, script guard with `noop_exit_code`) proves insufficient.

Problem: A cron hour range constrains scheduled runs to working hours, but queued runs (`noon run --detach`, MCP, webhooks, Git/agent hooks, shell entry) ignore the schedule. Today each script must check the clock itself, and prompt jobs need a wrapper because they cannot use `noop_exit_code`.

Candidate direction: A job-level five-field cron expression used as a start-gate window (e.g., `window: "* 8-16 * * 1-5"`), evaluated in the project timezone using the existing `internal/schedule` parser. No free-text windows (decision-5). Must join the shared-job approval digest (decision-2).

Open questions to settle before promotion:
1. **Out-of-window policy (hardest blocker):** Reject at queue time, dispatch and immediately record `skipped`/`noop`, or hold until the window opens? Holding directly conflicts with the 1-hour expiry of overdue queued runs (`internal/scheduler/plan.go:175`), since an overnight window is ~15 hours long. Rejecting at queue time or recording `skipped` at dispatch avoids silent overnight expiry.
2. **Foreground exemption:** Should manual `noon run NAME` bypass `window` (matching approval/pause exemptions) or require a flag?
3. **Interactions:** `missed: run_once` catch-up landing outside the window, `overlap: queue`, `cooldown`, `requests: each`, and how `noon list`/`noon next`/`noon status NAME` (NOON-80) report the next allowed start.

Related timezone-export caveat (supersedes the 2026-10-22 split note):
- Do **NOT** export `NOON_TIMEZONE` to jobs/hooks: `NOON_TIMEZONE` is already a Noon CLI input flag (`--timezone` in `internal/cli/root.go`) and is rejected by `noon serve` / `noon service`, so exporting it would break or override timezone in jobs/hooks that invoke `noon`.
- Do **NOT** pass `"Local"` directly to `TZ=`: Go's default timezone string `"Local"` is not a valid POSIX/IANA `TZ` value—`TZ=Local date` silently evaluates as **UTC** on macOS/Linux.
- If a small standalone task is ever split out to help script clock guards, export a non-colliding variable (e.g., `NOON_JOB_TIMEZONE`) containing an explicit IANA zone (or omit it when the project uses default `"Local"`, where `date` already uses host local time).

Non-goals: Free-text business-hours grammar; holiday calendars; systemd `OnCalendar` or iCalendar `RRULE`; setting `TZ` automatically.

Dependencies: none. Follows decision-2 and decision-5.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled

## Notes

Refinement (2026-10-22 review):

Summary: a job-level cron expression used as a window (window: "* 8-16 * * 1-5") lets a run start only in matching minutes in the project timezone, regardless of trigger. Value: a cron hour range limits only scheduled runs; webhooks, Git/agent hooks, MCP, --detach, and shell entry can start an event-driven agent job overnight (unattended PR comments, token spend). Today each script checks the clock itself, prompt jobs need a wrapper, and the check can disagree with the schedule.

Split recommendation: export NOON_TIMEZONE (the effective project timezone) to jobs and hooks as a small standalone task. Do not set TZ: it would silently change existing scripts' date output, and decision-5 follows cron, which does not set it. Scripts use TZ=$NOON_TIMEZONE date. This fixes the clock-guard mismatch documented at docs/configuration.md (working hours recipe) independently of the window feature.

Keep the window itself in draft until an event-driven job needs it. Hardest open question remains out-of-window handling (reject, skip/noop, or hold) and how holding interacts with the one-hour expiry of overdue queued runs.

Refinement (2026-12-05 triage): kept in draft; corrected the 2026-10-22 NOON_TIMEZONE split note because NOON_TIMEZONE is already a CLI input env var rejected by serve/service, and Go's default 'Local' evaluates as UTC under POSIX TZ=Local.

Refinement (2026-12-21): NOON-117 gives each queued run its own expiry (never, the one-hour default, or an explicit instant) in place of the fixed one-hour rule. That removes the blocker recorded under open question 1: a run held until its window opens can be given an expiry at or after the window instead of silently expiring overnight. The policy choice (reject, skip, or hold) is still open. NOON-119 also adds a held-not-cancelled queued run for paused one-time jobs, which is the same dispatch shape a hold would need. Re-evaluate this draft after NOON-117 and NOON-119 land; still draft.
