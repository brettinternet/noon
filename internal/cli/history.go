package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/config"
	urfave "github.com/urfave/cli/v3"
)

func historyRuns(_ context.Context, cmd *urfave.Command) error {
	limit := cmd.Int("limit")
	statuses := cmd.StringSlice("status")
	values, err := input(cmd)
	if err != nil {
		return err
	}
	job := ""
	if cmd.Args().Len() == 1 {
		job = cmd.Args().First()
	}
	history, err := app.ListRunsForJobs(values, uniqueTargets(cmd.Args().Slice()), statuses, limit)
	if err != nil {
		return err
	}
	runs := history.Runs
	if cmd.Bool("json") {
		return emit(cmd, map[string]any{"runs": runs})
	}
	style := styleFor(cmd, cmd.Writer)
	if len(runs) == 0 {
		if len(statuses) > 0 {
			if job != "" {
				fmt.Fprintf(cmd.Writer, "No runs of %s match --status %s.\n", job, strings.Join(statuses, ","))
			} else {
				fmt.Fprintf(cmd.Writer, "No runs match --status %s.\n", strings.Join(statuses, ","))
			}
		} else if job != "" {
			fmt.Fprintf(cmd.Writer, "No runs of %s yet. Suggested action: %s\n", cell(job, -1), style.render(humanText(guidance(cmd, "noon run")+" "+shellArgument(job)), "heading"))
		} else {
			fmt.Fprintln(cmd.Writer, "No runs yet. Suggested action: "+style.render(humanText(guidance(cmd, "noon run")), "heading")+" (list jobs to run)")
		}
		return nil
	}
	style.printHistory(cmd.Writer, runs, time.Now())
	return nil
}

func (s humanStyle) printHistory(out io.Writer, runs []app.Run, now time.Time) {
	rows := make([][]tableCell, 1, len(runs)+1)
	rows[0] = []tableCell{{"RUN", "heading"}, {"JOB", "heading"}, {"STATUS", "heading"}, {"TRIGGER", "heading"}, {"STARTED", "heading"}, {"DURATION", "heading"}, {"EXIT", "heading"}}
	for _, run := range runs {
		exit := "—"
		if run.ExitCode != nil {
			exit = strconv.Itoa(*run.ExitCode)
		}
		status := runDisplayStatus(run)
		row := []tableCell{
			{strconv.FormatInt(run.ID, 10), ""}, {run.Job, "heading"}, {status, status}, {run.Trigger, ""},
			{app.RelativeTime(run.StartedAt, now), ""}, {app.DurationText(run.DurationMS), ""}, {exit, ""},
		}
		rows = append(rows, row)
	}
	s.printBoundedRows(out, rows, "  ", outputWidth(out), 0, 1)
}

func runLogs(ctx context.Context, cmd *urfave.Command) error {
	rawArgs := cmd.Args().Slice()
	multi := len(rawArgs) > 1
	follow := cmd.Bool("follow")
	pathOnly := cmd.Bool("path")
	statuses := cmd.StringSlice("status")
	statusSet := cmd.IsSet("status")
	if err := app.ValidateRunStatuses(statuses); err != nil {
		return err
	}
	sectionSet := cmd.IsSet("section")
	tailSet := cmd.IsSet("tail")
	afterSet := cmd.IsSet("after-cursor")
	matchSet := cmd.IsSet("match")
	contextSet := cmd.IsSet("context")
	limitSet := cmd.IsSet("limit-bytes")
	hasSelection := sectionSet || tailSet || afterSet || matchSet || contextSet || limitSet
	if multi {
		if !follow {
			return usageError("logs with multiple targets requires --follow", "Pass --follow to stream multiple targets, or pass a single target")
		}
		if pathOnly || cmd.Bool("json") || afterSet || sectionSet || matchSet || contextSet || limitSet {
			return usageError("multiple targets cannot be used with --json, --after-cursor, --section, --match, --context, --limit-bytes, or --path", "These flags support a single target only; pass one target or use --follow with optional --tail, --timestamps, or --status")
		}
	}
	if pathOnly && cmd.Bool("timestamps") {
		return usageError("logs --path cannot be used with --timestamps", "Read the log with noon logs [NAME|RUN] --timestamps")
	}
	if pathOnly && (follow || cmd.Bool("json")) {
		return usageError("logs --path cannot be used with --json or --follow", "Run noon logs [NAME|RUN] --json and read .run.log.path")
	}
	if pathOnly && hasSelection {
		return usageError("logs --path cannot be used with log selection flags", "Read the selected log with noon logs [NAME|RUN]")
	}
	if follow && cmd.Bool("json") {
		return usageError("logs --follow cannot be used with --json", "Run noon logs without --follow to get JSON")
	}
	if follow && sectionSet {
		return usageError("logs --section cannot be used with --follow", "Read a section after the run finishes")
	}
	if follow && (matchSet || contextSet || limitSet) {
		return usageError("logs --follow cannot be used with --match, --context, or --limit-bytes", "Use --tail or --after-cursor to choose where following starts")
	}
	var query app.LogQuery
	query.Section = cmd.String("section")
	if sectionSet && query.Section == "" {
		return usageError("section must be all, job, or hook", "")
	}
	if tailSet {
		value := cmd.Int("tail")
		query.Tail = &value
	}
	if afterSet {
		value := cmd.Int64("after-cursor")
		query.After = &value
	}
	if matchSet {
		value := cmd.String("match")
		query.Match = &value
	}
	if contextSet {
		value := cmd.Int("context")
		query.Context = &value
	}
	if limitSet {
		value := cmd.Int("limit-bytes")
		query.LimitBytes = &value
	}
	query.RepairUTF8 = cmd.Bool("json")
	query.Timestamps = cmd.Bool("timestamps")
	query.IncludeActivePartial = !hasSelection && !follow
	if err := app.ValidateLogQuery(query); err != nil {
		return err
	}
	values, err := input(cmd)
	if err != nil {
		return err
	}
	cfg, err := app.LoadJobs(values, time.Now())
	if err != nil {
		return configError(err)
	}
	if multi {
		return followMultipleLogs(ctx, cmd, values, cfg, rawArgs, statuses, statusSet, query.Tail, query.Timestamps)
	}
	selector := ""
	if cmd.Args().Len() == 1 {
		selector = cmd.Args().First()
	}
	var run app.Run
	if selector != "" {
		if id, parseErr := strconv.ParseInt(selector, 10, 64); parseErr == nil {
			if statusSet {
				return usageError("logs --status cannot be combined with a run ID", "Run noon logs [NAME] --status STATUS or select a numeric RUN without --status")
			}
			run, err = app.RunByID(cfg.StateDir, id)
			if app.NoDatabase(err) {
				return noRuns(cmd, "", statuses)
			}
			if app.IsMissingRun(err) {
				return app.RunNotFoundError(id)
			}
			if err != nil {
				return stateError(err)
			}
		} else {
			var found bool
			run, found, err = app.LatestRun(cfg.StateDir, cfg.Project, selector, statuses)
			if err != nil {
				return stateError(err)
			}
			if !found {
				if _, configured := cfg.Jobs[selector]; !configured {
					retained, historyErr := app.Runs(cfg.StateDir, cfg.Project, selector, 1)
					if historyErr != nil {
						return stateError(historyErr)
					}
					if len(retained) == 0 {
						return app.MissingJobError(selector, "logs", cfg.Jobs)
					}
				}
				return noRuns(cmd, selector, statuses)
			}
		}
	} else {
		var found bool
		run, found, err = app.LatestRun(cfg.StateDir, cfg.Project, "", statuses)
		if err != nil {
			return stateError(err)
		}
		if !found {
			return noRuns(cmd, "", statuses)
		}
	}
	if pathOnly {
		if !run.Log.Available || run.Log.Path == nil {
			return app.MissingRunLogError(run)
		}
		if _, _, err := app.ReadRunLog(cfg.StateDir, run.ID); err != nil {
			return logReadError(run, err)
		}
		_, err := fmt.Fprintln(cmd.Writer, *run.Log.Path)
		return err
	}
	if follow {
		if runIsActive(run) {
			var targets []string
			if selector != "" {
				targets = []string{selector}
			}
			resume := startProgramResume(resumeTerminalWriter(cmd.Writer), logsFollowResumeCommand(cmd, values, cfg, targets, statuses, statusSet, query.Tail, query.After, query.Timestamps))
			defer resume.Finish()
		}
		if err := app.FollowLog(ctx, cfg.StateDir, run.ID, query.After, query.Tail, cmd.Writer, cmd.Writer, cmd.ErrWriter, query.Timestamps); err != nil {
			return logReadError(run, err)
		}
		return nil
	}
	run, selection, err := app.ReadRunLogSelection(cfg.StateDir, run.ID, query)
	if err != nil {
		return logReadError(run, err)
	}
	if !run.Log.Available {
		return app.MissingRunLogError(run)
	}
	resume := guidance(cmd, "noon logs") + fmt.Sprintf(" %d", run.ID)
	if sectionSet {
		resume += " --section " + shellArgument(query.Section)
	}
	resume += fmt.Sprintf(" --after-cursor %d", selection.Next)
	if query.Timestamps {
		resume += " --timestamps"
	}
	for _, name := range []string{"match", "context", "limit-bytes"} {
		if cmd.IsSet(name) {
			resume += " --" + name + " " + shellArgument(fmt.Sprint(cmd.Value(name)))
		}
	}
	if cmd.Bool("json") {
		result := map[string]any{
			"run": run, "log": app.ValidLogText(selection.Bytes), "next": selection.Next, "resume": resume,
			"size": selection.Size, "truncated": selection.Truncated, "matched_lines": selection.MatchedLines,
		}
		if query.Timestamps {
			lineTimes := selection.LineTimes
			if lineTimes == nil {
				lineTimes = []app.LineTime{}
			}
			result["line_times"] = lineTimes
		}
		return emit(cmd, result)
	}
	if err := printRunResultHeader(cmd.ErrWriter, run); err != nil {
		return err
	}
	if query.Timestamps {
		err = writeTimestampedLog(cmd.Writer, selection, matchSet)
	} else {
		_, err = cmd.Writer.Write(selection.Bytes)
	}
	if err != nil {
		return err
	}
	if hasSelection {
		if _, err = fmt.Fprintln(cmd.ErrWriter, "Continue: "+resume); err != nil {
			return err
		}
	}
	if job, ok := cfg.Jobs[run.Job]; ok && run.Project == cfg.Project && run.AgentSessionID != nil {
		err = printAgentResume(cmd.ErrWriter, job, *run.AgentSessionID)
	}
	return err
}

// printRunResultHeader prints a compact summary header to stderr when a run
// recorded a structured result or result status, keeping stdout raw for piping.
func printRunResultHeader(out io.Writer, run app.Run) error {
	if run.Result != nil {
		var details []string
		if n := len(run.Result.Findings); n == 1 {
			details = append(details, "1 finding")
		} else if n > 1 {
			details = append(details, fmt.Sprintf("%d findings", n))
		}
		if n := len(run.Result.Artifacts); n == 1 {
			details = append(details, "1 artifact")
		} else if n > 1 {
			details = append(details, fmt.Sprintf("%d artifacts", n))
		}
		suffix := ""
		if len(details) > 0 {
			suffix = " (" + strings.Join(details, ", ") + ")"
		}
		_, err := fmt.Fprintf(out, "Result: %s%s\n", cell(run.Result.Summary, -1), suffix)
		return err
	}
	if run.ResultStatus == "" {
		return nil
	}
	if run.ResultError != "" {
		_, err := fmt.Fprintf(out, "Result: %s (%s)\n", cell(run.ResultStatus, -1), cell(run.ResultError, -1))
		return err
	}
	_, err := fmt.Fprintf(out, "Result: %s\n", cell(run.ResultStatus, -1))
	return err
}

// printAgentResume prints the command that continues an agent run's session, if the profile can resume.
func printAgentResume(out io.Writer, job config.Job, sessionID string) error {
	command := app.AgentResumeCommand(job, sessionID, job.CWD != "" && !sameDirectory(job.CWD))
	if command == "" {
		return nil
	}
	_, err := fmt.Fprintln(out, "Resume: "+command)
	return err
}

// sameDirectory reports whether dir is the invocation directory, comparing resolved paths.
func sameDirectory(dir string) bool {
	wd, err := os.Getwd()
	if err != nil {
		return false
	}
	resolvedDir, dirErr := filepath.EvalSymlinks(dir)
	resolvedWD, wdErr := filepath.EvalSymlinks(wd)
	return dirErr == nil && wdErr == nil && resolvedDir == resolvedWD
}

func writeTimestampedLog(out io.Writer, selection app.LogSelection, matching bool) error {
	times := selection.LineTimes
	timeIndex := 0
	first := true
	for start := 0; start < len(selection.Bytes); {
		end := len(selection.Bytes)
		if newline := bytes.IndexByte(selection.Bytes[start:], '\n'); newline >= 0 {
			end = start + newline + 1
		}
		contentEnd := end
		if contentEnd > start && selection.Bytes[contentEnd-1] == '\n' {
			contentEnd--
		}
		separator := matching && bytes.Equal(selection.Bytes[start:contentEnd], []byte("--"))
		if !first || !selection.TimestampContinuation || separator {
			var receipt *string
			if !separator && timeIndex < len(times) {
				receipt = times[timeIndex].Time
			}
			prefix := app.LogTimestampLabel(receipt) + " "
			if n, err := io.WriteString(out, prefix); err != nil {
				return err
			} else if n != len(prefix) {
				return io.ErrShortWrite
			}
		}
		if !separator {
			timeIndex++
		}
		if n, err := out.Write(selection.Bytes[start:end]); err != nil {
			return err
		} else if n != end-start {
			return io.ErrShortWrite
		}
		start = end
		first = false
	}
	return nil
}

func noRuns(cmd *urfave.Command, job string, statuses []string) error {
	if cmd.Bool("json") {
		return emit(cmd, map[string]any{"run": nil, "log": ""})
	}
	if len(statuses) > 0 {
		if job != "" {
			fmt.Fprintf(cmd.Writer, "No runs of %s match --status %s.\n", job, strings.Join(statuses, ","))
		} else {
			fmt.Fprintf(cmd.Writer, "No runs match --status %s.\n", strings.Join(statuses, ","))
		}
	} else if job != "" {
		fmt.Fprintf(cmd.Writer, "No runs of %s yet. Suggested action: %s %s\n", job, guidance(cmd, "noon run"), shellArgument(job))
	} else {
		fmt.Fprintln(cmd.Writer, guidance(cmd, "No runs yet. Suggested action: noon run (list jobs to run)"))
	}
	return nil
}

func logReadError(run app.Run, err error) error {
	if failure, ok := err.(*app.Error); ok {
		return failure
	}
	if app.IsMissingLog(err) {
		return app.MissingRunLogError(run)
	}
	return stateError(err)
}

var followPrefixPalette = []string{"36", "33", "32", "35", "34", "31"}

func formatFollowPrefix(label string, width, index int, style humanStyle) string {
	padded := label + strings.Repeat(" ", width-utf8.RuneCountInString(label))
	if !style {
		return padded + " | "
	}
	code := followPrefixPalette[index%len(followPrefixPalette)]
	return "\x1b[" + code + "m" + padded + " |\x1b[0m "
}

func followMultipleLogs(ctx context.Context, cmd *urfave.Command, values config.Input, cfg config.Config, rawArgs, statuses []string, statusSet bool, tail *int, timestamps bool) error {
	type resolvedTarget struct {
		label string
		run   app.Run
	}
	selectors := uniqueTargets(rawArgs)
	resolved := make([]resolvedTarget, 0, len(selectors))
	seenRuns := make(map[int64]bool, len(selectors))
	maxWidth := 0
	for _, selector := range selectors {
		if selector == "" {
			return usageError("logs targets must not be empty", "Pass job names or run IDs")
		}
		var run app.Run
		if id, parseErr := strconv.ParseInt(selector, 10, 64); parseErr == nil {
			if statusSet {
				return usageError("logs --status cannot be combined with a run ID", "Run noon logs [NAME...] --follow --status STATUS or select numeric RUNs without --status")
			}
			var err error
			run, err = app.RunByID(cfg.StateDir, id)
			if app.NoDatabase(err) || app.IsMissingRun(err) {
				return app.RunNotFoundError(id)
			}
			if err != nil {
				return stateError(err)
			}
		} else {
			var found bool
			var err error
			run, found, err = app.LatestRun(cfg.StateDir, cfg.Project, selector, statuses)
			if err != nil {
				return stateError(err)
			}
			if !found {
				if _, configured := cfg.Jobs[selector]; !configured {
					retained, historyErr := app.Runs(cfg.StateDir, cfg.Project, selector, 1)
					if historyErr != nil {
						return stateError(historyErr)
					}
					if len(retained) == 0 {
						return app.MissingJobError(selector, "logs", cfg.Jobs)
					}
				}
				return app.MatchingJobRunNotFoundError(selector, statuses)
			}
		}
		if seenRuns[run.ID] {
			continue
		}
		seenRuns[run.ID] = true
		label := humanText(selector)
		if width := utf8.RuneCountInString(label); width > maxWidth {
			maxWidth = width
		}
		resolved = append(resolved, resolvedTarget{label: label, run: run})
	}
	style := styleFor(cmd, cmd.Writer)
	targets := make([]app.FollowTarget, len(resolved))
	anyActive := false
	for i, item := range resolved {
		if runIsActive(item.run) {
			anyActive = true
		}
		targets[i] = app.FollowTarget{
			RunID:  item.run.ID,
			Prefix: formatFollowPrefix(item.label, maxWidth, i, style),
		}
	}
	if anyActive {
		resume := startProgramResume(resumeTerminalWriter(cmd.Writer), logsFollowResumeCommand(cmd, values, cfg, selectors, statuses, statusSet, tail, nil, timestamps))
		defer resume.Finish()
	}
	if err := app.FollowLogs(ctx, cfg.StateDir, targets, tail, cmd.Writer, cmd.Writer, cmd.ErrWriter, timestamps); err != nil {
		if failure, ok := err.(*app.Error); ok {
			return failure
		}
		return stateError(err)
	}
	return nil
}
