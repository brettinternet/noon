package app

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"time"

	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/schedule"
	"github.com/brettinternet/noon/internal/store"
)

// LoadJobs resolves every job source through the same merge operation.
func LoadJobs(input config.Input, now time.Time) (config.Config, error) {
	cfg, err := config.Load(input)
	if err == nil {
		err = MergeTemporaryJobs(&cfg, now, true)
	}
	return cfg, err
}

// MergeTemporaryJobs refreshes state-backed jobs without changing config files.
// A hand-written config definition always wins. Cached callers must disable
// shadow deletion, then reload current config before retrying a collision.
func MergeTemporaryJobs(cfg *config.Config, now time.Time, deleteShadowed bool) error {
	values, err := TemporaryJobs(*cfg, now)
	if err != nil {
		return err
	}
	return MergeTemporaryRows(cfg, values, now, deleteShadowed)
}

// TemporaryJobs reads retained definitions without resolving them, so remove
// and cancel still work after a definition stops resolving.
func TemporaryJobs(cfg config.Config, now time.Time) ([]store.TemporaryJob, error) {
	state, err := store.OpenExisting(cfg.StateDir)
	if errors.Is(err, store.ErrNoDatabase) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	values, err := state.TemporaryJobs(cfg.Project, now)
	return values, errors.Join(err, state.Close())
}

// MergeTemporaryRows merges rows already read for cfg's project. A row that
// cannot merge is skipped and reported, so the rest of cfg stays usable.
func MergeTemporaryRows(cfg *config.Config, values []store.TemporaryJob, now time.Time, deleteShadowed bool) error {
	cfg.Jobs = maps.Clone(cfg.Jobs)
	for name, job := range cfg.Jobs {
		if job.Source == "temporary" {
			delete(cfg.Jobs, name)
		}
	}
	if len(values) == 0 {
		return nil
	}
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return err
	}
	var errs []error
	for _, value := range values {
		if _, exists := cfg.Jobs[value.Name]; exists {
			if !deleteShadowed {
				errs = append(errs, fmt.Errorf("temporary job %q requires current config before shadow deletion", value.Name))
			} else if err := RemoveTemporaryJob(*cfg, value.Name, now); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		job, err := config.JobFromSource(value.Definition, value.Name, cfg.Agents, cfg.DefaultAgent, cfg.Hooks, false, cfg.Project, cfg.Timezone, true)
		if err != nil {
			errs = append(errs, fmt.Errorf("temporary job %q no longer resolves: %w; run noon remove %s", value.Name, err, value.Name))
			continue
		}
		job.Source, job.Shared = "temporary", false
		job.Temporary = &config.TemporaryJob{DefinitionDigest: value.Digest, CreatedAt: value.CreatedAt.In(loc), RequestedBy: value.RequestedBy, Key: value.Key}
		if value.IsOnce() {
			job.Until = nil
			job.Once = &config.OnceJob{At: value.OnceAt.In(loc), RunID: *value.OnceRunID, RunStatus: value.OnceRunStatus}
			if value.OnceExpiresAt != nil {
				exp := value.OnceExpiresAt.In(loc)
				job.Once.ExpiresAt = &exp
			}
			if value.EndedAt != nil {
				at := value.EndedAt.In(loc)
				job.Temporary.EndedAt = &at
				rem := value.EndedAt.Add(store.OneTimeJobGrace).In(loc)
				job.Temporary.RemovesAt = &rem
			}
		} else {
			rem := value.End().Add(store.TemporaryJobGrace).In(loc)
			job.Temporary.RemovesAt = &rem
			if value.EndedAt != nil {
				at := value.EndedAt.In(loc)
				job.Temporary.EndedAt = &at
			}
		}
		cfg.Jobs[value.Name] = job
	}
	return errors.Join(errs...)
}

func RemoveTemporaryJob(cfg config.Config, name string, now time.Time) error {
	state, err := store.Open(cfg.StateDir)
	if err != nil {
		return err
	}
	defer state.Close()
	return state.DeleteTemporaryJob(cfg.Project, name, now)
}

type AddedTemporaryJob struct {
	SchemaVersion int    `json:"schema_version"`
	Job           Job    `json:"job"`
	Created       bool   `json:"created"`
	Reason        string `json:"reason,omitempty"`
	Scheduler     string `json:"scheduler"`
}

// AddTemporaryJob is called only by the CLI: no remote adapter exposes creation.
func AddTemporaryJob(cfg config.Config, requested config.Job, key string, due *time.Time, now time.Time, expireAfter ...string) (AddedTemporaryJob, error) {
	fail := func(message string) (AddedTemporaryJob, error) {
		return AddedTemporaryJob{}, UsageError(message, "Use noon add NAME SCHEDULE --temporary --for 2h --sh COMMAND")
	}
	var expiry string
	if len(expireAfter) > 0 {
		expiry = expireAfter[0]
	}
	if expiry != "" {
		if due == nil {
			return AddedTemporaryJob{}, UsageError("--expire-after requires --in or --at", "Use --in DURATION or --at TIME with --expire-after")
		}
		if _, err := ParseExpireAfter(expiry); err != nil {
			return AddedTemporaryJob{}, err
		}
	}
	if requested.Until == nil || !requested.Until.After(now) {
		return fail("a temporary job requires an end after now")
	}
	if requested.Until.Sub(now) > MaxTemporaryLifetime {
		return fail("temporary jobs must end within 7 days (including minute rounding)")
	}
	if key != "" && !ValidIdempotencyKey(key) {
		return fail("invalid key: use 1–200 characters of [A-Za-z0-9._:-]")
	}
	if requested.Schedule == nil && requested.ScheduleExpression == "" && due == nil {
		return fail("a temporary job requires a schedule, --in, or --at")
	}
	if err := CheckAddConfigMode(cfg, true); err != nil {
		return AddedTemporaryJob{}, err
	}
	if existing, ok := cfg.Jobs[requested.Name]; ok && existing.Source != "temporary" {
		return AddedTemporaryJob{}, &Error{Code: "exists", Message: fmt.Sprintf("job %q already exists", requested.Name), Hint: "noon remove " + requested.Name}
	}
	src, err := config.AddJob(nil, requested.Name, requested)
	if err != nil {
		return fail(err.Error())
	}
	job, err := config.JobFromSource(src, requested.Name, cfg.Agents, cfg.DefaultAgent, cfg.Hooks, false, cfg.Project, cfg.Timezone, true)
	if err != nil {
		return fail(err.Error())
	}
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return AddedTemporaryJob{}, err
	}
	occurs := due != nil && due.Before(*job.Until)
	if job.Schedule != nil {
		next := job.Schedule.Next(now, loc)
		occurs = occurs || !next.IsZero() && next.Before(*job.Until)
	}
	if !occurs || due != nil && !due.Before(*job.Until) {
		return fail("job has no occurrence or queued run before its end")
	}
	state, err := store.Open(cfg.StateDir)
	if err != nil {
		return AddedTemporaryJob{}, err
	}
	id, err := state.RegisterProject(cfg.Project, now)
	if err != nil {
		state.Close()
		return AddedTemporaryJob{}, err
	}
	_, created, err := state.CreateTemporaryJob(store.TemporaryJob{ProjectID: id, Name: job.Name, Definition: src, Digest: job.Digest, Until: *job.Until, CreatedAt: now, RequestedBy: "cli", Key: key, ConfigFile: cfg.ConfigFile}, now)
	closeErr := state.Close()
	if errors.Is(err, store.ErrJobExists) {
		return AddedTemporaryJob{}, &Error{Code: "exists", Message: fmt.Sprintf("job %q already exists", job.Name), Hint: "noon remove " + job.Name}
	}
	if err != nil || closeErr != nil {
		return AddedTemporaryJob{}, errors.Join(err, closeErr)
	}
	if err := MergeTemporaryJobs(&cfg, now, true); err != nil {
		return AddedTemporaryJob{}, err
	}
	if due != nil && created {
		if _, err := QueueRun(cfg, job.Name, "", *due, now, nil, false, "cli", QueueOptions{ExpireAfter: expiry}); err != nil {
			return AddedTemporaryJob{}, err
		}
	}
	view, err := inspectConfig(cfg, now)
	if err == nil {
		view, err = WithApprovals(view)
	}
	if err == nil {
		view, err = WithLastRuns(view, cfg.StateDir)
	}
	if err == nil {
		view, err = WithScheduler(view, now)
	}
	if err != nil {
		return AddedTemporaryJob{}, err
	}
	result := AddedTemporaryJob{SchemaVersion: 1, Created: created, Scheduler: view.Project.Scheduler}
	if !created {
		result.Reason = "duplicate"
	}
	for _, item := range view.Jobs {
		if item.Name == job.Name {
			result.Job = item
		}
	}
	return result, nil
}

const MaxOneTimeDelay = 365 * 24 * time.Hour

// AddOneTimeJob is called only by the CLI: no remote adapter exposes creation.
func AddOneTimeJob(cfg config.Config, requested config.Job, key string, due time.Time, now time.Time, expireAfter ...string) (AddedTemporaryJob, error) {
	fail := func(message string) (AddedTemporaryJob, error) {
		return AddedTemporaryJob{}, UsageError(message, "Use noon add NAME --once --in 2h --sh COMMAND")
	}
	var expiry string
	if len(expireAfter) > 0 {
		expiry = expireAfter[0]
	}
	if expiry != "" {
		if _, err := ParseExpireAfter(expiry); err != nil {
			return AddedTemporaryJob{}, err
		}
	}
	if requested.Schedule != nil || requested.ScheduleExpression != "" {
		return fail("--once cannot be combined with a schedule")
	}
	if requested.Until != nil {
		return fail("--once cannot be combined with --for or --until")
	}
	if due.IsZero() || due.Before(now) {
		return fail("a one-time job requires a run time in the future")
	}
	if due.Sub(now) > MaxOneTimeDelay {
		return fail("one-time jobs must be due within 365 days")
	}
	if key != "" && !ValidIdempotencyKey(key) {
		return fail("invalid key: use 1–200 characters of [A-Za-z0-9._:-]")
	}
	if err := CheckAddConfigMode(cfg, true); err != nil {
		return AddedTemporaryJob{}, err
	}
	if existing, ok := cfg.Jobs[requested.Name]; ok && existing.Source != "temporary" {
		return AddedTemporaryJob{}, &Error{Code: "exists", Message: fmt.Sprintf("job %q already exists", requested.Name), Hint: "noon remove " + requested.Name}
	}
	src, err := config.AddJob(nil, requested.Name, requested)
	if err != nil {
		return fail(err.Error())
	}
	job, err := config.JobFromSource(src, requested.Name, cfg.Agents, cfg.DefaultAgent, cfg.Hooks, false, cfg.Project, cfg.Timezone, true)
	if err != nil {
		return fail(err.Error())
	}
	neverExpires, expireDur, err := ResolveQueueExpiry(true, job.Missed, expiry)
	if err != nil {
		return AddedTemporaryJob{}, err
	}
	state, err := store.Open(cfg.StateDir)
	if err != nil {
		return AddedTemporaryJob{}, err
	}
	id, err := state.RegisterProject(cfg.Project, now)
	if err != nil {
		state.Close()
		return AddedTemporaryJob{}, err
	}
	_, created, scheduler, err := state.CreateOneTimeJob(
		store.TemporaryJob{ProjectID: id, Name: job.Name, Definition: src, Digest: job.Digest, CreatedAt: now, RequestedBy: "cli", Key: key, ConfigFile: cfg.ConfigFile},
		store.QueueRunInput{ProjectID: id, Job: job.Name, Digest: job.Digest, RequestedBy: "cli", Trigger: "queued", DueAt: due, Now: now, NeverExpires: neverExpires, ExpireAfter: expireDur},
		now,
	)
	closeErr := state.Close()
	if errors.Is(err, store.ErrJobExists) {
		return AddedTemporaryJob{}, &Error{Code: "exists", Message: fmt.Sprintf("job %q already exists", job.Name), Hint: "noon remove " + job.Name}
	}
	if err != nil || closeErr != nil {
		return AddedTemporaryJob{}, errors.Join(err, closeErr)
	}
	if err := MergeTemporaryJobs(&cfg, now, true); err != nil {
		return AddedTemporaryJob{}, err
	}
	view, err := inspectConfig(cfg, now)
	if err == nil {
		view, err = WithApprovals(view)
	}
	if err == nil {
		view, err = WithLastRuns(view, cfg.StateDir)
	}
	if err == nil {
		view, err = WithScheduler(view, now)
	}
	if err != nil {
		return AddedTemporaryJob{}, err
	}
	result := AddedTemporaryJob{SchemaVersion: 1, Created: created, Scheduler: scheduler}
	if !created {
		result.Reason = "duplicate"
	}
	for _, item := range view.Jobs {
		if item.Name == job.Name {
			result.Job = item
		}
	}
	return result, nil
}

// CheckAddConfigMode verifies that adding a job will not conflict with an
// already-enabled project's config_file mode.
func CheckAddConfigMode(cfg config.Config, temporary bool) error {
	state, err := store.OpenExisting(cfg.StateDir)
	if errors.Is(err, store.ErrNoDatabase) {
		return nil
	}
	if err != nil {
		return err
	}
	approval, err := state.ApprovalForProject(cfg.Project)
	if closeErr := state.Close(); err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if !approval.Enabled {
		return nil
	}
	if approval.ConfigFile.Valid {
		if cfg.ConfigFile != nil && *cfg.ConfigFile == approval.ConfigFile.String {
			return nil
		}
		display := displayConfigPath(cfg.Project, approval.ConfigFile.String)
		hint := fmt.Sprintf("Edit %s directly, or run noon enable to switch to automatic config", display)
		if temporary {
			hint = fmt.Sprintf("Use --config %s, or run noon enable to switch to automatic config", display)
		}
		return &Error{Code: "explicit_config", Message: fmt.Sprintf("project is enabled with explicit config %s", display), Hint: hint}
	}
	if cfg.ConfigFile != nil {
		display := displayConfigPath(cfg.Project, *cfg.ConfigFile)
		return &Error{Code: "explicit_config", Message: fmt.Sprintf("project is enabled with automatic config, not --config %s", display), Hint: fmt.Sprintf("Omit --config, or run noon --config %s enable to switch config mode", display)}
	}
	return nil
}

func displayConfigPath(project, path string) string {
	if rel, err := filepath.Rel(project, path); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		if rel, err := filepath.Rel(project, resolved); err == nil && filepath.IsLocal(rel) {
			return rel
		}
	}
	return path
}

func EnableAddedJob(cfg config.Config, job config.Job, now time.Time) error {
	state, err := store.Open(cfg.StateDir)
	if err != nil {
		return err
	}
	defer state.Close()
	var explicit *string
	if cfg.ConfigFile != nil {
		explicit = cfg.ConfigFile
	}
	err = state.EnableAddedJob(cfg.Project, explicit, job.Name, job.Digest, job.Shared, now)
	if errors.Is(err, store.ErrConfigModeConflict) {
		return &Error{Code: "explicit_config", Message: err.Error(), Hint: "Run noon enable to switch config mode"}
	}
	return err
}
func SetPaused(stateDir, project, name string, paused bool, now time.Time) error {
	_, err := SetJobsPaused(stateDir, project, []string{name}, paused, now)
	return err
}

func SetJobsPaused(stateDir, project string, names []string, paused bool, now time.Time) (int, error) {
	if paused {
		return PauseJobs(stateDir, project, names, store.PauseWindow{}, "cli", now)
	}
	return withPauses(stateDir, project, names, now, func(state *store.Store) (int, error) {
		return state.SetJobsPaused(project, names, false, now)
	})
}

// PauseJobs records a validated window; the zero window is open-ended.
// requestedBy is "cli" or "web:ADDR".
func PauseJobs(stateDir, project string, names []string, window store.PauseWindow, requestedBy string, now time.Time) (int, error) {
	return withPauses(stateDir, project, names, now, func(state *store.Store) (int, error) {
		return state.PauseJobs(project, names, window, requestedBy, now)
	})
}

func withPauses(stateDir, project string, names []string, now time.Time, change func(*store.Store) (int, error)) (int, error) {
	if len(names) == 0 {
		return 0, nil
	}
	state, err := store.Open(stateDir)
	if err != nil {
		return 0, err
	}
	defer state.Close()
	if _, err := state.RegisterProject(project, now); err != nil {
		return 0, err
	}
	return change(state)
}

// ResolvePauseWindow resolves pause times once in loc. For and until are
// exclusive, from requires one of them, and for counts from the start. Empty
// values mean an open-ended pause that starts now.
func ResolvePauseWindow(fromValue, forValue, untilValue string, now time.Time, loc *time.Location) (store.PauseWindow, error) {
	var window store.PauseWindow
	hint := `Use --for 8h, or --from "2026-11-07 22:00" --until "2026-11-08 06:00"`
	switch {
	case forValue != "" && untilValue != "":
		return window, UsageError("cannot combine --for with --until", hint)
	case forValue == "" && untilValue == "":
		if fromValue != "" {
			return window, UsageError("--from requires --for or --until", hint)
		}
		return window, nil
	}
	base := now
	if fromValue != "" {
		start, err := ResolveTime(fromValue, now, loc)
		if errors.Is(err, schedule.ErrPastTime) {
			return window, UsageError("from must be after now", hint)
		}
		if err != nil {
			return window, UsageError(fmt.Sprintf("invalid from time %q: use "+timeFormatList, fromValue), hint)
		}
		if !start.After(now) {
			return window, UsageError("from must be after now", hint)
		}
		start = start.In(loc)
		window.Start, base = &start, start
	}
	var end time.Time
	var err error
	if window.Start != nil && untilValue != "" && strings.Contains(strings.TrimSpace(untilValue), " ") {
		end, err = ResolveTime(untilValue, now, loc)
		if errors.Is(err, schedule.ErrPastTime) {
			return window, UsageError("until must be after from", hint)
		}
		if err != nil {
			return window, UsageError(fmt.Sprintf("invalid until time %q: use "+timeFormatList, untilValue), hint)
		}
		if !end.After(base) {
			return window, UsageError("until must be after from", hint)
		}
		end = end.In(loc)
	} else {
		end, err = ResolveEnd(forValue, untilValue, base, loc)
		if err != nil {
			message := err.Error()
			if window.Start != nil {
				message = strings.Replace(message, "after now", "after from", 1)
			}
			return window, UsageError(message, hint)
		}
	}
	window.End = &end
	return window, nil
}
