package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/cli"
	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/runner"
	"github.com/brettinternet/noon/internal/scheduler"
	"github.com/brettinternet/noon/internal/store"
)

func TestTimestampedLogViews(t *testing.T) {
	root := sandbox(t)
	stateDir := filepath.Join(root, "state-dir")
	t.Setenv("NOON_STATE_DIR", stateDir)
	manifest := `jobs:
  timed:
    run: "printf 'alpha\\nFAIL bad\\nomega\\n'"
`
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	var runOut, runErr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"noon", "run", "timed"}, config.BuildOpts{}, &runOut, &runErr); code != 0 || runOut.String() != "alpha\nFAIL bad\nomega\n" {
		t.Fatalf("foreground run output was prefixed or changed: exit=%d stdout=%q stderr=%q", code, runOut.String(), runErr.String())
	}
	var jsonRunOut, jsonRunErr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"noon", "run", "timed", "--json"}, config.BuildOpts{}, &jsonRunOut, &jsonRunErr); code != 0 {
		t.Fatalf("create timestamp fixture run: exit=%d stdout=%s stderr=%s", code, jsonRunOut.String(), jsonRunErr.String())
	}
	var runResult map[string]any
	if err := json.Unmarshal(jsonRunOut.Bytes(), &runResult); err != nil {
		t.Fatal(err)
	}
	runID := int64(runResult["run"].(map[string]any)["id"].(float64))
	state, err := store.OpenExisting(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := state.RunByID(runID)
	if err != nil {
		_ = state.Close()
		t.Fatal(err)
	}
	t1 := time.Date(2026, 10, 19, 12, 34, 56, 789_000_000, time.UTC)
	t2 := t1.Add(time.Second)
	records := []store.TimingRecord{
		{Start: 0, End: int64(len("alpha\n")), UnixMilli: t1.UnixMilli()},
		{Start: int64(len("alpha\n")), End: int64(len("alpha\nFAIL bad\n")), UnixMilli: t2.UnixMilli()},
	}
	encoded := make([]byte, len(records)*24)
	for i, record := range records {
		start := i * 24
		binary.LittleEndian.PutUint64(encoded[start:start+8], uint64(record.Start))
		binary.LittleEndian.PutUint64(encoded[start+8:start+16], uint64(record.End))
		binary.LittleEndian.PutUint64(encoded[start+16:start+24], uint64(record.UnixMilli))
	}
	if err := os.WriteFile(filepath.Join(stateDir, stored.LogPath.String)+".timing", encoded, 0o600); err != nil {
		_ = state.Close()
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	invokeText := func(args ...string) (int, string, string) {
		t.Helper()
		var out, stderr bytes.Buffer
		code := cli.Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &out, &stderr)
		return code, out.String(), stderr.String()
	}
	const raw = "alpha\nFAIL bad\nomega\n"
	if code, out, _ := invokeText("logs", fmt.Sprint(runID)); code != 0 || out != raw {
		t.Fatalf("default log changed: exit=%d output=%q", code, out)
	}
	code, out, _ := invokeText("logs", fmt.Sprint(runID), "-t")
	want := app.LogTimestampLabel(stringPointerForTest(store.FormatTime(t1))) + " alpha\n" +
		app.LogTimestampLabel(stringPointerForTest(store.FormatTime(t2))) + " FAIL bad\n" +
		strings.Repeat("-", app.LogTimestampWidth) + " omega\n"
	if code != 0 || out != want {
		t.Fatalf("timestamped output: exit=%d got=%q want=%q", code, out, want)
	}
	prefix := strings.SplitN(out, " ", 2)[0]
	if len(prefix) != app.LogTimestampWidth || prefix[19] != '.' || prefix[23] != '+' && prefix[23] != '-' || prefix[26] != ':' {
		t.Fatalf("timestamp prefix lacks fixed milliseconds or explicit offset: %q", prefix)
	}
	code, out, _ = invokeText("logs", fmt.Sprint(runID), "--match", "FAIL", "--context", "1", "--timestamps")
	want = app.LogTimestampLabel(stringPointerForTest(store.FormatTime(t1))) + " 1-alpha\n" +
		app.LogTimestampLabel(stringPointerForTest(store.FormatTime(t2))) + " 2:FAIL bad\n" +
		strings.Repeat("-", app.LogTimestampWidth) + " 3-omega\n"
	if code != 0 || out != want {
		t.Fatalf("timestamp prefix ordering with search/context: exit=%d got=%q want=%q", code, out, want)
	}

	code, jsonOut, _ := invokeText("--json", "logs", fmt.Sprint(runID))
	if code != 0 {
		t.Fatalf("default JSON log: exit=%d output=%s", code, jsonOut)
	}
	var plain map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &plain); err != nil || plain["log"] != raw {
		t.Fatalf("default JSON log changed: %s err=%v", jsonOut, err)
	}
	if _, ok := plain["line_times"]; ok {
		t.Fatalf("default JSON unexpectedly included line_times: %+v", plain)
	}
	code, jsonOut, _ = invokeText("--json", "logs", fmt.Sprint(runID), "--timestamps")
	var timestamped map[string]any
	if code != 0 || json.Unmarshal([]byte(jsonOut), &timestamped) != nil || timestamped["log"] != raw {
		t.Fatalf("timestamp JSON changed raw log: exit=%d output=%s", code, jsonOut)
	}
	lineTimes := timestamped["line_times"].([]any)
	if len(lineTimes) != 3 || lineTimes[0].(map[string]any)["offset"] != float64(0) || lineTimes[1].(map[string]any)["offset"] != float64(len("alpha\n")) || lineTimes[2].(map[string]any)["time"] != nil {
		t.Fatalf("timestamp JSON line_times = %+v", lineTimes)
	}
	if !strings.Contains(timestamped["resume"].(string), "--timestamps") {
		t.Fatalf("resume guidance dropped timestamps option: %+v", timestamped)
	}
	code, jsonOut, _ = invokeText("--json", "logs", fmt.Sprint(runID), "--timestamps", "--after-cursor", "0", "--limit-bytes", "3")
	var page map[string]any
	if code != 0 || json.Unmarshal([]byte(jsonOut), &page) != nil || page["log"] != "alp" || page["next"] != float64(3) {
		t.Fatalf("timestamped raw page/cursor changed: exit=%d output=%s", code, jsonOut)
	}
	selectionArgs := []string{"logs", fmt.Sprint(runID), "--after-cursor", "0", "--limit-bytes", "3"}
	code, _, rawGuidance := invokeText(selectionArgs...)
	if code != 0 || !strings.HasPrefix(rawGuidance, "Continue: noon logs ") || !strings.Contains(rawGuidance, "--after-cursor 3 --limit-bytes 3") {
		t.Fatalf("raw selection guidance: exit=%d stderr=%q", code, rawGuidance)
	}
	code, _, timestampGuidance := invokeText(append(selectionArgs, "--timestamps")...)
	wantGuidance := strings.Replace(rawGuidance, " --limit-bytes 3", " --timestamps --limit-bytes 3", 1)
	if code != 0 || timestampGuidance != wantGuidance {
		t.Fatalf("timestamped selection guidance: exit=%d stderr=%q want=%q", code, timestampGuidance, wantGuidance)
	}
	if code, _, errOut := invokeText("logs", fmt.Sprint(runID), "--path", "--timestamps"); code != 2 || !strings.Contains(errOut, "cannot be used with --timestamps") {
		t.Fatalf("--path accepted --timestamps: exit=%d stderr=%q", code, errOut)
	}
}

type logChunkWriter chan []byte

func (w logChunkWriter) Write(p []byte) (int, error) {
	w <- bytes.Clone(p)
	return len(p), nil
}

func TestTimestampedFollowStreamsPartialLinesOnce(t *testing.T) {
	root := sandbox(t)
	stateDir := filepath.Join(root, "state-dir")
	t.Setenv("NOON_STATE_DIR", stateDir)
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte("version: 1\njobs: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	now := time.Date(2026, 10, 19, 16, 0, 0, 0, time.UTC)
	project, err := state.RegisterProject(root, now)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := runner.ProcessStartIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	run, err := state.CreateRun(store.NewRun{ProjectID: project, Job: "follow", Trigger: "manual", Digest: "test", Now: now, OwnerPID: os.Getpid(), OwnerStart: identity})
	if err != nil {
		t.Fatal(err)
	}
	log, err := state.RunLog(project, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SetRunLog(run.ID, log.Path()); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}

	chunks := make(logChunkWriter, 16)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	result := make(chan int, 1)
	go func() {
		result <- cli.Run(ctx, []string{"noon", "logs", fmt.Sprint(run.ID), "--follow", "--timestamps"}, config.BuildOpts{}, chunks, io.Discard)
	}()
	var displayed strings.Builder
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for !strings.Contains(displayed.String(), "partial") {
		select {
		case chunk := <-chunks:
			displayed.Write(chunk)
		case <-deadline.C:
			t.Fatalf("follow buffered a partial line until newline: %q", displayed.String())
		}
	}

	if _, err := log.Write([]byte(" continuation\n")); err != nil {
		t.Fatal(err)
	}
	logBytes, truncated, err := log.Close()
	if err != nil || truncated {
		t.Fatalf("close followed log: bytes=%d truncated=%t err=%v", logBytes, truncated, err)
	}
	exit := 0
	if err := state.FinishRun(run.ID, project, run.Job, store.Outcome{Status: "succeeded", FinishedAt: now.Add(2 * time.Second), ExitCode: &exit, LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated}); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-result:
		if code != 0 {
			t.Fatalf("timestamped follow exit=%d output=%q", code, displayed.String())
		}
	case <-ctx.Done():
		t.Fatalf("timestamped follow did not stop: %q", displayed.String())
	}
	for {
		select {
		case chunk := <-chunks:
			displayed.Write(chunk)
		default:
			goto drained
		}
	}
drained:
	completed, err := state.RunByID(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, timing, err := state.ReadRunLogWithTiming(completed)
	if err != nil {
		t.Fatal(err)
	}
	millis, ok := store.TimingAt(timing, 0)
	if !ok {
		t.Fatalf("first partial line lost its captured timing: %+v", timing)
	}
	firstTime := store.FormatTime(time.UnixMilli(millis))
	want := app.LogTimestampLabel(&firstTime) + " partial continuation\n"
	if displayed.String() != want {
		t.Fatalf("follow duplicated prefix or altered stream: got=%q want=%q", displayed.String(), want)
	}

	var resumedOut, resumedErr bytes.Buffer
	code := cli.Run(context.Background(), []string{"noon", "logs", fmt.Sprint(run.ID), "--follow", "--timestamps", "--after-cursor", "3"}, config.BuildOpts{}, &resumedOut, &resumedErr)
	if code != 0 || resumedOut.String() != "tial continuation\n" {
		t.Fatalf("resumed partial line got prefix or changed cursor: exit=%d output=%q stderr=%q", code, resumedOut.String(), resumedErr.String())
	}
}

func stringPointerForTest(value string) *string { return &value }

func TestHistoryAndLogs(t *testing.T) {
	t.Run("history, target selection, retention and shared JSON", func(t *testing.T) {
		project := sandbox(t)
		stateDir := filepath.Join(t.TempDir(), "state")
		t.Setenv("NOON_STATE_DIR", stateDir)
		manifest := `jobs:
  tests:
    run: "printf 'tests-log\\377'"
  bad:
    run: "printf bad-log; exit 7"
  prune:
    run: "printf old-log"
`
		if err := os.WriteFile(filepath.Join(project, "noon.yaml"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		runJSON := func(name string, wantExit int) int64 {
			t.Helper()
			var out, stderr bytes.Buffer
			code := cli.Run(context.Background(), []string{"noon", "run", name, "--json"}, config.BuildOpts{}, &out, &stderr)
			if code != wantExit {
				t.Fatalf("run %s: exit=%d want=%d stdout=%s stderr=%s", name, code, wantExit, out.String(), stderr.String())
			}
			var result map[string]any
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatalf("run JSON: %v: %s", err, out.String())
			}
			run := result["run"].(map[string]any)
			if _, ok := run["scheduled_at"]; !ok || run["scheduled_at"] != nil {
				t.Fatalf("shared run JSON lacks nullable scheduled_at: %+v", run)
			}
			if _, ok := run["log"].(map[string]any); !ok {
				t.Fatalf("shared run JSON lacks log metadata: %+v", run)
			}
			return int64(run["id"].(float64))
		}
		testsID := runJSON("tests", 0)
		badID := runJSON("bad", 7)

		// Multiple filters must merge before limiting, without duplicate runs.
		for _, tc := range []struct {
			flags []string
			ids   []int64
		}{
			{nil, []int64{badID, testsID}},
			{[]string{"--limit", "1"}, []int64{badID}},
			{[]string{"--status", "succeeded", "--limit", "1"}, []int64{testsID}},
		} {
			args := append([]string{"history", "tests", "bad", "tests", "--json"}, tc.flags...)
			code, result := invoke(t, args...)
			if code != 0 {
				t.Fatalf("multi-history: %d %+v", code, result)
			}
			got := result["runs"].([]any)
			if len(got) != len(tc.ids) {
				t.Fatalf("multi-history count: %+v", got)
			}
			for i, id := range tc.ids {
				if int64(got[i].(map[string]any)["id"].(float64)) != id {
					t.Fatalf("multi-history order: %+v", got)
				}
			}
		}

		code, history := invoke(t, "history", "--json")
		if code != 0 {
			t.Fatalf("history failed: %+v", history)
		}
		runs := history["runs"].([]any)
		if len(runs) != 2 {
			t.Fatalf("history count=%d: %+v", len(runs), runs)
		}
		newest, previous := runs[0].(map[string]any), runs[1].(map[string]any)
		if int64(newest["id"].(float64)) != badID || newest["status"] != "failed" || newest["exit_code"] != float64(7) || int64(previous["id"].(float64)) != testsID || previous["status"] != "succeeded" {
			t.Fatalf("history order/status/exit = %+v", runs)
		}
		for _, key := range []string{"id", "project", "job", "status", "trigger", "digest", "scheduled_at", "created_at", "started_at", "finished_at", "duration_ms", "exit_code", "signal", "error", "requested_by", "idempotency_key", "due_at", "cancel_requested_at", "event_file", "depth", "log"} {
			if _, ok := newest[key]; !ok {
				t.Fatalf("run JSON missing %q: %+v", key, newest)
			}
		}
		if newest["scheduled_at"] != nil || newest["signal"] != nil || newest["error"] != nil {
			t.Fatalf("nullable run values were not null: %+v", newest)
		}
		canonicalProject, err := filepath.EvalSymlinks(project)
		if err != nil {
			t.Fatal(err)
		}
		digest, digestIsString := newest["digest"].(string)
		if newest["project"] != canonicalProject || !digestIsString || digest == "" || newest["depth"] != float64(0) || newest["event_file"] != nil || newest["requested_by"] != nil || newest["idempotency_key"] != nil || newest["due_at"] != nil || newest["cancel_requested_at"] != nil {
			t.Fatalf("run project/request context: %+v", newest)
		}
		newestLog := newest["log"].(map[string]any)
		if newestLog["available"] != true || newestLog["bytes"] == float64(0) {
			t.Fatalf("run log metadata: %+v", newestLog)
		}
		newestPath, ok := newestLog["path"].(string)
		if !ok || !filepath.IsAbs(newestPath) {
			t.Fatalf("history log path is not absolute: %+v", newestLog)
		}
		if _, err := os.Stat(newestPath); err != nil {
			t.Fatalf("history log path does not exist: %q: %v", newestPath, err)
		}
		code, listJSON := invoke(t, "list", "--json")
		if code != 0 {
			t.Fatalf("list JSON failed: %+v", listJSON)
		}
		jobs := listJSON["jobs"].([]any)
		for _, raw := range jobs {
			job := raw.(map[string]any)
			if job["name"] == "bad" {
				last := job["last_run"].(map[string]any)
				if int64(last["id"].(float64)) != badID {
					t.Fatalf("list last_run mismatch: %+v", job)
				}
			}
		}
		for _, args := range [][]string{{"list"}, {}} {
			var out, stderr bytes.Buffer
			if code := cli.Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &out, &stderr); code != 0 || !strings.Contains(out.String(), "LAST") || !strings.Contains(out.String(), "✗ exit 7") {
				t.Fatalf("LAST column missing for %v: code=%d stdout=%s stderr=%s", args, code, out.String(), stderr.String())
			}
		}

		code, limited := invoke(t, "history", "--limit", "1", "--json")
		if code != 0 || len(limited["runs"].([]any)) != 1 || int64(limited["runs"].([]any)[0].(map[string]any)["id"].(float64)) != badID {
			t.Fatalf("history limit: %d %+v", code, limited)
		}
		code, statusBeforeLimit := invoke(t, "history", "--status", "succeeded", "--limit", "1", "--json")
		if code != 0 || len(statusBeforeLimit["runs"].([]any)) != 1 || int64(statusBeforeLimit["runs"].([]any)[0].(map[string]any)["id"].(float64)) != testsID {
			t.Fatalf("status filter was applied after limit: exit=%d history=%+v", code, statusBeforeLimit)
		}
		code, commaStatuses := invoke(t, "history", "--status", "failed,succeeded", "--json")
		if code != 0 || len(commaStatuses["runs"].([]any)) != 2 {
			t.Fatalf("comma-separated status filter: exit=%d history=%+v", code, commaStatuses)
		}
		code, repeatedStatuses := invoke(t, "history", "--status", "failed", "--status", "succeeded", "--json")
		if code != 0 || len(repeatedStatuses["runs"].([]any)) != 2 {
			t.Fatalf("repeated status filter: exit=%d history=%+v", code, repeatedStatuses)
		}
		code, invalidStatus := invoke(t, "history", "--status", "bogus", "--json")
		if code != 2 || invalidStatus["error"].(map[string]any)["code"] != "usage" || !strings.Contains(invalidStatus["error"].(map[string]any)["hint"].(string), "queued, running, succeeded, noop, failed") || !strings.Contains(invalidStatus["error"].(map[string]any)["hint"].(string), "expired") {
			t.Fatalf("invalid status did not list valid values: exit=%d error=%+v", code, invalidStatus)
		}
		code, invalidLimit := invoke(t, "history", "--limit", "51", "--json")
		if code != 2 || invalidLimit["error"].(map[string]any)["code"] != "usage" {
			t.Fatalf("invalid limit: %d %+v", code, invalidLimit)
		}
		code, emptyJob := invoke(t, "history", "", "--json")
		if code != 1 || emptyJob["error"].(map[string]any)["code"] != "not_found" {
			t.Fatalf("empty job matched all history: %d %+v", code, emptyJob)
		}
		code, unknown := invoke(t, "history", "tset", "--json")
		if code != 1 || unknown["error"].(map[string]any)["code"] != "not_found" || !strings.Contains(unknown["error"].(map[string]any)["hint"].(string), "tests") {
			t.Fatalf("unknown job: %d %+v", code, unknown)
		}

		code, bareLog := invoke(t, "logs", "--json")
		if code != 0 || int64(bareLog["run"].(map[string]any)["id"].(float64)) != badID || bareLog["log"] != "bad-log" {
			t.Fatalf("bare logs selection: %d %+v", code, bareLog)
		}
		logRun := bareLog["run"].(map[string]any)
		logPath, ok := logRun["log"].(map[string]any)["path"].(string)
		if !ok || logPath != newestPath {
			t.Fatalf("logs and history paths differ: logs=%+v history=%q", logRun["log"], newestPath)
		}
		var pathOut, pathErr bytes.Buffer
		code = cli.Run(context.Background(), []string{"noon", "logs", fmt.Sprint(badID), "--path"}, config.BuildOpts{}, &pathOut, &pathErr)
		if code != 0 || pathErr.Len() != 0 || pathOut.String() != newestPath+"\n" {
			t.Fatalf("logs --path: exit=%d stdout=%q stderr=%q want=%q", code, pathOut.String(), pathErr.String(), newestPath+"\n")
		}
		for _, args := range [][]string{{"logs", fmt.Sprint(badID), "--path", "--json"}, {"logs", fmt.Sprint(badID), "--path", "--follow"}} {
			var conflictOut, conflictErr bytes.Buffer
			code := cli.Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &conflictOut, &conflictErr)
			if code != 2 || !strings.Contains(conflictOut.String()+conflictErr.String(), "log.path") {
				t.Fatalf("logs --path conflict %v: exit=%d stdout=%q stderr=%q", args, code, conflictOut.String(), conflictErr.String())
			}
			if args[len(args)-1] == "--json" {
				var errorOutput map[string]any
				if err := json.Unmarshal(conflictOut.Bytes(), &errorOutput); err != nil {
					t.Fatalf("logs --path --json did not return JSON error: %v stdout=%q", err, conflictOut.String())
				}
				failure := errorOutput["error"].(map[string]any)
				if failure["code"] != "usage" || !strings.Contains(failure["hint"].(string), "log.path") || conflictErr.Len() != 0 {
					t.Fatalf("logs --path --json error = %+v stderr=%q", failure, conflictErr.String())
				}
			}
		}
		code, namedLog := invoke(t, "logs", "tests", "--json")
		if code != 0 || int64(namedLog["run"].(map[string]any)["id"].(float64)) != testsID || namedLog["log"] != "tests-log�" {
			t.Fatalf("job logs selection or UTF-8 replacement: %d %+v", code, namedLog)
		}
		code, repairedPage := invoke(t, "logs", fmt.Sprint(testsID), "--json", "--after-cursor", "0", "--limit-bytes", "10")
		if code != 0 || repairedPage["log"] != "tests-log" || repairedPage["next"] != float64(9) || len(repairedPage["log"].(string)) > 10 {
			t.Fatalf("repaired forward page exceeded its byte cap or used repaired cursor: %d %+v", code, repairedPage)
		}
		code, repairedNext := invoke(t, "logs", fmt.Sprint(testsID), "--json", "--after-cursor", "9", "--limit-bytes", "3")
		if code != 0 || repairedNext["log"] != "�" || repairedNext["next"] != float64(10) || len(repairedNext["log"].(string)) > 3 {
			t.Fatalf("repaired next page did not resume at raw byte offset 9: %d %+v", code, repairedNext)
		}
		code, runLog := invoke(t, "logs", fmt.Sprint(testsID), "--json")
		if code != 0 || int64(runLog["run"].(map[string]any)["id"].(float64)) != testsID {
			t.Fatalf("run ID logs selection: %d %+v", code, runLog)
		}
		var rawOut, rawErr bytes.Buffer
		if code := cli.Run(context.Background(), []string{"noon", "logs", "tests"}, config.BuildOpts{}, &rawOut, &rawErr); code != 0 || !bytes.Equal(rawOut.Bytes(), []byte{'t', 'e', 's', 't', 's', '-', 'l', 'o', 'g', 0xff}) {
			t.Fatalf("plain logs did not preserve stored bytes: %d %v %q", code, rawOut.Bytes(), rawErr.String())
		}

		state, err := store.Open(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		projectID, err := state.RegisterProject(project, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		var oldRun int64
		for i := range 22 {
			now := time.Now().Add(time.Duration(i) * time.Millisecond)
			run, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "prune", Trigger: "manual", Digest: "test", Now: now, OwnerPID: os.Getpid(), OwnerStart: "test", EventData: []byte(`{"pruned":true}`), EventSource: "cli"})
			if err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				oldRun = run.ID
			}
			log, err := state.RunLog(projectID, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := log.Write([]byte("old-log")); err != nil {
				t.Fatal(err)
			}
			logBytes, truncated, err := log.Close()
			if err != nil {
				t.Fatal(err)
			}
			if err := state.SetRunLog(run.ID, log.Path()); err != nil {
				t.Fatal(err)
			}
			exit := 0
			if err := state.FinishRun(run.ID, projectID, "prune", store.Outcome{Status: "succeeded", FinishedAt: now, ExitCode: &exit, LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated}); err != nil {
				t.Fatal(err)
			}
		}
		if err := state.Close(); err != nil {
			t.Fatal(err)
		}
		missingLog := filepath.Join(stateDir, "logs", fmt.Sprint(projectID), fmt.Sprintf("%d.log", testsID))
		if err := os.Remove(missingLog); err != nil {
			t.Fatal(err)
		}
		var missingOut, missingErr bytes.Buffer
		code = cli.Run(context.Background(), []string{"noon", "logs", fmt.Sprint(testsID), "--follow"}, config.BuildOpts{}, &missingOut, &missingErr)
		if code != 1 || !strings.Contains(missingErr.String(), "Logs are kept for the newest 10 runs per job") {
			t.Fatalf("missing terminal log follow did not explain retention: exit=%d stdout=%s stderr=%s", code, missingOut.String(), missingErr.String())
		}
		missingOut.Reset()
		missingErr.Reset()
		code = cli.Run(context.Background(), []string{"noon", "logs", fmt.Sprint(testsID), "--path"}, config.BuildOpts{}, &missingOut, &missingErr)
		if code != 1 || missingOut.Len() != 0 || !strings.Contains(missingErr.String(), "Logs are kept for the newest 10 runs per job") {
			t.Fatalf("missing terminal log path did not explain retention: exit=%d stdout=%s stderr=%s", code, missingOut.String(), missingErr.String())
		}
		code, defaultHistory := invoke(t, "history", "--json")
		if code != 0 || len(defaultHistory["runs"].([]any)) != 20 {
			t.Fatalf("default history limit: %d %+v", code, defaultHistory)
		}
		code, maximumHistory := invoke(t, "history", "--limit", "50", "--json")
		if code != 0 || len(maximumHistory["runs"].([]any)) != 24 {
			t.Fatalf("maximum history limit: %d %+v", code, maximumHistory)
		}
		code, prunedHistory := invoke(t, "history", "prune", "--limit", "50", "--json")
		var prunedRun map[string]any
		for _, raw := range prunedHistory["runs"].([]any) {
			run := raw.(map[string]any)
			if int64(run["id"].(float64)) == oldRun {
				prunedRun = run
				break
			}
		}
		if code != 0 || prunedRun == nil {
			t.Fatalf("pruned run missing from history: exit=%d history=%+v", code, prunedHistory)
		}
		prunedLog := prunedRun["log"].(map[string]any)
		if prunedLog["available"] != false || prunedLog["path"] != nil || prunedRun["event_file"] != nil {
			t.Fatalf("pruned run paths were not null: run=%+v", prunedRun)
		}
		var out, stderr bytes.Buffer
		code = cli.Run(context.Background(), []string{"noon", "logs", fmt.Sprint(oldRun), "--path"}, config.BuildOpts{}, &out, &stderr)
		if code != 1 || !strings.Contains(stderr.String(), "Logs are kept for the newest 10 runs per job") {
			t.Fatalf("pruned log path error: exit=%d stdout=%s stderr=%s", code, out.String(), stderr.String())
		}
	})

	t.Run("logs skip newer queued runs without an explicit status", func(t *testing.T) {
		project := sandbox(t)
		manifest := "jobs:\n  tests:\n    run: 'printf started-log'\n"
		if err := os.WriteFile(filepath.Join(project, "noon.yaml"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, stderr bytes.Buffer
		if code := cli.Run(context.Background(), []string{"noon", "run", "tests"}, config.BuildOpts{}, &out, &stderr); code != 0 {
			t.Fatalf("run tests: exit=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
		}
		out.Reset()
		stderr.Reset()
		if code := cli.Run(context.Background(), []string{"noon", "enable"}, config.BuildOpts{}, &out, &stderr); code != 0 {
			t.Fatalf("enable project for queued fixture: exit=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
		}
		out.Reset()
		stderr.Reset()
		if code := cli.Run(context.Background(), []string{"noon", "run", "tests", "--detach"}, config.BuildOpts{}, &out, &stderr); code != 0 {
			t.Fatalf("queue tests: exit=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
		}
		code, queuedHistory := invoke(t, "history", "tests", "--status", "queued", "--json")
		if code != 0 || len(queuedHistory["runs"].([]any)) != 1 {
			t.Fatalf("queued run fixture missing: exit=%d history=%+v", code, queuedHistory)
		}
		queuedID := int64(queuedHistory["runs"].([]any)[0].(map[string]any)["id"].(float64))
		code, latestStarted := invoke(t, "logs", "tests", "--json")
		if code != 0 || int64(latestStarted["run"].(map[string]any)["id"].(float64)) == queuedID || latestStarted["log"] != "started-log" {
			t.Fatalf("logs selected newer queued run instead of latest started: exit=%d result=%+v", code, latestStarted)
		}
		code, explicitlyQueued := invoke(t, "logs", "tests", "--status", "queued", "--json")
		if code != 1 || explicitlyQueued["error"].(map[string]any)["code"] != "not_found" || explicitlyQueued["error"].(map[string]any)["message"] != fmt.Sprintf("run %d is queued and has not started", queuedID) || explicitlyQueued["error"].(map[string]any)["hint"] != fmt.Sprintf("Follow it: noon logs %d --follow", queuedID) {
			t.Fatalf("explicit queued selection did not select the queued run: exit=%d result=%+v", code, explicitlyQueued)
		}
		code, cancelled := invoke(t, "cancel", fmt.Sprint(queuedID), "--json")
		if code != 0 {
			t.Fatalf("cancel queued: %d %+v", code, cancelled)
		}
		code, neverStarted := invoke(t, "logs", fmt.Sprint(queuedID), "--json")
		failure := neverStarted["error"].(map[string]any)
		if code != 1 || failure["code"] != "not_found" || failure["message"] != fmt.Sprintf("run %d was cancelled and never started, so it has no log", queuedID) || failure["hint"] != nil {
			t.Fatalf("never-started log: %d %+v", code, neverStarted)
		}
	})

	t.Run("removed jobs remain readable from retained history", func(t *testing.T) {
		project := sandbox(t)
		manifest := "jobs:\n  gone:\n    run: 'printf retained-log'\n  keep:\n    run: 'true'\n"
		path := filepath.Join(project, "noon.yaml")
		if err := os.WriteFile(path, []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, stderr bytes.Buffer
		if code := cli.Run(context.Background(), []string{"noon", "run", "gone"}, config.BuildOpts{}, &out, &stderr); code != 0 {
			t.Fatalf("run gone: exit=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
		}
		if err := os.WriteFile(path, []byte("jobs:\n  keep:\n    run: 'true'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, history := invoke(t, "history", "gone", "--json")
		if code != 0 || len(history["runs"].([]any)) != 1 || history["runs"].([]any)[0].(map[string]any)["job"] != "gone" {
			t.Fatalf("removed job history: exit=%d result=%+v", code, history)
		}
		code, logs := invoke(t, "logs", "gone", "--json")
		if code != 0 || logs["log"] != "retained-log" {
			t.Fatalf("removed job logs: exit=%d result=%+v", code, logs)
		}
		code, outText, errText := invokeText(t, "logs", "gone", "--status", "failed")
		if code != 0 || outText != "No runs of gone match --status failed.\n" || errText != "" {
			t.Fatalf("empty logs status selection message: exit=%d stdout=%q stderr=%q", code, outText, errText)
		}
		code, outText, errText = invokeText(t, "history", "gone", "--status", "failed")
		if code != 0 || outText != "No runs of gone match --status failed.\n" || errText != "" {
			t.Fatalf("empty history status selection message: exit=%d stdout=%q stderr=%q", code, outText, errText)
		}
		for _, command := range []string{"history", "logs"} {
			code, unknown := invoke(t, command, "never-seen", "--json")
			if code != 1 || unknown["error"].(map[string]any)["code"] != "not_found" {
				t.Fatalf("%s accepted a never-seen job: exit=%d result=%+v", command, code, unknown)
			}
		}
	})

	t.Run("tail selection and query usage errors", func(t *testing.T) {
		project := sandbox(t)
		stateDir := filepath.Join(t.TempDir(), "state")
		t.Setenv("NOON_STATE_DIR", stateDir)
		manifest := "jobs:\n  tests:\n    run: \"printf 'one\\ntwo\\nthree\\n'\"\n"
		if err := os.WriteFile(filepath.Join(project, "noon.yaml"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		var runOut, runErr bytes.Buffer
		if code := cli.Run(context.Background(), []string{"noon", "run", "tests"}, config.BuildOpts{}, &runOut, &runErr); code != 0 {
			t.Fatalf("run tests: exit=%d stdout=%q stderr=%q", code, runOut.String(), runErr.String())
		}
		var out, stderr bytes.Buffer
		if code := cli.Run(context.Background(), []string{"noon", "logs", "tests", "--tail", "2"}, config.BuildOpts{}, &out, &stderr); code != 0 {
			t.Fatalf("logs --tail 2: exit=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
		}
		if out.String() != "two\nthree\n" || stderr.String() != fmt.Sprintf("Continue: noon logs --state-dir %s 1 --after-cursor 14\n", stateDir) {
			t.Fatalf("tail output/cursor = stdout %q stderr %q", out.String(), stderr.String())
		}
		for _, args := range [][]string{
			{"logs", "1", "--status", "failed"},
			{"logs", "tests", "--context", "2"},
			{"logs", "tests", "--match", "("},
			{"logs", "tests", "--follow", "--match", "boom"},
			{"logs", "tests", "--path", "--tail", "1"},
			{"logs", "tests", "--section", "nope"},
			{"logs", "tests", "--section="},
			{"logs", "tests", "--section", "job", "--follow"},
		} {
			out.Reset()
			stderr.Reset()
			code := cli.Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &out, &stderr)
			if code != 2 || out.Len() != 0 || !strings.Contains(stderr.String(), "noon:") {
				t.Errorf("usage case %v: exit=%d stdout=%q stderr=%q", args, code, out.String(), stderr.String())
			}
		}
	})

	t.Run("read-only inspection with no state", func(t *testing.T) {
		root := sandbox(t)
		manifest := "jobs:\n  tests:\n    run: 'printf not-run'\n"
		if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"history"}, {"logs"}, {"list"}} {
			var out, stderr bytes.Buffer
			code := cli.Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &out, &stderr)
			if code != 0 || stderr.Len() != 0 {
				t.Fatalf("%v: exit=%d stdout=%s stderr=%s", args, code, out.String(), stderr.String())
			}
			if args[0] != "list" && !strings.Contains(out.String(), "No runs") {
				t.Fatalf("%v did not report no runs: %q", args, out.String())
			}
		}
		if _, err := os.Stat(filepath.Join(root, "state", "noon")); !os.IsNotExist(err) {
			t.Fatalf("inspection created state: %v", err)
		}
		if entries := projectFiles(t, root); len(entries) != 1 || entries[0] != "noon.yaml" {
			t.Fatalf("inspection changed project files: %v", entries)
		}
	})
}

func TestLogsFollow(t *testing.T) {
	t.Run("queued transitions", func(t *testing.T) {
		for _, cancelled := range []bool{true, false} {
			t.Run(fmt.Sprintf("cancelled=%t", cancelled), func(t *testing.T) {
				project := sandbox(t)
				stateDir := filepath.Join(project, "state", "noon")
				if err := os.WriteFile(filepath.Join(project, "noon.yaml"), []byte("jobs:\n  queued:\n    run: \"printf 'queued-output\\\\n'\"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				for _, args := range [][]string{{"enable"}, {"run", "queued", "--detach"}} {
					var out, stderr bytes.Buffer
					if code := cli.Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &out, &stderr); code != 0 {
						t.Fatalf("%v: exit=%d %s", args, code, &stderr)
					}
				}
				ctx, stop := context.WithCancel(context.Background())
				defer stop()
				notices, writer := io.Pipe()
				defer notices.Close()
				var output bytes.Buffer
				done := make(chan int, 1)
				go func() {
					done <- cli.Run(ctx, []string{"noon", "logs", "1", "--follow"}, config.BuildOpts{}, &output, writer)
					_ = writer.Close()
				}()
				reader := bufio.NewReader(notices)
				line, err := reader.ReadString('\n')
				if err != nil || line != "noon: run 1 is queued; waiting for it to start\n" {
					t.Fatalf("queued notice=%q err=%v", line, err)
				}
				if cancelled {
					var out, stderr bytes.Buffer
					if code := cli.Run(ctx, []string{"noon", "cancel", "1"}, config.BuildOpts{}, &out, &stderr); code != 0 {
						t.Fatalf("cancel: exit=%d %s", code, &stderr)
					}
				} else {
					schedulerCtx, stopScheduler := context.WithCancel(ctx)
					ticks := time.NewTicker(10 * time.Millisecond)
					defer ticks.Stop()
					schedulerDone := make(chan error, 1)
					go func() {
						schedulerDone <- scheduler.Serve(schedulerCtx, scheduler.ServeOptions{
							StateDir: stateDir, StateDirDefault: stateDir, UserConfigDir: filepath.Join(project, "config"),
							Version: "test", Environment: os.Environ(), Logger: io.Discard, IgnoreSignals: true, Ticks: ticks.C,
						})
					}()
					defer func() {
						stopScheduler()
						if err := <-schedulerDone; err != nil {
							t.Errorf("scheduler: %v", err)
						}
					}()
				}
				stderrDone := make(chan string, 1)
				go func() {
					data, _ := io.ReadAll(reader)
					stderrDone <- string(data)
				}()
				select {
				case code := <-done:
					stderr := <-stderrDone
					if cancelled {
						if code != 1 || stderr != "noon: run 1 was cancelled and never started, so it has no log\n" || output.Len() != 0 {
							t.Fatalf("cancelled follow: exit=%d out=%q err=%q", code, &output, stderr)
						}
					} else if code != 0 || output.String() != "queued-output\n" || stderr != "" {
						t.Fatalf("started follow: exit=%d out=%q err=%q", code, &output, stderr)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("queued follow did not finish within 2s")
				}
			})
		}
	})
	t.Run("owner exits during follow", func(t *testing.T) {
		project := sandbox(t)
		stateDir := filepath.Join(project, "state", "noon")
		state, err := store.Open(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		projectID, err := state.RegisterProject(project, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		owner := exec.Command("sh", "-c", "printf 'before-owner-exit\\n'; exec sleep 30")
		output, err := owner.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := owner.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = owner.Process.Kill(); _ = owner.Wait() }()
		identity, err := runner.ProcessStartIdentity(owner.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		run, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "orphan", Trigger: "manual", Digest: "test", Now: time.Now(), OwnerPID: owner.Process.Pid, OwnerStart: identity})
		if err != nil {
			t.Fatal(err)
		}
		log, err := state.RunLog(projectID, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(output).ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if _, err := log.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := log.Close(); err != nil {
			t.Fatal(err)
		}
		if err := state.SetRunLog(run.ID, log.Path()); err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		followOut, writer := io.Pipe()
		defer followOut.Close()
		var stderr bytes.Buffer
		done := make(chan int, 1)
		go func() {
			done <- cli.Run(ctx, []string{"noon", "logs", fmt.Sprint(run.ID), "--follow"}, config.BuildOpts{}, writer, &stderr)
			_ = writer.Close()
		}()
		got, err := bufio.NewReader(followOut).ReadString('\n')
		if err != nil || got != line {
			t.Fatalf("live output=%q err=%v", got, err)
		}
		if err := owner.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = owner.Wait()
		select {
		case code := <-done:
			if code != 1 || !strings.Contains(stderr.String(), "owner process exited without recording a result") || !strings.Contains(stderr.String(), fmt.Sprintf("Record it: noon cancel %d", run.ID)) {
				t.Fatalf("orphan follow: exit=%d stderr=%q", code, &stderr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("orphan follow did not stop within 3s")
		}
		err = app.FollowLog(ctx, stateDir, run.ID, nil, nil, io.Discard, io.Discard, io.Discard, false)
		if failure, ok := err.(*app.Error); !ok || failure.Code != "orphaned" {
			t.Fatalf("orphan error=%v", err)
		}
		unchanged, err := state.RunByID(run.ID)
		if err != nil || unchanged.Status != "running" || unchanged.FinishedAt.Valid {
			t.Fatalf("follow mutated orphan: %+v err=%v", unchanged, err)
		}
	})
	project := sandbox(t)
	stateDir := filepath.Join(t.TempDir(), "state")
	t.Setenv("NOON_STATE_DIR", stateDir)
	manifest := `jobs:
  tests:
    run: 'printf "earlier\\n"; sleep 0.2; printf "first\\n"; sleep 0.5; printf "later\\n"'
  tail:
    run: "printf 'earlier\\n'; sleep 0.2; printf 'latest\\n'; sleep 0.5; printf 'later\\n'"
  large:
    run: "head -c 1048576 /dev/zero | tr '\\000' x; sleep 0.3; head -c 100000 /dev/zero | tr '\\000' y; printf 'TAIL-MARKER\\n'"
  partial:
    run: "printf 'complete\\npartial'; sleep 1; printf '\\nfinished\\n'"
`
	if err := os.WriteFile(filepath.Join(project, "noon.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	projectID, err := state.RegisterProject(project, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()

	runAndFollow := func(name string, followArgs []string, readyLine string) (string, time.Time) {
		t.Helper()
		type result struct {
			code int
			out  string
			err  string
			at   time.Time
		}
		runDone := make(chan result, 1)
		go func() {
			var out, stderr bytes.Buffer
			code := cli.Run(context.Background(), []string{"noon", "run", name}, config.BuildOpts{}, &out, &stderr)
			runDone <- result{code: code, out: out.String(), err: stderr.String(), at: time.Now()}
		}()
		runID, deadline := int64(0), time.Now().Add(3*time.Second)
		for time.Now().Before(deadline) {
			runs, err := state.RunsForJob(projectID, name)
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) > 0 && runs[0].Status == "running" {
				runID = runs[0].ID
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if runID == 0 {
			t.Fatalf("%s run did not become active", name)
		}
		if readyLine != "" {
			ready := false
			readyDeadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(readyDeadline) {
				runs, err := state.RunsForJob(projectID, name)
				if err != nil {
					t.Fatal(err)
				}
				if len(runs) > 0 && runs[0].LogPath.Valid {
					data, readErr := state.ReadRunLog(runs[0])
					if readErr == nil && bytes.Contains(data, []byte(readyLine)) {
						ready = true
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !ready {
				t.Fatalf("%s log did not contain %q before follow", name, readyLine)
			}
		}
		followStarted := time.Now()
		followDone := make(chan result, 1)
		go func() {
			var out, stderr bytes.Buffer
			args := append([]string{"noon", "logs", fmt.Sprint(runID)}, followArgs...)
			code := cli.Run(context.Background(), args, config.BuildOpts{}, &out, &stderr)
			followDone <- result{code: code, out: out.String(), err: stderr.String(), at: time.Now()}
		}()
		var runResult result
		select {
		case runResult = <-runDone:
			if runResult.code != 0 {
				t.Fatalf("%s run failed: %d %s", name, runResult.code, runResult.err)
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("%s run did not finish", name)
		}
		select {
		case followed := <-followDone:
			if followed.code != 0 {
				t.Fatalf("%s follow failed: %d stdout=%q stderr=%q", name, followed.code, followed.out, followed.err)
			}
			if followed.at.Sub(runResult.at) > 2*time.Second || followed.at.Before(followStarted) {
				t.Fatalf("%s follow returned too late: run=%s follow=%s", name, runResult.at, followed.at)
			}
			return followed.out, runResult.at
		case <-time.After(3 * time.Second):
			t.Fatalf("%s follow did not return after the run finished", name)
			return "", time.Time{}
		}
	}

	type partialRunResult struct {
		code int
		err  string
	}
	partialDone := make(chan partialRunResult, 1)
	go func() {
		var out, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{"noon", "run", "partial"}, config.BuildOpts{}, &out, &stderr)
		partialDone <- partialRunResult{code: code, err: stderr.String()}
	}()
	partialRunID := int64(0)
	partialDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(partialDeadline) {
		runs, err := state.RunsForJob(projectID, "partial")
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) > 0 && runs[0].Status == "running" && runs[0].LogPath.Valid {
			data, readErr := state.ReadRunLog(runs[0])
			if readErr == nil && bytes.Equal(data, []byte("complete\npartial")) {
				partialRunID = runs[0].ID
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if partialRunID == 0 {
		t.Fatal("partial run did not expose its unterminated log line while active")
	}
	var plainOut, plainErr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"noon", "logs", fmt.Sprint(partialRunID)}, config.BuildOpts{}, &plainOut, &plainErr); code != 0 || plainErr.Len() != 0 || plainOut.String() != "complete\npartial" {
		t.Fatalf("unflagged active log = exit %d stdout=%q stderr=%q; want all raw bytes", code, plainOut.String(), plainErr.String())
	}
	var jsonOut, jsonErr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"noon", "logs", fmt.Sprint(partialRunID), "--json"}, config.BuildOpts{}, &jsonOut, &jsonErr); code != 0 || jsonErr.Len() != 0 {
		t.Fatalf("unflagged active JSON log = exit %d stdout=%q stderr=%q", code, jsonOut.String(), jsonErr.String())
	}
	var jsonLog struct {
		Log string `json:"log"`
	}
	if err := json.Unmarshal(jsonOut.Bytes(), &jsonLog); err != nil || jsonLog.Log != "complete\npartial" {
		t.Fatalf("unflagged active JSON log=%q err=%v; want complete and partial lines", jsonLog.Log, err)
	}
	var selectedOut, selectedErr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"noon", "logs", fmt.Sprint(partialRunID), "--after-cursor", "0"}, config.BuildOpts{}, &selectedOut, &selectedErr); code != 0 || selectedOut.String() != "complete\n" {
		t.Fatalf("flagged active log = exit %d stdout=%q stderr=%q; want only complete lines", code, selectedOut.String(), selectedErr.String())
	}
	select {
	case result := <-partialDone:
		if result.code != 0 {
			t.Fatalf("partial run failed: exit=%d stderr=%q", result.code, result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("partial run did not finish")
	}

	followed, _ := runAndFollow("tests", []string{"--follow"}, "")
	if !strings.Contains(followed, "earlier\nfirst\nlater\n") {
		t.Fatalf("follow omitted output written after it began: %q", followed)
	}
	followed, _ = runAndFollow("tail", []string{"--tail", "1", "--follow"}, "latest\n")
	if strings.Contains(followed, "earlier\n") || !strings.Contains(followed, "latest\nlater\n") {
		t.Fatalf("tail follow output = %q; want latest and later but not earlier", followed)
	}
	followed, _ = runAndFollow("large", []string{"--follow"}, "")
	notice := "[noon: output past 1 MiB is shown when the run ends]"
	noticeAt := strings.Index(followed, notice)
	if noticeAt < 0 || noticeAt > (1<<20)+1 || !strings.Contains(followed, "TAIL-MARKER") || strings.Index(followed, "TAIL-MARKER") < noticeAt {
		t.Fatalf("follow exposed overflow tail before notice or omitted terminal tail: notice=%d len=%d tail=%q", noticeAt, len(followed), followed[len(followed)-min(len(followed), 100):])
	}
	var out, stderr bytes.Buffer
	code := cli.Run(context.Background(), []string{"noon", "logs", "--follow", "--json"}, config.BuildOpts{}, &out, &stderr)
	if code != 2 || !strings.Contains(out.String(), `"code":"usage"`) || !strings.Contains(out.String(), "cannot be used with --json") || stderr.Len() != 0 {
		t.Fatalf("follow JSON exit=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
	}
}

func TestStructuredResultCLIAndHooks(t *testing.T) {
	root := sandbox(t)
	stateDir := filepath.Join(root, "state-dir")
	t.Setenv("NOON_STATE_DIR", stateDir)

	hookDir := t.TempDir()
	symlinkTarget := filepath.Join(t.TempDir(), "secret-target.json")
	const secret = "DO_NOT_LEAK_SECRET_42"
	if err := os.WriteFile(symlinkTarget, []byte(`{"schema_version":1,"summary":"`+secret+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	hookCmd := func(name string) string {
		envFile := filepath.Join(hookDir, name+".env")
		stdinFile := filepath.Join(hookDir, name+".stdin")
		return fmt.Sprintf("env > %q && cat > %q", envFile, stdinFile)
	}

	manifest := fmt.Sprintf(`jobs:
  valid:
    run: |
      printf 'job-log-line\n'
      printf '{"schema_version":1,"summary":"Review found 1 issue","findings":[{"severity":"error","title":"Missing check","detail":"nil deref","location":"main.go:42"}],"artifacts":[{"label":"diff","path":"/does/not/exist/patch.diff","url":"https://example.com/pr/1"}]}' > "$NOON_RESULT_FILE"
    on_success: %q
  plain:
    run: "printf 'plain-log\\n'"
    on_success: %q
  malformed:
    run: |
      printf 'bad-log\n'
      printf '{broken %s' > "$NOON_RESULT_FILE"
    on_success: %q
  oversized:
    run: |
      printf 'big-log\n'
      printf '{"schema_version":1,"summary":"%s%%017000d"}' 0 > "$NOON_RESULT_FILE"
  symlinked:
    run: |
      printf 'link-log\n'
      ln -s %q "$NOON_RESULT_FILE"
  failing:
    run: |
      printf 'fail-log\n'
      printf '{"schema_version":1,"summary":"all passed"}' > "$NOON_RESULT_FILE"
      exit 1
    on_failure: %q
  nooping:
    noop_exit_code: 3
    run: |
      printf 'noop-log\n'
      printf '{"schema_version":1,"summary":"all passed"}' > "$NOON_RESULT_FILE"
      exit 3
    on_noop: %q
`, hookCmd("valid"), hookCmd("plain"), secret, hookCmd("malformed"), secret, symlinkTarget, hookCmd("failing"), hookCmd("nooping"))

	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	invoke := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := cli.Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &out, &errOut)
		return code, out.String(), errOut.String()
	}
	readHookEnv := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(hookDir, name+".env"))
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(data)) {
			if value, ok := strings.CutPrefix(strings.TrimSpace(line), "NOON_RESULT_FILE="); ok {
				return value
			}
		}
		return ""
	}
	readHookStdin := func(name string) map[string]any {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(hookDir, name+".stdin"))
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatalf("hook %s stdin JSON: %v\n%s", name, err, data)
		}
		return payload["run"].(map[string]any)
	}

	// 1. Valid result: exposed in run --json, history --json, logs --json, logs human, and on_success hook.
	code, out, stderr := invoke("run", "valid", "--json")
	if code != 0 {
		t.Fatalf("run valid exit=%d out=%s err=%s", code, out, stderr)
	}
	var validRunResp map[string]any
	if err := json.Unmarshal([]byte(out), &validRunResp); err != nil {
		t.Fatal(err)
	}
	validRun := validRunResp["run"].(map[string]any)
	if validRun["status"] != "succeeded" || validRun["result_status"] != "ok" {
		t.Fatalf("valid run JSON = %+v", validRun)
	}
	res := validRun["result"].(map[string]any)
	if res["summary"] != "Review found 1 issue" || len(res["findings"].([]any)) != 1 || len(res["artifacts"].([]any)) != 1 {
		t.Fatalf("valid result payload = %+v", res)
	}

	code, out, _ = invoke("history", "valid", "--json")
	if code != 0 {
		t.Fatalf("history valid exit=%d out=%s", code, out)
	}
	var histResp map[string]any
	if err := json.Unmarshal([]byte(out), &histResp); err != nil {
		t.Fatal(err)
	}
	histRun := histResp["runs"].([]any)[0].(map[string]any)
	if histRun["result_status"] != "ok" || histRun["result"].(map[string]any)["summary"] != "Review found 1 issue" {
		t.Fatalf("history --json missing result: %+v", histRun)
	}

	code, out, _ = invoke("logs", "valid", "--json")
	if code != 0 {
		t.Fatalf("logs valid --json exit=%d out=%s", code, out)
	}
	var logsResp map[string]any
	if err := json.Unmarshal([]byte(out), &logsResp); err != nil {
		t.Fatal(err)
	}
	if logsResp["run"].(map[string]any)["result"].(map[string]any)["summary"] != "Review found 1 issue" {
		t.Fatalf("logs --json missing result: %+v", logsResp)
	}

	code, out, stderr = invoke("logs", "valid")
	if code != 0 || !strings.HasPrefix(out, "job-log-line\n") || !strings.Contains(stderr, "Result: Review found 1 issue (1 finding, 1 artifact)") {
		t.Fatalf("logs valid human: exit=%d stdout=%q stderr=%q", code, out, stderr)
	}

	hookResultFile := readHookEnv("valid")
	if hookResultFile == "" {
		t.Fatal("on_success hook did not receive NOON_RESULT_FILE")
	}
	if _, err := os.Stat(hookResultFile); err != nil {
		t.Fatalf("on_success hook NOON_RESULT_FILE unreadable: %v", err)
	}
	hookRun := readHookStdin("valid")
	if hookRun["result_status"] != "ok" || hookRun["result"].(map[string]any)["summary"] != "Review found 1 issue" {
		t.Fatalf("on_success hook stdin missing result: %+v", hookRun)
	}

	// 2. Absent result: preserves existing output with no result fields.
	code, _, _ = invoke("run", "plain")
	if code != 0 {
		t.Fatalf("run plain exit=%d", code)
	}
	code, out, _ = invoke("history", "plain", "--json")
	if code != 0 {
		t.Fatalf("history plain exit=%d", code)
	}
	var plainHist map[string]any
	if err := json.Unmarshal([]byte(out), &plainHist); err != nil {
		t.Fatal(err)
	}
	plainRun := plainHist["runs"].([]any)[0].(map[string]any)
	for _, key := range []string{"result", "result_status", "result_error"} {
		if _, ok := plainRun[key]; ok {
			t.Fatalf("absent result included %q in history --json: %+v", key, plainRun)
		}
	}
	code, out, stderr = invoke("logs", "plain")
	if code != 0 || !strings.HasPrefix(out, "plain-log\n") || stderr != "" {
		t.Fatalf("logs plain human changed: exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if got := readHookEnv("plain"); got != "" {
		t.Fatalf("plain hook unexpectedly received NOON_RESULT_FILE=%q", got)
	}

	// 3. Malformed, oversized, and symlinked results: invalid/oversized status, no leak, status unchanged.
	for _, tc := range []struct {
		job        string
		wantStatus string
	}{
		{"malformed", "invalid"},
		{"oversized", "oversized"},
		{"symlinked", "invalid"},
	} {
		code, out, stderr = invoke("run", tc.job, "--json")
		if code != 0 {
			t.Fatalf("run %s exit=%d out=%s err=%s", tc.job, code, out, stderr)
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatal(err)
		}
		run := resp["run"].(map[string]any)
		if run["status"] != "succeeded" || run["result_status"] != tc.wantStatus {
			t.Fatalf("%s run = %+v, want succeeded/%s", tc.job, run, tc.wantStatus)
		}
		errText, _ := run["result_error"].(string)
		if errText == "" || strings.Contains(errText, secret) {
			t.Fatalf("%s result_error = %q (must be non-empty and never leak secret)", tc.job, errText)
		}
		if _, hasResult := run["result"]; hasResult {
			t.Fatalf("%s unexpectedly exposed unvalidated result: %+v", tc.job, run)
		}
	}
	if got := readHookEnv("malformed"); got != "" {
		t.Fatalf("malformed hook unexpectedly received NOON_RESULT_FILE=%q", got)
	}
	if badHookRun := readHookStdin("malformed"); badHookRun["result_status"] != "invalid" || badHookRun["result_error"] == "" {
		t.Fatalf("malformed hook stdin = %+v", badHookRun)
	}
	if _, err := os.Stat(symlinkTarget); err != nil {
		t.Fatalf("symlink target was disturbed: %v", err)
	}

	// 4. Failing (exit 1) and noop (exit 3) jobs cannot change run status to succeeded.
	code, out, _ = invoke("run", "failing", "--json")
	if code != 1 {
		t.Fatalf("run failing exit=%d, want 1", code)
	}
	var failResp map[string]any
	if err := json.Unmarshal([]byte(out), &failResp); err != nil {
		t.Fatal(err)
	}
	failRun := failResp["run"].(map[string]any)
	if failRun["status"] != "failed" || failRun["result_status"] != "ok" || failRun["result"].(map[string]any)["summary"] != "all passed" {
		t.Fatalf("failing run = %+v", failRun)
	}
	if readHookEnv("failing") == "" || readHookStdin("failing")["status"] != "failed" {
		t.Fatalf("on_failure hook did not receive valid result/status")
	}

	code, out, _ = invoke("run", "nooping", "--json")
	if code != 0 {
		t.Fatalf("run nooping exit=%d, want 0", code)
	}
	var noopResp map[string]any
	if err := json.Unmarshal([]byte(out), &noopResp); err != nil {
		t.Fatal(err)
	}
	noopRun := noopResp["run"].(map[string]any)
	if noopRun["status"] != "noop" || noopRun["result_status"] != "ok" || noopRun["result"].(map[string]any)["summary"] != "all passed" {
		t.Fatalf("nooping run = %+v", noopRun)
	}
	if readHookEnv("nooping") == "" || readHookStdin("nooping")["status"] != "noop" {
		t.Fatalf("on_noop hook did not receive valid result/status")
	}
}

func TestLogsFollowMultiTarget(t *testing.T) {
	t.Run("usage errors without follow or with single-target flags", func(t *testing.T) {
		root := sandbox(t)
		if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte("jobs:\n  a:\n    run: \"echo a\"\n  b:\n    run: \"echo b\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cases := [][]string{
			{"logs", "a", "b"},
			{"logs", "a", "b", "--follow", "--json"},
			{"logs", "a", "b", "--follow", "--after-cursor", "0"},
			{"logs", "a", "b", "--follow", "--section", "job"},
			{"logs", "a", "b", "--follow", "--match", "a"},
			{"logs", "a", "b", "--follow", "--context", "1"},
			{"logs", "a", "b", "--follow", "--limit-bytes", "64"},
			{"logs", "a", "b", "--follow", "--path"},
		}
		for _, args := range cases {
			var out, stderr bytes.Buffer
			code := cli.Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &out, &stderr)
			if code != 2 {
				t.Fatalf("%v: exit=%d, want 2; out=%q err=%q", args, code, &out, &stderr)
			}
		}
		var out, stderr bytes.Buffer
		_ = cli.Run(context.Background(), []string{"noon", "logs", "a", "b"}, config.BuildOpts{}, &out, &stderr)
		if !strings.Contains(stderr.String(), "--follow") {
			t.Fatalf("missing --follow hint: %q", stderr.String())
		}
	})

	t.Run("deduplication, padded prefixes, tail, timestamps, color vs never, and unchanged single-target", func(t *testing.T) {
		root := sandbox(t)
		manifest := "jobs:\n  a:\n    run: \"printf 'a1\\\\na2\\\\n'\"\n  worker:\n    run: \"printf 'w1\\\\nw2\\\\n'\"\n"
		if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, job := range []string{"a", "worker"} {
			var out, stderr bytes.Buffer
			if code := cli.Run(context.Background(), []string{"noon", "run", job}, config.BuildOpts{}, &out, &stderr); code != 0 {
				t.Fatalf("run %s: exit=%d %s", job, code, &stderr)
			}
		}

		// Deduplication in argument order + padded plain prefixes with --color=never.
		var plainOut, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{"noon", "logs", "a", "worker", "a", "1", "--follow", "--color=never"}, config.BuildOpts{}, &plainOut, &stderr)
		wantPlain := "a      | a1\na      | a2\nworker | w1\nworker | w2\n"
		if code != 0 || plainOut.String() != wantPlain || stderr.Len() != 0 {
			t.Fatalf("plain multi follow: exit=%d out=%q want=%q err=%q", code, plainOut.String(), wantPlain, stderr.String())
		}

		// Colorized prefixes with --color=always; stripping ANSI matches plain output.
		var colorOut bytes.Buffer
		stderr.Reset()
		code = cli.Run(context.Background(), []string{"noon", "logs", "a", "worker", "--follow", "--color=always"}, config.BuildOpts{}, &colorOut, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("color multi follow: exit=%d err=%q", code, stderr.String())
		}
		if !strings.Contains(colorOut.String(), "\x1b[36ma      |\x1b[0m a1\n") || !strings.Contains(colorOut.String(), "\x1b[33mworker |\x1b[0m w1\n") {
			t.Fatalf("unexpected colorized prefixes: %q", colorOut.String())
		}
		ansi := regexp.MustCompile(`\x1b\[[0-9;]*m`)
		if stripped := ansi.ReplaceAllString(colorOut.String(), ""); stripped != wantPlain {
			t.Fatalf("stripped color output = %q, want %q", stripped, wantPlain)
		}

		// Per-run --tail and --timestamps placed after prefix.
		var tailTimeOut bytes.Buffer
		stderr.Reset()
		code = cli.Run(context.Background(), []string{"noon", "logs", "a", "worker", "--follow", "--tail", "1", "--timestamps", "--color=never"}, config.BuildOpts{}, &tailTimeOut, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("tail+timestamps multi follow: exit=%d err=%q", code, stderr.String())
		}
		lines := strings.Split(strings.TrimSuffix(tailTimeOut.String(), "\n"), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 lines (1 per target), got %d: %q", len(lines), tailTimeOut.String())
		}
		tsPattern := regexp.MustCompile(`^(a     |worker) \| \d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}[+-]\d{2}:\d{2} (a2|w2)$`)
		for _, line := range lines {
			if !tsPattern.MatchString(line) {
				t.Fatalf("line does not match padded prefix + timestamp + tail: %q", line)
			}
		}

		// Single-target output remains completely unchanged (unprefixed, uncolored).
		var singleOut bytes.Buffer
		stderr.Reset()
		code = cli.Run(context.Background(), []string{"noon", "logs", "a", "--follow", "--color=always"}, config.BuildOpts{}, &singleOut, &stderr)
		if code != 0 || singleOut.String() != "a1\na2\n" || stderr.Len() != 0 {
			t.Fatalf("single-target follow changed: exit=%d out=%q err=%q", code, singleOut.String(), stderr.String())
		}
	})

	t.Run("awaiting a queued run alongside another target", func(t *testing.T) {
		project := sandbox(t)
		stateDir := filepath.Join(project, "state", "noon")
		manifest := "jobs:\n  done:\n    run: \"printf 'done-line\\\\n'\"\n  later:\n    run: \"printf 'later-line\\\\n'\"\n"
		if err := os.WriteFile(filepath.Join(project, "noon.yaml"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"enable"}, {"run", "done"}, {"run", "later", "--detach"}} {
			var out, stderr bytes.Buffer
			if code := cli.Run(context.Background(), append([]string{"noon"}, args...), config.BuildOpts{}, &out, &stderr); code != 0 {
				t.Fatalf("%v: exit=%d %s", args, code, &stderr)
			}
		}
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		notices, writer := io.Pipe()
		defer notices.Close()
		var output bytes.Buffer
		done := make(chan int, 1)
		go func() {
			done <- cli.Run(ctx, []string{"noon", "logs", "done", "2", "--follow", "--color=never"}, config.BuildOpts{}, &output, writer)
			_ = writer.Close()
		}()
		reader := bufio.NewReader(notices)
		line, err := reader.ReadString('\n')
		if err != nil || line != "noon: run 2 is queued; waiting for it to start\n" {
			t.Fatalf("queued notice = %q err=%v", line, err)
		}
		schedulerCtx, stopScheduler := context.WithCancel(ctx)
		ticks := time.NewTicker(10 * time.Millisecond)
		defer ticks.Stop()
		schedulerDone := make(chan error, 1)
		go func() {
			schedulerDone <- scheduler.Serve(schedulerCtx, scheduler.ServeOptions{
				StateDir: stateDir, StateDirDefault: stateDir, UserConfigDir: filepath.Join(project, "config"),
				Version: "test", Environment: os.Environ(), Logger: io.Discard, IgnoreSignals: true, Ticks: ticks.C,
			})
		}()
		defer func() {
			stopScheduler()
			if err := <-schedulerDone; err != nil {
				t.Errorf("scheduler: %v", err)
			}
		}()
		stderrDone := make(chan string, 1)
		go func() {
			data, _ := io.ReadAll(reader)
			stderrDone <- string(data)
		}()
		select {
		case code := <-done:
			stderrText := <-stderrDone
			want := "done | done-line\n2    | later-line\n"
			if code != 0 || output.String() != want || stderrText != "" {
				t.Fatalf("queued multi follow: exit=%d out=%q want=%q err=%q", code, output.String(), want, stderrText)
			}
		case <-time.After(4 * time.Second):
			t.Fatal("queued multi follow did not finish within 4s")
		}
	})

	t.Run("orphaned runs exit 1 naming orphaned runs", func(t *testing.T) {
		project := sandbox(t)
		stateDir := filepath.Join(project, "state", "noon")
		if err := os.WriteFile(filepath.Join(project, "noon.yaml"), []byte("jobs:\n  a:\n    run: \"echo a\"\n  b:\n    run: \"echo b\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		state, err := store.Open(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		projectID, err := state.RegisterProject(project, now)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range []struct {
			job  string
			pid  int
			text string
		}{
			{"a", 999999991, "orphan-a\n"},
			{"b", 999999992, "orphan-b"},
		} {
			run, err := state.CreateRun(store.NewRun{
				ProjectID: projectID, Job: spec.job, Trigger: "manual", Digest: "sha256:test",
				Now: now, OwnerPID: spec.pid, OwnerStart: "dead-owner",
			})
			if err != nil {
				t.Fatal(err)
			}
			log, err := state.RunLog(projectID, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = log.Write([]byte(spec.text))
			_, _, _ = log.Close()
			if err := state.SetRunLog(run.ID, log.Path()); err != nil {
				t.Fatal(err)
			}
		}
		_ = state.Close()

		var out, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{"noon", "logs", "a", "b", "--follow", "--color=never"}, config.BuildOpts{}, &out, &stderr)
		if code != 1 {
			t.Fatalf("orphaned multi follow: exit=%d, want 1; out=%q err=%q", code, out.String(), stderr.String())
		}
		if got, want := out.String(), "a | orphan-a\nb | orphan-b\n"; got != want {
			t.Fatalf("orphaned stdout = %q, want %q", got, want)
		}
		if !strings.Contains(stderr.String(), "1") || !strings.Contains(stderr.String(), "2") || !strings.Contains(stderr.String(), "noon cancel 1 2") {
			t.Fatalf("orphaned stderr missing run IDs or cancel hint: %q", stderr.String())
		}
	})
}
