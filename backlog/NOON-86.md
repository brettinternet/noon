---
id: NOON-86
title: Let MCP agents propose temporary jobs that run only after human approval
status: draft
type: feature
priority: low
labels: [mcp, security, cli, tui]
blocked_by: [NOON-70]
rank: af417d05f417d05a4
created: 2026-10-22T22:08:00Z
updated: 2026-12-05T19:24:45Z
---

Draft, not ready work. NOON-70 (temporary jobs) is done, so the technical foundation exists—however, this changes the MCP authority boundary in `docs/design.md` and `decision-2` ("MCP clients cannot add or approve jobs"). **Promotion requires a recorded ADR (`decision-7`) first.**

Outcome: An MCP agent without shell access (or connected over remote HTTP MCP) can propose a bounded temporary job (<= 7 days), which stays inert (`needs_approval`, pinned to its exact SHA-256 digest) until a human explicitly approves it via CLI or TUI. MCP gains no unapproved execution authority.

Refined v1 contract (narrowed for safety):
- **Dedicated tool `propose_job`:** Do not overload `run_job`. Accepts bounded temporary-job fields (name, schedule, `for`/`until` <= 7 days, `in`/`at`, action, description, timeout, idempotency key) and inserts a pending temporary job with `approved = 0`, pinned `digest`, and `requested_by` set to the MCP client identity.
- **Human approval required for every proposal (NO standing auto-approval in v1):**
  - Cut the earlier "standing auto-approval for prompt jobs" idea from v1: auto-approving agent-authored prompts lets prompt injection convert into unattended recurring persistence without human inspection, weakening decision-2. Revisit only if a real workflow proves human approval is too slow.
- **Abuse bounds:** Cap pending proposals per project (e.g., 10 max) so a noisy agent or leaked HTTP bearer token cannot spam unbounded proposals. Expired unapproved proposals clean up automatically through NOON-70's existing grace path; approving never extends `until`.
- **Approval surfaces:** CLI (`noon approve NAME` / `noon reject NAME`, or subcommand/flag consistent with `noon enable`) and TUI approve/reject actions; bare `noon`, `noon status`, and TUI surface pending proposals clearly with requester, command/prompt, schedule, and expiry. Keep the Web viewer outside approval authority (preserving `decision-6`, showing the CLI approval command instead, unless `decision-6` is explicitly amended in `decision-7`).
- Return the exact host CLI approval command in `propose_job`'s response so the agent can hand it to the user in chat.

Open questions to settle in `decision-7` before promotion:
1. Whether remote HTTP MCP may call `propose_job`, or stdio MCP only.
2. Exact CLI command naming (`noon approve NAME` / `noon reject NAME` vs `noon enable --proposal NAME`).
3. Whether an optional `on_proposal` notification hook is needed, or dashboard + agent chat relay suffice.

Non-goals: MCP approving or editing jobs; standing auto-approval in v1; proposals for permanent config jobs; lifetimes over 7 days; JSON API `/v1/` proposal routes; Web viewer approval (without amending decision-6).

Dependencies: NOON-70 (done); requires a new ADR (`decision-7`) before promotion to `todo`.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled

## Notes

Refinement (2026-12-05 triage): kept in draft pending decision-7 ADR; dropped standing auto-approval from v1 to preserve decision-2; clarified Web viewer stays read-only/command-hint per decision-6.
