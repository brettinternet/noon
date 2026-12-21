package mcp_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/cli"
	"github.com/brettinternet/noon/internal/config"
	noonmcp "github.com/brettinternet/noon/internal/mcp"
	"github.com/brettinternet/noon/internal/scheduler"
	"github.com/brettinternet/noon/internal/store"
	protocol "github.com/modelcontextprotocol/go-sdk/mcp"
)

const defaultTestLogLimit = 16_384

func TestMCP(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv("HOME", root)
	for _, key := range []string{"NOON_PROJECT", "NOON_JOB", "NOON_DEPTH", "NOON_EVENT_FILE", "NOON_STATE_DIR"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	userConfigDir := filepath.Join(root, "user")
	stateDir := filepath.Join(root, "state", "noon")
	t.Setenv("XDG_CONFIG_HOME", userConfigDir)
	t.Setenv("XDG_STATE_HOME", filepath.Dir(stateDir))
	input := config.Input{CWD: root, UserConfigDir: userConfigDir, StateDirDefault: stateDir}

	manifest := "jobs:\n  shared: {run: 'true'}\n  approved: {run: 'printf mcp-finished'}\n  queued-cancel: {run: 'true'}\n  search: {run: \"printf 'before\\nneedle\\nafter\\n'\"}\n  hooked: {run: 'printf job-out; exit 3', on_failure: 'printf hook-out'}\n  large: {run: 'seq 1 5000'}\n  invalid: {run: \"printf '\\\\377\\\\n'\"}\n"
	writeManifest(t, root, manifest)
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.Enable(cfg, time.Now()); err != nil {
		t.Fatalf("enable fixture project: %v", err)
	}
	writeManifest(t, root, strings.Replace(manifest, "shared: {run: 'true'}", "shared: {run: 'false'}", 1))
	disabledProject := filepath.Join(root, "disabled")
	if err := os.Mkdir(disabledProject, 0o700); err != nil {
		t.Fatal(err)
	}
	projectState, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := projectState.RegisterProject(disabledProject, time.Now()); err != nil {
		_ = projectState.Close()
		t.Fatal(err)
	}
	if err := projectState.Close(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	server := noonmcp.NewServer(input, "test")
	clientTransport, serverTransport := protocol.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := protocol.NewClient(&protocol.Implementation{Name: "mcp-test", Version: "1.2.3"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = clientSession.Close()
		if err := serverSession.Wait(); err != nil {
			t.Errorf("MCP server session: %v", err)
		}
	})

	tools, err := clientSession.ListTools(ctx, &protocol.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	toolNames := make([]string, 0, len(tools.Tools))
	byName := make(map[string]*protocol.Tool, len(tools.Tools))
	for _, tool := range tools.Tools {
		toolNames = append(toolNames, tool.Name)
		byName[tool.Name] = tool
	}
	slices.Sort(toolNames)
	wantTools := []string{"cancel_run", "get_run", "list_jobs", "list_projects", "list_runs", "run_job", "status"}
	if !reflect.DeepEqual(toolNames, wantTools) {
		t.Fatalf("tools/list names = %v, want %v", toolNames, wantTools)
	}
	var cliOut, cliErr bytes.Buffer
	if code := cli.Run(ctx, []string{"noon", "--json", "mcp"}, config.BuildOpts{}, &cliOut, &cliErr); code != 2 {
		t.Fatalf("mcp --json exit=%d stdout=%s stderr=%s", code, &cliOut, &cliErr)
	}
	var usage map[string]any
	if err := json.Unmarshal(cliOut.Bytes(), &usage); err != nil || usage["error"].(map[string]any)["code"] != "usage" {
		t.Fatalf("mcp --json did not produce the CLI usage error: %s err=%v", &cliOut, err)
	}
	for _, name := range []string{"status", "list_jobs", "list_projects", "list_runs", "get_run"} {
		if byName[name].Annotations == nil || !byName[name].Annotations.ReadOnlyHint {
			t.Errorf("%s missing readOnlyHint", name)
		}
	}
	// Remote clients must see and end CLI-created definitions, never create them
	// or attach a second temporary schedule to them.
	t.Run("temporary jobs visibility and cancellation", func(t *testing.T) {
		cfg, err := config.Load(input)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		until := now.Add(time.Hour)
		result, err := app.AddTemporaryJob(cfg, config.Job{Name: "ephemeral", Run: []string{"true"}, Enabled: true, Until: &until}, "mcp-visible", &now, now)
		if err != nil || !result.Created {
			t.Fatalf("CLI operation: %+v %v", result, err)
		}
		listed := callTool(t, ctx, clientSession, "list_jobs", map[string]any{})
		if listed.IsError {
			t.Fatal(listed)
		}
		found := false
		for _, item := range decodeObject(t, listed.StructuredContent)["jobs"].([]any) {
			job := item.(map[string]any)
			if job["name"] == "ephemeral" {
				found = true
				if job["source"] != "temporary" || job["temporary"].(map[string]any)["requested_by"] != "cli" || job["approval"] != "not_required" {
					t.Fatalf("list metadata: %+v", job)
				}
			}
		}
		if !found {
			t.Fatal("temporary job absent")
		}
		status := callTool(t, ctx, clientSession, "status", map[string]any{})
		if status.IsError || !strings.Contains(fmt.Sprint(decodeObject(t, status.StructuredContent)["notices"]), "temporary job") {
			t.Fatalf("status: %+v", status)
		}
		refused := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "ephemeral", "schedule": "every 10m", "for": "1h"})
		if !refused.IsError || decodeObject(t, refused.StructuredContent)["error"].(map[string]any)["code"] != "usage" {
			t.Fatalf("schedule temporary job: %+v", refused)
		}
		cancelled := callTool(t, ctx, clientSession, "cancel_run", map[string]any{"job": "ephemeral"})
		if cancelled.IsError || len(decodeObject(t, cancelled.StructuredContent)["ended_temporary_jobs"].([]any)) != 1 {
			t.Fatalf("cancel: %+v", cancelled)
		}
		view, err := app.ListJobs(input, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, job := range view.Jobs {
			if job.Name == "ephemeral" && (!job.Ended || job.Temporary.EndedAt == nil) {
				t.Fatalf("cancel did not end: %+v", job)
			}
		}
		if err := app.RemoveTemporaryJob(cfg, "ephemeral", time.Now()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("temporary schedules retain client metadata and cancel by job", func(t *testing.T) {
		result := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "approved", "schedule": "every 10m", "for": "2h", "key": "temporary", "data": map[string]any{"pr": 42}})
		value := decodeObject(t, result.StructuredContent)
		if result.IsError || value["created"] != true || value["temporary_schedule"].(map[string]any)["requested_by"] != "mcp:mcp-test/1.2.3" {
			t.Fatalf("create: %+v", value)
		}
		bad := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "approved", "schedule": "every 10m", "for": "2h", "in": "1h"})
		if !bad.IsError || decodeObject(t, bad.StructuredContent)["error"].(map[string]any)["code"] != "usage" {
			t.Fatal(bad)
		}
		cancelled := callTool(t, ctx, clientSession, "cancel_run", map[string]any{"job": "approved"})
		if cancelled.IsError {
			t.Fatal(cancelled)
		}
		state, err := store.OpenExisting(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		values, err := state.TemporarySchedules(root)
		if err != nil || len(values) != 0 {
			t.Fatalf("cancel retained schedules: %+v %v", values, err)
		}
	})
	projectsResult := callTool(t, ctx, clientSession, "list_projects", map[string]any{})
	projectsValue := decodeObject(t, projectsResult.StructuredContent)
	projects := projectsValue["projects"].([]any)
	if projectsResult.IsError || projectsValue["schema_version"] != float64(1) || len(projects) != 1 || projects[0].(map[string]any)["path"] != root {
		t.Fatalf("list_projects did not return only enabled projects: %+v", projectsValue)
	}
	if byName["cancel_run"].Annotations == nil || byName["cancel_run"].Annotations.DestructiveHint == nil || !*byName["cancel_run"].Annotations.DestructiveHint {
		t.Error("cancel_run missing destructiveHint")
	}

	listResult := callTool(t, ctx, clientSession, "list_jobs", map[string]any{})
	if listResult.IsError {
		t.Fatalf("list_jobs failed: %s", textContent(listResult))
	}
	var listOut, listErr bytes.Buffer
	if code := cli.Run(ctx, []string{"noon", "list", "--json"}, config.BuildOpts{}, &listOut, &listErr); code != 0 {
		t.Fatalf("noon list --json: exit=%d stdout=%s stderr=%s", code, &listOut, &listErr)
	}
	var wantList, gotList any
	if err := json.Unmarshal(listOut.Bytes(), &wantList); err != nil {
		t.Fatal(err)
	}
	gotList = decodeValue(t, listResult.StructuredContent)
	if !reflect.DeepEqual(gotList, wantList) {
		t.Fatalf("list_jobs differs from noon list --json:\n got: %s\nwant: %s", listResult.StructuredContent, listOut.Bytes())
	}

	userProject := filepath.Join(userConfigDir, "noon")
	if err := os.MkdirAll(filepath.Join(userProject, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userProject, "config.yaml"), []byte("jobs: {personal: {run: 'true'}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userProject, "noon.yaml"), []byte("jobs: {repository: {run: 'true'}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userProject, ".git", "noon.yaml"), []byte("jobs: {private: {run: 'true'}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	userList := callTool(t, ctx, clientSession, "list_jobs", map[string]any{"project": userProject})
	userView := decodeObject(t, userList.StructuredContent)
	userJobs := userView["jobs"].([]any)
	if userList.IsError || userView["project"].(map[string]any)["path"] != userProject || len(userJobs) != 1 {
		t.Fatalf("MCP user project jobs: %+v", userView)
	}
	userJob := userJobs[0].(map[string]any)
	if userJob["name"] != "personal" || userJob["shared"] != false || userJob["approval"] != "not_required" || userJob["cwd"] != userProject {
		t.Fatalf("MCP user job: %+v", userJob)
	}
	// An explicit project must override a server started with --user.
	userInput := input
	userInput.User = true
	userClientTransport, userServerTransport := protocol.NewInMemoryTransports()
	userServerSession, err := noonmcp.NewServer(userInput, "test").Connect(ctx, userServerTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	userClientSession, err := protocol.NewClient(&protocol.Implementation{Name: "mcp-user-test", Version: "1.2.3"}, nil).Connect(ctx, userClientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	for project, want := range map[string]string{root: "approved", userProject: "personal"} {
		result := callTool(t, ctx, userClientSession, "list_jobs", map[string]any{"project": project})
		view := decodeObject(t, result.StructuredContent)
		if result.IsError || view["project"].(map[string]any)["path"] != project || !slices.ContainsFunc(view["jobs"].([]any), func(job any) bool { return job.(map[string]any)["name"] == want }) {
			t.Fatalf("--user server list_jobs for %s: %s", project, textContent(result))
		}
	}
	_ = userClientSession.Close()
	if err := userServerSession.Wait(); err != nil {
		t.Fatalf("MCP --user server session: %v", err)
	}

	statusResult := callTool(t, ctx, clientSession, "status", map[string]any{})
	if statusResult.IsError || decodeObject(t, statusResult.StructuredContent)["schema_version"] != float64(1) {
		t.Fatalf("status result: %s", textContent(statusResult))
	}
	if result := callTool(t, ctx, clientSession, "list_jobs", map[string]any{"project": "relative"}); !result.IsError || decodeObject(t, result.StructuredContent)["error"].(map[string]any)["code"] != "usage" {
		t.Fatalf("relative project path was accepted: %+v", result)
	}

	refused := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "shared"})
	if !refused.IsError {
		t.Fatalf("unapproved shared job succeeded: %+v", refused)
	}
	refusal := decodeObject(t, refused.StructuredContent)["error"].(map[string]any)
	if refusal["code"] != "needs_approval" || refusal["hint"] != "Run noon enable" {
		t.Fatalf("unapproved shared job error = %+v", refusal)
	}
	state, err := store.OpenExisting(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(input)
	if err != nil {
		_ = state.Close()
		t.Fatal(err)
	}
	unapproved, err := state.RunsForProject(cfg.Project, "shared", 50)
	_ = state.Close()
	if err != nil || len(unapproved) != 0 {
		t.Fatalf("rejected job request created a run: runs=%+v err=%v", unapproved, err)
	}

	withMCPEnvironment(t, "NOON_DEPTH", "3", func() {
		refused := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "approved"})
		if !refused.IsError || decodeObject(t, refused.StructuredContent)["error"].(map[string]any)["code"] != "recursion" {
			t.Fatalf("MCP ignored its process recursion depth: %+v", refused)
		}
	})
	withMCPEnvironment(t, "NOON_PROJECT", root, func() {
		withMCPEnvironment(t, "NOON_JOB", "approved", func() {
			refused := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "approved"})
			if !refused.IsError || decodeObject(t, refused.StructuredContent)["error"].(map[string]any)["code"] != "recursion" {
				t.Fatalf("MCP ignored its process project/job recursion guard: %+v", refused)
			}
		})
	})
	tooLarge := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "approved", "data": strings.Repeat("x", store.MaxEventBytes)})
	if !tooLarge.IsError || decodeObject(t, tooLarge.StructuredContent)["error"].(map[string]any)["code"] != "usage" {
		t.Fatalf("MCP accepted oversized event data: %+v", tooLarge)
	}

	queued := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "approved", "in": "1h", "data": map[string]any{"context": "from-agent", "count": 2}})
	if queued.IsError {
		t.Fatalf("approved job queue: %s", textContent(queued))
	}
	queuedValue := decodeObject(t, queued.StructuredContent)
	queuedRunID := int64(queuedValue["run"].(map[string]any)["id"].(float64))
	invalidGetRunSelectors := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": queuedRunID, "job": "approved"})
	if !invalidGetRunSelectors.IsError || decodeObject(t, invalidGetRunSelectors.StructuredContent)["error"].(map[string]any)["code"] != "usage" {
		t.Fatalf("get_run accepted run_id together with job: %+v", invalidGetRunSelectors)
	}
	missingGetRunSelector := callTool(t, ctx, clientSession, "get_run", map[string]any{})
	if !missingGetRunSelector.IsError || decodeObject(t, missingGetRunSelector.StructuredContent)["error"].(map[string]any)["code"] != "usage" {
		t.Fatalf("get_run accepted neither run_id nor job: %+v", missingGetRunSelector)
	}
	queuedDetail := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": queuedRunID})
	if queuedDetail.IsError {
		t.Fatalf("get_run queued run: %s", textContent(queuedDetail))
	}
	queuedValue = decodeObject(t, queuedDetail.StructuredContent)
	queuedRun := queuedValue["run"].(map[string]any)
	if queuedRun["status"] != "queued" || queuedValue["log"] != "" || queuedRun["log"].(map[string]any)["available"] != false {
		t.Fatalf("get_run queued run returned unavailable-log error or wrong details: %+v", queuedValue)
	}
	missing := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": int64(999999)})
	if !missing.IsError || decodeObject(t, missing.StructuredContent)["error"].(map[string]any)["code"] != "not_found" {
		t.Fatalf("get_run did not preserve missing-run error: %+v", missing)
	}
	state, err = store.OpenExisting(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := state.RunByID(queuedRunID)
	_ = state.Close()
	if err != nil || stored.Status != "queued" || stored.RequestedBy.String != "mcp:mcp-test/1.2.3" {
		t.Fatalf("queued MCP run metadata: run=%+v err=%v", stored, err)
	}
	if eventPath, ok := state.EventFilePath(stored); !ok {
		t.Fatalf("queued MCP run has no event file: %+v", stored)
	} else {
		data, err := os.ReadFile(eventPath)
		if err != nil {
			t.Fatal(err)
		}
		var event map[string]any
		if err := json.Unmarshal(data, &event); err != nil {
			t.Fatalf("decode MCP event file: %v", err)
		}
		if event["schema_version"] != float64(1) || event["source"] != "mcp" || !reflect.DeepEqual(event["data"], map[string]any{"context": "from-agent", "count": float64(2)}) {
			t.Fatalf("MCP event file shape/data: %+v", event)
		}
	}

	runs := callTool(t, ctx, clientSession, "list_runs", map[string]any{"job": "approved"})
	if runs.IsError {
		t.Fatalf("list_runs: %s", textContent(runs))
	}
	if got := len(decodeObject(t, runs.StructuredContent)["runs"].([]any)); got != 1 {
		t.Fatalf("list_runs returned %d records, want one", got)
	}
	queuedRuns := callTool(t, ctx, clientSession, "list_runs", map[string]any{"job": "approved", "status": []string{"queued"}})
	if queuedRuns.IsError {
		t.Fatalf("list_runs status filter: %s", textContent(queuedRuns))
	}
	queuedList := decodeObject(t, queuedRuns.StructuredContent)["runs"].([]any)
	if len(queuedList) != 1 || queuedList[0].(map[string]any)["status"] != "queued" {
		t.Fatalf("list_runs status filter returned %+v", queuedList)
	}
	invalidStatuses := callTool(t, ctx, clientSession, "list_runs", map[string]any{"status": []string{"bogus"}})
	if !invalidStatuses.IsError || decodeObject(t, invalidStatuses.StructuredContent)["error"].(map[string]any)["code"] != "usage" || !strings.Contains(decodeObject(t, invalidStatuses.StructuredContent)["error"].(map[string]any)["hint"].(string), "expired") {
		t.Fatalf("list_runs accepted an invalid status or omitted valid values: %+v", invalidStatuses)
	}

	dayWordLoc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		t.Fatal(err)
	}
	dayWordNow := time.Now().In(dayWordLoc)
	wantTomorrowNine := time.Date(dayWordNow.Year(), dayWordNow.Month(), dayWordNow.Day()+1, 9, 0, 0, 0, dayWordLoc)
	dayWordQueued := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "approved", "at": "tomorrow 9am"})
	if dayWordQueued.IsError {
		t.Fatalf("day-word at queue: %s", textContent(dayWordQueued))
	}
	dayWordDueRaw := decodeObject(t, dayWordQueued.StructuredContent)["run"].(map[string]any)["due_at"].(string)
	dayWordDue, err := time.Parse(time.RFC3339, dayWordDueRaw)
	if err != nil || !dayWordDue.Equal(wantTomorrowNine) {
		t.Fatalf("day-word at due_at = %q (err=%v), want %s", dayWordDueRaw, err, wantTomorrowNine.Format(time.RFC3339))
	}

	immediate := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "approved"})
	if immediate.IsError {
		t.Fatalf("immediate job queue: %s", textContent(immediate))
	}
	immediateID := int64(decodeObject(t, immediate.StructuredContent)["run"].(map[string]any)["id"].(float64))
	boundedWait := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": immediateID, "wait_seconds": 61})
	if !boundedWait.IsError || decodeObject(t, boundedWait.StructuredContent)["error"].(map[string]any)["code"] != "usage" {
		t.Fatalf("get_run accepted a wait over 60 seconds: %+v", boundedWait)
	}
	boundedLog := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": immediateID, "log_bytes": 65537})
	if !boundedLog.IsError || decodeObject(t, boundedLog.StructuredContent)["error"].(map[string]any)["code"] != "usage" {
		t.Fatalf("get_run accepted a log tail over 65536 bytes: %+v", boundedLog)
	}
	invalidContext := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": immediateID, "context": 0})
	if !invalidContext.IsError || decodeObject(t, invalidContext.StructuredContent)["error"].(map[string]any)["code"] != "usage" {
		t.Fatalf("get_run accepted context without match: %+v", invalidContext)
	}
	for _, section := range []string{"bad", ""} {
		invalidSection := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": immediateID, "section": section})
		if !invalidSection.IsError || decodeObject(t, invalidSection.StructuredContent)["error"].(map[string]any)["code"] != "usage" {
			t.Fatalf("get_run accepted invalid section: %+v", invalidSection)
		}
	}

	schedulerCtx, stopScheduler := context.WithCancel(ctx)
	schedulerDone := make(chan error, 1)
	go func() {
		schedulerDone <- scheduler.Serve(schedulerCtx, scheduler.ServeOptions{
			StateDir: stateDir, StateDirDefault: stateDir, UserConfigDir: userConfigDir,
			Version: "test", Environment: os.Environ(), Logger: io.Discard, IgnoreSignals: true,
		})
	}()
	defer func() {
		stopScheduler()
		select {
		case err := <-schedulerDone:
			if err != nil {
				t.Errorf("stop scheduler: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("scheduler did not stop")
		}
	}()

	detail := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": immediateID, "wait_seconds": 5})
	if detail.IsError {
		t.Fatalf("get_run wait: %s", textContent(detail))
	}
	detailValue := decodeObject(t, detail.StructuredContent)
	if detailValue["run"].(map[string]any)["status"] != "succeeded" || !strings.Contains(detailValue["log"].(string), "mcp-finished") {
		t.Fatalf("get_run did not return the finished run and log: %+v", detailValue)
	}
	if _, ok := detailValue["line_times"]; ok {
		t.Fatalf("default get_run unexpectedly included line_times: %+v", detailValue)
	}
	newerRequest := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "approved"})
	if newerRequest.IsError {
		t.Fatalf("queue newer approved run: %s", textContent(newerRequest))
	}
	newerID := int64(decodeObject(t, newerRequest.StructuredContent)["run"].(map[string]any)["id"].(float64))
	newerDetail := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": newerID, "wait_seconds": 5})
	if newerDetail.IsError || decodeObject(t, newerDetail.StructuredContent)["run"].(map[string]any)["status"] != "succeeded" {
		t.Fatalf("newer approved run did not finish: %+v", newerDetail)
	}
	newerQueued := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "approved", "in": "1h"})
	if newerQueued.IsError {
		t.Fatalf("queue newer approved run for status selection: %s", textContent(newerQueued))
	}
	newerQueuedID := int64(decodeObject(t, newerQueued.StructuredContent)["run"].(map[string]any)["id"].(float64))
	byJob := callTool(t, ctx, clientSession, "get_run", map[string]any{"job": "approved", "project": root, "status": []string{"succeeded"}})
	if byJob.IsError {
		t.Fatalf("get_run by job and status: %s", textContent(byJob))
	}
	byJobRun := decodeObject(t, byJob.StructuredContent)["run"].(map[string]any)
	if int64(byJobRun["id"].(float64)) != newerID || byJobRun["status"] != "succeeded" {
		t.Fatalf("get_run by job/status did not select newest matching run: %+v", byJobRun)
	}
	byQueuedJob := callTool(t, ctx, clientSession, "get_run", map[string]any{"job": "approved", "status": []string{"queued"}})
	if byQueuedJob.IsError || int64(decodeObject(t, byQueuedJob.StructuredContent)["run"].(map[string]any)["id"].(float64)) != newerQueuedID {
		t.Fatalf("get_run by job did not allow explicitly selected queued run: %+v", byQueuedJob)
	}
	for _, tool := range []string{"list_runs", "get_run"} {
		emptyJob := callTool(t, ctx, clientSession, tool, map[string]any{"job": ""})
		if !emptyJob.IsError || decodeObject(t, emptyJob.StructuredContent)["error"].(map[string]any)["code"] != "not_found" {
			t.Fatalf("%s treated an explicit empty job as all jobs: %+v", tool, emptyJob)
		}
	}
	noMatchingJobRun := callTool(t, ctx, clientSession, "get_run", map[string]any{"job": "approved", "status": []string{"failed"}})
	if !noMatchingJobRun.IsError || decodeObject(t, noMatchingJobRun.StructuredContent)["error"].(map[string]any)["code"] != "not_found" {
		t.Fatalf("get_run by job accepted a status with no matching run: %+v", noMatchingJobRun)
	}

	searchRequest := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "search"})
	if searchRequest.IsError {
		t.Fatalf("queue searchable job: %s", textContent(searchRequest))
	}
	searchID := int64(decodeObject(t, searchRequest.StructuredContent)["run"].(map[string]any)["id"].(float64))
	searchResult := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": searchID, "wait_seconds": 5, "match": "needle", "context": 1})
	if searchResult.IsError {
		t.Fatalf("get_run with match: %s", textContent(searchResult))
	}
	searchValue := decodeObject(t, searchResult.StructuredContent)
	if searchValue["log"] != "1-before\n2:needle\n3-after\n" || searchValue["matched_lines"] != float64(1) {
		t.Fatalf("get_run match result = %+v", searchValue)
	}
	timestampedSearch := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": searchID, "match": "needle", "context": 1, "timestamps": true})
	if timestampedSearch.IsError {
		t.Fatalf("get_run timestamps: %s", textContent(timestampedSearch))
	}
	timestampValue := decodeObject(t, timestampedSearch.StructuredContent)
	lineTimes := timestampValue["line_times"].([]any)
	if timestampValue["log"] != searchValue["log"] || len(lineTimes) != 3 || lineTimes[0].(map[string]any)["offset"] != float64(0) || lineTimes[1].(map[string]any)["offset"] != float64(len("before\n")) || lineTimes[2].(map[string]any)["offset"] != float64(len("before\nneedle\n")) {
		t.Fatalf("timestamped MCP lines did not preserve raw text/offsets: %+v", timestampValue)
	}
	if _, err := time.Parse(store.TimestampLayout, lineTimes[0].(map[string]any)["time"].(string)); err != nil {
		t.Fatalf("MCP line time is not the shared UTC format: %+v", lineTimes[0])
	}
	searchNext := int64(searchValue["next"].(float64))
	searchPage := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": searchID, "after": searchNext, "match": "needle", "context": 1})
	if searchPage.IsError || decodeObject(t, searchPage.StructuredContent)["log"] != "" {
		t.Fatalf("get_run after terminal next: error=%v result=%+v", searchPage.IsError, searchPage.StructuredContent)
	}

	hookedRequest := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "hooked"})
	if hookedRequest.IsError {
		t.Fatalf("queue hooked job: %s", textContent(hookedRequest))
	}
	hookedID := int64(decodeObject(t, hookedRequest.StructuredContent)["run"].(map[string]any)["id"].(float64))
	hookedJob := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": hookedID, "wait_seconds": 5, "section": "job"})
	if hookedJob.IsError {
		t.Fatalf("get_run hooked job section: %s", textContent(hookedJob))
	}
	hookedValue := decodeObject(t, hookedJob.StructuredContent)
	if hookedValue["log"] != "job-out\n" || strings.Contains(hookedValue["log"].(string), "hook-out") {
		t.Fatalf("get_run section=job returned hook bytes: %+v", hookedValue)
	}

	invalidRequest := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "invalid"})
	if invalidRequest.IsError {
		t.Fatalf("queue invalid UTF-8 job: %s", textContent(invalidRequest))
	}
	invalidID := int64(decodeObject(t, invalidRequest.StructuredContent)["run"].(map[string]any)["id"].(float64))
	invalidDetail := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": invalidID, "wait_seconds": 5})
	if invalidDetail.IsError || decodeObject(t, invalidDetail.StructuredContent)["log"] != "�\n" {
		t.Fatalf("get_run invalid UTF-8 fixture: %+v", invalidDetail)
	}
	tooSmall := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": invalidID, "after": 0, "log_bytes": 2})
	if !tooSmall.IsError || decodeObject(t, tooSmall.StructuredContent)["error"].(map[string]any)["code"] != "usage" {
		t.Fatalf("get_run emitted repaired text beyond a two-byte budget: %+v", tooSmall)
	}
	invalidPage := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": invalidID, "after": 0, "log_bytes": 3})
	if invalidPage.IsError {
		t.Fatalf("get_run repaired page: %s", textContent(invalidPage))
	}
	invalidValue := decodeObject(t, invalidPage.StructuredContent)
	if invalidValue["log"] != "�" || invalidValue["next"] != float64(1) || len(invalidValue["log"].(string)) > 3 {
		t.Fatalf("get_run repaired page/cursor = %+v", invalidValue)
	}
	invalidNext := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": invalidID, "after": int64(invalidValue["next"].(float64)), "log_bytes": 3})
	if invalidNext.IsError {
		t.Fatalf("get_run repaired continuation: %s", textContent(invalidNext))
	}
	invalidNextValue := decodeObject(t, invalidNext.StructuredContent)
	if invalidNextValue["log"] != "\n" || invalidNextValue["next"] != float64(2) {
		t.Fatalf("get_run repaired continuation = %+v", invalidNextValue)
	}

	largeRequest := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "large"})
	if largeRequest.IsError {
		t.Fatalf("queue large job: %s", textContent(largeRequest))
	}
	largeID := int64(decodeObject(t, largeRequest.StructuredContent)["run"].(map[string]any)["id"].(float64))
	largeResult := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": largeID, "wait_seconds": 5})
	if largeResult.IsError {
		t.Fatalf("get_run default bounded tail: %s", textContent(largeResult))
	}
	largeValue := decodeObject(t, largeResult.StructuredContent)
	largeLog := largeValue["log"].(string)
	if len(largeLog) == 0 || len(largeLog) > defaultTestLogLimit || largeValue["size"].(float64) <= defaultTestLogLimit || largeValue["truncated"] != true || !strings.HasSuffix(largeLog, "\n") {
		t.Fatalf("get_run default page metadata/log = %+v", largeValue)
	}
	largeLines := strings.Split(strings.TrimSuffix(largeLog, "\n"), "\n")
	for i, line := range largeLines {
		if line == "" {
			t.Fatalf("default get_run page contains an empty/partial line: %+v", largeValue)
		}
		if i > 0 {
			previous, parseErr := strconv.Atoi(largeLines[i-1])
			current, currentErr := strconv.Atoi(line)
			if parseErr != nil || currentErr != nil || current != previous+1 {
				t.Fatalf("default get_run split or skipped a line: %+v", largeValue)
			}
		}
	}

	tail := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": immediateID, "log_bytes": 1})
	if tail.IsError || decodeObject(t, tail.StructuredContent)["log"] != "d" {
		t.Fatalf("get_run did not enforce a one-byte log tail: %+v", tail)
	}
	state, err = store.OpenExisting(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	stored, err = state.RunByID(immediateID)
	_ = state.Close()
	if err != nil || !stored.LogPath.Valid {
		t.Fatalf("get_run fixture log is not retained before pruning: run=%+v err=%v", stored, err)
	}
	if err := os.Remove(filepath.Join(stateDir, stored.LogPath.String)); err != nil {
		t.Fatalf("prune fixture log: %v", err)
	}
	prunedDetail := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": immediateID})
	if prunedDetail.IsError {
		t.Fatalf("get_run pruned run: %s", textContent(prunedDetail))
	}
	prunedValue := decodeObject(t, prunedDetail.StructuredContent)
	if prunedValue["run"].(map[string]any)["log"].(map[string]any)["available"] != false || prunedValue["log"] != "" {
		t.Fatalf("get_run returned a pruned log as available: %+v", prunedValue)
	}

	cancelQueued := callTool(t, ctx, clientSession, "run_job", map[string]any{"name": "queued-cancel", "in": "1h"})
	if cancelQueued.IsError {
		t.Fatalf("queue run to cancel: %s", textContent(cancelQueued))
	}
	cancelID := int64(decodeObject(t, cancelQueued.StructuredContent)["run"].(map[string]any)["id"].(float64))
	cancelResult := callTool(t, ctx, clientSession, "cancel_run", map[string]any{"run_id": cancelID})
	if cancelResult.IsError {
		t.Fatalf("cancel_run: %s", textContent(cancelResult))
	}
	cancelled := decodeObject(t, cancelResult.StructuredContent)["runs"].([]any)
	if len(cancelled) != 1 || cancelled[0].(map[string]any)["status"] != "cancelled" {
		t.Fatalf("queued run cancellation result: %+v", cancelled)
	}
	cancelledDetail := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": cancelID})
	if cancelledDetail.IsError {
		t.Fatalf("get_run cancelled run: %s", textContent(cancelledDetail))
	}
	cancelledValue := decodeObject(t, cancelledDetail.StructuredContent)
	cancelledRun := cancelledValue["run"].(map[string]any)
	if cancelledRun["status"] != "cancelled" || cancelledValue["log"] != "" || cancelledRun["log"].(map[string]any)["available"] != false {
		t.Fatalf("get_run cancelled run returned unavailable-log error or wrong details: %+v", cancelledValue)
	}

	// A stale owner identity must end a wait without recovering the run or hook.
	for _, hook := range []bool{false, true} {
		t.Run(fmt.Sprintf("orphan hook=%t", hook), func(t *testing.T) {
			state, err := store.Open(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			defer state.Close()
			projectID, err := state.RegisterProject(root, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			run, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: fmt.Sprintf("orphan-%t", hook), Trigger: "manual", Digest: "test", Now: time.Now(), OwnerPID: os.Getpid(), OwnerStart: "stale-identity"})
			if err != nil {
				t.Fatal(err)
			}
			if hook {
				if err := state.FinishRun(run.ID, projectID, run.Job, store.Outcome{Status: "succeeded", FinishedAt: time.Now(), HookEvent: "on_success"}); err != nil {
					t.Fatal(err)
				}
			}
			waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			result := callTool(t, waitCtx, clientSession, "get_run", map[string]any{"run_id": run.ID, "wait_seconds": 10})
			if result.IsError {
				t.Fatalf("orphan detail: %+v", result)
			}
			detail := decodeObject(t, result.StructuredContent)
			detailRun := detail["run"].(map[string]any)
			if detail["orphaned"] != true || detailRun["orphaned"] != detail["orphaned"] {
				t.Fatalf("top-level and run orphan fields disagree: %+v", detail)
			}
			listed := callTool(t, waitCtx, clientSession, "list_runs", map[string]any{"job": run.Job})
			if listed.IsError {
				t.Fatalf("list orphan run: %+v", listed)
			}
			listedRuns := decodeObject(t, listed.StructuredContent)["runs"].([]any)
			if len(listedRuns) != 1 || listedRuns[0].(map[string]any)["orphaned"] != true {
				t.Fatalf("list_runs omitted orphan status: %+v", listedRuns)
			}
			if !hook {
				dashboard := callTool(t, waitCtx, clientSession, "status", map[string]any{})
				if dashboard.IsError {
					t.Fatalf("status with orphan: %+v", dashboard)
				}
				notices := decodeObject(t, dashboard.StructuredContent)["notices"].([]any)
				foundOrphan := false
				for _, notice := range notices {
					if notice.(map[string]any)["code"] == "orphaned" {
						message := notice.(map[string]any)["message"].(string)
						foundOrphan = strings.Contains(message, run.Job) && strings.Contains(message, fmt.Sprintf("#%d", run.ID))
					}
				}
				if !foundOrphan {
					t.Fatalf("status omitted orphan run notice: %+v", notices)
				}
			}
			stored, err := state.RunByID(run.ID)
			if err != nil || (!hook && stored.Status != "running") || (hook && stored.HookStatus.String != "running") {
				t.Fatalf("inspection recovered orphan: %+v err=%v", stored, err)
			}
		})
	}

	writeManifest(t, root, "jobs:\n  keep: {run: 'true'}\n")
	retainedRuns := callTool(t, ctx, clientSession, "list_runs", map[string]any{"job": "approved", "status": []string{"succeeded"}})
	if retainedRuns.IsError || len(decodeObject(t, retainedRuns.StructuredContent)["runs"].([]any)) == 0 {
		t.Fatalf("list_runs could not resolve removed job history: %+v", retainedRuns)
	}
	retainedJobRun := callTool(t, ctx, clientSession, "get_run", map[string]any{"job": "approved", "status": []string{"succeeded"}})
	if retainedJobRun.IsError || decodeObject(t, retainedJobRun.StructuredContent)["run"].(map[string]any)["job"] != "approved" {
		t.Fatalf("get_run could not resolve removed job history: %+v", retainedJobRun)
	}
}

func TestHTTPMCPRequiresAnEnabledProject(t *testing.T) {
	input, _, runID := stdioFixture(t)
	server := noonmcp.NewHTTPServer(input, "test")
	ctx := context.Background()
	clientTransport, serverTransport := protocol.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := protocol.NewClient(&protocol.Implementation{Name: "mcp-http-test", Version: "1"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = clientSession.Close()
		if err := serverSession.Wait(); err != nil {
			t.Errorf("HTTP MCP server session: %v", err)
		}
	})

	for _, test := range []struct {
		name string
		args map[string]any
		code string
	}{
		{name: "missing project", args: map[string]any{}, code: "usage"},
		{name: "unknown project", args: map[string]any{"project": filepath.Join(input.CWD, "unknown")}, code: "not_found"},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := callTool(t, ctx, clientSession, "list_jobs", test.args)
			failure := decodeObject(t, result.StructuredContent)["error"].(map[string]any)
			if !result.IsError || failure["code"] != test.code {
				t.Fatalf("HTTP MCP %s result: %+v", test.name, result)
			}
		})
	}
	valid := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": runID})
	if valid.IsError || decodeObject(t, valid.StructuredContent)["run"].(map[string]any)["status"] != "queued" {
		t.Fatalf("HTTP MCP could not inspect an enabled project's run: %+v", valid)
	}
}

func TestMCPRunJobCallerEnvIsolation(t *testing.T) {
	input, stateDir, _ := stdioFixture(t)
	ctx := context.Background()

	connect := func(t *testing.T, server *protocol.Server) *protocol.ClientSession {
		t.Helper()
		clientTransport, serverTransport := protocol.NewInMemoryTransports()
		serverSession, err := server.Connect(ctx, serverTransport, nil)
		if err != nil {
			t.Fatal(err)
		}
		client := protocol.NewClient(&protocol.Implementation{Name: "mcp-env-test", Version: "1"}, nil)
		clientSession, err := client.Connect(ctx, clientTransport, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = clientSession.Close()
			if err := serverSession.Wait(); err != nil {
				t.Errorf("MCP server session: %v", err)
			}
		})
		return clientSession
	}

	t.Run("HTTP MCP ignores process env", func(t *testing.T) {
		t.Setenv("NOON_DEPTH", "3")
		t.Setenv("NOON_PROJECT", input.CWD)
		t.Setenv("NOON_JOB", "probe")

		session := connect(t, noonmcp.NewHTTPServer(input, "test"))
		result := callTool(t, ctx, session, "run_job", map[string]any{"project": input.CWD, "name": "probe", "key": "http-mcp-1"})
		if result.IsError {
			t.Fatalf("HTTP MCP run_job failed: %+v", result)
		}
		runID := int64(decodeObject(t, result.StructuredContent)["run"].(map[string]any)["id"].(float64))
		state, err := store.OpenExisting(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		run, err := state.RunByID(runID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Depth != 0 {
			t.Fatalf("HTTP MCP run depth = %d, want 0", run.Depth)
		}

		sched := callTool(t, ctx, session, "run_job", map[string]any{"project": input.CWD, "name": "probe", "schedule": "every 1m", "for": "10m", "key": "http-mcp-sched"})
		if sched.IsError {
			t.Fatalf("HTTP MCP temporary schedule failed: %+v", sched)
		}
	})

	t.Run("stdio MCP rejects max-depth and self-trigger", func(t *testing.T) {
		session := connect(t, noonmcp.NewServer(input, "test"))

		t.Setenv("NOON_DEPTH", "3")
		t.Setenv("NOON_PROJECT", input.CWD)
		t.Setenv("NOON_JOB", "other")
		for _, args := range []map[string]any{
			{"name": "probe", "key": "stdio-depth"},
			{"name": "probe", "schedule": "every 1m", "for": "10m", "key": "stdio-depth-sched"},
		} {
			result := callTool(t, ctx, session, "run_job", args)
			failure := decodeObject(t, result.StructuredContent)["error"].(map[string]any)
			if !result.IsError || failure["code"] != "recursion" {
				t.Fatalf("stdio MCP max-depth %v: %+v", args, result)
			}
		}

		t.Setenv("NOON_DEPTH", "1")
		t.Setenv("NOON_PROJECT", input.CWD)
		t.Setenv("NOON_JOB", "probe")
		for _, args := range []map[string]any{
			{"name": "probe", "key": "stdio-self"},
			{"name": "probe", "schedule": "every 1m", "for": "10m", "key": "stdio-self-sched"},
		} {
			result := callTool(t, ctx, session, "run_job", args)
			failure := decodeObject(t, result.StructuredContent)["error"].(map[string]any)
			if !result.IsError || failure["code"] != "recursion" {
				t.Fatalf("stdio MCP self-trigger %v: %+v", args, result)
			}
		}
	})
}

func TestServeStdioCanonicalIDsAndEOFDrain(t *testing.T) {
	input, _, _ := stdioFixture(t)
	server := noonmcp.NewServer(input, "test")
	lines := []string{
		`{"jsonrpc":"2.0","id":"\u0061","method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"stdio-test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		"", // blank lines are inter-message whitespace, not protocol errors
		marshalProtocolLine(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": map[string]any{}}),
	}
	output, elapsed, err := serveStdio(t, server, strings.Join(lines, "\n")+"\n", 2*time.Second)
	if err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("ServeStdio did not drain EOF promptly: %s", elapsed)
	}
	responses := protocolResponses(t, output)
	if len(responses) != 2 {
		t.Fatalf("got %d responses, want initialize and tools/list: %s", len(responses), output)
	}
	if responseForID(responses, "a") == nil {
		t.Fatalf("initialize response did not canonicalize escaped id: %s", output)
	}
	list := responseForID(responses, float64(2))
	if list == nil || len(list["result"].(map[string]any)["tools"].([]any)) != 7 {
		t.Fatalf("tools/list response was not drained: %s", output)
	}
}

func TestServeStdioConcurrentCancellationAndEOFDrain(t *testing.T) {
	input, _, runID := stdioFixture(t)
	server := noonmcp.NewServer(input, "test")
	lines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"stdio-test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		marshalProtocolLine(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "get_run", "arguments": map[string]any{"run_id": runID, "wait_seconds": 3}}}),
		marshalProtocolLine(t, map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": 2, "reason": "test cancellation"}}),
		marshalProtocolLine(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "cancel_run", "arguments": map[string]any{"run_id": runID}}}),
	}
	output, elapsed, err := serveStdio(t, server, strings.Join(lines, "\n")+"\n", 2*time.Second)
	if err != nil {
		t.Fatalf("ServeStdio concurrent requests: %v", err)
	}
	responses := protocolResponses(t, output)
	if len(responses) != 3 {
		t.Fatalf("got %d responses, want initialize, get_run, and cancel_run: %s", len(responses), output)
	}
	getRun := responseForID(responses, float64(2))
	cancelledGet := getRun != nil && getRun["error"] != nil
	if getRun != nil {
		if result, ok := getRun["result"].(map[string]any); ok {
			cancelledGet = cancelledGet || result["isError"] == true
		}
	}
	if !cancelledGet {
		t.Fatalf("notifications/cancelled did not interrupt the waiting get_run: %s", output)
	}
	cancel := responseForID(responses, float64(3))
	if cancel == nil {
		t.Fatalf("cancel_run response missing: %s", output)
	}
	cancelledRuns := cancel["result"].(map[string]any)["structuredContent"].(map[string]any)["runs"].([]any)
	if len(cancelledRuns) != 1 || cancelledRuns[0].(map[string]any)["status"] != "cancelled" {
		t.Fatalf("cancel_run did not cancel the waiting run: %+v", cancel["result"])
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("get_run blocked subsequent cancellation for %s", elapsed)
	}
}

func TestServeStdioContextShutdownCancelsPendingRequest(t *testing.T) {
	input, _, runID := stdioFixture(t)
	server := noonmcp.NewServer(input, "test")
	lines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"stdio-test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		marshalProtocolLine(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "get_run", "arguments": map[string]any{"run_id": runID, "wait_seconds": 60}}}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	output := new(bytes.Buffer)
	done := make(chan error, 1)
	go func() {
		done <- noonmcp.ServeStdio(ctx, server, strings.NewReader(strings.Join(lines, "\n")+"\n"), output)
	}()
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ServeStdio shutdown error = %v, want context cancellation", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeStdio did not cancel its pending SDK request")
	}
}

func stdioFixture(t *testing.T) (config.Input, string, int64) {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", root)
	userConfigDir := filepath.Join(root, "user")
	stateDir := filepath.Join(root, "state", "noon")
	t.Setenv("XDG_CONFIG_HOME", userConfigDir)
	t.Setenv("XDG_STATE_HOME", filepath.Dir(stateDir))
	input := config.Input{CWD: root, UserConfigDir: userConfigDir, StateDirDefault: stateDir}
	writeManifest(t, root, "jobs:\n  probe: {run: 'true'}\n")
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.Enable(cfg, time.Now()); err != nil {
		t.Fatalf("enable stdio fixture: %v", err)
	}
	now := time.Now()
	queued, err := app.QueueRun(cfg, "probe", "", now.Add(time.Hour), now, time.Now, false, "test")
	if err != nil {
		t.Fatalf("queue stdio fixture run: %v", err)
	}
	return input, stateDir, queued.Run.ID
}

func serveStdio(t *testing.T, server *protocol.Server, input string, timeout time.Duration) ([]byte, time.Duration, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	output := new(bytes.Buffer)
	done := make(chan error, 1)
	started := time.Now()
	go func() {
		done <- noonmcp.ServeStdio(ctx, server, strings.NewReader(input), output)
	}()
	select {
	case err := <-done:
		return append([]byte(nil), output.Bytes()...), time.Since(started), err
	case <-ctx.Done():
		t.Fatalf("ServeStdio did not finish before %s", timeout)
		return nil, time.Since(started), ctx.Err()
	}
}

func marshalProtocolLine(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func protocolResponses(t *testing.T, output []byte) []map[string]any {
	t.Helper()
	var responses []map[string]any
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		var response map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &response); err != nil {
			t.Fatalf("decode stdio response %q: %v", scanner.Text(), err)
		}
		responses = append(responses, response)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return responses
}

func responseForID(responses []map[string]any, id any) map[string]any {
	for _, response := range responses {
		if reflect.DeepEqual(response["id"], id) {
			return response
		}
	}
	return nil
}

func writeManifest(t *testing.T, root, manifest string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
}

func callTool(t *testing.T, ctx context.Context, session *protocol.ClientSession, name string, arguments map[string]any) *protocol.CallToolResult {
	t.Helper()
	result, err := session.CallTool(ctx, &protocol.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	return result
}

func decodeValue(t *testing.T, data any) any {
	t.Helper()
	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var value any
	if err := json.Unmarshal(encoded, &value); err != nil {
		t.Fatalf("decode structured content %s: %v", encoded, err)
	}
	return value
}

func decodeObject(t *testing.T, data any) map[string]any {
	t.Helper()
	object, ok := decodeValue(t, data).(map[string]any)
	if !ok {
		t.Fatalf("structured content is not an object: %#v", data)
	}
	return object
}

func textContent(result *protocol.CallToolResult) string {
	var text []string
	for _, content := range result.Content {
		if block, ok := content.(*protocol.TextContent); ok {
			text = append(text, block.Text)
		}
	}
	return strings.Join(text, "\n")
}

func withMCPEnvironment(t *testing.T, key, value string, action func()) {
	t.Helper()
	previous, exists := os.LookupEnv(key)
	if err := os.Setenv(key, value); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if exists {
			_ = os.Setenv(key, previous)
		} else {
			_ = os.Unsetenv(key)
		}
	}()
	action()
}

func TestMCPStructuredResults(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	userConfigDir := filepath.Join(root, "user")
	stateDir := filepath.Join(root, "state", "noon")
	input := config.Input{CWD: root, UserConfigDir: userConfigDir, StateDirDefault: stateDir}
	writeManifest(t, root, "jobs:\n  audit: {run: 'true'}\n")
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.Enable(cfg, time.Now()); err != nil {
		t.Fatal(err)
	}

	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	projects, err := state.ProjectRecords()
	if err != nil || len(projects) != 1 {
		_ = state.Close()
		t.Fatalf("projects=%+v err=%v", projects, err)
	}
	projectID := projects[0].ID
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	exit0 := 0
	const unreferencedPath = "/nonexistent/must-never-be-opened/secret.txt"

	// Create 11 valid runs so the oldest is pruned, plus 1 invalid run.
	var firstID, latestValidID, invalidID int64
	for i := range 11 {
		run, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "audit", Trigger: "manual", Digest: "d", Now: now.Add(time.Duration(i) * time.Second)})
		if err != nil {
			_ = state.Close()
			t.Fatal(err)
		}
		if i == 0 {
			firstID = run.ID
		}
		latestValidID = run.ID
		log, err := state.RunLog(projectID, run.ID)
		if err != nil {
			_ = state.Close()
			t.Fatal(err)
		}
		_, _ = log.Write([]byte("ok\n"))
		logBytes, truncated, _ := log.Close()
		_ = state.SetRunLog(run.ID, log.Path())
		resPath, err := state.PrepareResultPath(run.ID)
		if err != nil {
			_ = state.Close()
			t.Fatal(err)
		}
		payload := fmt.Sprintf(`{"schema_version":1,"summary":"audit #%d","artifacts":[{"label":"report","path":%q}]}`, i, unreferencedPath)
		if err := os.WriteFile(resPath, []byte(payload), 0o600); err != nil {
			_ = state.Close()
			t.Fatal(err)
		}
		rel, status, errMsg := state.FinalizeResult(run.ID)
		if err := state.FinishRun(run.ID, projectID, "audit", store.Outcome{
			Status: "succeeded", FinishedAt: now.Add(time.Duration(i) * time.Second), ExitCode: &exit0,
			LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated,
			ResultPath: rel, ResultStatus: status, ResultError: errMsg,
		}); err != nil {
			_ = state.Close()
			t.Fatal(err)
		}
	}
	invRun, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "audit", Trigger: "manual", Digest: "d", Now: now.Add(time.Minute)})
	if err != nil {
		_ = state.Close()
		t.Fatal(err)
	}
	invalidID = invRun.ID
	log, _ := state.RunLog(projectID, invRun.ID)
	_, _ = log.Write([]byte("inv\n"))
	logBytes, truncated, _ := log.Close()
	_ = state.SetRunLog(invRun.ID, log.Path())
	if err := state.FinishRun(invRun.ID, projectID, "audit", store.Outcome{
		Status: "succeeded", FinishedAt: now.Add(time.Minute), ExitCode: &exit0,
		LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated,
		ResultStatus: "invalid", ResultError: "result file is not valid JSON",
	}); err != nil {
		_ = state.Close()
		t.Fatal(err)
	}
	_ = state.Close()

	ctx := context.Background()
	server := noonmcp.NewHTTPServer(input, "test")
	clientTransport, serverTransport := protocol.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := protocol.NewClient(&protocol.Implementation{Name: "mcp-test", Version: "1.0.0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = clientSession.Close()
		_ = serverSession.Wait()
	})

	// Valid run via get_run: exposes summary and un-dereferenced artifact path.
	gotValid := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": latestValidID})
	if gotValid.IsError {
		t.Fatalf("get_run valid failed: %+v", gotValid)
	}
	validRunMap := decodeObject(t, gotValid.StructuredContent)["run"].(map[string]any)
	validRes := validRunMap["result"].(map[string]any)
	if validRunMap["result_status"] != "ok" || validRes["summary"] != "audit #10" {
		t.Fatalf("get_run valid result = %+v", validRunMap)
	}
	artifacts := validRes["artifacts"].([]any)
	if len(artifacts) != 1 || artifacts[0].(map[string]any)["path"] != unreferencedPath {
		t.Fatalf("get_run artifact path altered: %+v", artifacts)
	}

	// Invalid run via get_run: reports invalid status and error without result object.
	gotInvalid := callTool(t, ctx, clientSession, "get_run", map[string]any{"run_id": invalidID})
	if gotInvalid.IsError {
		t.Fatalf("get_run invalid failed: %+v", gotInvalid)
	}
	invRunMap := decodeObject(t, gotInvalid.StructuredContent)["run"].(map[string]any)
	if invRunMap["result_status"] != "invalid" || invRunMap["result_error"] != "result file is not valid JSON" {
		t.Fatalf("get_run invalid = %+v", invRunMap)
	}
	if _, hasResult := invRunMap["result"]; hasResult {
		t.Fatalf("get_run invalid unexpectedly included result: %+v", invRunMap)
	}

	// Pruned run via list_runs: reports pruned status honestly.
	listed := callTool(t, ctx, clientSession, "list_runs", map[string]any{"project": root, "job": "audit", "limit": 20})
	if listed.IsError {
		t.Fatalf("list_runs failed: %+v", listed)
	}
	foundPruned := false
	for _, item := range decodeObject(t, listed.StructuredContent)["runs"].([]any) {
		r := item.(map[string]any)
		if int64(r["id"].(float64)) == firstID {
			foundPruned = true
			if r["result_status"] != "pruned" {
				t.Fatalf("pruned run in list_runs = %+v", r)
			}
			if _, hasResult := r["result"]; hasResult {
				t.Fatalf("pruned run unexpectedly included result: %+v", r)
			}
		}
	}
	if !foundPruned {
		t.Fatalf("pruned run %d not returned by list_runs", firstID)
	}
}

func TestMCPRunJobInputs(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv("HOME", root)
	userConfigDir := filepath.Join(root, "user")
	stateDir := filepath.Join(root, "state", "noon")
	input := config.Input{CWD: root, UserConfigDir: userConfigDir, StateDirDefault: stateDir}
	writeManifest(t, root, "jobs:\n  review:\n    run: 'true'\n    inputs:\n      - name: pr\n        pattern: '^[0-9]+$'\n  plain:\n    run: 'true'\n")
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.Enable(cfg, time.Now()); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	server := noonmcp.NewServer(input, "test")
	clientTransport, serverTransport := protocol.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := protocol.NewClient(&protocol.Implementation{Name: "mcp-test", Version: "1.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	// Valid inputs succeed and persist on the returned run.
	res, err := session.CallTool(ctx, &protocol.CallToolParams{
		Name:      "run_job",
		Arguments: map[string]any{"name": "review", "inputs": map[string]any{"pr": "123"}},
	})
	if err != nil || res.IsError {
		t.Fatalf("valid run_job failed: err=%v text=%s", err, textContent(res))
	}
	obj := decodeObject(t, res.StructuredContent)
	runObj := obj["run"].(map[string]any)
	inObj := runObj["inputs"].(map[string]any)
	if inObj["pr"] != "123" {
		t.Fatalf("returned run inputs = %+v", inObj)
	}

	// Missing, invalid-pattern, undeclared, and temporary-schedule calls fail cleanly.
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing", map[string]any{"name": "review"}, "missing required input"},
		{"bad pattern", map[string]any{"name": "review", "inputs": map[string]any{"pr": "abc"}}, "does not match pattern"},
		{"undeclared", map[string]any{"name": "plain", "inputs": map[string]any{"pr": "123"}}, "does not declare inputs"},
		{"schedule with inputs", map[string]any{"name": "review", "schedule": "every 10m", "for": "1h", "inputs": map[string]any{"pr": "123"}}, "inputs cannot be used with schedule"},
		{"schedule on inputs job", map[string]any{"name": "review", "schedule": "every 10m", "for": "1h"}, "declares required inputs"},
		{"expire_after without in or at", map[string]any{"name": "plain", "expire_after": "30m"}, "expire_after requires in or at"},
		{"expire_after too short", map[string]any{"name": "plain", "in": "1h", "expire_after": "30s"}, "at least 1m"},
	} {
		failRes, callErr := session.CallTool(ctx, &protocol.CallToolParams{Name: "run_job", Arguments: tc.args})
		if callErr != nil || !failRes.IsError || !strings.Contains(textContent(failRes), tc.want) {
			t.Errorf("%s: err=%v isError=%v text=%q want %q", tc.name, callErr, failRes.IsError, textContent(failRes), tc.want)
		}
	}

	// expire_after is accepted with in and with at, setting expires_at to due_at + expire_after.
	for _, args := range []map[string]any{
		{"name": "plain", "in": "1h", "expire_after": "30m"},
		{"name": "plain", "at": time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339), "expire_after": "45m"},
	} {
		okRes, callErr := session.CallTool(ctx, &protocol.CallToolParams{Name: "run_job", Arguments: args})
		if callErr != nil || okRes.IsError {
			t.Fatalf("run_job %v failed: err=%v text=%s", args, callErr, textContent(okRes))
		}
		runObj := decodeObject(t, okRes.StructuredContent)["run"].(map[string]any)
		if _, ok := runObj["expires_at"].(string); !ok {
			t.Fatalf("run_job %v missing expires_at: %+v", args, runObj)
		}
	}
}

func TestMCPOneTimeJobVisibilityAndNoCreationTool(t *testing.T) {
	input, _, _ := stdioFixture(t)
	cfg, err := app.LoadJobs(input, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := app.AddOneTimeJob(cfg, config.Job{Name: "check-later", Run: []string{"true"}, Enabled: true, Timeout: "1h"}, "k1", now.Add(48*time.Hour), now); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	clientTransport, serverTransport := protocol.NewInMemoryTransports()
	serverSession, err := noonmcp.NewServer(input, "test").Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := protocol.NewClient(&protocol.Implementation{Name: "mcp-once-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = session.Close()
		if err := serverSession.Wait(); err != nil {
			t.Errorf("MCP server session: %v", err)
		}
	}()

	// MCP exposes no creation tool.
	tools, err := session.ListTools(ctx, &protocol.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if strings.Contains(tool.Name, "add") || strings.Contains(tool.Name, "create") {
			t.Fatalf("unexpected creation tool exposed over MCP: %s", tool.Name)
		}
	}

	// list_jobs returns the once object on check-later.
	listed := callTool(t, ctx, session, "list_jobs", map[string]any{})
	if listed.IsError {
		t.Fatalf("list_jobs failed: %+v", listed)
	}
	jobs := decodeObject(t, listed.StructuredContent)["jobs"].([]any)
	var found map[string]any
	for _, item := range jobs {
		j := item.(map[string]any)
		if j["name"] == "check-later" {
			found = j
			break
		}
	}
	if found == nil {
		t.Fatalf("check-later missing from list_jobs: %+v", jobs)
	}
	once, ok := found["once"].(map[string]any)
	if !ok || once["at"] == nil || once["run_id"] == nil {
		t.Fatalf("check-later missing once object: %+v", found)
	}

	// run_job refuses queueing a pending one-time job.
	refused := callTool(t, ctx, session, "run_job", map[string]any{"name": "check-later"})
	if !refused.IsError {
		t.Fatalf("run_job on pending one-time job unexpectedly succeeded: %+v", refused)
	}
}
