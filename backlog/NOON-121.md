---
id: NOON-121
title: Run a hook when a run never starts or is interrupted
status: draft
type: feature
priority: low
labels: [runner, config, scheduler]
refs:
  - docs/hooks.md
  - docs/decisions/decision-7 - One-time-jobs-are-state-backed-definitions-that-end-after-their-run.md
created: 2026-12-21T15:40:33Z
updated: 2026-12-21T15:40:51Z
---

Draft, not ready work. Promote when the hook contract below is settled; one-time jobs (decision-7) make the gap matter more but do not depend on this.

Problem: lifecycle hooks run only for `succeeded`, `failed`, `timed_out`, and `noop` (`docs/hooks.md`, `matchingHook` in `internal/app/hooks.go`). A run that never produced a result is silent: `expired` (not started within its expiry), `interrupted` (scheduler stopped or restarted during the run), `cancelled` by the system (job ended, project disabled), and `missed` (`missed: skip`). For recurring work the next occurrence usually makes up for it. A one-time job runs at most once (decision-7 §3), so "it never ran" is exactly the outcome the user most needs to hear about and currently learns only by looking.

Candidate direction:
- A separate hook, for example `on_incomplete`, for `expired` and `interrupted` (and possibly system `cancelled` and `missed`), with user-config defaults like the other hooks. Do not widen `on_failure`: existing recipes count consecutive failures and pause jobs (`docs/hooks.md` § Consecutive failures), and `interrupted` after every `noon service restart` would trip them.
- Same stdin summary schema with the new statuses; no exit code; `NOON_LOG_FILE` unset when the run never started.
- Join the shared-job approval digest like the other per-job hooks (decision-2).

Open questions to settle before promotion:
1. Which statuses qualify. `cancelled` by a person must not notify; `cancelled` because the job ended or the project was disabled is arguable.
2. Where the hook runs for a run that never started: there is no run environment and `env_file` was never read. For `interrupted` during shutdown the scheduler is exiting; does the hook run on the next start (recovery) instead?
3. Whether `expired`/`interrupted` should also mark a job as failing in the dashboard, web overview, and `noon projects` state, which would give visibility without any hook.
4. Whether this is one-time jobs only or every job.

Non-goals: built-in notification providers (decision-4); retries; changing `on_failure` semantics.

Dependencies: none hard. Related: decision-7 consequences, NOON-119.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
