---
id: NOON-81
title: Demonstrate bounded isolated remediation with a verified human handoff
status: done
type: feature
priority: low
labels: [integration]
blocked_by: [NOON-79]
rank: ae53594d653594d1a
refs:
  - docs/decisions/decision-4 - Commands-agent-profiles-and-hooks-are-the-extension-model-no-plugin-system.md
files:
  - examples/ai/failure-triage/README.md
  - examples/ai/failure-triage/noon.yaml
  - examples/ai/failure-triage/scripts/triage.sh
  - examples/ai/failure-triage/scripts/notify.sh
  - examples/ai/failure-triage/scripts/remediate.sh
  - examples/README.md
  - integration/examples_test.go
created: 2026-10-18T16:09:00Z
updated: 2026-12-05T20:15:19Z
---

Why: Existing examples (`failure-triage`, `background-agents`, `container-agent`) show isolated pieces, but users adopting Noon for coding-agent remediation need one coherent, credential-free reference recipe showing how to turn an actionable failure into a bounded fix attempt in an isolated worktree, verify the patch, emit a structured `$NOON_RESULT_FILE` handoff, and stop cleanly without silent pushes or endless repair loops.

Outcome: `examples/ai/failure-triage` demonstrates bounded isolated remediation with deterministic preflight (`noop_exit_code`), an owned Git worktree, explicit verification, a durable per-incident attempt cap, and a structured `$NOON_RESULT_FILE` handoff consumed by `notify.sh`, verified offline in `integration/examples_test.go` with fake executables.

Settled contract:
- **Extend `examples/ai/failure-triage`** (do not add a new core Noon feature, workflow engine, or duplicate example directory):
  - **Deterministic preflight + `noop_exit_code`:** Check whether the failure is still actionable before invoking the agent; if already resolved or no actionable failure exists, exit with the configured `noop_exit_code` without launching the agent or creating a worktree.
  - **Isolated owned worktree:** Create an owned temporary worktree per incident (leaving unrelated changes in the primary checkout untouched), apply the remediation via a pluggable agent command (fake script in tests), and run an explicit verification command inside that worktree.
  - **Bounded per-incident attempt cap:** Persist attempt count keyed by incident/commit in a bounded state file outside tracked Git files (e.g., under `$TMPDIR` or `NOON_TRIAGE_STATE_DIR`) so reruns do not silently reset the cap for the same failing revision. Once the cap is reached, stop and emit a human-required blocker result without re-invoking the agent.
  - **Structured handoff via `$NOON_RESULT_FILE` (NOON-79):** Write a valid `schema_version: 1` JSON result distinguishing (1) verified patch proposal (including worktree path, branch/revision, and passing verification command), (2) human-required blocker / attempt cap reached (preserving failed worktree evidence for inspection), and update `notify.sh` to read `$NOON_RESULT_FILE` / stdin `run.result.summary` clearly.
  - **No implicit publication:** Never run `git push`, open PRs, or merge automatically; README documents sandbox limits and explicit human review/push handoff clearly, and states that automated tests exercise fake executables (not live provider credentials).
- Extend `integration/examples_test.go` (`TestExampleScripts`) with offline fake-agent coverage of all three outcomes (noop preflight, verified patch handoff preserving unrelated primary-checkout edits, and attempt-cap blocker).
- Update `examples/ai/failure-triage/README.md` and `examples/README.md`.

Non-goals: Core Noon DAGs or job dependencies; automatic merging/pushing/PR creation; real network or LLM API calls in tests; treating Git worktrees or job approval as a security sandbox.

Dependencies: NOON-79 (`$NOON_RESULT_FILE` structured results). Follows decision-4.

Modified-file contract: the files list plus this task record.

## Acceptance criteria

- [x] `task cli:test PKG=./integration -- -run TestExampleScripts -count=1 -v` exits 0: offline fake-agent tests for `examples/ai/failure-triage` prove (1) non-actionable preflight exits with `noop_exit_code` and never invokes the agent, (2) actionable failure creates an isolated worktree, leaves dirty unrelated primary-checkout edits untouched, runs verification, writes a valid `$NOON_RESULT_FILE` summary + artifact reference, and passes it to `notify.sh`, and (3) repeated failures hit the per-incident attempt cap and emit a human-required blocker without looping or resetting the cap.
  Evidence: task cli:test PKG=./integration -- -run TestExampleScripts -count=1 -v exited 0 (failure-triage, pipelines, and failure-triage-remediate all PASS: noop preflight without agent/worktree, isolated worktree verified patch preserving dirty primary edits + NOON_RESULT_FILE -> notify.sh, and per-incident attempt cap blocker without looping or resetting)
- [x] `examples/ai/failure-triage/README.md` and `examples/README.md` document only verified behavior, sandbox limits, and manual push/review handoff (no claim of live-provider verification). `task ci` exits 0.
  Evidence: examples/ai/failure-triage/README.md and examples/README.md document verified behavior, sandbox limits, manual review/push handoff, and offline fake-executable tests; task ci exited 0 (security, check, test, race, smoke all pass)

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci exited 0 (164.5s) and rebased checks passed before fast-forward merge to main (0c703ff)
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1 and AC#2 evidence recorded with commands and observed results
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: NOON-81 commit 0c703ff stays strictly within the 7-file contract; separate pre-approved commit bc08a29 fixed pre-existing a7f82e0 TestRemoteAPI auth rate-limit reset in integration/remote_api_test.go so task ci passes
- [x] No test was deleted, skipped, or weakened
  Evidence: No test was deleted, skipped, or weakened; TestRemoteAPI still checks all 20 unauthorized probes while resetting the per-peer limiter between routes
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: README.md and examples/README.md describe only implemented behavior, sandbox limits, and offline fake-executable verification

## Notes

Commits on main: bc08a29 (test: fix pre-existing SA4006 and TestRemoteAPI rate-limit reset; user-approved fix for a7f82e0 CI blocker in integration/remote_api_test.go) and 0c703ff (feat(examples): add bounded worktree remediation to failure-triage). AC#1: task cli:test PKG=./integration -- -run TestExampleScripts -count=1 -v -> PASS (failure-triage, pipelines, failure-triage-remediate). AC#2: task ci -> exited 0; READMEs document verified behavior, sandbox limits, manual push/review handoff, and offline fake-executable verification. Worktree noon-81 removed via wt remove.

## Summary

Extended examples/ai/failure-triage with scripts/remediate.sh (deterministic preflight + noop_exit_code 78, isolated owned Git worktree outside primary checkout, explicit VERIFY_CMD, bounded per-incident attempt cap in attempts.json, and schema_version 1 NOON_RESULT_FILE handoffs), updated triage.sh and notify.sh to emit/consume NOON_RESULT_FILE, added offline fake-agent coverage in integration/examples_test.go, and updated docs. Merged to main (0c703ff) and cleaned up worktree.
