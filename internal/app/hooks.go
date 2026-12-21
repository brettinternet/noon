package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/runner"
	"github.com/brettinternet/noon/internal/store"
	"github.com/charmbracelet/x/ansi"
)

const maxHookOutputBytes = 64 << 10

// HookResult describes the lifecycle command selected for a completed run.
type HookResult struct {
	Event, Status string
	ExitCode      *int
}

type hookPayload struct {
	SchemaVersion int `json:"schema_version"`
	Project       struct {
		Path string `json:"path"`
		Name string `json:"name"`
	} `json:"project"`
	Run                 Run     `json:"run"`
	PreviousStatus      *string `json:"previous_status"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
}

// HookOptions controls shutdown cancellation for lifecycle hook execution.
type HookOptions struct {
	KillGrace time.Duration
	ForceKill <-chan struct{}
}

// FinishRunWithHook records the run's terminal result and, when configured,
// executes its matching hook after that durable transition. A non-empty
// publicURL, the web viewer's base, gives the hook NOON_RUN_URL.
func FinishRunWithHook(state *store.Store, run store.Run, project string, job config.Job, hookEnvironment []string, publicURL string, outcome store.Outcome) (*HookResult, error) {
	return FinishRunWithHookContext(context.Background(), state, run, project, job, hookEnvironment, publicURL, outcome, HookOptions{})
}

// FinishRunWithHookContext records the run's terminal result and executes any
// matching hook using ctx for shutdown cancellation and options for escalation.
func FinishRunWithHookContext(ctx context.Context, state *store.Store, run store.Run, project string, job config.Job, hookEnvironment []string, publicURL string, outcome store.Outcome, options HookOptions) (*HookResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	event, command := matchingHook(outcome.Status, job)
	var previousStatus string
	var consecutiveFailures int
	var lookupErr error
	if command != nil {
		// Snapshot while this run still owns the running slot, not after FinishRun
		// permits a subsequent execution to complete.
		previousStatus, consecutiveFailures, lookupErr = state.PreviousResults(run.ProjectID, run.Job, run.ID)
		switch outcome.Status {
		case "succeeded":
			consecutiveFailures = 0
		case "failed", "timed_out":
			consecutiveFailures++
		} // A noop neither counts nor resets the streak.
		if lookupErr == nil {
			outcome.HookEvent = event
		}
	} else if outcome.Status == "interrupted" && run.Trigger != "manual" {
		outcome.HookPending = true
	}
	finishErr := state.FinishRun(run.ID, run.ProjectID, run.Job, outcome)
	if err := errors.Join(lookupErr, finishErr); err != nil {
		return nil, err
	}
	if command == nil {
		return nil, nil
	}
	stored, err := state.RunByID(run.ID)
	if err != nil {
		return nil, err
	}
	return runHook(ctx, state, stored, project, job, event, command, previousStatus, consecutiveFailures, hookEnvironment, publicURL, options)
}

// HasIncompleteHook reports whether job configures an on_incomplete hook.
func HasIncompleteHook(job config.Job) bool {
	return hasHook(job.OnIncomplete)
}

// ExecutePendingIncompleteHook runs on_incomplete for a background run whose
// hook has already been claimed as running by the scheduler.
func ExecutePendingIncompleteHook(ctx context.Context, state *store.Store, run store.Run, project string, job config.Job, baseEnvironment []string, publicURL string, options HookOptions) (*HookResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !hasHook(job.OnIncomplete) {
		return nil, nil
	}
	previousStatus, consecutiveFailures, err := state.PreviousResults(run.ProjectID, run.Job, run.ID)
	if err != nil {
		return nil, err
	}
	stored, err := state.RunByID(run.ID)
	if err != nil {
		return nil, err
	}
	// Incomplete hooks run with the job's base environment without env_file values.
	hookEnv := JobEnvironment(project, job, baseEnvironment)
	return runHook(ctx, state, stored, project, job, "on_incomplete", job.OnIncomplete, previousStatus, consecutiveFailures, hookEnv, publicURL, options)
}

func runHook(ctx context.Context, state *store.Store, stored store.Run, project string, job config.Job, event string, command any, previousStatus string, consecutiveFailures int, hookEnvironment []string, publicURL string, options HookOptions) (*HookResult, error) {
	payload := hookPayload{SchemaVersion: 1, Run: RunFromStore(state, stored), ConsecutiveFailures: consecutiveFailures}
	if previousStatus != "" {
		payload.PreviousStatus = &previousStatus
	}
	payload.Project.Path = project
	payload.Project.Name = filepath.Base(project)
	stdin, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode %s hook input: %w", event, err)
	}
	if hookEnvironment == nil {
		hookEnvironment = JobEnvironment(project, job, os.Environ())
	}
	env := SetEnv(hookEnvironment, "NOON_PROJECT", project)
	env = SetEnv(env, ansi.ProgramResumeTokenEnv, "")
	env = SetEnv(env, "NOON_JOB", job.Name)
	env = SetEnv(env, "NOON_RUN_ID", strconv.FormatInt(stored.ID, 10))
	runURL := ""
	if publicURL != "" {
		runURL = publicURL + "/runs/" + strconv.FormatInt(stored.ID, 10)
	}
	// Empty unsets it, so an inherited value never leaks into the hook.
	env = SetEnv(env, "NOON_RUN_URL", runURL)
	sessionID := ""
	if stored.AgentSessionID.Valid {
		sessionID = stored.AgentSessionID.String
	}
	env = SetEnv(env, "NOON_AGENT_SESSION_ID", sessionID)
	env = SetEnv(env, "NOON_DEPTH", strconv.Itoa(stored.Depth+1))
	if eventPath, ok := state.EventFilePath(stored); ok {
		env = SetEnv(env, "NOON_EVENT_FILE", eventPath)
	} else {
		env = SetEnv(env, "NOON_EVENT_FILE", "")
	}
	if event != "on_incomplete" {
		if resultPath, ok := state.ResultFilePath(stored); ok && stored.ResultStatus.Valid && stored.ResultStatus.String == "ok" {
			env = SetEnv(env, "NOON_RESULT_FILE", resultPath)
		} else {
			env = SetEnv(env, "NOON_RESULT_FILE", "")
		}
	} else {
		env = SetEnv(env, "NOON_RESULT_FILE", "")
	}
	env = SetEnv(env, "NOON_TRIGGER", stored.Trigger)
	env = SetEnv(env, "NOON_STATUS", stored.Status)
	env = SetEnv(env, "NOON_PREVIOUS_STATUS", previousStatus)
	env = SetEnv(env, "NOON_CONSECUTIVE_FAILURES", strconv.Itoa(consecutiveFailures))
	exitCode := 125
	if stored.ExitCode.Valid {
		exitCode = int(stored.ExitCode.Int64)
	}
	env = SetEnv(env, "NOON_EXIT_CODE", strconv.Itoa(exitCode))
	logPath, hasLog := state.RunLogFilePath(stored)
	if hasLog {
		env = SetEnv(env, "NOON_LOG_FILE", logPath)
	} else {
		env = SetEnv(env, "NOON_LOG_FILE", "")
	}

	killGrace := options.KillGrace
	if killGrace <= 0 {
		killGrace = 5 * time.Second
	}
	capture := &hookCapture{}
	result := runner.Run(ctx, runner.Spec{
		Argv: hookArgv(command), Dir: job.CWD, Env: env, Stdin: bytes.NewReader(stdin),
		Stdout: capture, Stderr: capture, Timeout: 30 * time.Second, KillGrace: killGrace,
		ForceKill: options.ForceKill,
	})
	status := "failed"
	hookExitCode := result.ExitCode
	switch {
	case result.TimedOut:
		status = "timed_out"
	case !result.Cancelled && result.StartError == nil && result.ExitCode == 0:
		status = "ok"
	}
	hookResult := &HookResult{Event: event, Status: status, ExitCode: &hookExitCode}
	if err := state.CompleteHookWithTiming(stored.ID, event, status, &hookExitCode, capture.Bytes(), capture.Timing()); err != nil {
		return hookResult, err
	}
	return hookResult, nil
}

func matchingHook(status string, job config.Job) (string, any) {
	switch status {
	case "succeeded":
		if hasHook(job.OnSuccess) {
			return "on_success", job.OnSuccess
		}
	case "failed", "timed_out":
		if hasHook(job.OnFailure) {
			return "on_failure", job.OnFailure
		}
	case "noop":
		if hasHook(job.OnNoop) {
			return "on_noop", job.OnNoop
		}
	}
	return "", nil
}

func hasHook(command any) bool {
	switch value := command.(type) {
	case string:
		return value != ""
	case []string:
		return len(value) > 0
	default:
		return false
	}
}

func hookArgv(command any) []string {
	switch value := command.(type) {
	case string:
		return []string{"/bin/sh", "-c", value}
	case []string:
		return append([]string(nil), value...)
	default:
		return nil
	}
}

type hookCapture struct {
	mu          sync.Mutex
	data        []byte
	timing      []store.TimingRecord
	lastByte    byte
	hasLastByte bool
	now         func() time.Time
}

func (w *hookCapture) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if remaining := maxHookOutputBytes - len(w.data); remaining > 0 {
		chunk := p[:min(len(p), remaining)]
		at := time.Now()
		if w.now != nil {
			at = w.now()
		}
		start := int64(len(w.data))
		w.timing = append(w.timing, store.TimingRecordsForChunk(start, chunk, w.lastByte, w.hasLastByte, at.UnixMilli())...)
		w.data = append(w.data, chunk...)
		if len(chunk) > 0 {
			w.lastByte, w.hasLastByte = chunk[len(chunk)-1], true
		}
	}
	return len(p), nil
}

func (w *hookCapture) Bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.data)
}

func (w *hookCapture) Timing() []store.TimingRecord {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.timing)
}
