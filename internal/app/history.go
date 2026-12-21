package app

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/runner"
	"github.com/brettinternet/noon/internal/store"
)

const (
	maxFollowLogBytes       = 1 << 20
	followLogReadChunkBytes = 64 << 10
)

// JobResult, ResultFinding, and ResultArtifact expose the bounded job-authored
// structured result contract across CLI, MCP, HTTP, and hooks.
type (
	JobResult      = store.JobResult
	ResultFinding  = store.ResultFinding
	ResultArtifact = store.ResultArtifact
)

// Run is the shared nullable run representation exposed by every client.
type Run struct {
	ID                int64             `json:"id"`
	Project           string            `json:"project"`
	Job               string            `json:"job"`
	Status            string            `json:"status"`
	Orphaned          bool              `json:"orphaned"`
	Trigger           string            `json:"trigger"`
	Digest            string            `json:"digest"`
	AgentSessionID    *string           `json:"agent_session_id"`
	RequestedBy       *string           `json:"requested_by"`
	IdempotencyKey    *string           `json:"idempotency_key"`
	DueAt             *string           `json:"due_at"`
	ExpiresAt         *string           `json:"expires_at,omitempty"`
	CancelRequestedAt *string           `json:"cancel_requested_at"`
	EventFile         *string           `json:"event_file"`
	Inputs            map[string]string `json:"inputs,omitempty"`
	Depth             int               `json:"depth"`
	ScheduledAt       *string           `json:"scheduled_at"`
	CreatedAt         string            `json:"created_at"`
	StartedAt         *string           `json:"started_at"`
	FinishedAt        *string           `json:"finished_at"`
	DurationMS        *int64            `json:"duration_ms"`
	ExitCode          *int              `json:"exit_code"`
	Signal            *string           `json:"signal"`
	Error             *string           `json:"error"`
	Log               RunLogInfo        `json:"log"`
	Hook              *RunHook          `json:"hook"`
	Result            *JobResult        `json:"result,omitempty"`
	ResultStatus      string            `json:"result_status,omitempty"`
	ResultError       string            `json:"result_error,omitempty"`
}

type RunHook struct {
	Event    string `json:"event"`
	Status   string `json:"status"`
	ExitCode *int   `json:"exit_code"`
}

type RunLogInfo struct {
	Path       *string `json:"path"`
	Bytes      int64   `json:"bytes"`
	Truncated  bool    `json:"truncated"`
	Available  bool    `json:"available"`
	HookOffset *int64  `json:"hook_offset"`
}

type RunsView struct {
	SchemaVersion int   `json:"schema_version"`
	Runs          []Run `json:"runs"`
}

type RunDetail struct {
	Orphaned      bool        `json:"orphaned"`
	SchemaVersion int         `json:"schema_version"`
	Run           Run         `json:"run"`
	Log           string      `json:"log"`
	Next          int64       `json:"next"`
	Size          int64       `json:"size"`
	Truncated     bool        `json:"truncated"`
	MatchedLines  *int        `json:"matched_lines"`
	LineTimes     *[]LineTime `json:"line_times,omitempty"`
}

// RunFromStore maps persisted state to the client-independent run JSON shape and inspects its owner.
func RunFromStore(state *store.Store, run store.Run) Run {
	if !activeStoredRun(run) {
		return mapRunFromStore(state, run)
	}
	current, orphaned, err := inspectStoredRun(state, run.ID)
	if err == nil {
		run = current
	}
	result := mapRunFromStore(state, run)
	result.Orphaned = orphaned
	return result
}

func mapRunFromStore(state *store.Store, run store.Run) Run {
	result := Run{
		ID: run.ID, Project: run.ProjectPath, Job: run.Job, Status: run.Status, Trigger: run.Trigger,
		Digest: run.Digest, Depth: run.Depth, CreatedAt: run.CreatedAt,
		Log: RunLogInfo{Bytes: run.LogBytes, Truncated: run.LogTruncated, Available: run.LogPath.Valid},
	}
	if path, ok := state.RunLogFilePath(run); ok {
		result.Log.Path = &path
	}
	if run.HookLogOffset.Valid {
		offset := run.HookLogOffset.Int64
		result.Log.HookOffset = &offset
	}
	if path, ok := state.EventFilePath(run); ok {
		result.EventFile = &path
	}
	if run.InputsJSON.Valid && run.InputsJSON.String != "" {
		if parsed, err := ParseInputsJSON(run.InputsJSON.String); err == nil && len(parsed) > 0 {
			result.Inputs = parsed
		}
	}
	if run.AgentSessionID.Valid {
		result.AgentSessionID = &run.AgentSessionID.String
	}
	if run.RequestedBy.Valid {
		result.RequestedBy = &run.RequestedBy.String
	}
	if run.IdempotencyKey.Valid {
		result.IdempotencyKey = &run.IdempotencyKey.String
	}
	if run.DueAt.Valid {
		result.DueAt = &run.DueAt.String
	}
	if run.ExpiresAt.Valid {
		if run.ExpiresAt.String != store.RunExpiresNever && run.ExpiresAt.String != "" {
			expires := run.ExpiresAt.String
			result.ExpiresAt = &expires
		}
	} else if run.Status == "queued" && run.DueAt.Valid {
		if due, err := time.Parse(store.TimestampLayout, run.DueAt.String); err == nil {
			expires := store.FormatTime(due.Add(store.DefaultQueueExpiry))
			result.ExpiresAt = &expires
		}
	}
	if run.CancelRequestedAt.Valid {
		result.CancelRequestedAt = &run.CancelRequestedAt.String
	}
	if run.ScheduledAt.Valid {
		result.ScheduledAt = &run.ScheduledAt.String
	}
	if run.StartedAt != "" {
		result.StartedAt = &run.StartedAt
	}
	if run.FinishedAt.Valid {
		result.FinishedAt = &run.FinishedAt.String
	}
	if run.StartedAt != "" && run.FinishedAt.Valid {
		started, startErr := time.Parse(store.TimestampLayout, run.StartedAt)
		finished, finishErr := time.Parse(store.TimestampLayout, run.FinishedAt.String)
		if startErr == nil && finishErr == nil {
			duration := finished.Sub(started).Milliseconds()
			result.DurationMS = &duration
		}
	}
	if run.ExitCode.Valid {
		code := int(run.ExitCode.Int64)
		result.ExitCode = &code
	}
	if run.Signal.Valid {
		result.Signal = &run.Signal.String
	}
	if run.Error.Valid {
		result.Error = &run.Error.String
	}
	if run.HookStatus.Valid {
		event := ""
		switch run.Status {
		case "succeeded":
			event = "on_success"
		case "failed", "timed_out":
			event = "on_failure"
		case "noop":
			event = "on_noop"
		case "expired", "interrupted", "missed":
			event = "on_incomplete"
		}
		if event != "" {
			hook := &RunHook{Event: event, Status: run.HookStatus.String}
			if run.HookExitCode.Valid {
				code := int(run.HookExitCode.Int64)
				hook.ExitCode = &code
			}
			result.Hook = hook
		}
	}
	if run.ResultStatus.Valid {
		result.ResultStatus = run.ResultStatus.String
		if run.ResultError.Valid {
			result.ResultError = run.ResultError.String
		}
		if run.ResultStatus.String == "ok" && run.ResultPath.Valid {
			parsed, errMsg := state.ReadRunResult(run)
			if errMsg != "" {
				result.ResultStatus = "invalid"
				result.ResultError = errMsg
			} else {
				result.Result = parsed
			}
		}
	}
	return result
}

// Runs returns newest-first history for a project without creating state.
func Runs(stateDir, project, job string, limit int) ([]Run, error) {
	return RunsWithStatuses(stateDir, project, job, nil, limit)
}

// RunsWithStatuses returns newest-first history filtered by status before the limit.
func RunsWithStatuses(stateDir, project, job string, statuses []string, limit int) ([]Run, error) {
	if err := ValidateRunStatuses(statuses); err != nil {
		return nil, err
	}
	return storedRuns(stateDir, project, job, statuses, false, limit)
}

// finishedStatuses are the outcomes of a run that started and ended.
var finishedStatuses = []string{"succeeded", "noop", "failed", "timed_out", "interrupted", "cancelled"}

// FinishedRuns returns newest-first runs of one job that started and ended,
// so each has a duration. Runs cancelled before start are excluded.
func FinishedRuns(stateDir, project, job string, limit int) ([]Run, error) {
	return storedRuns(stateDir, project, job, finishedStatuses, true, limit)
}

func storedRuns(stateDir, project, job string, statuses []string, startedOnly bool, limit int) ([]Run, error) {
	state, err := store.OpenExisting(stateDir)
	if errors.Is(err, store.ErrNoDatabase) {
		return []Run{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer state.Close()
	return storedRunsWithStore(state, project, job, statuses, startedOnly, limit)
}

func storedRunsWithStore(state *store.Store, project, job string, statuses []string, startedOnly bool, limit int) ([]Run, error) {
	if state == nil {
		return []Run{}, nil
	}
	stored, err := state.RunsForProjectFiltered(project, job, statuses, startedOnly, limit)
	if err != nil {
		return nil, err
	}
	runs := make([]Run, len(stored))
	for i, run := range stored {
		mapped, err := inspectAndMapRun(state, run)
		if err != nil {
			return nil, err
		}
		runs[i] = mapped
	}
	return runs, nil
}

func queuedRuns(state *store.Store, project string) ([]Run, error) {
	if state == nil {
		return []Run{}, nil
	}
	stored, err := state.QueuedRunsForProject(project)
	if err != nil {
		return nil, err
	}
	return mapRuns(state, stored)
}

func activeRuns(state *store.Store, project string) ([]Run, error) {
	if state == nil {
		return []Run{}, nil
	}
	stored, err := state.ActiveRunsForProject(project)
	if err != nil {
		return nil, err
	}
	return mapRuns(state, stored)
}

// LatestRun returns the newest matching run for a project without creating state.
func LatestRun(stateDir, project, job string, statuses []string) (Run, bool, error) {
	if err := ValidateRunStatuses(statuses); err != nil {
		return Run{}, false, err
	}
	state, err := store.OpenExisting(stateDir)
	if errors.Is(err, store.ErrNoDatabase) {
		return Run{}, false, nil
	}
	if err != nil {
		return Run{}, false, err
	}
	defer state.Close()
	stored, err := state.RunsForProjectFiltered(project, job, statuses, len(statuses) == 0, 1)
	if err != nil {
		return Run{}, false, err
	}
	if len(stored) == 0 {
		return Run{}, false, nil
	}
	run, err := inspectAndMapRun(state, stored[0])
	if err != nil {
		return Run{}, false, err
	}
	return run, true, nil
}

// ListRuns returns the CLI JSON history view for one project.
func ListRuns(input config.Input, job *string, statuses []string, limit int) (RunsView, error) {
	var jobs []string
	if job != nil {
		jobs = []string{*job}
	}
	return ListRunsForJobs(input, jobs, statuses, limit)
}

// ListRunsForJobs merges selected jobs' histories before applying the global limit.
func ListRunsForJobs(input config.Input, jobs []string, statuses []string, limit int) (RunsView, error) {
	if limit < 1 || limit > 50 {
		return RunsView{}, UsageError("--limit must be between 1 and 50", "")
	}
	if err := ValidateRunStatuses(statuses); err != nil {
		return RunsView{}, err
	}
	cfg, err := LoadJobs(input, time.Now())
	if err != nil {
		return RunsView{}, ConfigError(err)
	}
	selected := len(jobs) > 0
	if !selected {
		jobs = []string{""}
	}
	runs := []Run{}
	seen := make(map[string]bool)
	for _, jobName := range jobs {
		if seen[jobName] {
			continue
		}
		seen[jobName] = true
		if selected && jobName == "" {
			return RunsView{}, MissingJobError(jobName, "history", cfg.Jobs)
		}
		matching, err := RunsWithStatuses(cfg.StateDir, cfg.Project, jobName, statuses, limit)
		if err != nil {
			return RunsView{}, StateError(err)
		}
		if selected && len(matching) == 0 {
			if _, configured := cfg.Jobs[jobName]; !configured {
				retained, historyErr := Runs(cfg.StateDir, cfg.Project, jobName, 1)
				if historyErr != nil {
					return RunsView{}, StateError(historyErr)
				}
				if len(retained) == 0 {
					state, err := store.OpenExisting(cfg.StateDir)
					known := false
					if err == nil {
						known, err = state.WasTemporaryJob(cfg.Project, jobName)
						err = errors.Join(err, state.Close())
					}
					if err != nil && !errors.Is(err, store.ErrNoDatabase) {
						return RunsView{}, StateError(err)
					}
					if !known {
						return RunsView{}, MissingJobError(jobName, "history", cfg.Jobs)
					}
				}
			}
		}
		runs = append(runs, matching...)
	}
	slices.SortFunc(runs, func(a, b Run) int { return cmp.Compare(b.ID, a.ID) })
	if len(runs) > limit {
		runs = runs[:limit]
	}
	return RunsView{SchemaVersion: 1, Runs: runs}, nil
}

// WithLastRuns adds the latest started or finished non-noop run of each job to an inspection without creating state.
func WithLastRuns(view Inspection, stateDir string) (Inspection, error) {
	if len(view.Jobs) == 0 {
		return view, nil
	}
	state, err := store.OpenExisting(stateDir)
	if errors.Is(err, store.ErrNoDatabase) {
		return view, nil
	}
	if err != nil {
		return Inspection{}, err
	}
	defer state.Close()
	return withLastRuns(state, view)
}

func withLastRuns(state *store.Store, view Inspection) (Inspection, error) {
	if state == nil || len(view.Jobs) == 0 {
		return view, nil
	}
	stored, err := state.LatestRunsForProject(view.Project.Path)
	if err != nil {
		return Inspection{}, err
	}
	latest := make(map[string]Run, len(stored))
	for _, run := range stored {
		mapped, err := inspectAndMapRun(state, run)
		if err != nil {
			return Inspection{}, err
		}
		latest[run.Job] = mapped
	}
	streaks, err := state.FailureStreaksForProject(view.Project.Path)
	if err != nil {
		return Inspection{}, err
	}
	incomplete, err := state.IncompleteRunsForProject(view.Project.Path)
	if err != nil {
		return Inspection{}, err
	}
	location, _ := time.LoadLocation(view.Project.Timezone)
	if location == nil {
		location = time.UTC
	}
	for i := range view.Jobs {
		if run, ok := latest[view.Jobs[i].Name]; ok {
			view.Jobs[i].LastRun = &run
		}
		if streak, ok := streaks[view.Jobs[i].Name]; ok {
			view.Jobs[i].ConsecutiveFailures = streak.Count
			view.Jobs[i].latestFailureRunID = streak.LatestRunID
			if since, err := time.Parse(store.TimestampLayout, streak.Since); err == nil {
				since = since.In(location)
				view.Jobs[i].FailingSince = &since
			}
		}
		if inc, ok := incomplete[view.Jobs[i].Name]; ok {
			view.Jobs[i].Incomplete = inc.Status
			view.Jobs[i].incompleteRunID = inc.RunID
			if at, err := time.Parse(store.TimestampLayout, inc.FinishedAt); err == nil {
				at = at.In(location)
				view.Jobs[i].incompleteAt = &at
			}
		}
	}
	return view, nil
}

// RunByID finds a run by its globally unique ID without creating state.
func RunByID(stateDir string, id int64) (Run, error) {
	state, err := store.OpenExisting(stateDir)
	if err != nil {
		return Run{}, err
	}
	defer state.Close()
	return runByIDWithStore(state, id)
}

func runByIDWithStore(state *store.Store, id int64) (Run, error) {
	if state == nil {
		return Run{}, store.ErrNoDatabase
	}
	stored, err := state.RunByID(id)
	if err != nil {
		return Run{}, err
	}
	return inspectAndMapRun(state, stored)
}

// ReadRunLog retrieves a run and its exact stored bytes without modifying state.
func ReadRunLog(stateDir string, id int64) (Run, []byte, error) {
	state, err := store.OpenExisting(stateDir)
	if err != nil {
		return Run{}, nil, err
	}
	defer state.Close()
	stored, err := state.RunByID(id)
	if err != nil {
		return Run{}, nil, err
	}
	mapped, err := inspectAndMapRun(state, stored)
	if err != nil {
		return Run{}, nil, err
	}
	data, err := state.ReadRunLog(stored)
	return mapped, data, err
}

// GetRun optionally waits for a terminal status and returns one bounded log selection.
func GetRun(ctx context.Context, stateDir string, id int64, waitSeconds int, query LogQuery) (RunDetail, error) {
	if err := ctx.Err(); err != nil {
		return RunDetail{}, err
	}
	if waitSeconds < 0 || waitSeconds > 60 {
		return RunDetail{}, UsageError("wait_seconds must be between 0 and 60", "")
	}
	if query.LimitBytes == nil || *query.LimitBytes < 0 || *query.LimitBytes > 65536 {
		return RunDetail{}, UsageError("log_bytes must be between 0 and 65536", "")
	}
	if err := ValidateLogQuery(query); err != nil {
		return RunDetail{}, err
	}
	state, err := store.OpenExisting(stateDir)
	if err != nil {
		if NoDatabase(err) {
			return RunDetail{}, RunNotFoundError(id)
		}
		return RunDetail{}, StateError(err)
	}
	defer state.Close()
	run, orphaned, err := inspectStoredRun(state, id)
	if err != nil {
		if IsMissingRun(err) || NoDatabase(err) {
			return RunDetail{}, RunNotFoundError(id)
		}
		return RunDetail{}, StateError(err)
	}
	if waitSeconds > 0 && !orphaned && (run.Status == "queued" || activeStoredRun(run)) {
		timer := time.NewTimer(time.Duration(waitSeconds) * time.Second)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer timer.Stop()
		defer ticker.Stop()
		wait := true
		for wait && !orphaned && (run.Status == "queued" || activeStoredRun(run)) {
			select {
			case <-ctx.Done():
				return RunDetail{}, ctx.Err()
			case <-timer.C:
				wait = false
			case <-ticker.C:
				run, orphaned, err = inspectStoredRun(state, id)
				if err != nil {
					if IsMissingRun(err) || NoDatabase(err) {
						return RunDetail{}, RunNotFoundError(id)
					}
					return RunDetail{}, StateError(err)
				}
			}
		}
	}
	view, selection, err := ReadRunLogSelection(stateDir, id, query)
	if err != nil {
		if IsMissingRun(err) || NoDatabase(err) {
			return RunDetail{}, RunNotFoundError(id)
		}
		if failure, ok := err.(*Error); ok && failure.Usage {
			return RunDetail{}, failure
		}
		return RunDetail{}, StateError(err)
	}
	// Cancellation can arrive while reading a run that became terminal before
	// the wait loop, so it must also be observed on the non-waiting path.
	if err := ctx.Err(); err != nil {
		return RunDetail{}, err
	}
	run, orphaned, err = inspectStoredRun(state, id)
	if err != nil {
		if IsMissingRun(err) || NoDatabase(err) {
			return RunDetail{}, RunNotFoundError(id)
		}
		return RunDetail{}, StateError(err)
	}
	logInfo := view.Log
	view = mapRunFromStore(state, run)
	view.Log = logInfo
	view.Orphaned = orphaned
	detail := RunDetail{
		SchemaVersion: 1, Run: view, Orphaned: orphaned, Log: ValidLogText(selection.Bytes), Next: selection.Next,
		Size: selection.Size, Truncated: selection.Truncated, MatchedLines: selection.MatchedLines,
	}
	if query.Timestamps {
		lineTimes := selection.LineTimes
		if lineTimes == nil {
			lineTimes = []LineTime{}
		}
		detail.LineTimes = &lineTimes
	}
	return detail, nil
}

// FollowLog waits for queued runs, then streams live growth until completion or owner exit.
// Markers receives text that Noon inserts into the log stream, which isn't log content.
func FollowLog(ctx context.Context, stateDir string, id int64, after *int64, tail *int, out, markers, notices io.Writer, timestamps bool) error {
	state, err := store.OpenExisting(stateDir)
	if err != nil {
		return err
	}
	defer state.Close()
	run, orphaned, err := inspectStoredRun(state, id)
	if err != nil {
		return err
	}
	if run.Status == "queued" {
		if _, err := fmt.Fprintf(notices, "noon: run %d is queued; waiting for it to start\n", id); err != nil {
			return err
		}
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for run.Status == "queued" {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
				run, orphaned, err = inspectStoredRun(state, id)
				if err != nil {
					return err
				}
			}
		}
	}
	if err := ValidateLogQuery(LogQuery{After: after, Tail: tail}); err != nil {
		return err
	}
	var offset int64
	var lastByte byte
	var hasLastByte bool
	if tail != nil {
		var initial []byte
		if run.LogPath.Valid {
			initial, err = state.ReadRunLog(run)
			if errors.Is(err, store.ErrLogUnavailable) {
				initial = nil
			} else if err != nil {
				return err
			}
		}
		offset, err = FollowLogStart(initial, after, tail)
		if err != nil {
			return err
		}
		if offset > 0 {
			lastByte = initial[offset-1]
			hasLastByte = true
		}
	} else if after != nil && *after > 0 {
		var prev []byte
		var totalSize int64
		if run.LogPath.Valid {
			prev, totalSize, err = state.ReadRunLogRange(run, *after-1, 1)
			if errors.Is(err, store.ErrLogUnavailable) {
				totalSize = 0
			} else if err != nil {
				return err
			}
		}
		if *after > totalSize {
			return UsageError("after must not exceed log size", "")
		}
		offset = *after
		if len(prev) == 1 {
			lastByte = prev[0]
			hasLastByte = true
		}
	}
	followedRunning := activeStoredRun(run)
	stream := timestampStream{atLineStart: offset == 0 || hasLastByte && lastByte == '\n'}
	writeBytes := func(data []byte, start int64, timing []store.TimingRecord) error {
		if timestamps {
			return stream.write(out, data, start, timing, false)
		}
		n, err := out.Write(data)
		if err != nil {
			return err
		}
		if n != len(data) {
			return io.ErrShortWrite
		}
		return nil
	}
	writeUnavailable := func(data []byte) error {
		if timestamps {
			return stream.write(markers, data, 0, nil, true)
		}
		n, err := markers.Write(data)
		if err != nil {
			return err
		}
		if n != len(data) {
			return io.ErrShortWrite
		}
		return nil
	}
	drainRange := func(limit int64) (int64, error) {
		var totalSize int64
		for {
			readMax := int64(followLogReadChunkBytes)
			if limit >= 0 {
				remaining := limit - offset
				if remaining <= 0 {
					_, size, err := state.ReadRunLogRange(run, offset, 0)
					return size, err
				}
				readMax = min(readMax, remaining)
			}
			chunk, size, err := state.ReadRunLogRange(run, offset, readMax)
			if err != nil {
				return 0, err
			}
			totalSize = size
			if len(chunk) == 0 {
				return totalSize, nil
			}
			var timing []store.TimingRecord
			if timestamps {
				timing = state.ReadRunLogTiming(run)
			}
			if err := writeBytes(chunk, offset, timing); err != nil {
				return 0, err
			}
			lastByte = chunk[len(chunk)-1]
			hasLastByte = true
			offset += int64(len(chunk))
			if limit >= 0 && offset >= limit {
				return totalSize, nil
			}
			if int64(len(chunk)) < readMax {
				return totalSize, nil
			}
		}
	}
	markerShown := false
	statusCheck := time.Now().Add(time.Second)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		active := activeStoredRun(run)
		terminal := !active || orphaned
		if run.LogPath.Valid {
			if !terminal && markerShown {
				// Past the 1 MiB live cap; wait for terminal status without re-reading log bytes.
			} else {
				var readErr error
				if followedRunning && !markerShown {
					var totalSize int64
					totalSize, readErr = drainRange(maxFollowLogBytes)
					if readErr == nil {
						overflow := run.LogOverflow || run.LogTruncated || totalSize > maxFollowLogBytes
						if overflow {
							if offset > 0 && hasLastByte && lastByte != '\n' {
								if err := writeUnavailable([]byte("\n")); err != nil {
									return err
								}
							}
							if err := writeUnavailable([]byte("[noon: output past 1 MiB is shown when the run ends]\n")); err != nil {
								return err
							}
							markerShown = true
						}
					}
				}
				if readErr == nil && terminal {
					_, readErr = drainRange(-1)
				}
				if errors.Is(readErr, store.ErrLogUnavailable) {
					if terminal {
						if orphaned {
							return OrphanedRunError(id)
						}
						return MissingRunLogError(RunFromStore(state, run))
					}
				} else if readErr != nil {
					return readErr
				}
			}
		} else if !active {
			return MissingRunLogError(RunFromStore(state, run))
		}
		if orphaned {
			return OrphanedRunError(id)
		}
		if !active {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if !time.Now().Before(statusCheck) {
				run, orphaned, err = inspectStoredRun(state, id)
				if err != nil {
					return err
				}
				statusCheck = time.Now().Add(time.Second)
			}
		}
	}
}

// FollowTarget selects one run and its formatted line prefix for FollowLogs.
type FollowTarget struct {
	RunID  int64
	Prefix string
}

// FollowLogs streams whole lines from multiple runs in read order until every
// selected run (including its lifecycle hook) reaches a terminal state or is orphaned.
func FollowLogs(ctx context.Context, stateDir string, targets []FollowTarget, tail *int, out, markers, notices io.Writer, timestamps bool) error {
	if len(targets) == 0 {
		return nil
	}
	if err := ValidateLogQuery(LogQuery{Tail: tail}); err != nil {
		return err
	}
	state, err := store.OpenExisting(stateDir)
	if err != nil {
		return err
	}
	defer state.Close()

	type followState struct {
		target          FollowTarget
		run             store.Run
		orphaned        bool
		waitingQueued   bool
		initialized     bool
		followedRunning bool
		offset          int64
		markerShown     bool
		done            bool
		pending         []byte
		pendingOffset   int64
	}

	runs := make([]*followState, len(targets))
	for i, target := range targets {
		run, orphaned, err := inspectStoredRun(state, target.RunID)
		if err != nil {
			return err
		}
		fs := &followState{target: target, run: run, orphaned: orphaned}
		if run.Status == "queued" {
			if _, err := fmt.Fprintf(notices, "noon: run %d is queued; waiting for it to start\n", target.RunID); err != nil {
				return err
			}
			fs.waitingQueued = true
		}
		runs[i] = fs
	}

	writeAll := func(w io.Writer, data []byte) error {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n != len(data) {
			return io.ErrShortWrite
		}
		return nil
	}

	writeLine := func(w io.Writer, prefix string, line []byte, lineOffset int64, timing []store.TimingRecord, unavailable bool) error {
		var buf bytes.Buffer
		buf.Grow(len(prefix) + len(line) + 32)
		buf.WriteString(prefix)
		if timestamps {
			var receipt *string
			if !unavailable {
				if millis, ok := store.TimingAt(timing, lineOffset); ok {
					formatted := time.UnixMilli(millis).UTC().Format(store.TimestampLayout)
					receipt = &formatted
				}
			}
			buf.WriteString(LogTimestampLabel(receipt))
			buf.WriteByte(' ')
		}
		buf.Write(line)
		if len(line) == 0 || line[len(line)-1] != '\n' {
			buf.WriteByte('\n')
		}
		return writeAll(w, buf.Bytes())
	}

	emitChunk := func(fs *followState, chunk []byte, start int64, timing []store.TimingRecord) error {
		for pos := 0; pos < len(chunk); {
			nl := bytes.IndexByte(chunk[pos:], '\n')
			if nl < 0 {
				if len(fs.pending) == 0 {
					fs.pendingOffset = start + int64(pos)
				}
				fs.pending = append(fs.pending, chunk[pos:]...)
				return nil
			}
			end := pos + nl + 1
			var line []byte
			var lineStart int64
			if len(fs.pending) > 0 {
				line = append(fs.pending, chunk[pos:end]...)
				lineStart = fs.pendingOffset
				fs.pending = fs.pending[:0]
			} else {
				line = chunk[pos:end]
				lineStart = start + int64(pos)
			}
			if err := writeLine(out, fs.target.Prefix, line, lineStart, timing, false); err != nil {
				return err
			}
			pos = end
		}
		return nil
	}

	flushPending := func(fs *followState) error {
		if len(fs.pending) == 0 {
			return nil
		}
		var timing []store.TimingRecord
		if timestamps && fs.run.LogPath.Valid {
			timing = state.ReadRunLogTiming(fs.run)
		}
		line := fs.pending
		lineStart := fs.pendingOffset
		fs.pending = fs.pending[:0]
		return writeLine(out, fs.target.Prefix, line, lineStart, timing, false)
	}

	initRun := func(fs *followState) error {
		fs.initialized = true
		fs.followedRunning = activeStoredRun(fs.run)
		if tail == nil {
			return nil
		}
		var initial []byte
		if fs.run.LogPath.Valid {
			var err error
			initial, err = state.ReadRunLog(fs.run)
			if errors.Is(err, store.ErrLogUnavailable) {
				initial = nil
			} else if err != nil {
				return err
			}
		}
		offset, err := FollowLogStart(initial, nil, tail)
		if err != nil {
			return err
		}
		fs.offset = offset
		return nil
	}

	drainRange := func(fs *followState, limit int64) (int64, error) {
		var totalSize int64
		for {
			readMax := int64(followLogReadChunkBytes)
			if limit >= 0 {
				remaining := limit - fs.offset
				if remaining <= 0 {
					_, size, err := state.ReadRunLogRange(fs.run, fs.offset, 0)
					return size, err
				}
				readMax = min(readMax, remaining)
			}
			chunk, size, err := state.ReadRunLogRange(fs.run, fs.offset, readMax)
			if err != nil {
				return 0, err
			}
			totalSize = size
			if len(chunk) == 0 {
				return totalSize, nil
			}
			var timing []store.TimingRecord
			if timestamps {
				timing = state.ReadRunLogTiming(fs.run)
			}
			if err := emitChunk(fs, chunk, fs.offset, timing); err != nil {
				return 0, err
			}
			fs.offset += int64(len(chunk))
			if limit >= 0 && fs.offset >= limit {
				return totalSize, nil
			}
			if int64(len(chunk)) < readMax {
				return totalSize, nil
			}
		}
	}

	var orphanedIDs []int64
	var missingErr error
	statusCheck := time.Now().Add(time.Second)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		remaining := 0
		for _, fs := range runs {
			if fs.done {
				continue
			}
			if fs.waitingQueued {
				remaining++
				continue
			}
			if !fs.initialized {
				if err := initRun(fs); err != nil {
					return err
				}
			}
			active := activeStoredRun(fs.run)
			terminal := !active || fs.orphaned
			if fs.run.LogPath.Valid {
				if !terminal && fs.markerShown {
					// Past the 1 MiB live cap; wait for terminal status without re-reading log bytes.
				} else {
					var readErr error
					if fs.followedRunning && !fs.markerShown {
						var totalSize int64
						totalSize, readErr = drainRange(fs, maxFollowLogBytes)
						if readErr == nil {
							overflow := fs.run.LogOverflow || fs.run.LogTruncated || totalSize > maxFollowLogBytes
							if overflow {
								if err := flushPending(fs); err != nil {
									return err
								}
								if err := writeLine(markers, fs.target.Prefix, []byte("[noon: output past 1 MiB is shown when the run ends]\n"), 0, nil, true); err != nil {
									return err
								}
								fs.markerShown = true
							}
						}
					}
					if readErr == nil && terminal {
						_, readErr = drainRange(fs, -1)
					}
					if errors.Is(readErr, store.ErrLogUnavailable) {
						if terminal {
							if err := flushPending(fs); err != nil {
								return err
							}
							if fs.orphaned {
								orphanedIDs = append(orphanedIDs, fs.target.RunID)
							} else if missingErr == nil {
								missingErr = MissingRunLogError(RunFromStore(state, fs.run))
							}
							fs.done = true
							continue
						}
					} else if readErr != nil {
						return readErr
					}
				}
			} else if !active {
				if err := flushPending(fs); err != nil {
					return err
				}
				if fs.orphaned {
					orphanedIDs = append(orphanedIDs, fs.target.RunID)
				} else if missingErr == nil {
					missingErr = MissingRunLogError(RunFromStore(state, fs.run))
				}
				fs.done = true
				continue
			}
			if terminal {
				if err := flushPending(fs); err != nil {
					return err
				}
				if fs.orphaned {
					orphanedIDs = append(orphanedIDs, fs.target.RunID)
				}
				fs.done = true
				continue
			}
			remaining++
		}

		if remaining == 0 {
			if len(orphanedIDs) > 0 {
				return orphanedRunsError(orphanedIDs)
			}
			return missingErr
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			now := time.Now()
			checkActive := !now.Before(statusCheck)
			if checkActive {
				statusCheck = now.Add(time.Second)
			}
			for _, fs := range runs {
				if fs.done {
					continue
				}
				if fs.waitingQueued || checkActive {
					run, orphaned, err := inspectStoredRun(state, fs.target.RunID)
					if err != nil {
						return err
					}
					fs.run = run
					fs.orphaned = orphaned
					if fs.waitingQueued && run.Status != "queued" {
						fs.waitingQueued = false
					}
				}
			}
		}
	}
}

func orphanedRunsError(ids []int64) *Error {
	if len(ids) == 1 {
		return OrphanedRunError(ids[0])
	}
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return &Error{
		Code:    "orphaned",
		Message: fmt.Sprintf("runs %s owner processes exited without recording results", strings.Join(parts, ", ")),
		Hint:    fmt.Sprintf("Record them: noon cancel %s", strings.Join(parts, " ")),
	}
}

// inspectAndMapRun adds the read-only owner check to an active stored run.
func inspectAndMapRun(state *store.Store, run store.Run) (Run, error) {
	if !activeStoredRun(run) {
		return mapRunFromStore(state, run), nil
	}
	current, orphaned, err := inspectStoredRun(state, run.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return mapRunFromStore(state, run), nil
	}
	if err != nil {
		return Run{}, err
	}
	mapped := mapRunFromStore(state, current)
	mapped.Orphaned = orphaned
	return mapped, nil
}

// inspectStoredRun checks the same owner identity as recovery, but never writes.
// Re-read after a failed identity check so a normal finish is not called orphaned.
func inspectStoredRun(state *store.Store, id int64) (store.Run, bool, error) {
	run, err := state.RunByID(id)
	if err != nil || !activeStoredRun(run) {
		return run, false, err
	}
	alive, err := runner.ProcessOwnerAlive(int(run.OwnerPID.Int64), run.OwnerStart.String)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return run, false, err
	}
	if alive {
		return run, false, nil
	}
	run, err = state.RunByID(id)
	return run, err == nil && activeStoredRun(run), err
}

func activeStoredRun(run store.Run) bool {
	return run.Status == "running" || (run.HookStatus.Valid && run.HookStatus.String == "running")
}

// IsMissingRun reports a run lookup that did not find a stored row.
func IsMissingRun(err error) bool { return errors.Is(err, sql.ErrNoRows) }

// ValidLogText repairs invalid UTF-8 for JSON string output.
func ValidLogText(data []byte) string { return strings.ToValidUTF8(string(data), "\uFFFD") }

// IsMissingLog reports a run whose retained log is unavailable.
func IsMissingLog(err error) bool { return errors.Is(err, store.ErrLogUnavailable) }

// NoDatabase reports whether inspection found no store.
func NoDatabase(err error) bool { return errors.Is(err, store.ErrNoDatabase) }

// RelativeTime formats a stored run timestamp relative to now.
func RelativeTime(value *string, now time.Time) string {
	if value == nil {
		return "—"
	}
	at, err := time.Parse(store.TimestampLayout, *value)
	if err != nil {
		return "—"
	}
	elapsed := now.Sub(at)
	if elapsed < 0 {
		return "in " + shortDuration(-elapsed)
	}
	if elapsed < time.Minute {
		return "now"
	}
	return shortDuration(elapsed) + " ago"
}

func shortDuration(value time.Duration) string {
	if value < time.Minute {
		return fmt.Sprintf("%ds", max(1, int(value.Round(time.Second)/time.Second)))
	}
	if value < time.Hour {
		return fmt.Sprintf("%dm", int(value/time.Minute))
	}
	if value < 24*time.Hour {
		return fmt.Sprintf("%dh", int(value/time.Hour))
	}
	return fmt.Sprintf("%dd", int(value/(24*time.Hour)))
}

// DurationText formats stored elapsed time compactly for human output. Runs
// under a second keep milliseconds rather than rounding to "0s".
func DurationText(durationMS *int64) string {
	if durationMS == nil {
		return "—"
	}
	value := time.Duration(*durationMS) * time.Millisecond
	if value < time.Second {
		return value.String()
	}
	return value.Round(time.Second).String()
}

// ResultCounts returns human count phrases ("1 finding", "2 findings",
// "1 artifact", "3 artifacts") for non-empty result collections.
func ResultCounts(result *JobResult) []string {
	if result == nil {
		return nil
	}
	var details []string
	if n := len(result.Findings); n == 1 {
		details = append(details, "1 finding")
	} else if n > 1 {
		details = append(details, fmt.Sprintf("%d findings", n))
	}
	if n := len(result.Artifacts); n == 1 {
		details = append(details, "1 artifact")
	} else if n > 1 {
		details = append(details, fmt.Sprintf("%d artifacts", n))
	}
	return details
}
