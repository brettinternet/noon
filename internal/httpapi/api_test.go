package httpapi

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/store"
)

func TestAPIGetRunTimestampsAreOptInAndUseRawOffsets(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "state")
	userConfigDir := filepath.Join(root, "user-config")
	if err := os.MkdirAll(userConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte("version: 1\njobs: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := config.Input{CWD: root, UserConfigDir: userConfigDir, StateDirDefault: stateDir}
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
	defer state.Close()
	projects, err := state.ProjectRecords()
	if err != nil || len(projects) != 1 {
		t.Fatalf("project records=%+v err=%v", projects, err)
	}
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	run, err := state.CreateRun(store.NewRun{ProjectID: projects[0].ID, Job: "timed", Trigger: "manual", Digest: "test", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	log, err := state.RunLog(projects[0].ID, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Write([]byte("one\nmissing\ntwo\n")); err != nil {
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
	if err := state.FinishRun(run.ID, projects[0].ID, run.Job, store.Outcome{Status: "succeeded", FinishedAt: now, ExitCode: &exit, LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated}); err != nil {
		t.Fatal(err)
	}
	firstAt := now.Add(time.Second)
	lastAt := now.Add(3 * time.Second)
	lastStart := int64(len("one\nmissing\n"))
	records := []store.TimingRecord{
		{Start: 0, End: int64(len("one\n")), UnixMilli: firstAt.UnixMilli()},
		{Start: lastStart, End: int64(len("one\nmissing\ntwo\n")), UnixMilli: lastAt.UnixMilli()},
	}
	encoded := make([]byte, len(records)*24)
	for i, record := range records {
		start := i * 24
		binary.LittleEndian.PutUint64(encoded[start:start+8], uint64(record.Start))
		binary.LittleEndian.PutUint64(encoded[start+8:start+16], uint64(record.End))
		binary.LittleEndian.PutUint64(encoded[start+16:start+24], uint64(record.UnixMilli))
	}
	if err := os.WriteFile(filepath.Join(stateDir, log.Path())+".timing", encoded, 0o600); err != nil {
		t.Fatal(err)
	}

	handler := NewAPIHandler(input, stateDir)
	request := func(query string) map[string]any {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/runs/%d%s", run.ID, query), nil))
		if response.Code != http.StatusOK {
			t.Fatalf("get_run %s: status=%d body=%s", query, response.Code, response.Body)
		}
		var value map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	const raw = "one\nmissing\ntwo\n"
	plain := request("")
	if plain["log"] != raw {
		t.Fatalf("default API log changed: %+v", plain)
	}
	if _, ok := plain["line_times"]; ok {
		t.Fatalf("default API response unexpectedly included line_times: %+v", plain)
	}
	timed := request("?timestamps=true")
	lineTimes := timed["line_times"].([]any)
	if timed["log"] != raw || len(lineTimes) != 3 || lineTimes[0].(map[string]any)["offset"] != float64(0) || lineTimes[1].(map[string]any)["offset"] != float64(len("one\n")) || lineTimes[1].(map[string]any)["time"] != nil || lineTimes[2].(map[string]any)["offset"] != float64(lastStart) {
		t.Fatalf("timestamped API response changed text or offsets: %+v", timed)
	}
	if _, err := time.Parse(store.TimestampLayout, lineTimes[2].(map[string]any)["time"].(string)); err != nil {
		t.Fatalf("API time is not UTC run-time format: %+v", lineTimes[2])
	}
}

func TestAPIQueueRoutingAndErrorMapping(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "state")
	userConfigDir := filepath.Join(root, "user-config")
	if err := os.MkdirAll(userConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte("timezone: America/Denver\njobs:\n  full:\n    run: 'true'\n    requests: each\n  scheduled:\n    run: 'true'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := config.Input{CWD: root, UserConfigDir: userConfigDir, StateDirDefault: stateDir}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.Enable(cfg, time.Now()); err != nil {
		t.Fatal(err)
	}
	state, err := store.OpenExisting(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	records, err := state.ProjectRecords()
	if err != nil || len(records) != 1 {
		_ = state.Close()
		t.Fatalf("project records = %+v err=%v", records, err)
	}
	projectID := records[0].ID
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	handler := NewAPIHandler(input, stateDir)
	queuePath := fmt.Sprintf("/v1/projects/%d/jobs/full/runs", projectID)
	denver, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Fatal(err)
	}
	nowDenver := time.Now().In(denver)
	wantTomorrowNine := time.Date(nowDenver.Year(), nowDenver.Month(), nowDenver.Day()+1, 9, 0, 0, 0, denver)
	dayWordResp := httptest.NewRecorder()
	handler.ServeHTTP(dayWordResp, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/projects/%d/jobs/scheduled/runs", projectID), strings.NewReader(`{"at":"tomorrow 9am"}`)))
	if dayWordResp.Code != http.StatusAccepted {
		t.Fatalf("day-word at status=%d body=%s", dayWordResp.Code, dayWordResp.Body)
	}
	var dayWordBody struct {
		Run struct {
			DueAt string `json:"due_at"`
		} `json:"run"`
	}
	if err := json.Unmarshal(dayWordResp.Body.Bytes(), &dayWordBody); err != nil {
		t.Fatalf("day-word decode: %v body=%s", err, dayWordResp.Body)
	}
	dayWordDue, err := time.Parse(time.RFC3339, dayWordBody.Run.DueAt)
	if err != nil || !dayWordDue.Equal(wantTomorrowNine) {
		t.Fatalf("day-word due_at=%q (err=%v), want %s", dayWordBody.Run.DueAt, err, wantTomorrowNine.Format(time.RFC3339))
	}
	invalidKey := httptest.NewRecorder()
	handler.ServeHTTP(invalidKey, httptest.NewRequest(http.MethodPost, queuePath, strings.NewReader(`{"key":""}`)))
	if invalidKey.Code != http.StatusBadRequest || !strings.Contains(invalidKey.Body.String(), `"code":"usage"`) {
		t.Fatalf("empty idempotency key response: status=%d body=%s", invalidKey.Code, invalidKey.Body)
	}
	oversizedDataBody := `{"data":"` + strings.Repeat("x", store.MaxEventBytes) + `"}`
	oversizedData := httptest.NewRecorder()
	handler.ServeHTTP(oversizedData, httptest.NewRequest(http.MethodPost, queuePath, strings.NewReader(oversizedDataBody)))
	if oversizedData.Code != http.StatusBadRequest || !strings.Contains(oversizedData.Body.String(), `"code":"usage"`) {
		t.Fatalf("oversized data response: status=%d body=%s", oversizedData.Code, oversizedData.Body)
	}
	for i := 0; i < 20; i++ {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, queuePath, nil))
		if response.Code != http.StatusAccepted {
			t.Fatalf("queue request %d status=%d body=%s", i+1, response.Code, response.Body)
		}
	}
	full := httptest.NewRecorder()
	handler.ServeHTTP(full, httptest.NewRequest(http.MethodPost, queuePath, nil))
	var failure struct {
		SchemaVersion int `json:"schema_version"`
		Error         struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(full.Body.Bytes(), &failure); err != nil || full.Code != http.StatusTooManyRequests || failure.SchemaVersion != 1 || failure.Error.Code != "queue_full" {
		t.Fatalf("queue cap response: status=%d body=%s err=%v", full.Code, full.Body, err)
	}

	method := httptest.NewRecorder()
	handler.ServeHTTP(method, httptest.NewRequest(http.MethodPut, fmt.Sprintf("/v1/projects/%d/jobs", projectID), nil))
	if method.Code != http.StatusMethodNotAllowed || method.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("wrong method response: status=%d Allow=%q body=%s", method.Code, method.Header().Get("Allow"), method.Body)
	}
	admin := httptest.NewRecorder()
	handler.ServeHTTP(admin, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/projects/%d/jobs/full/approve", projectID), nil))
	if admin.Code != http.StatusNotFound {
		t.Fatalf("unimplemented approval route status=%d body=%s", admin.Code, admin.Body)
	}

	oversizedBody := strings.NewReader(strings.Repeat(" ", int(MaxAPIRequestBytes+1)))
	oversized := httptest.NewRecorder()
	handler.ServeHTTP(oversized, httptest.NewRequest(http.MethodPost, queuePath, oversizedBody))
	if oversized.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized request status=%d body=%s", oversized.Code, oversized.Body)
	}
}

func TestAPIQueueIgnoresProcessEnvironment(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "state")
	userConfigDir := filepath.Join(root, "user-config")
	if err := os.MkdirAll(userConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte("jobs:\n  probe:\n    run: 'true'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := config.Input{CWD: root, UserConfigDir: userConfigDir, StateDirDefault: stateDir}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.Enable(cfg, time.Now()); err != nil {
		t.Fatal(err)
	}
	state, err := store.OpenExisting(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	records, err := state.ProjectRecords()
	if err != nil || len(records) != 1 {
		_ = state.Close()
		t.Fatalf("project records = %+v err=%v", records, err)
	}
	projectID := records[0].ID
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("NOON_DEPTH", "3")
	t.Setenv("NOON_PROJECT", root)
	t.Setenv("NOON_JOB", "probe")

	handler := NewAPIHandler(input, stateDir)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/projects/%d/jobs/probe/runs", projectID), nil))
	if response.Code != http.StatusAccepted {
		t.Fatalf("API queue status=%d body=%s", response.Code, response.Body)
	}
	var queued struct {
		Run struct {
			ID int64 `json:"id"`
		} `json:"run"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &queued); err != nil {
		t.Fatal(err)
	}
	state, err = store.OpenExisting(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	run, err := state.RunByID(queued.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Depth != 0 {
		t.Fatalf("API queued run depth = %d, want 0", run.Depth)
	}
}

func TestAPIStructuredResults(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "state")
	userConfigDir := filepath.Join(root, "user-config")
	if err := os.MkdirAll(userConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte("version: 1\njobs:\n  audit:\n    run: 'true'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := config.Input{CWD: root, UserConfigDir: userConfigDir, StateDirDefault: stateDir}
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
	defer state.Close()
	projects, err := state.ProjectRecords()
	if err != nil || len(projects) != 1 {
		t.Fatalf("projects=%+v err=%v", projects, err)
	}
	projectID := projects[0].ID
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	exit0 := 0
	const unreferencedPath = "/nonexistent/artifact/never-opened.txt"

	// Create 11 valid runs (oldest gets pruned) + 1 invalid run.
	var prunedID, validID, invalidID int64
	for i := range 11 {
		run, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "audit", Trigger: "manual", Digest: "d", Now: now.Add(time.Duration(i) * time.Second)})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			prunedID = run.ID
		}
		validID = run.ID
		log, _ := state.RunLog(projectID, run.ID)
		_, _ = log.Write([]byte("line\n"))
		logBytes, truncated, _ := log.Close()
		_ = state.SetRunLog(run.ID, log.Path())
		resPath, err := state.PrepareResultPath(run.ID)
		if err != nil {
			t.Fatal(err)
		}
		payload := fmt.Sprintf(`{"schema_version":1,"summary":"api run %d","artifacts":[{"label":"out","path":%q}]}`, i, unreferencedPath)
		if err := os.WriteFile(resPath, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		rel, status, errMsg := state.FinalizeResult(run.ID)
		if err := state.FinishRun(run.ID, projectID, "audit", store.Outcome{
			Status: "succeeded", FinishedAt: now.Add(time.Duration(i) * time.Second), ExitCode: &exit0,
			LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated,
			ResultPath: rel, ResultStatus: status, ResultError: errMsg,
		}); err != nil {
			t.Fatal(err)
		}
	}
	invRun, err := state.CreateRun(store.NewRun{ProjectID: projectID, Job: "audit", Trigger: "manual", Digest: "d", Now: now.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	invalidID = invRun.ID
	log, _ := state.RunLog(projectID, invRun.ID)
	_, _ = log.Write([]byte("bad\n"))
	logBytes, truncated, _ := log.Close()
	_ = state.SetRunLog(invRun.ID, log.Path())
	if err := state.FinishRun(invRun.ID, projectID, "audit", store.Outcome{
		Status: "succeeded", FinishedAt: now.Add(time.Minute), ExitCode: &exit0,
		LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated,
		ResultStatus: "oversized", ResultError: "result file exceeds 16384 bytes",
	}); err != nil {
		t.Fatal(err)
	}

	handler := NewAPIHandler(input, stateDir)
	getJSON := func(path string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", path, rec.Code, rec.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// /v1/runs/{validID}
	validResp := getJSON(fmt.Sprintf("/v1/runs/%d", validID))["run"].(map[string]any)
	if validResp["result_status"] != "ok" || validResp["result"].(map[string]any)["summary"] != "api run 10" {
		t.Fatalf("GET valid run = %+v", validResp)
	}
	arts := validResp["result"].(map[string]any)["artifacts"].([]any)
	if len(arts) != 1 || arts[0].(map[string]any)["path"] != unreferencedPath {
		t.Fatalf("GET valid run artifact path = %+v", arts)
	}

	// /v1/runs/{invalidID}
	invalidResp := getJSON(fmt.Sprintf("/v1/runs/%d", invalidID))["run"].(map[string]any)
	if invalidResp["result_status"] != "oversized" || invalidResp["result_error"] != "result file exceeds 16384 bytes" {
		t.Fatalf("GET invalid run = %+v", invalidResp)
	}
	if _, hasResult := invalidResp["result"]; hasResult {
		t.Fatalf("GET invalid run unexpectedly included result: %+v", invalidResp)
	}

	// /v1/projects/{id}/runs includes pruned status for prunedID.
	runsList := getJSON(fmt.Sprintf("/v1/projects/%d/runs?job=audit&limit=20", projectID))["runs"].([]any)
	foundPruned := false
	for _, item := range runsList {
		r := item.(map[string]any)
		if int64(r["id"].(float64)) == prunedID {
			foundPruned = true
			if r["result_status"] != "pruned" {
				t.Fatalf("pruned run in /v1/projects/{id}/runs = %+v", r)
			}
			if _, hasResult := r["result"]; hasResult {
				t.Fatalf("pruned run unexpectedly included result: %+v", r)
			}
		}
	}
	if !foundPruned {
		t.Fatalf("pruned run %d not found in /v1/projects/{id}/runs", prunedID)
	}
}

func TestListenerAuthRateLimiting(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var logs []string
	limiter := NewAuthLimiter(AuthLimiterOptions{
		MaxFailures: 3,
		Window:      time.Minute,
		MaxPeers:    8,
		LogInterval: time.Minute,
		Now:         func() time.Time { return now },
		Logf:        func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	})
	token := strings.Repeat("t", 32)
	api := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mcp := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	handler := NewListenerHandler(NewHandler(nil), api, mcp, nil, []byte(token), WithAuthLimiter(limiter))

	// Alternate failing requests across /v1/ and /mcp from the same peer IP (different ports and spoofed XFF).
	for i, path := range []string{"/v1/projects", "/mcp", "/v1/runs/1"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = fmt.Sprintf("192.0.2.10:%d", 40000+i)
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", i+1))
		req.Header.Set("Authorization", "Bearer wrong")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d (%s): status=%d, want 401", i+1, path, rec.Code)
		}
	}

	// Next attempt on both /v1/ and /mcp from the same IP is rate-limited with 429 + Retry-After.
	for _, path := range []string{"/v1/projects", "/mcp"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "192.0.2.10:50000"
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("blocked %s: status=%d Retry-After=%q", path, rec.Code, rec.Header().Get("Retry-After"))
		}
	}

	// A valid request from another IP succeeds unaffected.
	other := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	other.RemoteAddr = "192.0.2.11:50001"
	other.Header.Set("Authorization", "Bearer "+token)
	otherRec := httptest.NewRecorder()
	handler.ServeHTTP(otherRec, other)
	if otherRec.Code != http.StatusNoContent {
		t.Fatalf("other IP valid request: status=%d, want 204", otherRec.Code)
	}

	// Only one log line emitted during the failure flood.
	if len(logs) != 1 {
		t.Fatalf("auth failure logs = %d (%v), want 1 throttled log", len(logs), logs)
	}

	// After the window elapses, the previously blocked IP recovers.
	now = now.Add(time.Minute)
	recovered := httptest.NewRequest(http.MethodGet, "/v1/projects", nil)
	recovered.RemoteAddr = "192.0.2.10:50002"
	recovered.Header.Set("Authorization", "Bearer "+token)
	recoveredRec := httptest.NewRecorder()
	handler.ServeHTTP(recoveredRec, recovered)
	if recoveredRec.Code != http.StatusOK {
		t.Fatalf("recovered request: status=%d, want 200", recoveredRec.Code)
	}
}

func TestAPIRejectsInputsJob(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte(
		"jobs:\n  review:\n    run: 'true'\n    inputs:\n      - name: pr\n        pattern: '^[0-9]+$'\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	input := config.Input{CWD: root, StateDir: &stateDir}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.Enable(cfg, time.Now()); err != nil {
		t.Fatal(err)
	}
	state, err := store.OpenExisting(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	records, err := state.ProjectRecords()
	_ = state.Close()
	if err != nil || len(records) != 1 {
		t.Fatalf("project records = %+v err=%v", records, err)
	}
	handler := NewAPIHandler(input, stateDir)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/v1/projects/%d/jobs/review/runs", records[0].ID), nil))
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "requires declared inputs") {
		t.Fatalf("API inputs job status=%d body=%s", response.Code, response.Body)
	}
}

func TestAPIRunExpireAfter(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "noon.yaml"), []byte("jobs:\n  plain:\n    run: 'true'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := config.Input{CWD: root, StateDir: &stateDir}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := app.Enable(cfg, time.Now()); err != nil {
		t.Fatal(err)
	}
	state, err := store.OpenExisting(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	records, err := state.ProjectRecords()
	_ = state.Close()
	if err != nil || len(records) != 1 {
		t.Fatalf("project records = %+v err=%v", records, err)
	}
	handler := NewAPIHandler(input, stateDir)
	endpoint := fmt.Sprintf("/v1/projects/%d/jobs/plain/runs", records[0].ID)
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Refused without in/at or with duration < 1m.
	for _, body := range []string{`{"expire_after":"30m"}`, `{"in":"1h","expire_after":"30s"}`, `{"in":"1h","expire_after":"soon"}`} {
		rec := post(body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s: status=%d, want 400; body=%s", body, rec.Code, rec.Body)
		}
	}

	// Accepted with in and with at.
	at := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	for _, body := range []string{
		`{"in":"1h","expire_after":"30m"}`,
		fmt.Sprintf(`{"at":%q,"expire_after":"45m"}`, at),
	} {
		rec := post(body)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("POST %s: status=%d, want 202; body=%s", body, rec.Code, rec.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		runObj := out["run"].(map[string]any)
		if _, ok := runObj["expires_at"].(string); !ok {
			t.Fatalf("POST %s missing expires_at: %+v", body, runObj)
		}
	}
}
