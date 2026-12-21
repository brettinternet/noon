---
id: NOON-125
title: Fix noon status NAME output for healthy pending one-time jobs
status: done
type: bug
priority: medium
labels: [cli, delight]
refs:
  - docs/decisions/decision-7 - One-time-jobs-are-state-backed-definitions-that-end-after-their-run.md
files:
  - internal/app/explain.go
  - internal/app/explain_test.go
  - internal/cli/dashboard.go
  - internal/cli/dashboard_test.go
  - docs/cli.md
created: 2026-12-21T17:41:00Z
updated: 2026-12-21T17:52:47Z
---

Why: In internal/app/explain.go, ExplainJob adds Blocker{Code: "one_time", Message: "one-time job ... already has its single run", Command: "noon remove <name>"} to queue.Blockers for every pending one-time job. Because a healthy pending one-time job has no dispatch blockers, nextAction selects queue.Blockers[0].Command and prints "Suggested action: noon remove <name>" — telling the user or agent to delete a healthy job. Additionally, dispatchSummary falls into the generic !hasSchedule branch and prints "Scheduler can dispatch queued runs of this job right now (no recurring schedule configured).", which reads as if the future run will fire immediately rather than at its scheduled time.

Outcome:
- For a pending (unended) one-time job, the one_time queue blocker has no remediation Command (empty string), so noon status NAME never suggests noon remove <name> for a healthy one-time job. (Ended one-time jobs keep their existing ended behavior.)
- For a healthy pending one-time job (dispatchEligible && jobView.Once != nil), dispatchSummary describes its scheduled run accurately in project-local time (for example: "One-time run #<id> is scheduled for YYYY-MM-DD HH:MM." when due in the future, or "One-time run #<id> is due and ready for scheduler dispatch." when due_at <= now), instead of "Scheduler can dispatch queued runs of this job right now (no recurring schedule configured).".
- When the scheduler is offline or the one-time job is paused, dispatch blockers still take precedence and suggest the real next action (noon service install / noon resume <name>).
- Queue section still accurately reports that queueing a second run is not allowed on a one-time job (Code: "one_time"), without framing a healthy one-time job as needing removal.

Scope: internal/app/explain.go, internal/app/explain_test.go, internal/cli/dashboard.go, internal/cli/dashboard_test.go, and docs/cli.md if status NAME output examples mention one-time jobs.

Non-goals: allowing a second run to be queued on a one-time job (decision-7 §3); changing noon status NAME output for recurring or manual jobs.

Modified-file contract: the files list plus this task record. Justify other paths in Implementation Notes before changing them.

## Acceptance criteria

- [x] task cli:test PKG=./internal/app -- -run TestExplain -count=1 exits 0 and covers a healthy pending one-time job: NextAction is empty (never "noon remove <name>"), queue.Blockers contains code one_time with empty Command, dispatch.Summary names the scheduled run ID and time (not "right now" or "no recurring schedule"), and a paused or scheduler-offline one-time job still suggests noon resume / scheduler start.
  Evidence: AC#1: task cli:test PKG=./internal/app -- -run TestExplain -count=1 -v exited 0 (PASS TestExplainJob/pending_one-time_job: verified empty Next, one_time blocker with empty Command, project-local scheduled run ID & time in Dispatch.Summary, due-now summary, and paused/offline Next actions)
- [x] task cli:test PKG=./internal/cli -- -run TestStatus -count=1 exits 0 and covers human and JSON noon status NAME for a healthy pending one-time job showing no "Suggested action: noon remove" and clearly naming when the one-time run is scheduled.
  Evidence: AC#2: task cli:test PKG=./internal/cli -- -run TestStatus -count=1 -v exited 0 (PASS TestStatusOneTimeJobExplanation: verified human and JSON noon status demo omit noon remove and clearly report scheduled one-time run ID and time)
- [x] After task cli:build in an isolated temp repo and state dir, bin/noon add demo --once --in 2h --sh true followed by bin/noon status demo prints neither "noon remove demo" nor "no recurring schedule configured". task ci exits 0.
  Evidence: AC#3: task cli:build + isolated temp repo/state dir: bin/noon add demo --once --in 2h --sh true followed by bin/noon status demo printed neither "noon remove demo" nor "no recurring schedule configured"; task ci exited 0 (security, check, race, smoke all green)

## Definition of done

- [x] task ci passes on the final commit
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [x] No test was deleted, skipped, or weakened
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled

## Notes

AC#1: `task cli:test PKG=./internal/app -- -run TestExplain -count=1 -v` exited 0 (PASS `TestExplainJob/pending_one-time_job`: empty `Next`, `one_time` queue blocker with empty `Command`, project-local scheduled run ID & time in `Dispatch.Summary`, due-now summary, paused/offline `Next` actions).
AC#2: `task cli:test PKG=./internal/cli -- -run TestStatus -count=1 -v` exited 0 (PASS `TestStatusOneTimeJobExplanation`: human and JSON `noon status demo` omit `noon remove` and clearly name scheduled run ID and time).
AC#3: `task cli:build` + isolated temp repo/state dir `bin/noon add demo --once --in 2h --sh true` followed by `bin/noon status demo` printed neither `noon remove demo` nor `no recurring schedule configured`; `task ci` exited 0 (security, check, race, smoke all green).
