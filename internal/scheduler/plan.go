// Package scheduler plans scheduled work without performing I/O or reading a clock.
package scheduler

import (
	"cmp"
	"slices"
	"time"

	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/schedule"
)

type JobKey struct {
	Project int64
	Job     string
}

// JobInput is a validated job. Active includes project opt-in, approval and pause
// state. Nil Location means UTC, as in schedule.Next.
type JobInput struct {
	Key         JobKey
	Schedule    *schedule.Schedule // nil means manual
	ProjectPath string
	Splay       time.Duration
	Jitter      time.Duration
	Until       *time.Time
	Location    *time.Location
	Active      bool
	HoldQueued  bool      // paused one-time job: hold queued run without cancelling or starting
	Missed      string    // run_once | skip
	Resumed     time.Time // end of a pause that expired with no schedule state; zero otherwise
	Overlap     string    // skip | queue
	Parallel    bool      // may run beside other jobs in its project
}

type JobState struct {
	Key         JobKey
	ScheduleKey string
	NextAt      time.Time
}

type Run struct {
	ID           int64
	Key          JobKey
	Status       string
	DueAt        time.Time
	ExpiresAt    time.Time
	NeverExpires bool
}

type NewRun struct {
	Key                JobKey
	Status, Trigger    string
	ScheduledAt, DueAt time.Time
}

// Due returns state changes and at most one occurrence per scheduled job.
// Inputs are snapshots with unique job/state keys and run IDs, and are never
// mutated. Callers must apply the returned changes atomically before replanning.
// Reactivation commands must delete state so reactivation behaves as first sight.
func Due(now time.Time, jobs []JobInput, states []JobState, runs []Run) (upsert []JobState, remove []JobKey, create []NewRun) {
	previous := make(map[JobKey]JobState, len(states))
	for _, state := range states {
		previous[state.Key] = state
	}
	running, queued := map[JobKey]bool{}, map[JobKey]bool{}
	for _, run := range runs {
		if run.Status == "running" {
			running[run.Key] = true
		} else if run.Status == "queued" && !run.DueAt.After(now) {
			queued[run.Key] = true
		}
	}
	retained := make(map[JobKey]bool, len(jobs))
	for _, job := range jobs {
		if !job.Active || job.Schedule == nil || (job.Until != nil && !now.Before(*job.Until)) {
			continue
		}
		retained[job.Key] = true
		loc := job.Location
		if loc == nil {
			loc = time.UTC
		}
		key := schedule.StateKey(job.Schedule.String(), loc.String(), job.ProjectPath, job.Key.Job, job.Splay, job.Jitter)
		state, exists := previous[job.Key]
		seeded := false
		if !exists || state.ScheduleKey != key {
			if job.Resumed.IsZero() || !job.Resumed.Before(now) {
				nominal, _ := job.Schedule.NextEffective(now, loc, job.ProjectPath, job.Key.Job, job.Splay, job.Jitter, time.Time{})
				upsert = append(upsert, JobState{job.Key, key, nominal})
				continue
			}
			// Occurrences inside an expired pause never count as missed; later
			// ones missed while the scheduler was offline follow the missed policy.
			nominal, _ := job.Schedule.AfterPause(job.Resumed, loc, job.ProjectPath, job.Key.Job, job.Splay, job.Jitter)
			state, seeded = JobState{job.Key, key, nominal}, true
		}
		effective := schedule.EffectiveStart(job.ProjectPath, job.Key.Job, state.NextAt, job.Splay, job.Jitter)
		if effective.After(now) || (job.Until != nil && !effective.Before(*job.Until)) {
			if seeded {
				upsert = append(upsert, state)
			}
			continue
		}
		run := NewRun{job.Key, "queued", "schedule", state.NextAt, effective}
		if now.Sub(effective) > time.Minute {
			run.DueAt = now
			if job.Missed == "skip" {
				run.Status = "missed"
			} else {
				run.Trigger = "catch_up"
			}
		}
		if run.Status == "queued" && (queued[job.Key] || (running[job.Key] && job.Overlap != "queue")) {
			run.Status = "skipped"
		}
		create = append(create, run)
		if run.Trigger == "catch_up" || run.Status == "missed" {
			intervalPhase := time.Time{}
			if _, interval := job.Schedule.Interval(); interval {
				intervalPhase = state.NextAt
			}
			state.NextAt, _ = job.Schedule.NextEffective(now, loc, job.ProjectPath, job.Key.Job, job.Splay, job.Jitter, intervalPhase)
		} else {
			state.NextAt = job.Schedule.Next(state.NextAt, loc)
		}
		upsert = append(upsert, state)
	}
	for _, state := range states {
		if !retained[state.Key] {
			remove = append(remove, state.Key)
		}
	}
	return
}

// Dispatch cancels ineligible queued work, expires old work, and fills capacity
// up to config.DefaultMaxConcurrentRuns in (DueAt, ID) order. All running work
// counts, including foreground runs and runs whose jobs have since been removed
// or disabled. Cancellation takes precedence over expiry; neither operation
// stops an already-running process.
//
// A project runs either one exclusive job or any number of parallel jobs, each
// job at most once. A waiting exclusive run holds back later runs in its project
// so a stream of parallel work cannot starve it.
func Dispatch(now time.Time, jobs []JobInput, runs []Run) (start, expire, cancel []int64) {
	return DispatchWithLimit(now, jobs, runs, config.DefaultMaxConcurrentRuns)
}

// DispatchWithLimit behaves like Dispatch with a caller-supplied global
// concurrent-run ceiling. Values <= 0 default to config.DefaultMaxConcurrentRuns.
func DispatchWithLimit(now time.Time, jobs []JobInput, runs []Run, maxConcurrent int) (start, expire, cancel []int64) {
	if maxConcurrent <= 0 {
		maxConcurrent = config.DefaultMaxConcurrentRuns
	}
	active := make(map[JobKey]bool, len(jobs))
	held := make(map[JobKey]bool, len(jobs))
	parallel := make(map[JobKey]bool, len(jobs))
	for _, job := range jobs {
		notEnded := job.Until == nil || now.Before(*job.Until)
		active[job.Key] = job.Active && notEnded
		held[job.Key] = job.HoldQueued && notEnded
		parallel[job.Key] = job.Parallel
	}
	busy := map[int64]int{}          // running runs per project
	exclusive := map[int64]bool{}    // an exclusive run is running
	barrier := map[int64]bool{}      // an exclusive run is waiting
	runningJobs := map[JobKey]bool{} // jobs with a running run
	running := 0
	begin := func(key JobKey) {
		busy[key.Project]++
		exclusive[key.Project] = exclusive[key.Project] || !parallel[key]
		runningJobs[key] = true
		running++
	}
	var pending []Run
	for _, run := range runs {
		switch run.Status {
		case "running":
			begin(run.Key)
		case "queued":
			pending = append(pending, run)
		}
	}
	slices.SortFunc(pending, func(a, b Run) int {
		if order := a.DueAt.Compare(b.DueAt); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	for _, run := range pending {
		switch {
		case !active[run.Key] && !held[run.Key]:
			cancel = append(cancel, run.ID)
		case runExpired(now, run):
			expire = append(expire, run.ID)
		case held[run.Key]:
		case run.DueAt.After(now) || barrier[run.Key.Project]:
		case parallel[run.Key]:
			if !exclusive[run.Key.Project] && !runningJobs[run.Key] && running < maxConcurrent {
				start = append(start, run.ID)
				begin(run.Key)
			}
		case busy[run.Key.Project] == 0 && running < maxConcurrent:
			start = append(start, run.ID)
			begin(run.Key)
		default:
			barrier[run.Key.Project] = true
		}
	}
	return
}

func runExpired(now time.Time, run Run) bool {
	if run.NeverExpires {
		return false
	}
	expiresAt := run.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = run.DueAt.Add(time.Hour)
	}
	return now.After(expiresAt)
}
