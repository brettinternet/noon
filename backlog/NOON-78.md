---
id: NOON-78
title: Tie verification evidence to the repository inputs actually checked
status: draft
type: feature
priority: low
labels: [store, runner, cli, mcp]
blocked_by: [NOON-79]
rank: adc47711dc4771194
created: 2026-10-18T16:09:00Z
updated: 2026-12-05T19:24:44Z
---

Draft, not ready work. Re-evaluate and promote after NOON-79 (`$NOON_RESULT_FILE`) ships so provenance and structured job results share one coherent run-inspection contract.

Problem: A green test/verification run can predate the latest edit, and a commit SHA alone cannot tell a clean checkout from two dirty working trees. Humans and agents inspecting a run need to know whether a past green run still matches the repository's current Git state without Noon trying to become a build-cache or hermetic input-hashing engine.

Narrowed candidate scope (Git-only advisory provenance v1):
- For Git checkouts only (opt-in or automatic lightweight probe via `git`; omitted/`unknown` for non-Git and `--user` projects):
  - At run start: capture `head_sha` (`git rev-parse HEAD`), `dirty` (whether tracked/untracked changes exist via `git status --porcelain`), and optionally a size-bounded hash of the porcelain status + `git diff HEAD` (capped at e.g. 1 MiB, marking `unhashed` if larger).
  - At run finish: re-probe `head_sha` / dirty state and record `changed_during_run: true` if the working tree moved while the job ran.
- Expose advisory `provenance` metadata on `app.Run` (`history --json`, `logs --json`, MCP `get_run`, HTTP `/v1/runs/{id}`, and hook stdin JSON), plus a read-only current-checkout comparison (`matches`, `stale`, `dirty_unverified`, `changed_during_run`, `unknown`).
- Never claim verified-current when `changed_during_run` is true, inputs were unhashed/unreadable, `git` is absent, or the run ended `noop`/`skipped`/`failed`/`cancelled`. Never leak file contents or diffs.

Non-goals (explicitly cut from earlier broad draft): Generic non-Git filesystem hashing; per-job file dependency globs; submodule recursion; caching or skipping job runs; reproducible-build attestation; provenance as approval/authorization.

Open questions before promotion:
- Automatic capture for every Git project run vs opt-in per job (cost of ~2 short `git` calls per run on huge monorepos).
- Exact JSON field alignment alongside NOON-79's `run.result`.
- Timeout/failure handling if `git` is slow or locked on a repo (must degrade cleanly to `unknown`, never failing or delaying the job).

Dependencies: NOON-79 (align `Run` schema and inspection surfaces). Preserves decision-3.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled

## Notes

Refinement (2026-12-05 triage): narrowed from broad arbitrary-file input hashing to a bounded advisory Git HEAD/dirty start+finish snapshot; gated behind NOON-79 so Run provenance and structured results share one schema.
