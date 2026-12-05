---
id: NOON-81
title: Demonstrate bounded isolated remediation with a verified human handoff
status: todo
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
updated: 2026-12-05T19:24:44Z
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

- [ ] `task cli:test PKG=./integration -- -run TestExampleScripts -count=1 -v` exits 0: offline fake-agent tests for `examples/ai/failure-triage` prove (1) non-actionable preflight exits with `noop_exit_code` and never invokes the agent, (2) actionable failure creates an isolated worktree, leaves dirty unrelated primary-checkout edits untouched, runs verification, writes a valid `$NOON_RESULT_FILE` summary + artifact reference, and passes it to `notify.sh`, and (3) repeated failures hit the per-incident attempt cap and emit a human-required blocker without looping or resetting the cap.
- [ ] `examples/ai/failure-triage/README.md` and `examples/README.md` document only verified behavior, sandbox limits, and manual push/review handoff (no claim of live-provider verification). `task ci` exits 0.

## Definition of done

- [ ] task ci passes on the final commit
- [ ] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [ ] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [ ] No test was deleted, skipped, or weakened
- [ ] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
