---
id: NOON-86
title: Let MCP agents propose temporary jobs that run only after human approval
status: draft
type: feature
priority: low
labels: [mcp, security, cli, tui]
blocked_by: [NOON-70, NOON-119]
rank: af417d05f417d05a4
created: 2026-10-22T22:08:00Z
updated: 2026-12-21T15:54:30Z
---

Draft, not ready work. The technical foundation exists once NOON-119 (one-time jobs, decision-7) is done. This changes the MCP authority boundary in `docs/design.md`, decision-2 ("MCP clients cannot add or approve jobs"), and decision-7 §8 ("only the CLI creates definitions"). **Promotion requires a recorded ADR (`decision-8`) first.**

Outcome: an MCP agent without shell access (or connected over remote HTTP MCP) can propose a state-backed job, which stays inert (`needs_approval`, pinned to its exact SHA-256 digest) until a human explicitly approves it from the CLI or TUI. MCP gains no unapproved execution authority.

Why retargeted (2026-12-21): decision-7 made "do this once, later" a first-class one-time job. That is the request agents make most ("on Thursday, check this") and the smallest grant to approve: one run, at most once, with a visible time. Proposals for recurring temporary jobs are a larger grant and come second.

Refined v1 contract (narrowed for safety):
- **v1 proposes one-time jobs only.** Dedicated tool `propose_job`; do not overload `run_job`. It accepts the `noon add --once` fields (name, `in` or `at`, action, description, timeout, `expire_after`, idempotency key) and inserts a pending one-time job with `approved = 0`, a pinned `digest`, and `requested_by` set to the MCP client identity. Bounded recurring proposals (`schedule` with `for`/`until` within 7 days) are a follow-up once v1 has been used.
- **Nothing is queued until approval.** The run is created when a human approves. If the proposed time has passed by then, approval fails and says so; it never runs late by surprise and never extends the requested time.
- **Human approval for every proposal (no standing auto-approval in v1):** auto-approving agent-authored prompts lets prompt injection become unattended execution without human inspection, weakening decision-2. Revisit only if a real workflow proves human approval too slow.
- **Abuse bounds:** cap pending proposals per project (for example 10) so a noisy agent or a leaked HTTP bearer token cannot spam proposals. Unapproved proposals whose time has passed clean up through the one-time job retention path (NOON-119).
- **Approval surfaces:** CLI (`noon approve NAME` / `noon reject NAME`, or a subcommand or flag consistent with `noon enable`) and TUI approve/reject actions. Bare `noon`, `noon status`, `noon projects` (the cross-project one-time list from NOON-120), and the TUI show pending proposals with requester, command or prompt, time, and expiry. The web viewer stays outside approval authority (decision-6) and shows the CLI approval command instead, unless decision-8 explicitly amends decision-6.
- `propose_job` returns the exact host CLI approval command so the agent can hand it to the user in chat.

Open questions to settle in `decision-8` before promotion:
1. Whether remote HTTP MCP may call `propose_job`, or stdio MCP only.
2. Exact CLI command naming (`noon approve NAME` / `noon reject NAME` versus `noon enable --proposal NAME`).
3. Whether an optional `on_proposal` notification hook is needed, or the dashboard plus the agent relaying the command in chat suffice.
4. Whether a proposal whose time passed before approval may be approved to run now, or must be proposed again.

Non-goals: MCP approving or editing jobs; standing auto-approval in v1; recurring proposals in v1; proposals for permanent config jobs; JSON API `/v1/` proposal routes; web viewer approval (without amending decision-6).

Dependencies: NOON-119 (one-time jobs); NOON-70 (done); a new ADR (`decision-8`) before promotion to `todo`.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled

## Notes

Refinement (2026-12-05 triage): kept in draft pending decision-7 ADR; dropped standing auto-approval from v1 to preserve decision-2; clarified Web viewer stays read-only/command-hint per decision-6.

Refinement (2026-12-21): retargeted at one-time jobs after decision-7 and NOON-119. v1 proposes one-time jobs only (one run, at most once), recurring proposals follow; the required ADR is now decision-8 because decision-7 was used for one-time jobs; nothing is queued before approval. Still draft.
