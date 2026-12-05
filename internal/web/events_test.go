package web

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/runner"
	"github.com/brettinternet/noon/internal/store"
)

func TestEventStreamRunLog(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	stateDir := t.TempDir()
	projectDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "noon.yaml"), []byte("version: 1\njobs:\n  build:\n    run: echo ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	projectID, err := state.RegisterProject(projectDir, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.EnableProject(projectDir, nil, nil, now); err != nil {
		t.Fatal(err)
	}
	identity, err := runner.ProcessStartIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	run, err := state.CreateRun(store.NewRun{
		ProjectID: projectID, Job: "build", Trigger: "manual", Digest: "test",
		Now: now, OwnerPID: os.Getpid(), OwnerStart: identity,
	})
	if err != nil {
		t.Fatal(err)
	}
	log, err := state.RunLog(projectID, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SetRunLog(run.ID, log.Path()); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Write([]byte("before\n")); err != nil {
		t.Fatal(err)
	}

	h := New(Options{
		Token:    webToken,
		Input:    config.Input{CWD: stateDir, UserConfigDir: t.TempDir(), StateDir: &stateDir},
		StateDir: stateDir,
		Version:  "test",
		Now:      func() time.Time { return now },
	})
	t.Cleanup(h.Shutdown)
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	cookie := sessionCookie(t, h, loginRequest(string(webToken)))

	request, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/events?run=%d&after=%d", server.URL, run.ID, len("before\n")), nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(cookie)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /events?run=%d status=%d", run.ID, response.StatusCode)
	}

	type sseEvent struct {
		name string
		data string
	}
	events := make(chan sseEvent, 16)
	go func() {
		defer close(events)
		scanner := bufio.NewScanner(response.Body)
		var name string
		for scanner.Scan() {
			line := scanner.Text()
			if value, ok := strings.CutPrefix(line, "event: "); ok {
				name = value
			} else if value, ok := strings.CutPrefix(line, "data: "); ok {
				events <- sseEvent{name: name, data: value}
				name = ""
			}
		}
	}()

	nextEvent := func() sseEvent {
		t.Helper()
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("SSE stream closed unexpectedly")
			}
			return ev
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for SSE event")
			return sseEvent{}
		}
	}

	if ev := nextEvent(); ev.name != "state" {
		t.Fatalf("first event = %+v, want state", ev)
	}

	if _, err := log.Write([]byte("line-1\n")); err != nil {
		t.Fatal(err)
	}
	var gotLines []logLine
	for len(gotLines) < 1 {
		ev := nextEvent()
		if ev.name == "log" {
			var line logLine
			if err := json.Unmarshal([]byte(ev.data), &line); err != nil {
				t.Fatal(err)
			}
			gotLines = append(gotLines, line)
		}
	}

	if _, err := log.Write([]byte("line-2\n")); err != nil {
		t.Fatal(err)
	}
	logBytes, truncated, err := log.Close()
	if err != nil || truncated {
		t.Fatalf("close log: bytes=%d truncated=%t err=%v", logBytes, truncated, err)
	}
	exit := 0
	if err := state.FinishRun(run.ID, projectID, run.Job, store.Outcome{
		Status: "succeeded", FinishedAt: now.Add(time.Second), ExitCode: &exit,
		LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated,
	}); err != nil {
		t.Fatal(err)
	}

	var gotEnd bool
	for !gotEnd {
		ev := nextEvent()
		switch ev.name {
		case "log":
			var line logLine
			if err := json.Unmarshal([]byte(ev.data), &line); err != nil {
				t.Fatal(err)
			}
			gotLines = append(gotLines, line)
		case "end":
			if ev.data != fmt.Sprint(run.ID) {
				t.Fatalf("end event data = %q, want %d", ev.data, run.ID)
			}
			gotEnd = true
		}
	}

	if len(gotLines) != 2 || gotLines[0] != (logLine{HTML: "line-1", End: 14}) || gotLines[1] != (logLine{HTML: "line-2", End: 21}) {
		t.Fatalf("streamed log lines = %+v, want line-1@14 and line-2@21", gotLines)
	}
}
