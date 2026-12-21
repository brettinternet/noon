---
id: NOON-120
title: List pending one-time jobs across projects in noon projects and the web overview
status: done
type: feature
priority: medium
labels: [cli, http, delight]
blocked_by: [NOON-119]
refs:
  - docs/cli.md
  - docs/web.md
  - docs/decisions/decision-7 - One-time-jobs-are-state-backed-definitions-that-end-after-their-run.md
  - docs/decisions/decision-6 - An-optional-web-viewer-is-an-authenticated-adapter-on-the-scheduler-listener.md
files:
  - internal/app/overview.go
  - internal/app/overview_test.go
  - internal/app/projects.go
  - internal/cli/dashboard.go
  - internal/cli/dashboard_test.go
  - internal/web/pages.go
  - internal/web/templates/overview.html
  - internal/web/web_test.go
  - docs/cli.md
  - docs/web.md
  - docs/design.md
created: 2026-12-21T15:40:32Z
updated: 2026-12-21T16:58:51Z
---

Why: a one-time job is created in whatever checkout the agent happened to be in, and the session that created it is closed. Days later the question is "what did I ask Noon to do later, anywhere?". Per-project views answer it one project at a time; `noon projects` shows only each project's single next time; and the web viewer's upcoming list stops at 24 hours, so a task for Thursday is invisible on Monday. decision-7 §7 makes visibility the thing that keeps long-waiting state-backed work from being forgotten.

Outcome:

```console
$ noon projects
PROJECT  PATH              STATE  NEXT
app      /home/me/app      ok     Tue 02:00 (in 17h)
infra    /home/me/infra    ok     -
user     ~/.config/noon    ok     2027-01-12 08:00 (in 22d)
One-time: app/check-pr Thu 09:00 · user/renew-cert 2027-01-12 08:00
```

The web overview gains a "One-time" table (job, project, when, command summary) between "Projects" and the upcoming list, shown only when at least one is pending.

Settled contract:
- One `internal/app` operation returns every pending one-time job across enabled projects (including the user project): project ID and name, job, run time, optional expiry, paused flag, and the same command summary `noon list` shows. Pending means its run is still queued. Ended ones are excluded. Order by run time, then project, then job. No horizon and no row cap other than what the page can hold (cap the web table at 50 with a count of the rest).
- `noon projects`: human output appends one `One-time:` line as above when any are pending, and omits it otherwise; times 7 or more days away show the date. `--json` gains `once: [{project_id, project, job, at, expires_at?, paused}]`, always present (empty array when none). The existing columns, states, and suggested action are unchanged.
- Web overview (`internal/web/templates/overview.html`): the table links each row to its project page. It adds no actions (decision-6 §4). The 24h upcoming list keeps its window; a one-time job due within 24h appears in both.
- Missing-checkout and config-error projects contribute nothing, as they do for upcoming runs.
- Read-only: neither surface creates state.

Implementation guidance: `app.Overview` (`internal/app/overview.go`) already walks every enabled project's dashboard for the web viewer, and `app.Projects` (`internal/app/projects.go`) backs `noon projects`; add the list where both can share it. Jobs carry the `once` data added by NOON-119.

Scope: the app operation, `noon projects` human and JSON output (`internal/cli/dashboard.go`), the web overview template and its view model (`internal/web/pages.go`), docs: `docs/cli.md` (`noon projects`), `docs/web.md` (overview), `docs/design.md` (the `noon projects` bullet under Experience).

Tests (critical only): one `internal/app` test that two projects with pending, ended, and paused one-time jobs yield the right rows in order (wrong or missing rows mean forgotten work). Extend the existing `noon projects` CLI test and the web overview test for the new line and table; no new test files.

Non-goals: a new command; `noon next` across projects; listing ordinary queued runs or temporary schedules across projects; TUI cross-project views; any action on these rows.

Dependencies: NOON-119 (blocked_by).

Modified-file contract: the files list plus this task record. Justify other paths in Implementation Notes before changing them.

## Acceptance criteria

- [x] After `task cli:build`, with HOME, XDG_CONFIG_HOME, XDG_STATE_HOME, and NOON_STATE_DIR under one `mktemp -d` and two temp Git repos `one` and `two`: after `bin/noon -C one add later --once --in 8d --sh true`, `bin/noon -C two add sooner --once --in 2h --sh true`, and `bin/noon -C two add gone --once --in 1h --sh true` followed by `bin/noon -C two cancel gone`: `bin/noon projects --json` exits 0 with `once` holding exactly two entries ordered `sooner` then `later`, each with `project_id`, `project`, `job`, `at`, and `paused` false; human `bin/noon projects` ends its table with one `One-time:` line naming `two/sooner` and `one/later`, the latter with a `YYYY-MM-DD` date; after `bin/noon -C one remove later` and `bin/noon -C two remove sooner` the `One-time:` line is absent and JSON `once` is an empty array. No command created state beyond what the adds did.
  Evidence: task cli:build + isolated mktemp -d with repos one/two: pre-add bin/noon projects --json returned once:[] without creating NOON_STATE_DIR; after adding later (+8d), sooner (+2h), and cancelling gone (+1h), projects --json returned 2 once entries ordered sooner then later with project_id/project/job/at/paused:false, human projects printed 'One-time: two/sooner Mon 11:53 · one/later 2026-12-29 09:53'; after removing both, One-time line absent and JSON once:[].

- [x] `task cli:test PKG=./internal/app -- -count=1` exits 0 and covers the shared operation over two projects with pending, paused, and ended one-time jobs: ended ones are excluded, paused ones are flagged, and order is by time, then project, then job.
  Evidence: task cli:test PKG=./internal/app -- -count=1 exited 0 (6.605s); TestPendingOnceJobsAcrossProjects covers Overview and ProjectStatuses over two projects with pending, paused, and ended one-time jobs, verifying ended exclusion, paused flag, expires_at, command summary, and time/project/job ordering.

- [x] `task cli:test PKG=./internal/web -- -count=1` exits 0 and covers the overview rendering a "One-time" table that links each row to its project page when a one-time job is pending, and no such section when none is. `task cli:test PKG=./internal/cli -- -run TestProjects -count=1` exits 0 with the new line and JSON field covered.
  Evidence: task cli:test PKG=./internal/web -- -count=1 exited 0 (1.511s) with TestWebOverviewOneTimeTable verifying One-time table between Projects and Upcoming linking rows to /projects/1 and omission when none pending; task cli:test PKG=./internal/cli -- -run TestProjects -count=1 exited 0 (0.247s) covering human One-time line and JSON once array.

- [x] `docs/cli.md` (`noon projects`), `docs/web.md` (overview), and `docs/design.md` describe the list as implemented. `task ci` exits 0.
  Evidence: Updated docs/cli.md (Projects), docs/web.md (Pages overview), and docs/design.md (noon projects bullet); task ci exited 0 (security, gofmt/vet/staticcheck, git-cliff, race tests across all packages, cli:build, smoke).

## Definition of done

- [x] task ci passes on the final commit
  Evidence: task ci passed on final commit 817a396
- [x] Every checked acceptance criterion has an AC#N evidence line in Implementation Notes naming the command and its result
  Evidence: AC#1-AC#4 evidence lines recorded in Implementation Notes
- [x] The diff stays within the modified-file contract, or Implementation Notes justify each deviation
  Evidence: All 11 modified files match the modified-file contract exactly
- [x] No test was deleted, skipped, or weakened
  Evidence: Only added tests (TestPendingOnceJobsAcrossProjects, TestWebOverviewOneTimeTable, extended TestProjects); none deleted/skipped/weakened
- [x] README, docs, and command help describe only implemented behavior; docs/design.md matches any contract the task settled
  Evidence: docs/cli.md, docs/web.md, and docs/design.md updated to match implemented behavior

## Notes

AC#1: task cli:build + isolated mktemp -d with repos one/two -> pre-add projects --json returned once:[] with NOON_STATE_DIR absent; after adds/cancel, projects --json returned 2 once entries ordered sooner then later with project_id/project/job/at/paused:false and human output printed 'One-time: two/sooner Mon 11:53 · one/later 2026-12-29 09:53'; after removes, One-time line absent and once:[].
AC#2: task cli:test PKG=./internal/app -- -count=1 -> PASS (6.605s), TestPendingOnceJobsAcrossProjects verifies Overview and ProjectStatuses over two projects with pending, paused, and ended one-time jobs ordered by time, project, job.
AC#3: task cli:test PKG=./internal/web -- -count=1 -> PASS (1.511s, TestWebOverviewOneTimeTable); task cli:test PKG=./internal/cli -- -run TestProjects -count=1 -> PASS (0.247s).
AC#4: Updated docs/cli.md, docs/web.md, docs/design.md; task ci -> PASS (all checks, race tests, build, smoke).
Commit: 817a3969bbcbe441fbf9003e2bbf39809044ed52 on branch noon-120-cross-project-once-list. Self-review: 11/11 modified files match contract, no defects found.
