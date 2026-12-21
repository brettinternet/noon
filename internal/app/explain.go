package app

import (
	"cmp"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/service"
	"github.com/brettinternet/noon/internal/store"
)

const globalConcurrencyLimit = 4

// Blocker describes a single eligibility gate or warning with a stable code.
type Blocker struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Command string `json:"command,omitempty"`
}

// ModeExplanation describes foreground execution eligibility (`noon run NAME`).
type ModeExplanation struct {
	Eligible bool      `json:"eligible"`
	Summary  string    `json:"summary"`
	Blockers []Blocker `json:"blockers"`
}

// QueueExplanation describes due-now queue eligibility (`noon run NAME --detach`).
type QueueExplanation struct {
	Eligible      bool       `json:"eligible"`
	Summary       string     `json:"summary"`
	Requests      string     `json:"requests"`
	QueuedCount   int        `json:"queued_count"`
	QueueLimit    int        `json:"queue_limit,omitempty"`
	CoalesceRunID *int64     `json:"coalesce_run_id,omitempty"`
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`
	Blockers      []Blocker  `json:"blockers"`
	Warnings      []Blocker  `json:"warnings,omitempty"`
}

// DispatchExplanation describes background scheduler dispatch eligibility right now.
type DispatchExplanation struct {
	Eligible          bool                     `json:"eligible"`
	Summary           string                   `json:"summary"`
	HasSchedule       bool                     `json:"has_schedule"`
	NoSchedule        bool                     `json:"no_schedule,omitempty"`
	NextAt            *time.Time               `json:"next_at,omitempty"`
	PauseStartsAt     *time.Time               `json:"pause_starts_at,omitempty"`
	PauseEndsAt       *time.Time               `json:"pause_ends_at,omitempty"`
	TemporarySchedule *store.TemporarySchedule `json:"temporary_schedule,omitempty"`
	GlobalRunning     int                      `json:"global_running"`
	GlobalLimit       int                      `json:"global_limit"`
	ProjectRunning    int                      `json:"project_running"`
	Blockers          []Blocker                `json:"blockers"`
}

// JobExplanation is the versioned, read-only eligibility report for one job.
type JobExplanation struct {
	SchemaVersion int                 `json:"schema_version"`
	Project       DashboardProject    `json:"project"`
	Scheduler     SchedulerView       `json:"scheduler"`
	Job           Job                 `json:"job"`
	Foreground    ModeExplanation     `json:"foreground"`
	Queue         QueueExplanation    `json:"queue"`
	Dispatch      DispatchExplanation `json:"dispatch"`
	Next          string              `json:"next,omitempty"`
}

var blockerRank = map[string]int{
	"config_error":            1,
	"unsupported_platform":    2,
	"not_enabled":             3,
	"needs_approval":          4,
	"disabled":                5,
	"ended":                   6,
	"one_time":                7,
	"paused":                  8,
	"scheduler_offline":       9,
	"orphaned_run":            10,
	"queue_full":              11,
	"cooldown_active":         12,
	"merge_coalesced":         13,
	"job_running":             14,
	"project_busy":            15,
	"global_concurrency_full": 16,
}

func sortBlockers(blockers []Blocker) []Blocker {
	if blockers == nil {
		return []Blocker{}
	}
	slices.SortStableFunc(blockers, func(a, b Blocker) int {
		ra, rb := blockerRank[a.Code], blockerRank[b.Code]
		if ra == 0 {
			ra = 999
		}
		if rb == 0 {
			rb = 999
		}
		if c := cmp.Compare(ra, rb); c != 0 {
			return c
		}
		return cmp.Compare(a.Code, b.Code)
	})
	return blockers
}

// ExplainJob inspects one job's eligibility across foreground execution,
// queueing a due-now request, and background scheduler dispatch without
// mutating state or executing work.
func ExplainJob(input config.Input, name string, now time.Time) (JobExplanation, error) {
	cfg, err := LoadJobs(input, now)
	if err != nil {
		return JobExplanation{}, ConfigError(err)
	}
	cfgJob, ok := cfg.Jobs[name]
	if !ok {
		return JobExplanation{}, MissingJobError(name, "status", cfg.Jobs)
	}
	view, err := inspectConfig(cfg, now)
	if err != nil {
		return JobExplanation{}, ConfigError(err)
	}
	view, err = WithApprovals(view)
	if err != nil {
		return JobExplanation{}, StateError(err)
	}
	view, err = WithLastRuns(view, view.StateDir)
	if err != nil {
		return JobExplanation{}, StateError(err)
	}
	view, err = WithScheduler(view, now)
	if err != nil {
		return JobExplanation{}, StateError(err)
	}

	idx := slices.IndexFunc(view.Jobs, func(j Job) bool { return j.Name == name })
	if idx < 0 {
		return JobExplanation{}, MissingJobError(name, "status", cfg.Jobs)
	}
	jobView := view.Jobs[idx]

	loc, err := time.LoadLocation(view.Project.Timezone)
	if err != nil {
		loc = time.UTC
	}

	projectName := filepath.Base(view.Project.Path)
	if config.IsUserProject(view.Project.Path, input.UserConfigDir) {
		projectName = "user"
	}

	schedulerView := SchedulerView{State: view.Project.Scheduler}
	var (
		approvedDigest string
		hadApproval    bool
		activeRuns     []Run
		globalRunning  int
		cooldownRunID  int64
		cooldownUntil  time.Time
		cooldownActive bool
	)

	state, openErr := store.OpenExisting(view.StateDir)
	if openErr != nil && !errors.Is(openErr, store.ErrNoDatabase) {
		return JobExplanation{}, StateError(openErr)
	}
	if openErr == nil {
		defer state.Close()
		record, exists, err := state.SchedulerInfo()
		if err != nil {
			return JobExplanation{}, StateError(err)
		}
		if exists {
			schedulerView.PID = record.PID
			schedulerView.Version = record.Version
			schedulerView.Commit = record.Commit
			if at, err := time.Parse(store.TimestampLayout, record.HeartbeatAt); err == nil {
				schedulerView.HeartbeatAt = &at
			}
		}
		approval, err := state.ApprovalForProject(view.Project.Path)
		if err != nil {
			return JobExplanation{}, StateError(err)
		}
		approvedDigest, hadApproval = approval.Approvals[name]

		storedActive, err := state.ActiveRunsForProject(view.Project.Path)
		if err != nil {
			return JobExplanation{}, StateError(err)
		}
		activeRuns, err = mapRuns(state, storedActive)
		if err != nil {
			return JobExplanation{}, StateError(err)
		}
		globalRunning, err = state.RunningRunCount()
		if err != nil {
			return JobExplanation{}, StateError(err)
		}
		cooldownRunID, cooldownUntil, cooldownActive, err = state.ActiveCooldownRun(view.Project.Path, name, cfgJob.Cooldown, now)
		if err != nil {
			return JobExplanation{}, StateError(err)
		}
	}

	schedulerCommand := "noon service install"
	if options, err := service.CurrentConfig(view.StateDir); err == nil {
		installed, installErr := false, error(nil)
		_, installed, installErr = service.IsInstalled(options)
		if installed || service.IsUnsupported(installErr) {
			schedulerCommand = "noon serve"
		}
	}

	var (
		sameJobOrphan       *Run
		sameJobRunning      *Run
		otherProjectOrphans []Run
		otherProjectRunning []Run
		projectRunningCount int
		jobQueuedCount      int
		dueQueuedRun        *Run
		waitingExclusiveRun *Run
	)
	nowStamp := store.FormatTime(now)
	for i := range activeRuns {
		run := activeRuns[i]
		switch run.Status {
		case "running":
			projectRunningCount++
			if run.Job == name {
				if run.Orphaned {
					if sameJobOrphan == nil {
						r := run
						sameJobOrphan = &r
					}
				} else if sameJobRunning == nil {
					r := run
					sameJobRunning = &r
				}
				continue
			}
			otherCfg, known := cfg.Jobs[run.Job]
			otherParallel := known && otherCfg.Parallel
			// An exclusive job conflicts with any running job in the project;
			// a parallel job conflicts only with an exclusive (or unknown) running job.
			if !cfgJob.Parallel || !otherParallel {
				if run.Orphaned {
					otherProjectOrphans = append(otherProjectOrphans, run)
				} else {
					otherProjectRunning = append(otherProjectRunning, run)
				}
			}
		case "queued":
			if run.Job == name {
				jobQueuedCount++
				if dueQueuedRun == nil && run.DueAt != nil && *run.DueAt <= nowStamp {
					r := run
					dueQueuedRun = &r
				}
			} else if cfgJob.Parallel && waitingExclusiveRun == nil && run.DueAt != nil && *run.DueAt <= nowStamp {
				otherCfg, known := cfg.Jobs[run.Job]
				if !known || !otherCfg.Parallel {
					r := run
					waitingExclusiveRun = &r
				}
			}
		}
	}

	platformBlocker := func() Blocker {
		msg := fmt.Sprintf("job %q does not support the current platform (%s/%s)", name, cfg.Platform.OS, cfg.Platform.Arch)
		if hint := cfgJob.PlatformHint(cfg.Platform); hint != "" {
			msg += ": " + hint
		}
		return Blocker{Code: "unsupported_platform", Message: msg}
	}
	disabledBlocker := func() Blocker {
		return Blocker{
			Code:    "disabled",
			Message: fmt.Sprintf("job %q is disabled in %s", name, jobView.Source),
		}
	}
	approvalBlocker := func() Blocker {
		msg := fmt.Sprintf("shared job %q has not been approved for background runs", name)
		if hadApproval && approvedDigest != "" && approvedDigest != jobView.Digest {
			msg = fmt.Sprintf("shared job %q definition digest differs from the approved digest; re-approve to allow background runs", name)
		}
		return Blocker{Code: "needs_approval", Message: msg, Command: "noon enable"}
	}
	endedBlocker := func() Blocker {
		msg := fmt.Sprintf("job %q has ended", name)
		if jobView.Temporary != nil && jobView.Temporary.EndedAt != nil {
			msg = fmt.Sprintf("job %q ended at %s", name, jobView.Temporary.EndedAt.In(loc).Format(time.RFC3339))
		} else if jobView.Until != nil {
			msg = fmt.Sprintf("job %q ended at %s", name, jobView.Until.In(loc).Format(time.RFC3339))
		}
		cmd := ""
		if jobView.Once != nil {
			cmd = fmt.Sprintf("noon add %s --once", name)
		} else if jobView.Temporary != nil {
			cmd = fmt.Sprintf("noon add %s --temporary", name)
		}
		return Blocker{Code: "ended", Message: msg, Command: cmd}
	}
	pausedMessage := func(forQueue bool) string {
		base := fmt.Sprintf("job %q is paused", name)
		if jobView.PauseEndsAt != nil {
			base = fmt.Sprintf("job %q is paused until %s", name, jobView.PauseEndsAt.In(loc).Format(time.RFC3339))
		}
		if forQueue {
			return base + " (queued runs are accepted unless unpaused is required, but will not dispatch while paused)"
		}
		return base
	}

	// 1. Foreground mode (`noon run NAME`):
	// Requires only platform support, enabled job, and no active same-job running lock.
	// Does NOT require project enablement, approval, scheduler, or unpaused state.
	var fgBlockers []Blocker
	if !jobView.PlatformSupported {
		fgBlockers = append(fgBlockers, platformBlocker())
	}
	if !jobView.Enabled {
		fgBlockers = append(fgBlockers, disabledBlocker())
	}
	if sameJobOrphan != nil {
		fgBlockers = append(fgBlockers, Blocker{
			Code:    "orphaned_run",
			Message: fmt.Sprintf("orphaned run #%d holds the running lock for job %q", sameJobOrphan.ID, name),
			Command: fmt.Sprintf("noon cancel %d", sameJobOrphan.ID),
		})
	} else if sameJobRunning != nil {
		fgBlockers = append(fgBlockers, Blocker{
			Code:    "job_running",
			Message: fmt.Sprintf("job %q is already running as run #%d", name, sameJobRunning.ID),
			Command: fmt.Sprintf("noon logs %d --follow", sameJobRunning.ID),
		})
	}
	fgBlockers = sortBlockers(fgBlockers)
	fgEligible := len(fgBlockers) == 0
	fgSummary := fmt.Sprintf("Eligible for foreground execution (`noon run %s`); foreground runs do not require project enablement, approval, a running scheduler, or unpaused state.", name)
	if !fgEligible {
		fgSummary = fmt.Sprintf("Blocked from foreground execution: %s.", fgBlockers[0].Message)
	}
	foreground := ModeExplanation{
		Eligible: fgEligible,
		Summary:  fgSummary,
		Blockers: fgBlockers,
	}

	// 2. Queue mode (`noon run NAME --detach`):
	requestsMode := cfgJob.Requests
	if requestsMode == "" {
		requestsMode = "merge"
	}
	var queueBlockers, queueWarnings []Blocker
	if !jobView.PlatformSupported {
		queueBlockers = append(queueBlockers, platformBlocker())
	}
	if !view.Project.Enabled {
		queueBlockers = append(queueBlockers, Blocker{
			Code:    "not_enabled",
			Message: "project is not enabled for background runs",
			Command: "noon enable",
		})
	}
	if jobView.Shared && jobView.Approval == "needs_approval" {
		queueBlockers = append(queueBlockers, approvalBlocker())
	}
	if !jobView.Enabled {
		queueBlockers = append(queueBlockers, disabledBlocker())
	}
	if jobView.Ended {
		queueBlockers = append(queueBlockers, endedBlocker())
	} else if jobView.Once != nil {
		queueBlockers = append(queueBlockers, Blocker{
			Code:    "one_time",
			Message: fmt.Sprintf("one-time job %q already has its single run", name),
		})
	}
	if requestsMode == "each" && jobQueuedCount >= store.MaxQueuedRequestsPerJob {
		queueBlockers = append(queueBlockers, Blocker{
			Code:    "queue_full",
			Message: fmt.Sprintf("job %q queue is full (%d/%d queued runs)", name, jobQueuedCount, store.MaxQueuedRequestsPerJob),
			Command: fmt.Sprintf("noon cancel %s", name),
		})
	}
	var cooldownUntilLocal *time.Time
	if cooldownActive {
		untilLocal := cooldownUntil.In(loc)
		cooldownUntilLocal = &untilLocal
		queueBlockers = append(queueBlockers, Blocker{
			Code:    "cooldown_active",
			Message: fmt.Sprintf("cooldown active from run #%d until %s; a due-now request will not create a new run", cooldownRunID, untilLocal.Format(time.RFC3339)),
		})
	}
	var coalesceRunID *int64
	if !cooldownActive && jobView.Once == nil && requestsMode != "each" && dueQueuedRun != nil {
		id := dueQueuedRun.ID
		coalesceRunID = &id
		queueBlockers = append(queueBlockers, Blocker{
			Code:    "merge_coalesced",
			Message: fmt.Sprintf("requests=merge: due-now request would coalesce into queued run #%d instead of creating a new run", dueQueuedRun.ID),
		})
	}
	if jobView.Paused {
		queueWarnings = append(queueWarnings, Blocker{
			Code:    "paused",
			Message: pausedMessage(true),
			Command: fmt.Sprintf("noon resume %s", name),
		})
	}
	if view.Project.Scheduler != "running" {
		queueWarnings = append(queueWarnings, Blocker{
			Code:    "scheduler_offline",
			Message: "scheduler is offline; queued runs are accepted and will wait until the scheduler starts",
			Command: schedulerCommand,
		})
	}
	queueBlockers = sortBlockers(queueBlockers)
	queueWarnings = sortBlockers(queueWarnings)
	queueEligible := len(queueBlockers) == 0
	queueSummary := fmt.Sprintf("Eligible to queue a new run (`noon run %s --detach`, requests=%s).", name, requestsMode)
	if queueEligible && len(queueWarnings) > 0 {
		queueSummary = fmt.Sprintf("Eligible to queue a new run (`noon run %s --detach`, requests=%s), but %s.", name, requestsMode, queueWarnings[0].Message)
	} else if !queueEligible {
		queueSummary = fmt.Sprintf("Cannot enqueue a new run right now: %s.", queueBlockers[0].Message)
	}
	queueLimit := 0
	if requestsMode == "each" {
		queueLimit = store.MaxQueuedRequestsPerJob
	}
	queue := QueueExplanation{
		Eligible:      queueEligible,
		Summary:       queueSummary,
		Requests:      requestsMode,
		QueuedCount:   jobQueuedCount,
		QueueLimit:    queueLimit,
		CoalesceRunID: coalesceRunID,
		CooldownUntil: cooldownUntilLocal,
		Blockers:      queueBlockers,
		Warnings:      queueWarnings,
	}

	// 3. Dispatch mode (scheduler background execution right now):
	var dispatchBlockers []Blocker
	if view.Project.ConfigError != "" {
		dispatchBlockers = append(dispatchBlockers, Blocker{
			Code:    "config_error",
			Message: "scheduler recorded a project config error: " + view.Project.ConfigError,
			Command: "noon config check",
		})
	}
	if !jobView.PlatformSupported {
		dispatchBlockers = append(dispatchBlockers, platformBlocker())
	}
	if !view.Project.Enabled {
		dispatchBlockers = append(dispatchBlockers, Blocker{
			Code:    "not_enabled",
			Message: "project is not enabled for background runs",
			Command: "noon enable",
		})
	}
	if jobView.Shared && jobView.Approval == "needs_approval" {
		dispatchBlockers = append(dispatchBlockers, approvalBlocker())
	}
	if !jobView.Enabled {
		dispatchBlockers = append(dispatchBlockers, disabledBlocker())
	}
	if jobView.Ended {
		dispatchBlockers = append(dispatchBlockers, endedBlocker())
	}
	if jobView.Paused {
		dispatchBlockers = append(dispatchBlockers, Blocker{
			Code:    "paused",
			Message: pausedMessage(false),
			Command: fmt.Sprintf("noon resume %s", name),
		})
	}
	if view.Project.Scheduler != "running" {
		dispatchBlockers = append(dispatchBlockers, Blocker{
			Code:    "scheduler_offline",
			Message: "scheduler is offline; background runs cannot dispatch until it starts",
			Command: schedulerCommand,
		})
	}
	if sameJobOrphan != nil {
		dispatchBlockers = append(dispatchBlockers, Blocker{
			Code:    "orphaned_run",
			Message: fmt.Sprintf("orphaned run #%d for job %q blocks background dispatch", sameJobOrphan.ID, name),
			Command: fmt.Sprintf("noon cancel %d", sameJobOrphan.ID),
		})
	} else if len(otherProjectOrphans) > 0 {
		first := otherProjectOrphans[0]
		dispatchBlockers = append(dispatchBlockers, Blocker{
			Code:    "orphaned_run",
			Message: fmt.Sprintf("orphaned run #%d (%s) blocks background runs in this project", first.ID, first.Job),
			Command: fmt.Sprintf("noon cancel %d", first.ID),
		})
	}
	if sameJobOrphan == nil && sameJobRunning != nil {
		dispatchBlockers = append(dispatchBlockers, Blocker{
			Code:    "job_running",
			Message: fmt.Sprintf("job %q is already running as run #%d", name, sameJobRunning.ID),
			Command: fmt.Sprintf("noon logs %d --follow", sameJobRunning.ID),
		})
	}
	if len(otherProjectRunning) > 0 {
		parts := make([]string, 0, len(otherProjectRunning))
		for _, r := range otherProjectRunning {
			parts = append(parts, fmt.Sprintf("#%d (%s)", r.ID, r.Job))
		}
		reason := "exclusive job requires an idle project"
		if cfgJob.Parallel {
			reason = "an exclusive job is running in this project"
		}
		dispatchBlockers = append(dispatchBlockers, Blocker{
			Code:    "project_busy",
			Message: fmt.Sprintf("project is busy with %s (%s)", strings.Join(parts, ", "), reason),
		})
	} else if cfgJob.Parallel && projectRunningCount > 0 && waitingExclusiveRun != nil {
		dispatchBlockers = append(dispatchBlockers, Blocker{
			Code:    "project_busy",
			Message: fmt.Sprintf("waiting exclusive run #%d (%s) holds the project dispatch barrier", waitingExclusiveRun.ID, waitingExclusiveRun.Job),
		})
	}
	if globalRunning >= globalConcurrencyLimit {
		dispatchBlockers = append(dispatchBlockers, Blocker{
			Code:    "global_concurrency_full",
			Message: fmt.Sprintf("global concurrency limit reached (%d/%d running across all projects)", globalRunning, globalConcurrencyLimit),
		})
	}
	dispatchBlockers = sortBlockers(dispatchBlockers)
	dispatchEligible := len(dispatchBlockers) == 0
	hasSchedule := jobView.Schedule != nil || jobView.TemporarySchedule != nil
	dispatchSummary := "Scheduler can dispatch this job right now."
	if dispatchEligible && jobView.Once != nil {
		scheduledAt := jobView.Once.At.In(loc)
		if scheduledAt.After(now) {
			dispatchSummary = fmt.Sprintf("One-time run #%d is scheduled for %s.", jobView.Once.RunID, scheduledAt.Format("2006-01-02 15:04"))
		} else {
			dispatchSummary = fmt.Sprintf("One-time run #%d is due and ready for scheduler dispatch.", jobView.Once.RunID)
		}
	} else if dispatchEligible && !hasSchedule {
		dispatchSummary = "Scheduler can dispatch queued runs of this job right now (no recurring schedule configured)."
	} else if !dispatchEligible {
		dispatchSummary = fmt.Sprintf("Blocked from background dispatch: %s.", dispatchBlockers[0].Message)
	}
	dispatch := DispatchExplanation{
		Eligible:          dispatchEligible,
		Summary:           dispatchSummary,
		HasSchedule:       hasSchedule,
		NoSchedule:        !hasSchedule,
		NextAt:            jobView.NextAt,
		PauseStartsAt:     jobView.PauseStartsAt,
		PauseEndsAt:       jobView.PauseEndsAt,
		TemporarySchedule: jobView.TemporarySchedule,
		GlobalRunning:     globalRunning,
		GlobalLimit:       globalConcurrencyLimit,
		ProjectRunning:    projectRunningCount,
		Blockers:          dispatchBlockers,
	}

	nextAction := ""
	for _, list := range [][]Blocker{dispatch.Blockers, queue.Blockers, foreground.Blockers} {
		for _, b := range list {
			if b.Command != "" {
				nextAction = b.Command
				break
			}
		}
		if nextAction != "" {
			break
		}
	}
	if nextAction == "" && foreground.Eligible && jobView.Once == nil {
		nextAction = "noon run " + name
	}

	return JobExplanation{
		SchemaVersion: 1,
		Project: DashboardProject{
			Path:        view.Project.Path,
			Name:        projectName,
			Timezone:    view.Project.Timezone,
			Enabled:     view.Project.Enabled,
			ConfigError: view.Project.ConfigError,
		},
		Scheduler:  schedulerView,
		Job:        jobView,
		Foreground: foreground,
		Queue:      queue,
		Dispatch:   dispatch,
		Next:       nextAction,
	}, nil
}
