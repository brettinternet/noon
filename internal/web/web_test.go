package web

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/httpapi"
	"github.com/brettinternet/noon/internal/store"
)

var (
	webToken = []byte(strings.Repeat("w", 32))
	apiToken = strings.Repeat("a", 32)
)

func newTestHandler(t *testing.T, now time.Time) *Handler {
	t.Helper()
	stateDir := t.TempDir()
	h := New(Options{
		Token:    webToken,
		Input:    config.Input{CWD: stateDir, UserConfigDir: t.TempDir(), StateDir: &stateDir},
		StateDir: stateDir,
		Version:  "test",
		Now:      func() time.Time { return now },
	})
	t.Cleanup(h.Shutdown)
	return h
}

func serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	h.ServeHTTP(response, r)
	return response
}

func loginRequest(token string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(url.Values{"token": {token}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

func sessionCookie(t *testing.T, h *Handler, r *http.Request) *http.Cookie {
	t.Helper()
	response := serve(h, r)
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == cookieName {
			return cookie
		}
	}
	t.Fatalf("login status=%d set no session cookie", response.Code)
	return nil
}

func assertSecurityHeaders(t *testing.T, label string, response *httptest.ResponseRecorder) {
	t.Helper()
	header := response.Header()
	if header.Get("Content-Security-Policy") != "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'" ||
		header.Get("X-Content-Type-Options") != "nosniff" || header.Get("Referrer-Policy") != "same-origin" {
		t.Fatalf("%s: missing security headers: %v", label, header)
	}
}

func TestSessionsGuardPagesAndEvents(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	h := newTestHandler(t, now)
	valid := sessionCookie(t, h, loginRequest(string(webToken)))

	other := New(Options{Token: []byte(strings.Repeat("o", 32)), StateDir: t.TempDir(), Now: func() time.Time { return now }})
	t.Cleanup(other.Shutdown)
	otherCookie := sessionCookie(t, other, loginRequest(strings.Repeat("o", 32)))

	expired := &http.Cookie{Name: cookieName, Value: h.sign(now.Add(-time.Second))}
	expiry, mac, _ := strings.Cut(valid.Value, ".")
	tampered := &http.Cookie{Name: cookieName, Value: expiry + "9." + mac}

	for name, cookie := range map[string]*http.Cookie{"missing": nil, "tampered": tampered, "expired": expired, "other token": otherCookie} {
		for _, path := range []string{"/", "/projects/1", "/runs/1"} {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			if cookie != nil {
				r.AddCookie(cookie)
			}
			response := serve(h, r)
			if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/login" {
				t.Fatalf("%s cookie %s: status=%d location=%q", name, path, response.Code, response.Header().Get("Location"))
			}
		}
		r := httptest.NewRequest(http.MethodGet, "/events", nil)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		if response := serve(h, r); response.Code != http.StatusUnauthorized {
			t.Fatalf("%s cookie /events: status=%d", name, response.Code)
		}
	}

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(valid)
	response := serve(h, r)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("signed-in overview: status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body)
	}
	assertSecurityHeaders(t, "overview", response)
}

func TestLogin(t *testing.T) {
	h := newTestHandler(t, time.Now())
	for name, token := range map[string]string{"wrong": strings.Repeat("x", 32), "API": apiToken, "empty": ""} {
		response := serve(h, loginRequest(token))
		if response.Code != http.StatusUnauthorized || len(response.Result().Cookies()) != 0 {
			t.Fatalf("%s token: status=%d cookies=%v", name, response.Code, response.Result().Cookies())
		}
		if strings.Contains(response.Body.String(), token) && token != "" {
			t.Fatalf("%s token echoed in the form", name)
		}
	}

	plain := serve(h, loginRequest(string(webToken)))
	cookie := sessionCookie(t, h, loginRequest(string(webToken)))
	if plain.Code != http.StatusSeeOther || plain.Header().Get("Location") != "/" || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Secure || cookie.Path != "/" {
		t.Fatalf("plain login: status=%d cookie=%+v", plain.Code, cookie)
	}
	if strings.Contains(cookie.Value, string(webToken)) {
		t.Fatal("session cookie holds the token")
	}

	proxied := loginRequest(string(webToken))
	proxied.Header.Set("X-Forwarded-Proto", "https")
	if cookie := sessionCookie(t, h, proxied); !cookie.Secure {
		t.Fatalf("proxied HTTPS login cookie is not Secure: %+v", cookie)
	}
	direct := loginRequest(string(webToken))
	direct.TLS = &tls.ConnectionState{}
	if cookie := sessionCookie(t, h, direct); !cookie.Secure {
		t.Fatalf("TLS login cookie is not Secure: %+v", cookie)
	}
}

func TestCrossSitePostIsRejected(t *testing.T) {
	h := newTestHandler(t, time.Now())
	for _, path := range []string{"/login", "/logout"} {
		r := loginRequest(string(webToken))
		r.URL.Path = path
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		if response := serve(h, r); response.Code != http.StatusForbidden || len(response.Result().Cookies()) != 0 {
			t.Fatalf("cross-site POST %s: status=%d", path, response.Code)
		}
	}
}

func TestSecurityHeadersOnEveryResponse(t *testing.T) {
	h := newTestHandler(t, time.Now())
	cookie := sessionCookie(t, h, loginRequest(string(webToken)))
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/login", nil),
		loginRequest("wrong"),
		httptest.NewRequest(http.MethodGet, "/", nil),
		httptest.NewRequest(http.MethodGet, "/nope", nil),
		httptest.NewRequest(http.MethodGet, "/assets/"+assetHash+"/app.css", nil),
		httptest.NewRequest(http.MethodGet, "/assets/stale/app.css", nil),
		httptest.NewRequest(http.MethodGet, "/events", nil),
	} {
		assertSecurityHeaders(t, r.Method+" "+r.URL.Path, serve(h, r))
	}
	signed := httptest.NewRequest(http.MethodGet, "/projects/7", nil)
	signed.AddCookie(cookie)
	response := serve(h, signed)
	if response.Code != http.StatusNotFound || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unknown project: status=%d cache=%q", response.Code, response.Header().Get("Cache-Control"))
	}
	assertSecurityHeaders(t, "unknown project", response)

	asset := serve(h, httptest.NewRequest(http.MethodGet, "/assets/"+assetHash+"/app.js", nil))
	if asset.Code != http.StatusOK || asset.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("asset: status=%d cache=%q", asset.Code, asset.Header().Get("Cache-Control"))
	}
}

func TestEventStreamHeaders(t *testing.T) {
	h := newTestHandler(t, time.Now())
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	cookie := sessionCookie(t, h, loginRequest(string(webToken)))
	request, _ := http.NewRequest(http.MethodGet, server.URL+"/events", nil)
	request.AddCookie(cookie)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	buffer := make([]byte, 64)
	n, _ := response.Body.Read(buffer)
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" ||
		response.Header.Get("Cache-Control") != "no-store" || response.Header.Get("Content-Security-Policy") == "" ||
		!strings.HasPrefix(string(buffer[:n]), "event: state\ndata: {\"version\":\"test\"") {
		t.Fatalf("events: status=%d headers=%v first=%q", response.StatusCode, response.Header, buffer[:n])
	}
	// Shutdown ends open streams instead of holding the server's shutdown.
	h.Shutdown()
	done := make(chan struct{})
	go func() {
		for {
			if _, err := response.Body.Read(buffer); err != nil {
				close(done)
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stream outlived Shutdown")
	}
}

func TestRenderANSI(t *testing.T) {
	for _, test := range []struct{ name, in, want string }{
		{"escapes HTML", "<b>&", "&lt;b&gt;&amp;"},
		{"maps SGR to classes", "\x1b[1;31mred\x1b[0m plain", `<span class="b f1">red</span> plain`},
		{"keeps bright and 256 palette colors", "\x1b[92mA\x1b[38;5;4mB\x1b[38;2;1;2;3mC", `<span class="f10">A</span><span class="f4">B</span>C`},
		{"drops OSC 8 hyperlinks", "\x1b]8;;https://evil.example\x1b\\click\x1b]8;;\x1b\\", "click"},
		{"drops title OSC", "\x1b]0;pwned\x07after", "after"},
		{"drops C1 controls", "a\u009b2Kb\u0085c\u009d0;t\u009cd", "abcd"},
		{"drops C0 but keeps tabs", "a\rb\x08c\td\x00", "abc\td"},
		{"drops other CSI", "\x1b[2Ka\x1b[1Ab", "ab"},
	} {
		if got := string(renderANSI([]byte(test.in))); got != test.want {
			t.Errorf("%s: renderANSI(%q) = %q, want %q", test.name, test.in, got, test.want)
		}
	}
}

func TestWebQueueIgnoresProcessEnvironment(t *testing.T) {
	f := newActionFixture(t)
	t.Setenv("NOON_DEPTH", "3")
	t.Setenv("NOON_PROJECT", f.project)
	t.Setenv("NOON_JOB", "hello")

	response := f.post(fmt.Sprintf("/projects/%d/jobs/hello/runs", f.id), url.Values{"when": {"now"}}, f.cookie)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("web queue status=%d body=%s", response.Code, response.Body)
	}
	location := response.Header().Get("Location")
	rawID, ok := strings.CutPrefix(location, "/runs/")
	if !ok {
		t.Fatalf("web queue redirect = %q, want /runs/{id}", location)
	}
	rawID, _, _ = strings.Cut(rawID, "?")
	runID, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		t.Fatalf("parse run ID from %q: %v", location, err)
	}
	state, err := store.OpenExisting(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	run, err := state.RunByID(runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Depth != 0 {
		t.Fatalf("web queued run depth = %d, want 0", run.Depth)
	}
}

func TestWebOverviewFailingCountAndTableUseJobFailingSemantics(t *testing.T) {
	f := newActionFixture(t)
	state, err := store.Open(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	finish := func(job, status string, at time.Time) int64 {
		t.Helper()
		run, err := state.CreateRun(store.NewRun{ProjectID: f.id, Job: job, Trigger: "manual", Digest: "d", Now: at})
		if err != nil {
			t.Fatal(err)
		}
		if err := state.FinishRun(run.ID, f.id, job, store.Outcome{Status: status, FinishedAt: at.Add(time.Second)}); err != nil {
			t.Fatal(err)
		}
		return run.ID
	}

	// An interrupted latest run must not show in Failing or increment data-failing.
	finish("hello", "interrupted", f.now.Add(-5*time.Minute))
	_ = state.Close()

	getOverview := func() string {
		t.Helper()
		f.h.watcher.publish()
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(f.cookie)
		resp := serve(f.h, r)
		if resp.Code != http.StatusOK {
			t.Fatalf("GET /: status=%d body=%s", resp.Code, resp.Body)
		}
		return resp.Body.String()
	}

	body := getOverview()
	if !strings.Contains(body, `data-failing="0"`) || strings.Contains(body, "<h2>Failing</h2>") {
		t.Fatalf("interrupted run counted as failing in web overview:\n%s", body)
	}

	// A failed run followed by a noop run must count as 1 failing job and link to the failed run.
	state, err = store.Open(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	failID := finish("hello", "failed", f.now.Add(-4*time.Minute))
	finish("hello", "noop", f.now.Add(-3*time.Minute))
	_ = state.Close()

	body = getOverview()
	wantHref := fmt.Sprintf(`href="/runs/%d"`, failID)
	if !strings.Contains(body, `data-failing="1"`) || !strings.Contains(body, "<h2>Failing</h2>") || !strings.Contains(body, wantHref) {
		t.Fatalf("failed+noop job missing or wrong link (want %s) in web overview:\n%s", wantHref, body)
	}
}

func TestLoginRateLimitAndThrottledLogging(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var logs []string
	stateDir := t.TempDir()
	limiter := httpapi.NewAuthLimiter(httpapi.AuthLimiterOptions{
		MaxFailures: 3,
		Window:      time.Minute,
		MaxPeers:    8,
		LogInterval: time.Minute,
		Now:         func() time.Time { return now },
	})
	h := New(Options{
		Token:       webToken,
		Input:       config.Input{CWD: stateDir, UserConfigDir: t.TempDir(), StateDir: &stateDir},
		StateDir:    stateDir,
		Version:     "test",
		Now:         func() time.Time { return now },
		Logf:        func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
		AuthLimiter: limiter,
	})
	t.Cleanup(h.Shutdown)

	// Repeated failed logins from one IP hit 401 up to threshold, then 429 with Retry-After and message.
	for i := 0; i < 3; i++ {
		req := loginRequest("wrong-token")
		req.RemoteAddr = fmt.Sprintf("192.0.2.20:%d", 30000+i)
		resp := serve(h, req)
		if resp.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status=%d, want 401", i+1, resp.Code)
		}
	}
	for i := 0; i < 5; i++ {
		req := loginRequest(string(webToken))
		req.RemoteAddr = fmt.Sprintf("192.0.2.20:%d", 31000+i)
		resp := serve(h, req)
		if resp.Code != http.StatusTooManyRequests || resp.Header().Get("Retry-After") == "" {
			t.Fatalf("blocked attempt %d: status=%d Retry-After=%q", i+1, resp.Code, resp.Header().Get("Retry-After"))
		}
		if !strings.Contains(resp.Body.String(), "Too many failed sign-in attempts") {
			t.Fatalf("429 body missing human-readable message: %s", resp.Body.String())
		}
	}

	// Only 1 log line emitted across 8 failed/blocked attempts within the log interval.
	if len(logs) != 1 {
		t.Fatalf("failed login logs = %d (%v), want 1 throttled log", len(logs), logs)
	}

	// Valid login from another IP is unaffected.
	other := loginRequest(string(webToken))
	other.RemoteAddr = "192.0.2.21:40000"
	if resp := serve(h, other); resp.Code != http.StatusSeeOther {
		t.Fatalf("other IP valid login: status=%d, want 303", resp.Code)
	}

	// After the window elapses, the blocked IP recovers and another failure logs the suppressed count.
	now = now.Add(time.Minute)
	failAfter := loginRequest("still-wrong")
	failAfter.RemoteAddr = "192.0.2.20:32000"
	if resp := serve(h, failAfter); resp.Code != http.StatusUnauthorized {
		t.Fatalf("post-window failed login: status=%d, want 401", resp.Code)
	}
	if len(logs) != 2 || !strings.Contains(logs[1], "suppressed=7") {
		t.Fatalf("post-window logs = %v, want summary with suppressed=7", logs)
	}
	okReq := loginRequest(string(webToken))
	okReq.RemoteAddr = "192.0.2.20:32001"
	if resp := serve(h, okReq); resp.Code != http.StatusSeeOther {
		t.Fatalf("post-window valid login: status=%d, want 303", resp.Code)
	}
}

func TestWatcherWakesOnExternalChangesAndIgnoresIdle(t *testing.T) {
	f := newActionFixture(t)
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)

	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	w := newWatcherWithInterval(Options{
		Token:    webToken,
		Input:    config.Input{CWD: f.stateDir, UserConfigDir: t.TempDir(), StateDir: &f.stateDir},
		StateDir: f.stateDir,
		Version:  "test",
		Now:      func() time.Time { return now },
	}, 15*time.Millisecond, done)

	waitNext := func(t *testing.T, label string, ch <-chan struct{}) snapshot {
		t.Helper()
		select {
		case <-ch:
			snap, _ := w.state()
			return snap
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: watcher did not wake in time", label)
			return snapshot{}
		}
	}

	// Wait for initial publish.
	snap, ch := w.state()
	if snap.Seq == 0 {
		snap = waitNext(t, "initial", ch)
	}

	// Idle polling and heartbeat-only writes must not emit spurious change events.
	ext, err := store.Open(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer ext.Close()
	if err := ext.SetScheduler(store.SchedulerRecord{
		PID: 1, StartIdentity: "sched", Version: "test",
		StartedAt: store.FormatTime(now), HeartbeatAt: store.FormatTime(now),
	}); err != nil {
		t.Fatal(err)
	}
	// First SetScheduler inserts the scheduler row (which changes pid:started_at in ChangeStamp).
	// Wait for that event, then verify heartbeat-only updates do not emit events.
	snap, ch = w.state()
	snap = waitNext(t, "scheduler register", ch)
	_, ch = w.state()

	if err := ext.SetScheduler(store.SchedulerRecord{
		PID: 1, StartIdentity: "sched", Version: "test",
		StartedAt: store.FormatTime(now), HeartbeatAt: store.FormatTime(now.Add(store.HeartbeatInterval)),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
		t.Fatal("watcher emitted spurious change event on idle / heartbeat-only update")
	case <-time.After(80 * time.Millisecond):
	}

	// External queue must wake watcher promptly.
	_, ch = w.state()
	queued, err := ext.QueueRun(store.QueueRunInput{
		ProjectID: f.id, Job: "hello", Digest: "d", Now: now, DueAt: now,
		JobExists: true, JobEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	snap = waitNext(t, "external queue", ch)
	if snap.Seq == 0 {
		t.Fatalf("expected non-zero seq after queue")
	}

	// External pause must wake watcher promptly.
	_, ch = w.state()
	if err := ext.SetPaused(f.project, "hello", true, now); err != nil {
		t.Fatal(err)
	}
	waitNext(t, "external pause", ch)

	// External run start + finish must wake watcher promptly.
	_, ch = w.state()
	started, err := ext.CreateRun(store.NewRun{
		ProjectID: f.id, Job: "hello", Trigger: "manual", Digest: "d",
		Now: now.Add(time.Second), OwnerPID: 1, OwnerStart: "cli",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitNext(t, "external run start", ch)

	_, ch = w.state()
	exitZero := 0
	if err := ext.FinishRun(started.ID, f.id, "hello", store.Outcome{
		Status: "succeeded", FinishedAt: now.Add(2 * time.Second), ExitCode: &exitZero,
	}); err != nil {
		t.Fatal(err)
	}
	waitNext(t, "external run finish", ch)
	_ = queued
}

// Structured run results render in the Result section on the run page with
// HTML escaped, ESC sequences dropped, and artifact URLs rendered as text.
func TestWebRunResultSection(t *testing.T) {
	f := newActionFixture(t)
	state, err := store.Open(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	exitZero := 0

	// 1. Valid result with control sequence, <script>, error finding, and artifact URL.
	validRun, err := state.CreateRun(store.NewRun{ProjectID: f.id, Job: "hello", Trigger: "manual", Digest: "d", Now: f.now.Add(-3 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	resultFile, err := state.PrepareResultPath(validRun.ID)
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"schema_version":1,"summary":"CI \u001b[31mgreen\u001b[0m <script>alert(1)</script>","findings":[{"severity":"error","title":"Flaky test","detail":"Timed out","location":"main.go:42"}],"artifacts":[{"label":"report","path":"out/report.txt","url":"https://evil.example/a"}]}`
	if err := os.WriteFile(resultFile, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	resRel, resStatus, resErr := state.FinalizeResult(validRun.ID)
	if resStatus != "ok" || resErr != "" {
		t.Fatalf("FinalizeResult = (%q, %q, %q)", resRel, resStatus, resErr)
	}
	if err := state.FinishRun(validRun.ID, f.id, "hello", store.Outcome{
		Status: "succeeded", FinishedAt: f.now.Add(-2 * time.Minute), ExitCode: &exitZero,
		ResultPath: resRel, ResultStatus: resStatus,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Run without a result.
	absentRun, err := state.CreateRun(store.NewRun{ProjectID: f.id, Job: "hello", Trigger: "manual", Digest: "d", Now: f.now.Add(-2 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if err := state.FinishRun(absentRun.ID, f.id, "hello", store.Outcome{
		Status: "succeeded", FinishedAt: f.now.Add(-time.Minute), ExitCode: &exitZero,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Pruned result.
	prunedRun, err := state.CreateRun(store.NewRun{ProjectID: f.id, Job: "hello", Trigger: "manual", Digest: "d", Now: f.now.Add(-time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if err := state.FinishRun(prunedRun.ID, f.id, "hello", store.Outcome{
		Status: "succeeded", FinishedAt: f.now, ExitCode: &exitZero, ResultStatus: "pruned",
	}); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	getRun := func(id int64) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/runs/%d", id), nil)
		r.AddCookie(f.cookie)
		resp := serve(f.h, r)
		if resp.Code != http.StatusOK {
			t.Fatalf("GET /runs/%d: status=%d body=%s", id, resp.Code, resp.Body)
		}
		return resp.Body.String()
	}

	validBody := getRun(validRun.ID)
	for _, want := range []string{
		"<h2>Result</h2>",
		"CI green &lt;script&gt;alert(1)&lt;/script&gt;",
		`<td class="bad">error</td>`,
		"Flaky test",
		"Timed out",
		"<code>main.go:42</code>",
		"report",
		"out/report.txt",
		"https://evil.example/a",
		`data-status="succeeded"`,
	} {
		if !strings.Contains(validBody, want) {
			t.Fatalf("valid run page missing %q:\n%s", want, validBody)
		}
	}
	if strings.Contains(validBody, "<script>alert(1)</script>") {
		t.Fatalf("unescaped <script> in run page:\n%s", validBody)
	}
	if strings.Contains(validBody, "\x1b") || strings.Contains(validBody, "[31m") {
		t.Fatalf("control sequence leaked into run page:\n%s", validBody)
	}
	if strings.Contains(validBody, `href="https://evil.example/a"`) {
		t.Fatalf("artifact URL rendered as href link:\n%s", validBody)
	}

	absentBody := getRun(absentRun.ID)
	if strings.Contains(absentBody, "<h2>Result</h2>") || strings.Contains(absentBody, `id="result"`) {
		t.Fatalf("run without result rendered a Result section:\n%s", absentBody)
	}

	prunedBody := getRun(prunedRun.ID)
	if !strings.Contains(prunedBody, "<h2>Result</h2>") || !strings.Contains(prunedBody, "pruned") {
		t.Fatalf("pruned run page missing Result section with status:\n%s", prunedBody)
	}
}

// A one-time job row on the web project page must display `once` and omit Run
// and Queue forms while keeping Pause available.
func TestWebOneTimeJobRow(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	root := t.TempDir()
	project := filepath.Join(root, "repo")
	stateDir := filepath.Join(root, "state")
	userConfig := filepath.Join(root, "user")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".git", "noon.yaml"), []byte("version: 1\njobs:\n  daily:\n    schedule: every 1h\n    run: [\"true\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := config.Input{CWD: project, UserConfigDir: userConfig, StateDir: &stateDir}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	added, err := app.AddOneTimeJob(cfg, config.Job{Name: "ping", Run: []string{"true"}, Enabled: true, Timeout: "1h"}, "k1", now.Add(48*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	// Recurring job with a completed run and a future queued run.
	state, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	projectID, err := state.RegisterProject(cfg.Project, now)
	if err != nil {
		t.Fatal(err)
	}
	finishedDaily, err := state.CreateRun(store.NewRun{
		ProjectID: projectID, Job: "daily", Trigger: "schedule", Digest: cfg.Jobs["daily"].Digest,
		Now: now.Add(-time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	exitZero := 0
	if err := state.FinishRun(finishedDaily.ID, projectID, "daily", store.Outcome{
		Status: "succeeded", FinishedAt: now.Add(-59 * time.Minute), ExitCode: &exitZero,
	}); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	queuedDaily, err := app.QueueRun(cfg, "daily", "", now.Add(24*time.Hour), now, func() time.Time { return now }, false, "cli")
	if err != nil {
		t.Fatal(err)
	}

	h := New(Options{
		Token:    webToken,
		Input:    config.Input{CWD: root, UserConfigDir: userConfig, StateDir: &stateDir},
		StateDir: stateDir,
		Version:  "test",
		Now:      func() time.Time { return now },
	})
	t.Cleanup(h.Shutdown)
	cookie := sessionCookie(t, h, loginRequest(string(webToken)))

	req := httptest.NewRequest(http.MethodGet, "/projects/1", nil)
	req.AddCookie(cookie)
	resp := serve(h, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /projects/1 status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	jobsStart := strings.Index(body, `<table class="jobs">`)
	runsStart := strings.Index(body, `<table class="runs">`)
	if jobsStart < 0 || runsStart < 0 {
		t.Fatalf("project page missing jobs or runs table:\n%s", body)
	}
	jobsEnd := strings.Index(body[jobsStart:], `</table>`)
	if jobsEnd < 0 {
		t.Fatalf("project page jobs table unclosed:\n%s", body)
	}
	jobsTable := body[jobsStart : jobsStart+jobsEnd]
	runsTable := body[runsStart:]
	pingIdx := strings.Index(jobsTable, `data-job="ping"`)
	dailyIdx := strings.Index(jobsTable, `data-job="daily"`)
	if pingIdx < 0 || dailyIdx < 0 {
		t.Fatalf("jobs table missing ping or daily row:\n%s", jobsTable)
	}
	pingEnd := strings.Index(jobsTable[pingIdx:], "</tr>")
	dailyEnd := strings.Index(jobsTable[dailyIdx:], "</tr>")
	if pingEnd < 0 || dailyEnd < 0 {
		t.Fatalf("jobs table row unclosed:\n%s", jobsTable)
	}
	pingRow := jobsTable[pingIdx : pingIdx+pingEnd]
	dailyRow := jobsTable[dailyIdx : dailyIdx+dailyEnd]
	if !strings.Contains(pingRow, `<td><code>once</code></td>`) || !strings.Contains(pingRow, `<td><span class="muted">—</span></td>`) || strings.Contains(pingRow, `queued`) {
		t.Fatalf("pending one-time job row must show once and — under Last (not queued):\n%s", pingRow)
	}
	wantFinishedLink := fmt.Sprintf(`<a href="/runs/%d">#%d</a>`, finishedDaily.ID, finishedDaily.ID)
	if !strings.Contains(dailyRow, wantFinishedLink) || !strings.Contains(dailyRow, `succeeded`) || strings.Contains(dailyRow, fmt.Sprintf("/runs/%d", queuedDaily.Run.ID)) {
		t.Fatalf("recurring job row must keep its last non-queued run %s:\n%s", wantFinishedLink, dailyRow)
	}
	for _, id := range []int64{added.Job.Once.RunID, queuedDaily.Run.ID} {
		wantRunLink := fmt.Sprintf(`<a class="row-link" href="/runs/%d">#%d</a>`, id, id)
		if !strings.Contains(runsTable, wantRunLink) {
			t.Fatalf("project Runs table missing queued run #%d:\n%s", id, runsTable)
		}
	}
	if strings.Contains(body, `/projects/1/jobs/ping/runs`) {
		t.Fatalf("project page must not render Run or Queue forms for one-time job:\n%s", body)
	}
	if !strings.Contains(body, `/projects/1/jobs/ping/pause`) {
		t.Fatalf("project page must keep Pause form for one-time job:\n%s", body)
	}

	// Run page disables "Run again" via Block after cancellation.
	if _, err := app.Cancel(stateDir, project, &added.Job.Once.RunID, "", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	runReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/runs/%d", added.Job.Once.RunID), nil)
	runReq.AddCookie(cookie)
	runResp := serve(h, runReq)
	if runResp.Code != http.StatusOK {
		t.Fatalf("GET /runs/%d status=%d", added.Job.Once.RunID, runResp.Code)
	}
	if !strings.Contains(runResp.Body.String(), `disabled title="Ended">Run again</button>`) {
		t.Fatalf("run page did not disable Run again:\n%s", runResp.Body.String())
	}
}

func TestWebOverviewOneTimeTable(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	root := t.TempDir()
	project := filepath.Join(root, "repo")
	stateDir := filepath.Join(root, "state")
	userConfig := filepath.Join(root, "user")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	input := config.Input{CWD: project, UserConfigDir: userConfig, StateDir: &stateDir}
	cfg, err := config.Load(input)
	if err != nil {
		t.Fatal(err)
	}
	// Schedule beyond 24h so it proves the overview shows it even outside the Upcoming window.
	added, err := app.AddOneTimeJob(cfg, config.Job{Name: "check-pr", Run: "echo check", Enabled: true, Timeout: "1h"}, "", now.Add(4*24*time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}

	h := New(Options{
		Token:    webToken,
		Input:    config.Input{CWD: root, UserConfigDir: userConfig, StateDir: &stateDir},
		StateDir: stateDir,
		Version:  "test",
		Now:      func() time.Time { return now },
	})
	t.Cleanup(h.Shutdown)
	cookie := sessionCookie(t, h, loginRequest(string(webToken)))

	getOverview := func() string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.AddCookie(cookie)
		resp := serve(h, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("GET / status=%d body=%s", resp.Code, resp.Body.String())
		}
		return resp.Body.String()
	}

	body := getOverview()
	projectsIdx := strings.Index(body, "<h2>Projects</h2>")
	onceIdx := strings.Index(body, "<h2>One-time</h2>")
	upcomingIdx := strings.Index(body, "<h2>Upcoming</h2>")
	if onceIdx < 0 || projectsIdx < 0 || upcomingIdx < 0 || !(projectsIdx < onceIdx && onceIdx < upcomingIdx) {
		t.Fatalf("One-time section missing or misplaced (projects=%d once=%d upcoming=%d):\n%s", projectsIdx, onceIdx, upcomingIdx, body)
	}
	onceSection := body[onceIdx:upcomingIdx]
	if !strings.Contains(onceSection, `href="/projects/1"`) || !strings.Contains(onceSection, ">check-pr</a>") || !strings.Contains(onceSection, "<td>repo</td>") || !strings.Contains(onceSection, "<code>echo check</code>") {
		t.Fatalf("One-time table missing expected row content:\n%s", onceSection)
	}
	if strings.Contains(onceSection, "<form") {
		t.Fatalf("One-time table must not contain action forms:\n%s", onceSection)
	}

	// Once ended, the One-time section disappears.
	if _, err := app.Cancel(stateDir, project, &added.Job.Once.RunID, "", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	body = getOverview()
	if strings.Contains(body, "<h2>One-time</h2>") {
		t.Fatalf("One-time section should be omitted when none are pending:\n%s", body)
	}
}
