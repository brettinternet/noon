package app

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/service"
	"github.com/brettinternet/noon/internal/store"
)

type DashboardProject struct {
	Path        string `json:"path"`
	Name        string `json:"name"`
	Timezone    string `json:"timezone"`
	Enabled     bool   `json:"enabled"`
	ConfigError string `json:"config_error"`
}
type SchedulerView struct {
	State            string     `json:"state"`
	PID              int        `json:"pid"`
	Version          string     `json:"version"`
	Commit           string     `json:"commit"`
	HeartbeatAt      *time.Time `json:"heartbeat_at"`
	DrainRequestedAt *time.Time `json:"drain_requested_at,omitempty"`
}
type DashboardService struct {
	Installed bool `json:"installed"`
}
type Notice struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
type DashboardView struct {
	SchemaVersion int              `json:"schema_version"`
	Project       DashboardProject `json:"project"`
	Scheduler     SchedulerView    `json:"scheduler"`
	Service       DashboardService `json:"service"`
	Jobs          []Job            `json:"jobs"`
	Queued        []Run            `json:"queued"`
	Notices       []Notice         `json:"notices"`
	Next          string           `json:"next"`
}

type serviceStatus struct {
	known       bool
	installed   bool
	unsupported bool
}

func openExistingOptional(stateDir string) (*store.Store, error) {
	state, err := store.OpenExisting(stateDir)
	if errors.Is(err, store.ErrNoDatabase) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return state, nil
}

func resolveServiceStatus(stateDir string) (serviceStatus, error) {
	options, err := service.CurrentConfig(stateDir)
	if err != nil {
		return serviceStatus{}, err
	}
	_, installed, err := service.IsInstalled(options)
	if err != nil {
		if service.IsUnsupported(err) {
			return serviceStatus{known: true, unsupported: true}, nil
		}
		return serviceStatus{}, err
	}
	return serviceStatus{known: true, installed: installed}, nil
}

func inspectWithStore(state *store.Store, input config.Input, now time.Time) (Inspection, error) {
	cfg, err := config.Load(input)
	if err != nil {
		return Inspection{}, err
	}
	if state != nil {
		values, err := state.TemporaryJobs(cfg.Project, now)
		if err != nil {
			return Inspection{}, err
		}
		if err := MergeTemporaryRows(&cfg, values, now, true); err != nil {
			return Inspection{}, err
		}
	}
	return inspectConfig(cfg, now)
}

func inspectionFallback(input config.Input, message string) (Inspection, error) {
	input.Timezone = nil
	cfg, err := config.LoadForDisable(input)
	if err != nil {
		return Inspection{}, err
	}
	return Inspection{Project: Project{Path: cfg.Project, Timezone: cfg.Timezone, Scheduler: "offline", ConfigError: message}, StateDir: cfg.StateDir, Jobs: []Job{}}, nil
}

// inspectionForDiagnostics preserves a config failure while resolving enough
// context to inspect existing state. It never uses invalid jobs for execution.
func inspectionForDiagnostics(input config.Input, now time.Time) (Inspection, error) {
	view, err := Inspect(input, now)
	if err == nil {
		return view, nil
	}
	return inspectionFallback(input, err.Error())
}

// inspectionForDiagnosticsWithStore preserves a config failure while resolving
// enough context to inspect existing state using an already-open store.
func inspectionForDiagnosticsWithStore(state *store.Store, input config.Input, now time.Time) (Inspection, error) {
	view, err := inspectWithStore(state, input, now)
	if err == nil {
		return view, nil
	}
	return inspectionFallback(input, err.Error())
}

// DashboardConfigError identifies configuration failures that prevent even
// resolving the dashboard's project/state context.
type DashboardConfigError struct{ Err error }

func (e *DashboardConfigError) Error() string { return e.Err.Error() }
func (e *DashboardConfigError) Unwrap() error { return e.Err }

// Dashboard builds the complete read-only project dashboard for all adapters.
func Dashboard(input config.Input, now time.Time, build ...config.BuildOpts) (DashboardView, error) {
	var buildOpts config.BuildOpts
	if len(build) > 0 {
		buildOpts = build[0]
	}
	cfg, loadErr := config.Load(input)
	var view Inspection
	var stateDir string
	if loadErr != nil {
		fallback, err := inspectionFallback(input, loadErr.Error())
		if err != nil {
			return DashboardView{}, &DashboardConfigError{Err: err}
		}
		view = fallback
		stateDir = fallback.StateDir
	} else {
		stateDir = cfg.StateDir
	}
	state, err := openExistingOptional(stateDir)
	if err != nil {
		return DashboardView{}, err
	}
	if state != nil {
		defer state.Close()
	}
	if loadErr == nil {
		var inspectErr error
		if state != nil {
			if values, err := state.TemporaryJobs(cfg.Project, now); err != nil {
				inspectErr = err
			} else {
				inspectErr = MergeTemporaryRows(&cfg, values, now, true)
			}
		}
		if inspectErr == nil {
			view, inspectErr = inspectConfig(cfg, now)
		}
		if inspectErr != nil {
			fallback, err := inspectionFallback(input, inspectErr.Error())
			if err != nil {
				return DashboardView{}, &DashboardConfigError{Err: err}
			}
			view = fallback
		}
	}
	return buildDashboard(state, view, input.UserConfigDir, now, serviceStatus{}, buildOpts)
}

func dashboardWithStore(state *store.Store, input config.Input, now time.Time, svc serviceStatus) (DashboardView, error) {
	view, err := inspectionForDiagnosticsWithStore(state, input, now)
	if err != nil {
		return DashboardView{}, &DashboardConfigError{Err: err}
	}
	return buildDashboard(state, view, input.UserConfigDir, now, svc, config.BuildOpts{})
}

func buildDashboard(state *store.Store, view Inspection, userConfigDir string, now time.Time, svc serviceStatus, build config.BuildOpts) (DashboardView, error) {
	configError := view.Project.ConfigError
	var err error
	view, err = withApprovals(state, view)
	if err != nil {
		return DashboardView{}, err
	}
	view, err = withLastRuns(state, view)
	if err != nil {
		return DashboardView{}, err
	}
	view, err = withScheduler(state, view, now)
	if err != nil {
		return DashboardView{}, err
	}
	if configError != "" {
		view.Project.ConfigError = configError
	}
	projectName := filepath.Base(view.Project.Path)
	if config.IsUserProject(view.Project.Path, userConfigDir) {
		projectName = "user"
	}
	result := DashboardView{
		SchemaVersion: 1,
		Project:       DashboardProject{Path: view.Project.Path, Name: projectName, Timezone: view.Project.Timezone, Enabled: view.Project.Enabled, ConfigError: view.Project.ConfigError},
		Scheduler:     SchedulerView{State: view.Project.Scheduler}, Jobs: view.Jobs, Notices: []Notice{},
	}
	result.Queued, err = queuedRuns(state, view.Project.Path)
	if err != nil {
		return DashboardView{}, err
	}
	active, err := activeRuns(state, view.Project.Path)
	if err != nil {
		return DashboardView{}, err
	}
	var orphanedRuns []Run
	for _, run := range active {
		if run.Status == "running" && run.Orphaned {
			orphanedRuns = append(orphanedRuns, run)
		}
	}
	sort.Slice(orphanedRuns, func(i, j int) bool { return orphanedRuns[i].ID < orphanedRuns[j].ID })
	var schedulerRecord store.SchedulerRecord
	var hasSchedulerRecord bool
	if state != nil {
		record, exists, err := state.SchedulerInfo()
		if err != nil {
			return DashboardView{}, err
		}
		if exists {
			schedulerRecord = record
			hasSchedulerRecord = true
			result.Scheduler.PID = record.PID
			result.Scheduler.Version = record.Version
			result.Scheduler.Commit = record.Commit
			if at, err := time.Parse(store.TimestampLayout, record.HeartbeatAt); err == nil {
				result.Scheduler.HeartbeatAt = &at
			}
			if record.DrainRequestedAt != "" && result.Scheduler.State == "running" {
				result.Scheduler.State = "draining"
				if at, err := time.Parse(store.TimestampLayout, record.DrainRequestedAt); err == nil {
					result.Scheduler.DrainRequestedAt = &at
				}
			}
		}
	}
	if !svc.known {
		svc, err = resolveServiceStatus(view.StateDir)
		if err != nil {
			return DashboardView{}, err
		}
	}
	result.Service.Installed = svc.installed
	scheduled, pending := false, 0
	for _, job := range result.Jobs {
		if job.Schedule != nil {
			scheduled = true
		}
		if job.Enabled && job.Approval == "needs_approval" {
			pending++
		}
	}
	add := func(code, message string) { result.Notices = append(result.Notices, Notice{code, message}) }
	if result.Project.ConfigError != "" {
		add("config_error", "Config error: "+result.Project.ConfigError)
	}
	if !result.Project.Enabled && scheduled {
		add("not_enabled", "Not enabled for background runs.")
	}
	if result.Project.Enabled && pending > 0 {
		add("needs_approval", fmt.Sprintf("%d shared jobs need approval.", pending))
	}
	if result.Project.Enabled && result.Scheduler.State == "offline" {
		add("scheduler_offline", "Scheduler offline; background work will wait.")
	}
	if result.Scheduler.State == "draining" {
		add("scheduler_draining", "Scheduler draining; waiting for active runs to finish before stopping.")
	}
	schedulerMismatch := false
	if hasSchedulerRecord && (result.Scheduler.State == "running" || result.Scheduler.State == "draining") {
		if message := schedulerVersionMismatchMessage(schedulerRecord, build); message != "" {
			schedulerMismatch = true
			add("scheduler_version_mismatch", message)
		}
	}
	if len(orphanedRuns) > 0 {
		runs := make([]string, 0, len(orphanedRuns))
		for _, run := range orphanedRuns {
			runs = append(runs, fmt.Sprintf("#%d %s (noon cancel %d)", run.ID, run.Job, run.ID))
		}
		add("orphaned", fmt.Sprintf("Orphaned runs %s block background runs in this project.", strings.Join(runs, ", ")))
	}
	var failing []Job
	for _, job := range result.Jobs {
		if job.Failing() {
			failing = append(failing, job)
		}
	}
	var temporary, temporaryJobs []string
	location, _ := time.LoadLocation(result.Project.Timezone)
	if location == nil {
		location = time.UTC
	}
	switch {
	case len(failing) == 1:
		job := failing[0]
		if job.ConsecutiveFailures == 0 && job.Incomplete != "" {
			when := ""
			if job.incompleteAt != nil {
				when = " " + job.incompleteAt.In(location).Format("Mon 15:04")
			}
			add("failing", fmt.Sprintf("%s did not run: run %d %s%s.", job.Name, job.incompleteRunID, job.Incomplete, when))
		} else {
			runs := "runs"
			if job.ConsecutiveFailures == 1 {
				runs = "run"
			}
			since := ""
			if job.FailingSince != nil {
				since = " since " + job.FailingSince.In(location).Format("Mon 15:04")
			}
			add("failing", fmt.Sprintf("%s failing: %d %s%s.", job.Name, job.ConsecutiveFailures, runs, since))
		}
	case len(failing) > 0:
		names := make([]string, 0, len(failing))
		for _, job := range failing {
			names = append(names, job.Name)
		}
		add("failing", fmt.Sprintf("%d jobs failing: %s.", len(failing), strings.Join(names, ", ")))
	}
	for _, job := range result.Jobs {
		if job.Temporary != nil && !job.Ended && job.Until != nil {
			temporaryJobs = append(temporaryJobs, fmt.Sprintf("%s until %s (%s)", job.Name, job.Until.In(location).Format("Mon 15:04"), job.Temporary.RequestedBy))
		}
		if value := job.TemporarySchedule; value != nil {
			temporary = append(temporary, fmt.Sprintf("%s until %s (%s)", job.Name, value.Until.In(location).Format("Mon 15:04"), value.RequestedBy))
		}
	}
	if len(temporaryJobs) > 0 {
		noun := "temporary jobs"
		if len(temporaryJobs) == 1 {
			noun = "temporary job"
		}
		add("temporary_job", fmt.Sprintf("%d %s: %s", len(temporaryJobs), noun, strings.Join(temporaryJobs, ", ")))
	}
	if len(temporary) > 0 {
		noun := "temporary schedules"
		if len(temporary) == 1 {
			noun = "temporary schedule"
		}
		add("temporary_schedule", fmt.Sprintf("%d %s: %s", len(temporary), noun, strings.Join(temporary, ", ")))
	}
	if len(result.Queued) > 0 {
		jobs := make([]string, 0, len(result.Queued))
		for _, run := range result.Queued {
			jobs = append(jobs, run.Job+" due "+RelativeTime(run.ScheduledAt, now))
		}
		add("queued", fmt.Sprintf("%d queued: %s", len(jobs), strings.Join(jobs, ", ")))
	}
	switch {
	case result.Project.ConfigError != "":
		result.Next = "noon config check"
	case !result.Project.Enabled && scheduled || result.Project.Enabled && pending > 0:
		result.Next = "noon enable"
	case result.Project.Enabled && result.Scheduler.State == "offline":
		result.Next = "noon service install"
		if result.Service.Installed || svc.unsupported {
			result.Next = "noon serve"
		}
	case schedulerMismatch:
		result.Next = "noon service install"
	case len(orphanedRuns) > 0:
		result.Next = fmt.Sprintf("noon cancel %d", orphanedRuns[0].ID)
	case len(failing) > 0:
		if failing[0].ConsecutiveFailures == 0 && failing[0].Incomplete != "" {
			result.Next = "noon history " + failing[0].Name
		} else {
			result.Next = "noon logs " + failing[0].Name + " -s failed"
		}
	default:
		result.Next = "noon add"
		for _, job := range result.Jobs {
			if job.Enabled && job.PlatformSupported && !job.Paused {
				result.Next = "noon run " + job.Name
				break
			}
		}
	}
	return result, nil
}
