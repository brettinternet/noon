---
id: NOON-122
title: Show structured run results in the TUI and web viewer
status: done
type: feature
priority: medium
labels: [tui, http, delight]
refs:
  - docs/agents.md
  - docs/web.md
  - docs/cli.md
  - docs/decisions/decision-7 - One-time-jobs-are-state-backed-definitions-that-end-after-their-run.md
  - docs/decisions/decision-6 - An-optional-web-viewer-is-an-authenticated-adapter-on-the-scheduler-listener.md
files:
  - internal/tui/view.go
  - internal/tui/logview.go
  - internal/tui/tui.go
  - internal/tui/tui_test.go
  - internal/web/pages.go
  - internal/web/templates/run.html
  - internal/web/assets/app.css
  - internal/web/web_test.go
  - integration/web_test.go
  - internal/app/history.go
  - internal/cli/history.go
  - docs/cli.md
  - docs/web.md
  - docs/agents.md
created: 2026-12-21T15:54:30Z
updated: 2026-12-21T16:23:35Z
---

Why: a job can write a bounded structured result to `$NOON_RESULT_FILE` (NOON-79): a `summary`, optional `findings`, optional `artifacts`. The CLI prints it (`Result: …` from `printRunResultHeader` in `internal/cli/history.go`) and JSON, MCP, and hooks carry it, but the two browsing surfaces do not: nothing in `internal/tui` or `internal/web` reads `app.Run.Result`. For an agent prompt job the log is a long transcript, so in the TUI and web viewer the answer to "what did it find?" is buried. One-time jobs (decision-7, NOON-119) make this the common case: the person who asked for the task opens the run days later and wants the outcome first.

Outcome (TUI run log header and runs view detail; web run page gains a "Result" block above the log):

```text
 app › jobs › check-pr › run 12   ✓ succeeded
 Result  CI green after rerun; 1 flaky test quarantined · 1 finding · 1 artifact
```

Settled contract:
- Source: `app.Run.Result`, `ResultStatus`, and `ResultError` as already returned by `internal/app`. No new store, app, or CLI behaviour; this task only renders.
- TUI: the runs view's selected-run detail and the log view header show one `Result` line with the summary and the finding and artifact counts, worded as the CLI header words them. It is truncated to the width, never wrapped into the log area. When the result is absent the line is omitted; when `result_status` is `invalid`, `oversized`, or `pruned` the line shows that status (and `result_error` when set) in the muted tone. A key in the log view opens the full result (summary, each finding with severity, title, detail, and location, each artifact with label and path or URL) in place of the log and returns with the same key or `esc`; list it in `?` help and in `docs/cli.md`.
- Web run page (`internal/web/templates/run.html`): a "Result" section between the summary and the log with the summary, a findings table (severity, title, detail, location), and an artifacts list. Artifact URLs are shown as text, not links, and paths are never dereferenced: results are job-authored, untrusted data (`docs/agents.md`), and Noon never opens artifact paths or URLs. Invalid, oversized, and pruned results show their status as in the TUI. The section live-updates with the rest of the summary when a running run finishes.
- Both surfaces drop terminal control sequences from result text as they already do for log lines, and the web page relies on `html/template` escaping; no result text reaches a command, an attribute that executes, or a link target.
- Severity uses the existing tones: `error` as failure, `warn` as warning, `info` muted. A result never changes how the run's own status is shown: a `succeeded` run with an `error` finding is still succeeded.
- No new actions and no new authority (decision-6 §4).

Implementation guidance: `runDetail` and `runFacts` (`internal/tui/view.go`) and `logHeader` (`internal/tui/logview.go`) build the lines to extend; `logSections` shows how the log view already switches content with a key. The web run page's view model is in `internal/web/pages.go`. Share the count wording with the CLI by moving it into `internal/app` if a second copy would otherwise appear.

Scope: TUI run detail, log header, and full-result view; web run page section and its CSS in the existing stylesheet; docs: `docs/cli.md` (TUI keys), `docs/web.md` (run page), `docs/agents.md` (one sentence: where results are shown).

Tests (critical only): extend the existing TUI and web tests with a run that has a result containing a control sequence and an HTML tag in its summary, asserting the summary renders as inert text on both surfaces (an injected sequence or tag from a job-authored file is the realistic failure). One case each for the absent and `pruned` states. No new test files.

Non-goals: showing results in `noon list`, the jobs table, or the overview; rendering Markdown; opening or linking artifacts; changing the result schema or its limits; a result for runs that never started.

Dependencies: none (NOON-79 is done). Independent of the one-time job tasks; it makes their results easier to read.

Modified-file contract: the files list plus this task record. Justify other paths in Implementation Notes before changing them.

## Acceptance criteria

- [x] `task cli:test PKG=./internal/tui -- -count=1` exits 0 and covers: a run with a valid result shows a `Result` line with its summary and finding and artifact counts in the runs view detail and in the log header; the full-result view lists each finding and artifact and returns to the log; a run without a result shows no `Result` line; a `pruned` result shows its status; a summary containing an ESC control sequence renders without that sequence.
  Evidence: task cli:test PKG=./internal/tui -- -count=1 -> ok github.com/brettinternet/noon/internal/tui (TestRunResults passed)

- [x] `task cli:test PKG=./internal/web -- -count=1` exits 0 and covers: the run page of a run with a valid result contains a Result section with the summary, a findings row, and an artifact whose URL appears as text and not as an `href`; a summary containing `<script>` is escaped; a run without a result has no Result section; a `pruned` result shows its status.
  Evidence: task cli:test PKG=./internal/web -- -count=1 -> ok github.com/brettinternet/noon/internal/web (TestWebRunResultSection passed)

- [x] `task cli:test PKG=./integration -- -run 'TestWebViewer' -count=1` exits 0 and, extended, covers the built binary end to end: a job whose command writes a valid result with summary `all good` to `$NOON_RESULT_FILE` is run by the scheduler, and its signed-in run page contains a Result section with `all good`.
  Evidence: task cli:test PKG=./integration -- -run TestWebViewer -count=1 -> ok github.com/brettinternet/noon/integration (TestWebViewer resulted job passed)

- [x] `docs/cli.md` lists the new TUI key and `docs/web.md` describes the Result section, including that artifact URLs are not links. `task ci` exits 0.
  Evidence: docs/cli.md lists v key, docs/web.md describes Result section and plain-text artifact URLs, docs/agents.md notes where results appear; task ci -> exit 0

## Definition of done

- [x] task ci passes on the final commit
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
- [x] No test was deleted, skipped, or weakened
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled

## Notes

Commit: 7bc409e (feat: show structured run results in TUI and web viewer)\nAC#1: task cli:test PKG=./internal/tui -- -count=1 -> exit 0 (ok github.com/brettinternet/noon/internal/tui; TestRunResults covers valid result line in runs detail & log header, v/esc full-result view, absent, pruned, ESC sequence stripped, HTML literal, error finding keeping succeeded status).\nAC#2: task cli:test PKG=./internal/web -- -count=1 -> exit 0 (ok github.com/brettinternet/noon/internal/web; TestWebRunResultSection covers Result section summary, findings row, plain-text artifact URL without href, escaped <script>, stripped ESC sequence, absent, pruned).\nAC#3: task cli:test PKG=./integration -- -run 'TestWebViewer' -count=1 -> exit 0 (ok github.com/brettinternet/noon/integration; resulted job writes summary 'all good' to  and appears in signed-in run page Result section).\nAC#4: docs/cli.md lists v key, docs/web.md describes Result section including non-link artifact URLs, docs/agents.md notes where results are shown; task ci -> exit 0 (betterleaks, govulncheck, gofmt, go vet, staticcheck, git-cliff, go test -race ./..., build, smoke).\nSelf-review: checked narrow-width truncation/wrapping, live-swap placement inside #summary, control-sequence stripping on both surfaces, and modified-file contract (all 14 files in contract).
