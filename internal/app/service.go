package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/brettinternet/noon/internal/config"
	process "github.com/brettinternet/noon/internal/runner"
	"github.com/brettinternet/noon/internal/service"
	"github.com/brettinternet/noon/internal/store"
)

type ServiceView struct {
	Installed               bool       `json:"installed"`
	UnitPath                string     `json:"unit_path"`
	ManagerState            string     `json:"manager_state"`
	SchedulerState          string     `json:"scheduler_state"`
	SchedulerHeartbeat      *time.Time `json:"scheduler_heartbeat,omitempty"`
	SchedulerDrainRequested *time.Time `json:"scheduler_drain_requested,omitempty"`
	Drift                   bool       `json:"drift"`
	SchedulerVersion        string     `json:"scheduler_version"`
	SchedulerCommit         string     `json:"scheduler_commit"`
}

const (
	DefaultDrainTimeout      = 10 * time.Minute
	defaultDrainPollInterval = 50 * time.Millisecond
)

type RestartOptions struct {
	Drain        bool
	DrainTimeout time.Duration
	PollInterval time.Duration
}

type RestartResult struct {
	UnitPath  string `json:"unit_path"`
	Restarted bool   `json:"restarted"`
	Drained   bool   `json:"drained,omitempty"`
}

type DrainTimeoutError struct {
	Timeout    time.Duration
	ActiveRuns int
}

func (e *DrainTimeoutError) Error() string {
	noun := "runs"
	if e.ActiveRuns == 1 {
		noun = "run"
	}
	return fmt.Sprintf("drain timed out after %s with %d active %s still running; drain was cleared", e.Timeout, e.ActiveRuns, noun)
}

func InstallService(ctx context.Context, options service.Config, runner service.Runner, build config.BuildOpts, now time.Time) (service.InstallResult, error) {
	// Read before install: a stopped service starting up must not be restarted again.
	record, exists, err := schedulerRecord(options.StateDir)
	if err != nil {
		return service.InstallResult{}, err
	}
	result, err := service.Install(ctx, options, runner)
	if err != nil || result.Changed {
		return result, err
	}
	if !exists || !schedulerLive(record, now) {
		// Install may have just started the current build; an older one may also be hung.
		result.Warning = "No live scheduler was found before install; if an older build is still running, use noon service restart."
		return result, nil
	}
	mismatch, known := compareSchedulerBuild(record, build)
	if !mismatch {
		if !known {
			result.Warning = "Scheduler build metadata is unknown; use noon service restart explicitly after an upgrade."
		}
		return result, nil
	}
	unit, err := service.CurrentUnit(options)
	if err != nil {
		return result, err
	}
	pid, err := service.RunningPID(ctx, unit, runner)
	if err != nil {
		return result, err
	}
	if pid <= 0 || pid != record.PID {
		result.Warning = "Scheduler is not identified as service-owned; restart its supervisor explicitly after an upgrade."
		return result, nil
	}
	// Check identity again after the manager lookup to reject exited/reused PIDs.
	if !schedulerLive(record, now) {
		return result, nil
	}
	if err := service.Restart(ctx, unit, runner); err != nil {
		return result, err
	}
	result.Restarted = true
	return result, nil
}

func schedulerRecord(stateDir string) (store.SchedulerRecord, bool, error) {
	state, err := store.OpenExisting(stateDir)
	if errors.Is(err, store.ErrNoDatabase) {
		return store.SchedulerRecord{}, false, nil
	}
	if err != nil {
		return store.SchedulerRecord{}, false, err
	}
	defer state.Close()
	return state.SchedulerInfo()
}

func schedulerHeartbeatAlive(record store.SchedulerRecord, now time.Time) bool {
	heartbeat, err := time.Parse(store.TimestampLayout, record.HeartbeatAt)
	return err == nil && store.HeartbeatAlive(heartbeat, now)
}

func schedulerLive(record store.SchedulerRecord, now time.Time) bool {
	if !schedulerHeartbeatAlive(record, now) {
		return false
	}
	alive, err := process.ProcessOwnerAlive(record.PID, record.StartIdentity)
	return err == nil && alive
}

func knownBuildField(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "unknown", "dev", "development", "test", "(devel)":
		return false
	default:
		return true
	}
}

// A known differing field proves mismatch even if the other field is unavailable.
// Matching requires both fields to be known; development labels prove nothing.
func compareSchedulerBuild(record store.SchedulerRecord, build config.BuildOpts) (mismatch, known bool) {
	versionKnown := knownBuildField(record.Version) && knownBuildField(build.Version)
	commitKnown := knownBuildField(record.Commit) && knownBuildField(build.Commit)
	return versionKnown && record.Version != build.Version || commitKnown && record.Commit != build.Commit, versionKnown && commitKnown
}

func formatBuildLabel(version, commit string) string {
	hasVersion := knownBuildField(version)
	hasCommit := knownBuildField(commit)
	switch {
	case hasVersion && hasCommit:
		return fmt.Sprintf("%s (commit %s)", strings.TrimSpace(version), strings.TrimSpace(commit))
	case hasVersion:
		return strings.TrimSpace(version)
	case hasCommit:
		return "commit " + strings.TrimSpace(commit)
	default:
		return "unknown"
	}
}

func schedulerVersionMismatchMessage(record store.SchedulerRecord, build config.BuildOpts) string {
	mismatch, _ := compareSchedulerBuild(record, build)
	if !mismatch {
		return ""
	}
	return fmt.Sprintf("Running scheduler (%s) differs from this CLI (%s); run noon service install or restart the scheduler.", formatBuildLabel(record.Version, record.Commit), formatBuildLabel(build.Version, build.Commit))
}

// SchedulerVersionMismatch reports a warning when stateDir has a live scheduler
// heartbeat whose known version or commit differs from build.
func SchedulerVersionMismatch(stateDir string, build config.BuildOpts, now time.Time) (string, error) {
	record, exists, err := schedulerRecord(stateDir)
	if err != nil || !exists || !schedulerHeartbeatAlive(record, now) {
		return "", err
	}
	return schedulerVersionMismatchMessage(record, build), nil
}

func schedulerBuildMessage(record store.SchedulerRecord, build config.BuildOpts) string {
	return fmt.Sprintf("Scheduler version=%q commit=%q; invoking binary version=%q commit=%q", record.Version, record.Commit, build.Version, build.Commit)
}

func RestartService(ctx context.Context, config service.Config, runner service.Runner) (string, error) {
	result, err := RestartServiceWithOptions(ctx, config, runner, RestartOptions{})
	return result.UnitPath, err
}

func RestartServiceWithOptions(ctx context.Context, cfg service.Config, runner service.Runner, opts RestartOptions) (RestartResult, error) {
	unit, err := service.CurrentUnit(cfg)
	if err != nil {
		return RestartResult{}, err
	}
	if !opts.Drain {
		if err := service.Restart(ctx, unit, runner); err != nil {
			return RestartResult{}, err
		}
		return RestartResult{UnitPath: unit.Path, Restarted: true}, nil
	}
	_, installed, err := service.IsInstalled(cfg)
	if err != nil {
		return RestartResult{}, err
	}
	if !installed {
		return RestartResult{}, fmt.Errorf("%w: %s", service.ErrNotInstalled, unit.Path)
	}
	record, exists, err := schedulerRecord(cfg.StateDir)
	if err != nil {
		return RestartResult{}, err
	}
	now := time.Now()
	if exists && schedulerLive(record, now) {
		if err := drainLiveScheduler(ctx, cfg.StateDir, record, now, opts); err != nil {
			return RestartResult{}, err
		}
	}
	if err := service.Restart(ctx, unit, runner); err != nil {
		return RestartResult{}, err
	}
	return RestartResult{UnitPath: unit.Path, Restarted: true, Drained: true}, nil
}

func drainLiveScheduler(ctx context.Context, stateDir string, record store.SchedulerRecord, now time.Time, opts RestartOptions) error {
	state, err := store.Open(stateDir)
	if err != nil {
		return err
	}
	defer state.Close()
	updated, err := state.RequestSchedulerDrain(record.PID, record.StartIdentity, now)
	if err != nil {
		return err
	}
	if !updated {
		return nil
	}
	timeout := opts.DrainTimeout
	if timeout <= 0 {
		timeout = DefaultDrainTimeout
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = defaultDrainPollInterval
	}
	checkDrained := func() (bool, int, error) {
		current, stillExists, err := state.SchedulerInfo()
		if err != nil {
			return false, 0, err
		}
		if !stillExists || current.PID != record.PID || current.StartIdentity != record.StartIdentity || !schedulerLive(current, time.Now()) {
			return true, 0, nil
		}
		active, err := state.RunningRunCount()
		if err != nil {
			return false, 0, err
		}
		return active == 0, active, nil
	}
	if drained, _, err := checkDrained(); err != nil {
		_ = state.ClearSchedulerDrain(record.PID, record.StartIdentity)
		return err
	} else if drained {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = state.ClearSchedulerDrain(record.PID, record.StartIdentity)
			return ctx.Err()
		case <-timer.C:
			drained, active, err := checkDrained()
			if err == nil && drained {
				return nil
			}
			_ = state.ClearSchedulerDrain(record.PID, record.StartIdentity)
			if err != nil {
				return err
			}
			return &DrainTimeoutError{Timeout: timeout, ActiveRuns: active}
		case <-ticker.C:
			drained, _, err := checkDrained()
			if err != nil {
				_ = state.ClearSchedulerDrain(record.PID, record.StartIdentity)
				return err
			}
			if drained {
				return nil
			}
		}
	}
}

func UninstallService(ctx context.Context, config service.Config, runner service.Runner) (string, bool, error) {
	return service.Uninstall(ctx, config, runner)
}

func ServiceUnitInstalled(config service.Config) (string, bool, error) {
	return service.IsInstalled(config)
}

func InspectService(ctx context.Context, config service.Config, runner service.Runner, now time.Time) (ServiceView, error) {
	manager, err := service.Inspect(ctx, config, runner)
	if err != nil {
		return ServiceView{}, err
	}
	view := ServiceView{
		Installed: manager.Installed, UnitPath: manager.UnitPath, ManagerState: manager.ManagerState,
		SchedulerState: "offline", Drift: manager.Drift,
	}
	state, err := store.OpenExisting(config.StateDir)
	if errors.Is(err, store.ErrNoDatabase) {
		return view, nil
	}
	if err != nil {
		return ServiceView{}, err
	}
	defer state.Close()
	record, exists, err := state.SchedulerInfo()
	if err != nil {
		return ServiceView{}, err
	}
	if !exists {
		return view, nil
	}
	heartbeat, err := time.Parse(store.TimestampLayout, record.HeartbeatAt)
	if err != nil {
		return view, nil
	}
	view.SchedulerHeartbeat = &heartbeat
	view.SchedulerVersion = record.Version
	view.SchedulerCommit = record.Commit
	if store.HeartbeatAlive(heartbeat, now) {
		if record.DrainRequestedAt != "" {
			view.SchedulerState = "draining"
			if at, err := time.Parse(store.TimestampLayout, record.DrainRequestedAt); err == nil {
				view.SchedulerDrainRequested = &at
			}
		} else {
			view.SchedulerState = "running"
		}
	}
	return view, nil
}
