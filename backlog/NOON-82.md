---
id: NOON-82
title: Continue the previous run agent session for follow-up jobs
status: draft
type: feature
priority: low
labels: [runner, config, store]
blocked_by: [NOON-59, NOON-79]
rank: ae82fa0be82fa0b9c
refs: [docs/agents.md]
created: 2026-10-18T16:33:00Z
updated: 2026-12-21T15:41:16Z
---

Draft, not ready work. NOON-59 (recorded `agent_session_id`) is done; keep drafted and re-evaluate only after NOON-79 (`$NOON_RESULT_FILE`) ships—structured per-run results may satisfy most follow-up workflows cleanly without unbounded conversation growth, surprise token spend, or provider-specific transcript fragility.

Problem: Some recurring agent jobs (e.g., babysitting one PR until merge or continuing a multi-day investigation) benefit from continuing a single agent conversation rather than starting a fresh session on every run.

Candidate direction (if still needed after NOON-79):
- Opt-in job setting (e.g., `session: continue` or `continue_session: true`) for prompt jobs whose agent profile declares a non-empty `resume_flag`.
- **Strict compatibility guard:** Only reuse a prior run's `agent_session_id` when the candidate run matches **(agent profile name, resolved `cwd`, and job `digest`)** and ended in an eligible terminal status (settling whether `failed`/`timed_out` breaks or continues the chain). Any change to `agent`, `cwd`, or job definition automatically starts a fresh session rather than resuming an incompatible transcript.
- **Honest continuity reporting:** Remember that `NOON-59` records a requested session ID, not proof a transcript still exists on disk, and tools like `pi --session-id` silently create a fresh session when the ID is missing. Explicitly define `on_missing` / fallback semantics and never falsely report a freshly created session as verified resumed continuity.
- **Growth & reset controls:** Define how a user resets a bloated session (e.g., `noon run NAME --fresh-session` or automatic reset on definition change / max consecutive resumes) and how `overlap: queue` / `requests: each` serialize access so two runs never resume the same session concurrently.
- Include the setting in the shared-job approval digest (decision-2).

Non-goals: Noon-managed transcripts or memory; summarization; attachable terminal sessions; agents picking arbitrary session IDs to resume.

Dependencies: NOON-59 (done), NOON-79 (re-evaluate demand after structured results ship).

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled

## Notes

Refinement: retain NOON-59 as the only required dependency; NOON-60 argument support is related, not required for continuity. Installed Pi 1.3.0 dist/main.js confirms --session-id resumes a matching project session or creates a missing one. Promotion must distinguish these outcomes and define compatibility after agent/cwd changes.

Refinement (2026-12-05 triage): kept in draft behind NOON-79 to verify whether structured results cover most follow-up needs first; tightened candidate compatibility contract to (agent, cwd, job_digest).

Refinement (2026-12-21): decision-7 §9 settles that a one-time job (NOON-119) starts a fresh agent session and the prompt must be self-contained; Noon carries no context. A second candidate use for this draft appeared there: resume the session that created a one-time job (pass a session ID at noon add --once time) rather than the previous run's session. It has the same blockers listed here (the recorded ID is not proof a transcript exists; some CLIs silently start fresh; context growth), plus transcripts being pruned in the days before the run. Keep both variants in this draft and settle them together; still behind NOON-79.
