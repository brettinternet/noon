package app

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/store"
)

// Enable approves the complete validated snapshot before any background use.
func Enable(cfg config.Config, now time.Time) (Project, []string, error) {
	project := Project{Path: cfg.Project, Timezone: cfg.Timezone, Scheduler: "offline"}
	digests := map[string]string{}
	approved := []string{}
	for name, job := range cfg.Jobs {
		if job.Shared {
			digests[name] = job.Digest
			approved = append(approved, name)
		}
	}
	slices.Sort(approved)
	state, err := store.Open(cfg.StateDir)
	if err != nil {
		return project, nil, err
	}
	defer state.Close()
	if err := state.EnableProject(cfg.Project, cfg.ConfigFile, digests, now); err != nil {
		return project, nil, err
	}
	project.Enabled = true
	if record, exists, err := state.SchedulerInfo(); err != nil {
		return project, nil, err
	} else if exists {
		if heartbeat, err := time.Parse(store.TimestampLayout, record.HeartbeatAt); err == nil && store.HeartbeatAlive(heartbeat, now) {
			project.Scheduler = "running"
		}
	}
	return project, approved, nil
}

func Disable(cfg config.Config, now time.Time) (Project, error) {
	project := Project{Path: cfg.Project, Timezone: cfg.Timezone, Scheduler: "offline"}
	state, err := store.Open(cfg.StateDir)
	if err != nil {
		return project, err
	}
	defer state.Close()
	return project, state.DisableProject(cfg.Project, now)
}

// Enabled reports whether state records cfg.Project as enabled, without creating state.
func Enabled(cfg config.Config) (bool, error) {
	state, err := store.OpenExisting(cfg.StateDir)
	if errors.Is(err, store.ErrNoDatabase) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer state.Close()
	approval, err := state.ApprovalForProject(cfg.Project)
	return approval.Enabled, err
}

// WithApprovals enriches an inspection without creating or migrating state.
func WithApprovals(view Inspection) (Inspection, error) {
	state, err := store.OpenExisting(view.StateDir)
	if errors.Is(err, store.ErrNoDatabase) {
		return view, nil
	}
	if err != nil {
		return Inspection{}, err
	}
	defer state.Close()
	return withApprovals(state, view)
}

func withApprovals(state *store.Store, view Inspection) (Inspection, error) {
	if state == nil {
		return view, nil
	}
	approval, err := state.ApprovalForProject(view.Project.Path)
	if err != nil {
		return Inspection{}, err
	}
	view.Project.ID = approval.ID
	view.Project.Enabled = approval.Enabled
	for i := range view.Jobs {
		job := &view.Jobs[i]
		if job.HasWebhook && approval.ID > 0 {
			job.WebhookPath = fmt.Sprintf("/hooks/%d/%s", approval.ID, job.Name)
		}
		if job.Shared && approval.Enabled && approval.Approvals[job.Name] == job.Digest {
			job.Approval = "approved"
		}
	}
	return view, nil
}
