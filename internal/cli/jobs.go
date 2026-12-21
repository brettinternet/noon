package cli

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/config"
	urfave "github.com/urfave/cli/v3"
)

func listJobs(_ context.Context, cmd *urfave.Command) error { return inspectJobs(cmd) }

func inspectJobs(cmd *urfave.Command) error {
	if err := noArgs(cmd); err != nil {
		return err
	}
	values, err := input(cmd)
	if err != nil {
		return err
	}
	now := time.Now()
	view, err := app.ListJobs(values, now)
	if err != nil {
		return err
	}
	if cmd.Bool("json") {
		return emit(cmd, map[string]any{"project": view.Project, "jobs": view.Jobs})
	}
	style := styleFor(cmd, cmd.Writer)
	if config.IsUserProject(view.Project.Path, values.UserConfigDir) {
		fmt.Fprintf(cmd.Writer, "user · %s\n", view.Project.Path)
	}
	fmt.Fprintf(cmd.Writer, "Scheduler %s\n", style.render(view.Project.Scheduler, view.Project.Scheduler))
	if view.Project.ConfigError != "" {
		fmt.Fprintf(cmd.Writer, "%s %s\n", style.render("Config error:", "failed"), cell(view.Project.ConfigError, 240))
	}
	if len(view.Jobs) == 0 {
		fmt.Fprintln(cmd.Writer, "No jobs. Add one with: "+style.render(humanText(guidance(cmd, `noon add tests "weekdays at 9am" -- task test`)), "heading"))
	} else {
		style.printJobs(cmd.Writer, view.Jobs, now, cmd.Bool("wide"))
	}
	changed, scheduled := 0, false
	for _, job := range view.Jobs {
		if job.Approval == "needs_approval" {
			changed++
		}
		if job.Schedule != nil {
			scheduled = true
		}
	}
	switch {
	case view.Project.Enabled && changed > 0:
		fmt.Fprintf(cmd.Writer, "%d shared jobs changed since you enabled this project. Suggested action: %s\n", changed, style.render(humanText(guidance(cmd, "noon enable")), "heading"))
	case !view.Project.Enabled && scheduled:
		fmt.Fprintln(cmd.Writer, "Not enabled for background runs. Suggested action: "+style.render(humanText(guidance(cmd, "noon enable")), "heading"))
	}
	return nil
}

func (s humanStyle) printJobs(out io.Writer, jobs []app.Job, now time.Time, wide bool) {
	rows := [][]tableCell{{{"JOB", "heading"}, {"SCHEDULE", "heading"}, {"NEXT", "heading"}, {"LAST", "heading"}, {"COMMAND", "heading"}}}
	overrides := 0
	for _, job := range jobs {
		scheduled, next := "manual", "-"
		if job.Once != nil {
			if job.Ended && job.Temporary != nil && job.Temporary.EndedAt != nil {
				scheduled = "once · ended " + job.Temporary.EndedAt.Format("2006-01-02 15:04")
			} else {
				scheduled = "once"
			}
		} else {
			if job.Schedule != nil {
				scheduled = *job.Schedule
				if job.SplayOffset != "" {
					scheduled += " +" + job.SplayOffset
				}
				if job.Jitter != "" {
					scheduled += " ~" + job.Jitter
				}
			}
			if job.Temporary != nil {
				if job.Ended && job.Temporary.EndedAt != nil {
					scheduled += " · temporary, ended " + job.Temporary.EndedAt.Format("2006-01-02 15:04")
				} else if job.Until != nil {
					scheduled += " · temporary until " + job.Until.Format("2006-01-02 15:04")
				}
			} else if job.Until != nil {
				scheduled += " until " + job.Until.Format("2006-01-02 15:04")
			}
		}
		if job.Temporary != nil && job.Ended {
			next = "ended"
		} else if !job.PlatformSupported {
			next = "other platform"
		} else if job.Paused {
			next = job.PauseStatus()
		} else if job.Approval == "needs_approval" {
			next = "needs approval"
		} else if !job.Enabled {
			next = "disabled"
		} else if job.Ended {
			next = "ended"
		} else if job.NextAt != nil {
			next = formatNextCell(*job.NextAt, now)
		}
		command := ""
		if job.Prompt != nil || job.PromptFile != nil {
			command = promptDescription(job.Agent, job.Prompt, job.PromptFile)
		} else {
			switch run := job.Run.(type) {
			case string:
				command = run
			case []string:
				quoted := make([]string, len(run))
				for i, arg := range run {
					quoted[i] = strconv.Quote(arg)
				}
				command = strings.Join(quoted, " ")
			}
		}
		lastRole := ""
		if job.LastRun != nil && job.LastRun.Status != "queued" {
			lastRole = runDisplayStatus(*job.LastRun)
		}
		rows = append(rows, []tableCell{{job.Name, "heading"}, {scheduled, ""}, {next, nextRole(job, next)}, {lastRunCell(job.LastRun, now), lastRole}, {command, ""}})
		if job.Overrides {
			overrides++
		}
	}
	width := outputWidth(out)
	if wide {
		width = 0
	}
	s.printBoundedRows(out, rows, "  ", width, 0)
	fmt.Fprintf(out, "%d jobs · %d overrides\n", len(jobs), overrides)
}

func formatNextStamp(at, now time.Time) string {
	if at.Sub(now) >= 7*24*time.Hour {
		return at.Format("2006-01-02 15:04")
	}
	return at.Format("Mon 15:04")
}

func formatNextCell(at, now time.Time) string {
	until := at.Sub(now)
	var amount int64
	var suffix string
	switch {
	case until >= 48*time.Hour:
		amount, suffix = int64(until/(24*time.Hour)), "d"
	case until >= time.Hour:
		amount, suffix = int64(until/time.Hour), "h"
	default:
		amount, suffix = int64(until/time.Minute), "m"
		if amount < 1 {
			amount = 1
		}
	}
	return fmt.Sprintf("%s (in %d%s)", formatNextStamp(at, now), amount, suffix)
}

func lastRunCell(run *app.Run, now time.Time) string {
	if run == nil || run.Status == "queued" {
		return "never"
	}
	at := run.StartedAt
	if at == nil {
		at = run.FinishedAt
	}
	relative := app.RelativeTime(at, now)
	if run.Status == "running" {
		status := runDisplayStatus(*run)
		if run.StartedAt == nil {
			return status
		}
		started, err := time.Parse(time.RFC3339Nano, *run.StartedAt)
		if err != nil {
			return status
		}
		elapsed := max(time.Duration(0), now.Sub(started))
		if elapsed < time.Minute {
			return fmt.Sprintf("%s %ds", status, max(0, int(elapsed.Round(time.Second)/time.Second)))
		}
		if elapsed < time.Hour {
			return fmt.Sprintf("%s %dm", status, int(elapsed/time.Minute))
		}
		if elapsed < 24*time.Hour {
			return fmt.Sprintf("%s %dh", status, int(elapsed/time.Hour))
		}
		return fmt.Sprintf("%s %dd", status, int(elapsed/(24*time.Hour)))
	}
	if run.Status == "succeeded" {
		return "✓ " + relative + " (" + app.DurationText(run.DurationMS) + ")"
	}
	if run.ExitCode != nil {
		return fmt.Sprintf("✗ exit %d · %s", *run.ExitCode, relative)
	}
	return "✗ " + run.Status + " · " + relative
}

func runDisplayStatus(run app.Run) string {
	if run.Status == "running" && run.Orphaned {
		return "orphaned"
	}
	return run.Status
}

// Render control and non-ASCII characters as escapes so terminal controls and
// wide glyphs cannot defeat the table's column budget.
func promptDescription(agent string, prompt, promptFile *string) string {
	if promptFile != nil {
		return agent + ": " + *promptFile
	}
	firstLine, _, _ := strings.Cut(*prompt, "\n")
	return agent + ": " + firstLine + "…"
}

func cell(text string, width int) string {
	var b strings.Builder
	for _, r := range text {
		if (r >= 32 && r < 127 || r == '…' || r == '—' || r == '✓' || r == '✗' || r == '·') && !unicode.IsControl(r) {
			b.WriteRune(r)
		} else {
			b.WriteString(strconv.QuoteRuneToASCII(r)[1 : len(strconv.QuoteRuneToASCII(r))-1])
		}
	}
	runes := []rune(b.String())
	if width >= 0 && len(runes) > width {
		if width <= 3 {
			return strings.Repeat(".", max(0, width))
		}
		return string(runes[:width-3]) + "..."
	}
	return string(runes)
}

// nextRole styles every pause status, including its end time, as paused.
func nextRole(job app.Job, next string) string {
	if job.Paused {
		return "paused"
	}
	return next
}

func nextRuns(_ context.Context, cmd *urfave.Command) error {
	values, err := input(cmd)
	if err != nil {
		return err
	}
	now, limit := time.Now(), int(cmd.Int("limit"))
	var timezone string
	var occurrences []app.Occurrence
	if cmd.IsSet("schedule") {
		if cmd.Args().Len() > 0 {
			return usageError("--schedule excludes job names", "Use noon next NAME or noon next --schedule EXPR")
		}
		parsed, err := parseScheduleArg(cmd.String("schedule"))
		if err != nil {
			return err
		}
		if values.Timezone != nil {
			timezone = *values.Timezone
		} else {
			cfg, err := config.Load(values)
			if err != nil {
				return configError(err)
			}
			timezone = cfg.Timezone
		}
		loc, err := time.LoadLocation(timezone)
		if err != nil {
			return configError(err)
		}
		if occurrences, err = app.PreviewSchedule(parsed, loc, now, limit); err != nil {
			return err
		}
	} else {
		view, err := app.ListJobs(values, now)
		if err != nil {
			return err
		}
		timezone = view.Project.Timezone
		if occurrences, err = app.Upcoming(view, uniqueTargets(cmd.Args().Slice()), limit); err != nil {
			return err
		}
	}
	if occurrences == nil {
		occurrences = []app.Occurrence{}
	}
	if cmd.Bool("json") {
		return emit(cmd, map[string]any{"timezone": timezone, "occurrences": occurrences})
	}
	if len(occurrences) == 0 {
		fmt.Fprintln(cmd.Writer, "No upcoming runs.")
	}
	style := styleFor(cmd, cmd.Writer)
	for _, item := range occurrences {
		line := item.At.Format("Mon 2006-01-02 15:04")
		if item.Job != "" {
			line += "  " + style.render(item.Job, "heading")
		}
		fmt.Fprintln(cmd.Writer, line)
	}
	return nil
}
