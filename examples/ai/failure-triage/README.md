# Automatic failure triage and bounded remediation

**Level:** advanced · **Shows:** `on_failure` hooks that queue jobs, hooks as wake-up signals, reconciling against `noon history`, bounded log reads, deterministic preflight (`noop_exit_code`), isolated Git worktree remediation, per-incident attempt caps, `$NOON_RESULT_FILE` structured handoffs

```text
test fails at 2am --on_failure--> noon run triage --detach
triage: noon history --status failed,timed_out -> runs without a report
        -> noon logs ID --section job --tail 300 -> agent -> .noon-triage/test-41.md + $NOON_RESULT_FILE
triage succeeds --on_success--> notify.sh reads $NOON_RESULT_FILE / run.result.summary

remediate (manual or queued):
  preflight (noon history + optional PREFLIGHT_CMD) -> exit 78 (noop) if nothing actionable
  attempt cap ($NOON_TRIAGE_STATE_DIR/attempts.json) -> stop with human-required blocker at MAX_ATTEMPTS
  isolated worktree (outside primary checkout) -> AGENT_CMD -> VERIFY_CMD -> commit on local branch
  -> $NOON_RESULT_FILE handoff (worktree + branch/rev) -> notify.sh (never pushes or merges)
```

When you sit down, the diagnosis or verified patch proposal is waiting:

```sh
noon history --status failed
noon logs triage                  # or open .noon-triage/test-41.md
noon run remediate                # optional: attempt a bounded fix in an isolated worktree
noon history remediate --json     # inspect run.result summary, findings, and worktree artifact
```

Setup: copy `noon.yaml` and `scripts/` into the project, ignore `.noon-triage/` in Git, then
`noon enable` and run a scheduler. Requires `jq` and `git`. Try it without waiting for a real
failure:

```sh
noon run test        # make it fail once; the hook queues triage
noon logs triage --follow
noon run remediate   # runs in a fresh worktree; leaves primary checkout untouched
```

When every retained failure already has a report, `triage` exits 78 (`noop_exit_code`). When no
job has an unresolved failure (or `PREFLIGHT_CMD` exits 0), `remediate` exits 78 without creating
a worktree or invoking the agent. Noon records `noop` and returns CLI exit 0 without running
either hook, so there is no false notification. Inspect idle polls with
`noon history --status noop`.

## Bounded remediation handoff

`scripts/remediate.sh` turns the latest unresolved failure into a bounded, reviewable local branch
without touching your primary checkout:

- **Deterministic preflight:** Checks `noon history` for the newest job whose latest terminal
  non-noop run is `failed` or `timed_out` within `SINCE_HOURS`. If the job has already succeeded
  since failing (or `PREFLIGHT_CMD` exits 0), it exits 78 before invoking the agent or creating a
  worktree.
- **Isolated owned worktree:** Creates a new worktree and local branch from `HEAD` under
  `WORKTREE_DIR` (default `$NOON_TRIAGE_STATE_DIR/worktrees`, or
  `${TMPDIR:-/tmp}/noon-remediate-<project>/worktrees`). Dirty tracked edits and untracked files
  in the primary checkout are left untouched.
- **Explicit verification:** Runs `VERIFY_CMD` (default `make test`) inside the worktree. Passing
  patches are committed locally on the worktree branch; failing attempts preserve the worktree for
  inspection and exit non-zero.
- **Per-incident attempt cap:** Persists attempt counts keyed by job and `HEAD` commit SHA in
  `$NOON_TRIAGE_STATE_DIR/attempts.json` (outside tracked Git files, bounded to the 100 most
  recent entries). Reruns on the same failing revision do not reset the cap. Once `MAX_ATTEMPTS`
  (default `2`) is reached, `remediate.sh` stops without invoking the agent, preserves the failed
  worktree reference, writes a human-required blocker to `$NOON_RESULT_FILE`, and exits non-zero.
- **Structured handoff (`$NOON_RESULT_FILE`):** Both `triage.sh` and `remediate.sh` write a
  `schema_version: 1` JSON result (`summary`, `findings`, `artifacts`). `scripts/notify.sh` reads
  `$NOON_RESULT_FILE` (or stdin `run.result.summary`) so success and failure hooks surface the
  exact outcome and worktree/report path.
- **Manual review and push only:** Neither script runs `git push`, `git merge`, or opens pull
  requests. Inspect the reported worktree or branch (`git -C <worktree> diff <base>..<branch>`),
  and push or merge manually if you approve the patch.

## Design notes and sandbox limits

- **The hook is only a wake-up.** If `test` and `e2e` both fail while a triage run is already
  waiting, Noon gives the second request that same waiting run rather than queueing another. So
  triage reconciles against `noon history` rather than trusting one request. `MAX_TRIAGE` caps one
  run and the next run continues.
- **Prompt-injection hygiene:** `triage.sh` collects each log itself and hands it to the model
  **with no tools**; both scripts use `--section job`, `--tail`, and `--limit-bytes`, and label
  log text as untrusted program output.
- **Worktrees and approval are not a security sandbox.** `noon enable` approves job definitions,
  not the scripts they execute, and a Git worktree only isolates files in the repository checkout.
  `AGENT_CMD` and `VERIFY_CMD` run with your user account's permissions and environment. For
  stronger isolation, run editing agents inside a container as shown in
  [container-agent](../container-agent/).
- **Recursion is bounded:** `triage` and `remediate` skip their own failures, `triage` has no
  `on_failure` hook, and Noon refuses hook-queued requests at depth 3 or more.

## Verification

Automated tests in `integration/examples_test.go` (`TestExamplesValidate` and
`TestExampleScripts`) validate `noon.yaml` and exercise `triage.sh`, `remediate.sh`, and
`notify.sh` offline using fake agent and notification executables—not live provider credentials or
network calls.
