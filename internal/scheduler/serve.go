package scheduler

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/brettinternet/noon/internal/app"
	"github.com/brettinternet/noon/internal/config"
	"github.com/brettinternet/noon/internal/httpapi"
	noonmcp "github.com/brettinternet/noon/internal/mcp"
	"github.com/brettinternet/noon/internal/runner"
	"github.com/brettinternet/noon/internal/schedule"
	"github.com/brettinternet/noon/internal/store"
	"github.com/brettinternet/noon/internal/web"
	"github.com/charmbracelet/x/ansi"
	protocol "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sys/unix"
)

// ServeOptions isolates time and ticks for deterministic loop tests.
type ServeOptions struct {
	StateDir          string
	StateDirDefault   string
	UserConfigDir     string
	Version           string
	Commit            string
	Environment       []string
	Now               func() time.Time
	Ticks             <-chan time.Time
	KillGrace         time.Duration
	Logger            io.Writer
	ListenAddr        string
	APITokenFile      string
	WebTokenFile      string
	PublicURL         string
	MaxConcurrentRuns int
	Platform          *config.Platform
	IgnoreSignals     bool
	OnReady           func()
	OnTick            func()
}

type SchedulerRunningError struct {
	PID       int
	StartedAt string
}

func (e *SchedulerRunningError) Error() string {
	return fmt.Sprintf("scheduler already running as PID %d, started at %s", e.PID, e.StartedAt)
}

type fileStamp struct {
	path    string
	info    os.FileInfo
	errText string
}

type projectConfig struct {
	project            store.EnabledProject
	config             *config.Config
	webhookSecrets     map[string][]byte
	webhookConfigError string
	temporaryError     string
	// configSelection names the last valid config's selection, which keeps
	// running while a later attempt fails; attemptedSelection names the last
	// load attempt's, so a failing selection is retried only when it changes.
	// loggedError is the last config error logged, so each is logged once.
	configSelection    string
	attemptedSelection string
	loggedError        string
	baseStamps         []fileStamp
	varsPaths          []string
	varsStamps         []fileStamp
	checkedAt          time.Time
	generation         uint64
}

type webhookSync struct {
	fingerprint [sha256.Size]byte
	initialized bool
}

var varsFilePathsFunc = config.VarsFilePaths

type runControl struct {
	projectID int64
	cancel    context.CancelFunc
	mu        sync.Mutex
	status    string
}

func (r *runControl) stop(status string) {
	r.mu.Lock()
	r.status = status
	r.mu.Unlock()
	r.cancel()
}

func (r *runControl) stopStatus() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// Serve supervises every enabled project's approved schedules until cancelled.
func Serve(ctx context.Context, options ServeOptions) error {
	if (options.APITokenFile != "" || options.WebTokenFile != "") && options.ListenAddr == "" {
		return errors.New("token files require an HTTP listener")
	}
	apiToken, webToken, err := config.ReadServeTokens(config.Serve{APITokenFile: options.APITokenFile, WebTokenFile: options.WebTokenFile})
	if err != nil {
		return err
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Logger == nil {
		options.Logger = os.Stderr
	}
	if options.KillGrace <= 0 {
		options.KillGrace = 10 * time.Second
	}
	if options.MaxConcurrentRuns <= 0 {
		options.MaxConcurrentRuns = config.DefaultMaxConcurrentRuns
	}
	if options.Environment == nil {
		options.Environment = os.Environ()
	}
	options.Environment = app.SetEnv(options.Environment, ansi.ProgramResumeTokenEnv, "")
	if !filepath.IsAbs(options.StateDir) {
		return fmt.Errorf("state directory must be absolute: %q", options.StateDir)
	}
	state, err := store.Open(options.StateDir)
	if err != nil {
		return err
	}
	defer state.Close()
	lock, err := acquireLock(options.StateDir)
	if err != nil {
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return err
		}
		record, exists, infoErr := state.SchedulerInfo()
		if infoErr != nil {
			return infoErr
		}
		if exists {
			return &SchedulerRunningError{PID: record.PID, StartedAt: record.StartedAt}
		}
		pid, started := readLockOwner(filepath.Join(options.StateDir, "scheduler.lock"))
		return &SchedulerRunningError{PID: pid, StartedAt: started}
	}
	defer lock.close()

	pid := os.Getpid()
	identity, err := runner.ProcessStartIdentity(pid)
	if err != nil {
		return fmt.Errorf("identify scheduler process: %w", err)
	}
	start := options.Now()
	startedAt := store.FormatTime(start)
	if err := lock.writeOwner(pid, identity, startedAt); err != nil {
		return err
	}
	record := store.SchedulerRecord{PID: pid, StartIdentity: identity, Version: options.Version, Commit: options.Commit, StartedAt: startedAt, HeartbeatAt: startedAt}
	if err := state.SetScheduler(record); err != nil {
		return fmt.Errorf("record scheduler owner: %w", err)
	}
	owned := true
	defer func() {
		if owned {
			_ = state.ClearScheduler(pid, identity)
		}
	}()
	if err := state.Recover(start, options.KillGrace); err != nil {
		return fmt.Errorf("recover stale runs: %w", err)
	}

	logger := schedulerLogger{writer: options.Logger, now: options.Now}
	configs := map[int64]*projectConfig{}
	initial, err := state.ReadSchedulerSnapshot(start)
	if err != nil {
		return err
	}
	for _, project := range initial.Projects {
		cached := &projectConfig{project: project}
		configs[project.ID] = cached
		if err := reloadProject(state, cached, options, start, &logger, true); err != nil {
			return err
		}
	}
	var webhookHandler *httpapi.Handler
	var httpServer *http.Server
	var httpErrors <-chan error
	var stopHTTP func()
	// Configs of registered but not-enabled projects, reloaded only when their files change.
	inactiveConfigs := map[int64]*projectConfig{}
	var webhooks webhookSync
	if options.ListenAddr != "" {
		projects, _, err := syncWebhookProjects(state, initial.Projects, initial.TemporaryJobs, configs, inactiveConfigs, options, start, &webhooks)
		if err != nil {
			return err
		}
		webhookHandler = httpapi.NewHandler(projects)
		var listenerHandler http.Handler = webhookHandler
		inspectInput := config.Input{CWD: options.StateDir, UserConfigDir: options.UserConfigDir, StateDirDefault: options.StateDirDefault, StateDir: &options.StateDir, Platform: options.Platform}
		var apiHandler, mcpHandler http.Handler
		if len(apiToken) > 0 {
			apiHandler = httpapi.NewAPIHandler(inspectInput, options.StateDir)
			mcpHandler = protocol.NewStreamableHTTPHandler(
				func(*http.Request) *protocol.Server { return noonmcp.NewHTTPServer(inspectInput, options.Version) },
				// Bearer authentication protects this endpoint against DNS rebinding.
				// Permit the public Host preserved by a reverse proxy on loopback.
				&protocol.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: httpapi.MaxAPIRequestBytes, DisableLocalhostProtection: true},
			)
		}
		var authLimiter *httpapi.AuthLimiter
		if apiHandler != nil || len(webToken) > 0 {
			authLimiter = httpapi.NewAuthLimiter(httpapi.AuthLimiterOptions{Now: options.Now, Logf: logger.event})
		}
		var viewer *web.Handler
		if len(webToken) > 0 {
			viewer = web.New(web.Options{Token: webToken, Input: inspectInput, StateDir: options.StateDir, Version: options.Version, Logf: logger.event, Now: options.Now, AuthLimiter: authLimiter})
			defer viewer.Shutdown()
		}
		if apiHandler != nil || viewer != nil {
			var webHandler http.Handler
			if viewer != nil {
				webHandler = viewer
			}
			listenerHandler = httpapi.NewListenerHandler(webhookHandler, apiHandler, mcpHandler, webHandler, apiToken, httpapi.WithAuthLimiter(authLimiter))
		}
		listener, err := net.Listen("tcp", options.ListenAddr)
		if err != nil {
			return fmt.Errorf("listen for webhooks on %q: %w", options.ListenAddr, err)
		}
		address := httpapi.ListenerAddress(listener)
		httpServer = httpapi.NewServer(listenerHandler)
		if viewer != nil {
			httpServer.RegisterOnShutdown(viewer.Shutdown)
		}
		done := make(chan struct{})
		failures := make(chan error, 1)
		go func() {
			if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				failures <- err
			}
			close(done)
		}()
		httpErrors = failures
		if len(apiToken) > 0 {
			logger.event("webhook and API listener listening address=%s", address)
		} else {
			logger.event("webhook listener listening address=%s", address)
		}
		if viewer != nil {
			logger.event("web viewer url=http://%s/", address)
		}
		if !httpapi.IsLoopbackAddress(address) {
			if len(apiToken) > 0 {
				logger.event("WARNING: API/webhook listener uses a non-loopback address; API requests need a bearer token and webhooks need signatures")
			} else {
				logger.event("WARNING: webhook listener uses a non-loopback address; requests still require signatures")
			}
		}
		var stopOnce sync.Once
		stopHTTP = func() {
			stopOnce.Do(func() {
				webhookHandler.SetHealthy(false)
				shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := httpServer.Shutdown(shutdown); err != nil {
					_ = httpServer.Close()
				}
				select {
				case <-done:
				case <-shutdown.Done():
					_ = httpServer.Close()
					<-done
				}
			})
		}
		defer stopHTTP()
	}
	logger.event("scheduler started state_dir=%q projects=%d max_concurrent_runs=%d", options.StateDir, len(initial.Projects), options.MaxConcurrentRuns)
	if options.OnReady != nil {
		options.OnReady()
	}

	serveContext, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	forceKill := make(chan struct{})
	var forceOnce sync.Once
	signals := make(chan os.Signal, 2)
	drainSignal := make(chan struct{}, 1)
	if !options.IgnoreSignals {
		signalDone := make(chan struct{})
		usrSignals := make(chan os.Signal, 1)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
		signal.Notify(usrSignals, syscall.SIGUSR1)
		defer func() {
			signal.Stop(signals)
			signal.Stop(usrSignals)
			close(signalDone)
		}()
		go func() {
			count := 0
			for {
				select {
				case <-signalDone:
					return
				case <-usrSignals:
					select {
					case drainSignal <- struct{}{}:
					default:
					}
				case <-signals:
					count++
					if count == 1 {
						cancelServe()
					} else {
						forceOnce.Do(func() { close(forceKill) })
						return
					}
				}
			}
		}()
	}

	var ticker *time.Ticker
	ticks := options.Ticks
	if ticks == nil {
		ticker = time.NewTicker(time.Second)
		defer ticker.Stop()
		ticks = ticker.C
	}
	completed := make(chan int64, 8)
	running := map[int64]*runControl{}
	var hookWG sync.WaitGroup
	stopped := false
	defer func() {
		if stopped {
			return
		}
		cancelServe()
		for _, control := range running {
			control.stop("interrupted")
		}
		for len(running) > 0 {
			id := <-completed
			delete(running, id)
			drainFinished(completed, running)
		}
		hookWG.Wait()
	}()
	lastTickError := ""
	handleTickError := func(err error) bool {
		if isFatalTickError(err) {
			if errors.Is(err, store.ErrOwnershipLost) {
				owned = false
			}
			var newer *store.StateTooNewError
			if errors.As(err, &newer) {
				owned = false
				logger.event("scheduler stopping: %s; run noon service install or restart the scheduler", newer.Error())
			}
			return true
		}
		if webhookHandler != nil {
			webhookHandler.SetHealthy(false)
		}
		message := err.Error()
		if message != lastTickError {
			lastTickError = message
			logger.event("tick error error=%q", message)
		}
		if options.OnTick != nil {
			options.OnTick()
		}
		return false
	}
	draining := false
	signalDrain := false
	enterDrain := func() {
		if !draining {
			draining = true
			logger.event("scheduler draining active_runs=%d", len(running))
		}
		if webhookHandler != nil {
			webhookHandler.SetHealthy(false)
		}
	}
	checkDrainState := func() (bool, error) {
		info, exists, err := state.SchedulerInfo()
		if err != nil {
			return draining, err
		}
		if !exists || info.PID != pid || info.StartIdentity != identity {
			return draining, store.ErrOwnershipLost
		}
		return signalDrain || info.DrainRequestedAt != "", nil
	}
tickLoop:
	for {
		drainFinished(completed, running)
		select {
		case <-ctx.Done():
			goto shutdown
		case <-serveContext.Done():
			goto shutdown
		case err := <-httpErrors:
			return fmt.Errorf("HTTP listener server: %w", err)
		case <-drainSignal:
			now := options.Now()
			if _, err := state.RequestSchedulerDrain(pid, identity, now); err != nil {
				signalDrain = true
				logger.event("drain record error error=%q", err.Error())
			}
			enterDrain()
			if len(running) == 0 {
				goto shutdown
			}
			continue
		case _, ok := <-ticks:
			if !ok {
				goto shutdown
			}
		case id := <-completed:
			delete(running, id)
			drainFinished(completed, running)
			if draining && len(running) == 0 {
				if stillDraining, err := checkDrainState(); err == nil && stillDraining {
					goto shutdown
				} else if err == nil && !stillDraining {
					draining = false
					logger.event("scheduler drain cleared")
				}
			}
			continue
		}
		now := options.Now()
		if err := state.CheckSchemaVersion(); err != nil {
			if handleTickError(err) {
				return err
			}
			continue
		}
		nextDraining, err := checkDrainState()
		if err != nil {
			if handleTickError(err) {
				return err
			}
			continue
		}
		if nextDraining {
			enterDrain()
			if len(running) == 0 {
				goto shutdown
			}
		} else if draining {
			draining = false
			logger.event("scheduler drain cleared")
		}
		if err := state.PurgeTemporaryJobs(now); err != nil {
			if handleTickError(err) {
				return err
			}
			continue
		}
		snapshot, err := state.ReadSchedulerSnapshot(now)
		if err != nil {
			if handleTickError(err) {
				return err
			}
			continue
		}
		activeProjects := make(map[int64]bool, len(snapshot.Projects))
		for _, project := range snapshot.Projects {
			activeProjects[project.ID] = true
			cached := configs[project.ID]
			if cached == nil {
				cached = &projectConfig{project: project}
				configs[project.ID] = cached
			}
			selection := configSelection(project)
			selectionChanged := cached.attemptedSelection != selection
			cached.project = project
			if selectionChanged {
				if err := reloadProject(state, cached, options, now, &logger, true); err != nil {
					if handleTickError(err) {
						return err
					}
					continue tickLoop
				}
			} else if !cached.checkedAt.IsZero() && now.Sub(cached.checkedAt) >= 2*time.Second {
				if err := reloadProject(state, cached, options, now, &logger, false); err != nil {
					if handleTickError(err) {
						return err
					}
					continue tickLoop
				}
			} else if cached.config == nil && cached.checkedAt.IsZero() {
				if err := reloadProject(state, cached, options, now, &logger, true); err != nil {
					if handleTickError(err) {
						return err
					}
					continue tickLoop
				}
			}
			if cached.config != nil {
				var rows []store.TemporaryJob
				for _, value := range snapshot.TemporaryJobs {
					if value.ProjectID == project.ID {
						rows = append(rows, value)
					}
				}
				merged := *cached.config
				err := app.MergeTemporaryRows(&merged, rows, now, false)
				cached.config = &merged
				message := ""
				if err != nil {
					message = err.Error()
				}
				if message != cached.temporaryError {
					// A collision may reflect config newer than the 2s poll, and
					// a changed failure must be recorded or cleared. Validate
					// current config before deleting shadows.
					if err := reloadProject(state, cached, options, now, &logger, true); err != nil {
						if handleTickError(err) {
							return err
						}
						continue tickLoop
					}
				}
			}
		}
		for id := range configs {
			if !activeProjects[id] {
				delete(configs, id)
			}
		}
		if webhookHandler != nil {
			projects, changed, err := syncWebhookProjects(state, snapshot.Projects, snapshot.TemporaryJobs, configs, inactiveConfigs, options, now, &webhooks)
			if err != nil {
				if handleTickError(err) {
					return err
				}
				continue
			}
			if changed {
				webhookHandler.ReplaceProjects(projects)
			}
		}
		for id, control := range running {
			if !activeProjects[control.projectID] {
				control.stop("cancelled")
				continue
			}
			requested, err := state.CancellationRequested(id)
			if err != nil {
				checkErr := fmt.Errorf("check cancellation for run %d: %w", id, err)
				if handleTickError(checkErr) {
					return checkErr
				}
				continue tickLoop
			}
			if requested {
				control.stop("cancelled")
			}
		}

		if err := state.CheckSchemaVersion(); err != nil {
			if handleTickError(err) {
				return err
			}
			continue
		}
		started, err := state.ScheduleTick(now, pid, identity,
			func(snapshot store.SchedulerSnapshot) (store.SchedulerPlan, error) {
				if draining {
					return store.SchedulerPlan{}, nil
				}
				// The transaction may have waited across an end time.
				now = options.Now()
				jobs, err := makeJobInputs(snapshot, configs)
				if err != nil {
					return store.SchedulerPlan{}, err
				}
				snapshot = withoutUnloaded(snapshot, configs, now)
				states, err := plannerStates(snapshot.States)
				if err != nil {
					return store.SchedulerPlan{}, err
				}
				runs, err := plannerRuns(snapshot.Runs)
				if err != nil {
					return store.SchedulerPlan{}, err
				}
				upsert, remove, create := Due(now, jobs, states, runs)
				plan := store.SchedulerPlan{}
				for _, value := range upsert {
					plan.Upsert = append(plan.Upsert, store.JobStateChange{ProjectID: value.Key.Project, Job: value.Key.Job, ScheduleKey: value.ScheduleKey, NextAt: value.NextAt})
				}
				for _, value := range remove {
					plan.Remove = append(plan.Remove, store.JobStateKey{ProjectID: value.Project, Job: value.Job})
				}
				for _, value := range create {
					cached := configs[value.Key.Project]
					job := cached.config.Jobs[value.Key.Job]
					requestedBy := ""
					if job.Temporary != nil {
						requestedBy = job.Temporary.RequestedBy
					}
					plan.Create = append(plan.Create, store.ScheduledRunInput{ProjectID: value.Key.Project, Job: value.Key.Job, Status: value.Status, Trigger: value.Trigger, Digest: job.Digest, ScheduledAt: value.ScheduledAt, DueAt: value.DueAt, RequestedBy: requestedBy})
				}
				if err := planTemporary(now, snapshot, configs, jobs, &plan); err != nil {
					return store.SchedulerPlan{}, err
				}
				return plan, nil
			},
			func(snapshot store.SchedulerSnapshot) (store.DispatchPlan, error) {
				if draining {
					return store.DispatchPlan{}, nil
				}
				jobs, err := makeJobInputs(snapshot, configs)
				if err != nil {
					return store.DispatchPlan{}, err
				}
				runs, err := plannerRuns(withoutUnloaded(snapshot, configs, options.Now()).Runs)
				if err != nil {
					return store.DispatchPlan{}, err
				}
				start, expire, cancel := DispatchWithLimit(options.Now(), jobs, runs, options.MaxConcurrentRuns)
				sessionIDs := make(map[int64]string)
				for _, id := range start {
					var queued store.ScheduledRun
					for _, candidate := range snapshot.Runs {
						if candidate.ID == id {
							queued = candidate
							break
						}
					}
					if queued.ID == 0 {
						return store.DispatchPlan{}, fmt.Errorf("dispatch selected unknown run %d", id)
					}
					if queued.AgentSessionID.Valid {
						sessionIDs[id] = queued.AgentSessionID.String
						continue
					}
					cached := configs[queued.ProjectID]
					if cached == nil || cached.config == nil {
						continue
					}
					job, exists := cached.config.Jobs[queued.Job]
					if !exists || job.AgentSessionIDFlag == "" {
						continue
					}
					sessionID, err := app.NewAgentSessionID()
					if err != nil {
						return store.DispatchPlan{}, err
					}
					sessionIDs[id] = sessionID
				}
				return store.DispatchPlan{Start: start, Expire: expire, Cancel: cancel, AgentSessionIDs: sessionIDs}, nil
			},
		)
		for _, run := range started {
			cached := configs[run.ProjectID]
			if cached == nil || cached.config == nil {
				return fmt.Errorf("scheduled run %d has no validated configuration snapshot", run.ID)
			}
			job, ok := cached.config.Jobs[run.Job]
			if !ok {
				return fmt.Errorf("scheduled run %d refers to missing job %q", run.ID, run.Job)
			}
			control := &runControl{projectID: run.ProjectID}
			runContext, cancel := context.WithCancel(context.Background())
			control.cancel = cancel
			running[run.ID] = control
			logger.event("run started project=%q job=%q run=%d trigger=%s", cached.project.Path, run.Job, run.ID, run.Trigger)
			go executeScheduledRun(runContext, serveContext, state, run, cached.project.Path, job, options, forceKill, control, &logger, completed)
		}
		if err != nil {
			if handleTickError(err) {
				return err
			}
			continue
		}
		if !draining {
			if err := dispatchPendingHooks(serveContext, state, snapshot, configs, options, pid, identity, forceKill, &logger, &hookWG); err != nil {
				logger.event("pending hooks error=%q", err.Error())
			}
		}
		if lastTickError != "" {
			lastTickError = ""
			logger.event("tick recovered")
		}
		if webhookHandler != nil {
			webhookHandler.SetHealthy(!draining)
		}
		if options.OnTick != nil {
			options.OnTick()
		}
		drainFinished(completed, running)
		if draining && len(running) == 0 {
			goto shutdown
		}
	}

shutdown:
	logger.event("scheduler shutting down")
	cancelServe()
	if stopHTTP != nil {
		stopHTTP()
	}
	for _, control := range running {
		control.stop("interrupted")
	}
	for len(running) > 0 {
		id := <-completed
		delete(running, id)
		drainFinished(completed, running)
	}
	hookWG.Wait()
	if err := state.ClearScheduler(pid, identity); err != nil {
		return fmt.Errorf("clear scheduler record: %w", err)
	}
	owned = false
	stopped = true
	logger.event("scheduler stopped")
	return nil
}

type schedulerLogger struct {
	writer io.Writer
	now    func() time.Time
	mu     sync.Mutex
}

func (l *schedulerLogger) event(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	line = strings.NewReplacer("\n", "\\n", "\r", "\\r").Replace(line)
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = fmt.Fprintf(l.writer, "%s %s\n", l.now().Local().Format("2006-01-02 15:04:05"), line)
}

type schedulerLock struct{ file *os.File }

func (l *schedulerLock) close() {
	_ = unix.Flock(int(l.file.Fd()), unix.LOCK_UN)
	_ = l.file.Close()
}

func (l *schedulerLock) writeOwner(pid int, identity, startedAt string) error {
	if err := l.file.Truncate(0); err != nil {
		return fmt.Errorf("write scheduler lock owner: %w", err)
	}
	if _, err := l.file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("write scheduler lock owner: %w", err)
	}
	if _, err := fmt.Fprintf(l.file, "%d %s %s\n", pid, identity, startedAt); err != nil {
		return fmt.Errorf("write scheduler lock owner: %w", err)
	}
	if err := l.file.Sync(); err != nil {
		return fmt.Errorf("sync scheduler lock owner: %w", err)
	}
	return nil
}

func acquireLock(stateDir string) (*schedulerLock, error) {
	path := filepath.Join(stateDir, "scheduler.lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open scheduler lock: %w", err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("secure scheduler lock: %w", err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, err
	}
	return &schedulerLock{file: file}, nil
}

func readLockOwner(path string) (int, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, "unknown"
	}
	fields := strings.Fields(string(data))
	if len(fields) < 3 {
		return 0, "unknown"
	}
	pid, _ := strconv.Atoi(fields[0])
	return pid, fields[2]
}

func reloadProject(state *store.Store, cached *projectConfig, options ServeOptions, now time.Time, logger *schedulerLogger, force bool) error {
	baseStamps, varsPaths, varsStamps, changed := stampProjectConfig(cached, cached.project, options.UserConfigDir, force)
	if !changed {
		cached.checkedAt = now
		return nil
	}
	input := config.Input{CWD: cached.project.Path, UserConfigDir: options.UserConfigDir, StateDirDefault: options.StateDirDefault, Platform: options.Platform}
	project := cached.project.Path
	input.Project = &project
	if cached.project.ConfigFile.Valid {
		file := cached.project.ConfigFile.String
		input.File = &file
	}
	loaded, err := config.Load(input)
	cached.baseStamps = baseStamps
	cached.varsPaths = varsPaths
	cached.varsStamps = varsStamps
	cached.checkedAt = now
	cached.attemptedSelection = configSelection(cached.project)
	if err != nil {
		if setErr := state.SetProjectConfigError(cached.project.ID, err.Error()); setErr != nil {
			return fmt.Errorf("record config error for %q: %w", cached.project.Path, setErr)
		}
		cached.logConfigError(logger, err.Error())
		return nil
	}
	// A temporary job that cannot merge is skipped and recorded, never
	// stopping the project's other jobs.
	loaded.StateDir = options.StateDir
	cached.temporaryError = ""
	if err := app.MergeTemporaryJobs(&loaded, now, true); err != nil {
		cached.temporaryError = err.Error()
	}
	cached.config = &loaded
	cached.configSelection = configSelection(cached.project)
	cached.webhookSecrets, cached.webhookConfigError = webhookSecretSnapshots(loaded, options.Environment)
	cached.generation++
	recorded := strings.Join(slices.DeleteFunc([]string{cached.temporaryError, cached.webhookConfigError}, func(message string) bool { return message == "" }), "; ")
	if err := state.SetProjectConfigError(cached.project.ID, recorded); err != nil {
		return fmt.Errorf("record config error for %q: %w", cached.project.Path, err)
	}
	cached.logConfigError(logger, recorded)
	return nil
}

// logConfigError logs a project's config error only when it differs from the
// last one logged; an empty message records recovery without logging.
func (cached *projectConfig) logConfigError(logger *schedulerLogger, message string) {
	if message == cached.loggedError {
		return
	}
	cached.loggedError = message
	if message != "" {
		logger.event("config error project=%q error=%q", cached.project.Path, message)
	}
}

func webhookSecretSnapshots(cfg config.Config, environment []string) (map[string][]byte, string) {
	secrets := map[string][]byte{}
	names := make([]string, 0, len(cfg.Jobs))
	for name := range cfg.Jobs {
		names = append(names, name)
	}
	slices.Sort(names)
	var missing []string
	for _, name := range names {
		webhook := cfg.Jobs[name].Webhook
		if webhook == nil {
			continue
		}
		value, found := "", false
		for _, entry := range environment {
			key, candidate, ok := strings.Cut(entry, "=")
			if ok && key == webhook.SecretEnv {
				value, found = candidate, true
			}
		}
		if !found || value == "" {
			missing = append(missing, fmt.Sprintf("job %q webhook secret environment variable %q is missing or empty", name, webhook.SecretEnv))
			continue
		}
		secrets[name] = []byte(value)
	}
	return secrets, strings.Join(missing, "; ")
}

func syncWebhookProjects(state *store.Store, enabled []store.EnabledProject, tempJobs []store.TemporaryJob, configs, inactive map[int64]*projectConfig, options ServeOptions, now time.Time, syncState *webhookSync) ([]httpapi.WebhookProject, bool, error) {
	records, err := state.ProjectRecords()
	if err != nil {
		return nil, false, fmt.Errorf("read webhook project records: %w", err)
	}
	active := make(map[int64]store.EnabledProject, len(enabled))
	for _, project := range enabled {
		active[project.ID] = project
	}
	seen := make(map[int64]bool)
	for _, record := range records {
		if record.Enabled {
			continue
		}
		seen[record.ID] = true
		projectState := store.EnabledProject{ID: record.ID, Path: record.Path, ConfigFile: record.ConfigFile}
		cached := inactive[record.ID]
		if cached == nil {
			cached = &projectConfig{project: projectState}
			inactive[record.ID] = cached
		}
		selection := configSelection(projectState)
		force := cached.project.Path != record.Path || cached.attemptedSelection != selection || cached.checkedAt.IsZero()
		if !force && now.Sub(cached.checkedAt) < 2*time.Second {
			continue
		}
		cached.project = projectState
		baseStamps, varsPaths, varsStamps, changed := stampProjectConfig(cached, projectState, options.UserConfigDir, force)
		cached.checkedAt = now
		if !changed {
			continue
		}
		cached.baseStamps = baseStamps
		cached.varsPaths = varsPaths
		cached.varsStamps = varsStamps
		cached.attemptedSelection = selection
		project := record.Path
		input := config.Input{CWD: project, UserConfigDir: options.UserConfigDir, StateDirDefault: options.StateDirDefault, Project: &project, Platform: options.Platform}
		if record.ConfigFile.Valid {
			file := record.ConfigFile.String
			input.File = &file
		}
		if loaded, err := config.Load(input); err == nil {
			cached.config = &loaded
			cached.configSelection = selection
			cached.webhookSecrets, _ = webhookSecretSnapshots(loaded, options.Environment)
			cached.generation++
		} else if cached.configSelection != selection {
			cached.config = nil
			cached.webhookSecrets = nil
			cached.generation++
		}
	}
	for id := range inactive {
		if !seen[id] {
			delete(inactive, id)
		}
	}
	fp := webhookFingerprint(records, active, configs, inactive, tempJobs)
	if syncState != nil && syncState.initialized && fp == syncState.fingerprint {
		return nil, false, nil
	}
	projects := make([]httpapi.WebhookProject, 0, len(records))
	for _, record := range records {
		var loaded config.Config
		var projectState store.EnabledProject
		var secrets map[string][]byte
		if record.Enabled {
			var exists bool
			projectState, exists = active[record.ID]
			if !exists {
				continue
			}
			cached := loadedConfig(projectState, configs)
			if cached == nil {
				continue
			}
			loaded = *cached.config
			secrets = cached.webhookSecrets
		} else {
			projectState = store.EnabledProject{ID: record.ID, Path: record.Path, ConfigFile: record.ConfigFile}
			cached := inactive[record.ID]
			if cached == nil || cached.config == nil {
				continue
			}
			loaded = *cached.config
			secrets = cached.webhookSecrets
		}
		// Requests must use the same state store as this scheduler, including overrides.
		loaded.StateDir = options.StateDir
		jobs := make(map[string]httpapi.WebhookJob, len(loaded.Jobs))
		for name, definition := range loaded.Jobs {
			jobs[name] = httpapi.WebhookJob{
				Definition: definition, Secret: secrets[name], Paused: projectState.Paused[name],
				Approved: !definition.Shared || projectState.Approvals[name] == definition.Digest,
			}
		}
		projects = append(projects, httpapi.WebhookProject{ID: record.ID, Config: loaded, Enabled: record.Enabled, Jobs: jobs})
	}
	if syncState != nil {
		syncState.fingerprint = fp
		syncState.initialized = true
	}
	return projects, true, nil
}

func webhookFingerprint(records []store.ProjectRecord, active map[int64]store.EnabledProject, configs, inactive map[int64]*projectConfig, tempJobs []store.TemporaryJob) [sha256.Size]byte {
	h := sha256.New()
	for _, record := range records {
		fmt.Fprintf(h, "p:%d:%q:%t:%t:%q\n", record.ID, record.Path, record.Enabled, record.ConfigFile.Valid, record.ConfigFile.String)
		if record.Enabled {
			projectState, exists := active[record.ID]
			if !exists {
				fmt.Fprintln(h, "missing")
				continue
			}
			cached := loadedConfig(projectState, configs)
			if cached == nil {
				fmt.Fprintln(h, "unloaded")
				continue
			}
			fmt.Fprintf(h, "gen:%d\n", cached.generation)
			if len(projectState.Paused) > 0 {
				names := make([]string, 0, len(projectState.Paused))
				for name, paused := range projectState.Paused {
					if paused {
						names = append(names, name)
					}
				}
				slices.Sort(names)
				for _, name := range names {
					fmt.Fprintf(h, "pause:%q\n", name)
				}
			}
			if len(projectState.Approvals) > 0 {
				names := make([]string, 0, len(projectState.Approvals))
				for name := range projectState.Approvals {
					names = append(names, name)
				}
				slices.Sort(names)
				for _, name := range names {
					fmt.Fprintf(h, "app:%q=%q\n", name, projectState.Approvals[name])
				}
			}
			for _, value := range tempJobs {
				if value.ProjectID == record.ID {
					ended := ""
					if value.EndedAt != nil {
						ended = store.FormatTime(*value.EndedAt)
					}
					fmt.Fprintf(h, "tmp:%q=%q:%s:%s\n", value.Name, value.Digest, store.FormatTime(value.Until), ended)
				}
			}
		} else {
			cached := inactive[record.ID]
			if cached == nil || cached.config == nil {
				fmt.Fprintln(h, "inactive-unloaded")
				continue
			}
			fmt.Fprintf(h, "inactive-gen:%d\n", cached.generation)
		}
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

func configSelection(project store.EnabledProject) string {
	if project.ConfigFile.Valid {
		return "explicit:" + project.ConfigFile.String
	}
	return "automatic"
}

func baseConfigPaths(project store.EnabledProject, userConfigDir string) ([]string, config.Input) {
	var paths []string
	input := config.Input{CWD: project.Path, UserConfigDir: userConfigDir, Project: &project.Path}
	if config.IsUserProject(project.Path, userConfigDir) {
		paths = append(paths, filepath.Join(project.Path, "config.yaml"))
	} else if project.ConfigFile.Valid {
		// Loading validates the user config even when an explicit file supplies jobs.
		input.File = &project.ConfigFile.String
		paths = append(paths, project.Path, project.ConfigFile.String, filepath.Join(userConfigDir, "noon", "config.yaml"))
	} else {
		paths = append(paths,
			project.Path,
			filepath.Join(userConfigDir, "noon", "config.yaml"),
			filepath.Join(project.Path, "noon.yaml"),
		)
		// A broken .git fails the reload itself, so it needs no stamp here.
		// The directory stamp catches added and removed fragments.
		if dir, fragments, err := config.FragmentPaths(project.Path); err == nil && dir != "" {
			paths = append(append(paths, dir), fragments...)
		}
		if local, err := config.LocalPath(project.Path); err == nil && local != "" {
			paths = append(paths, local)
		}
	}
	return paths, input
}

// stampProjectConfig stats base config files without YAML parsing and only
// re-parses config documents to discover vars_file paths when the base files
// or config selection changed. Cached vars_file paths are still statted on
// every poll so edits to a vars_file trigger an immediate reload.
func stampProjectConfig(cached *projectConfig, project store.EnabledProject, userConfigDir string, force bool) ([]fileStamp, []string, []fileStamp, bool) {
	basePaths, input := baseConfigPaths(project, userConfigDir)
	baseStamps := statPaths(basePaths)
	baseChanged := force || cached.baseStamps == nil || !sameStamps(cached.baseStamps, baseStamps) || cached.attemptedSelection != configSelection(project) || cached.project.Path != project.Path
	if baseChanged {
		varsPaths := varsFilePathsFunc(input)
		varsStamps := statPaths(varsPaths)
		return baseStamps, varsPaths, varsStamps, true
	}
	varsStamps := statPaths(cached.varsPaths)
	return baseStamps, cached.varsPaths, varsStamps, !sameStamps(cached.varsStamps, varsStamps)
}

func statPaths(paths []string) []fileStamp {
	stamps := make([]fileStamp, 0, len(paths))
	for _, path := range paths {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			// A dangling symlink is invalid config, unlike an absent optional
			// file. Stamp the link so removing it triggers recovery.
			info, err = os.Lstat(path)
		}
		stamp := fileStamp{path: path, info: info}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			stamp.errText = err.Error()
		}
		stamps = append(stamps, stamp)
	}
	return stamps
}

func sameStamps(a, b []fileStamp) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].path != b[i].path || a[i].errText != b[i].errText || (a[i].info == nil) != (b[i].info == nil) {
			return false
		}
		if a[i].info != nil && (a[i].info.Size() != b[i].info.Size() || a[i].info.Mode() != b[i].info.Mode() || !a[i].info.ModTime().Equal(b[i].info.ModTime()) || !os.SameFile(a[i].info, b[i].info)) {
			return false
		}
	}
	return true
}

// loadedConfig returns the project's validated snapshot for its current selection.
func loadedConfig(project store.EnabledProject, configs map[int64]*projectConfig) *projectConfig {
	cached := configs[project.ID]
	if cached == nil || cached.config == nil || cached.configSelection != configSelection(project) {
		return nil
	}
	return cached
}

// withoutUnloaded hides enabled projects that have no valid configuration yet
// from the planners, so a transient config error neither resets their schedule
// watermarks nor cancels their queued runs. Active temporary identities created
// after config capture also wait for the next reload. Running runs count toward caps.
func withoutUnloaded(snapshot store.SchedulerSnapshot, configs map[int64]*projectConfig, now time.Time) store.SchedulerSnapshot {
	unloaded := map[int64]bool{}
	for _, project := range snapshot.Projects {
		if loadedConfig(project, configs) == nil {
			unloaded[project.ID] = true
		}
	}
	deferred := map[JobKey]bool{}
	for _, project := range snapshot.Projects {
		for _, value := range snapshot.TemporaryJobs {
			if value.ProjectID == project.ID && !value.IsEnded(now) && !temporaryJobLoaded(value, configs) {
				deferred[JobKey{Project: value.ProjectID, Job: value.Name}] = true
			}
		}
	}
	if len(unloaded) == 0 && len(deferred) == 0 {
		return snapshot
	}
	filtered := store.SchedulerSnapshot{Projects: snapshot.Projects, TemporaryJobs: snapshot.TemporaryJobs}
	for _, state := range snapshot.States {
		if !unloaded[state.ProjectID] && !deferred[JobKey{Project: state.ProjectID, Job: state.Job}] {
			filtered.States = append(filtered.States, state)
		}
	}
	for _, value := range snapshot.Temporary {
		if !unloaded[value.ProjectID] {
			filtered.Temporary = append(filtered.Temporary, value)
		}
	}
	for _, run := range snapshot.Runs {
		if run.Status == "running" || (!unloaded[run.ProjectID] && !deferred[JobKey{Project: run.ProjectID, Job: run.Job}]) {
			filtered.Runs = append(filtered.Runs, run)
		}
	}
	return filtered
}

func temporaryJobLoaded(value store.TemporaryJob, configs map[int64]*projectConfig) bool {
	cached := configs[value.ProjectID]
	if cached == nil || cached.config == nil {
		return false
	}
	job := cached.config.Jobs[value.Name]
	return job.Temporary != nil && value.Digest == job.Temporary.DefinitionDigest && value.CreatedAt.Equal(job.Temporary.CreatedAt)
}

func makeJobInputs(snapshot store.SchedulerSnapshot, configs map[int64]*projectConfig) ([]JobInput, error) {
	jobs := make([]JobInput, 0)
	for _, project := range snapshot.Projects {
		cached := loadedConfig(project, configs)
		if cached == nil {
			continue
		}
		location, err := time.LoadLocation(cached.config.Timezone)
		if err != nil {
			return nil, fmt.Errorf("load timezone %q for %q: %w", cached.config.Timezone, project.Path, err)
		}
		for name, job := range cached.config.Jobs {
			// A newer temporary identity must not inherit a stale config job's
			// schedule or execute its action while it waits for reload.
			for _, value := range snapshot.TemporaryJobs {
				if value.ProjectID == project.ID && value.Name == name && !temporaryJobLoaded(value, configs) {
					job.Enabled = false
				}
			}
			isOnce := false
			if job.Temporary != nil {
				found := false
				for _, value := range snapshot.TemporaryJobs {
					if value.ProjectID == project.ID && value.Name == name && value.Digest == job.Temporary.DefinitionDigest && value.CreatedAt.Equal(job.Temporary.CreatedAt) {
						isOnce = value.IsOnce()
						if value.IsOnce() {
							if value.EndedAt != nil {
								end := *value.EndedAt
								job.Until = &end
							} else {
								job.Until = nil
							}
						} else {
							end := value.End()
							job.Until = &end
						}
						job.Temporary = nil
						found = true
						break
					}
				}
				if !found {
					job.Enabled = false
				}
			}
			eligible := job.Enabled && job.MatchesPlatform(cached.config.Platform) && (!job.Shared || project.Approvals[name] == job.Digest)
			active := eligible && !project.Paused[name]
			holdQueued := isOnce && eligible && project.Paused[name]
			jobs = append(jobs, JobInput{Key: JobKey{Project: project.ID, Job: name}, Schedule: job.Schedule, ProjectPath: project.Path, Splay: job.Splay, Jitter: job.Jitter, Until: job.EndTime(), Location: location, Active: active, HoldQueued: holdQueued, Missed: job.Missed, Overlap: job.Overlap, Parallel: job.Parallel, Resumed: project.Resumed[name]})
		}
	}
	return jobs, nil
}

// planTemporary feeds each durable phase through the same planner as config
// schedules, including the config plan's new queues in overlap suppression.
func planTemporary(now time.Time, snapshot store.SchedulerSnapshot, configs map[int64]*projectConfig, jobs []JobInput, plan *store.SchedulerPlan) error {
	byKey := make(map[JobKey]JobInput, len(jobs))
	for _, job := range jobs {
		byKey[job.Key] = job
	}
	runs, err := plannerRuns(snapshot.Runs)
	if err != nil {
		return err
	}
	for _, run := range plan.Create {
		runs = append(runs, Run{Key: JobKey{Project: run.ProjectID, Job: run.Job}, Status: run.Status, DueAt: run.DueAt})
	}
	for _, value := range snapshot.Temporary {
		key := JobKey{Project: value.ProjectID, Job: value.Job}
		job, ok := byKey[key]
		valid := ok && job.Active && now.Before(value.Until) && (job.Until == nil || now.Before(*job.Until))
		if valid {
			valid = configs[value.ProjectID].config.Jobs[value.Job].Digest == value.Digest
		}
		if !valid {
			plan.TemporaryRemove = append(plan.TemporaryRemove, store.JobStateKey{ProjectID: value.ProjectID, Job: value.Job})
			continue
		}
		parsed, err := schedule.Parse(value.Schedule)
		if err != nil {
			return err
		}
		job.Schedule, job.Splay, job.Jitter = &parsed, 0, 0
		if job.Until == nil || value.Until.Before(*job.Until) {
			job.Until = &value.Until
		}
		state := JobState{Key: key, ScheduleKey: schedule.StateKey(parsed.String(), job.Location.String(), job.ProjectPath, job.Key.Job, 0, 0), NextAt: value.NextAt}
		upsert, _, create := Due(now, []JobInput{job}, []JobState{state}, runs)
		for _, state := range upsert {
			value.NextAt = state.NextAt
			plan.TemporaryUpsert = append(plan.TemporaryUpsert, value)
		}
		for _, run := range create {
			plan.Create = append(plan.Create, store.ScheduledRunInput{ProjectID: key.Project, Job: key.Job, Status: run.Status, Trigger: run.Trigger, Digest: value.Digest, ScheduledAt: run.ScheduledAt, DueAt: run.DueAt, RequestedBy: value.RequestedBy, EventData: value.Data, EventSource: value.EventSource})
			runs = append(runs, Run{Key: key, Status: run.Status, DueAt: run.DueAt})
		}
	}
	return nil
}

func plannerStates(states []store.PersistedJobState) ([]JobState, error) {
	result := make([]JobState, 0, len(states))
	for _, state := range states {
		next, err := time.Parse(store.TimestampLayout, state.NextAt)
		if err != nil {
			return nil, fmt.Errorf("parse next time for project %d job %q: %w", state.ProjectID, state.Job, err)
		}
		result = append(result, JobState{Key: JobKey{Project: state.ProjectID, Job: state.Job}, ScheduleKey: state.ScheduleKey, NextAt: next})
	}
	return result, nil
}

func plannerRuns(runs []store.ScheduledRun) ([]Run, error) {
	result := make([]Run, 0, len(runs))
	for _, stored := range runs {
		var due time.Time
		if stored.DueAt.Valid {
			parsed, err := time.Parse(store.TimestampLayout, stored.DueAt.String)
			if err != nil {
				return nil, fmt.Errorf("parse due time for run %d: %w", stored.ID, err)
			}
			due = parsed
		}
		var expiresAt time.Time
		neverExpires := false
		if stored.ExpiresAt.Valid {
			if stored.ExpiresAt.String == store.RunExpiresNever {
				neverExpires = true
			} else {
				parsed, err := time.Parse(store.TimestampLayout, stored.ExpiresAt.String)
				if err != nil {
					return nil, fmt.Errorf("parse expiry time for run %d: %w", stored.ID, err)
				}
				expiresAt = parsed
			}
		}
		result = append(result, Run{ID: stored.ID, Key: JobKey{Project: stored.ProjectID, Job: stored.Job}, Status: stored.Status, DueAt: due, ExpiresAt: expiresAt, NeverExpires: neverExpires})
	}
	return result, nil
}

func isFatalTickError(err error) bool {
	if errors.Is(err, store.ErrOwnershipLost) {
		return true
	}
	var newer *store.StateTooNewError
	return errors.As(err, &newer)
}

func executeScheduledRun(ctx, shutdownCtx context.Context, state *store.Store, run store.Run, project string, job config.Job, options ServeOptions, forceKill <-chan struct{}, control *runControl, logger *schedulerLogger, completed chan<- int64) {
	defer func() { completed <- run.ID }()
	hookOptions := app.HookOptions{KillGrace: options.KillGrace, ForceKill: forceKill}
	fail := func(err error, runLog *store.RunLog) {
		code := 125
		outcome := store.Outcome{Status: "failed", FinishedAt: time.Now(), ExitCode: &code, Error: err.Error()}
		if runLog != nil {
			outcome.LogBytes, outcome.LogTruncated, _ = runLog.Close()
			outcome.LogPath = runLog.Path()
		}
		_, finishErr := app.FinishRunWithHookContext(shutdownCtx, state, run, project, job, app.JobEnvironment(project, job, options.Environment), options.PublicURL, outcome, hookOptions)
		if finishErr != nil {
			logger.event("run finish error project=%q job=%q run=%d error=%q", project, run.Job, run.ID, finishErr.Error())
			return
		}
		logger.event("run finished project=%q job=%q run=%d status=failed error=%q", project, run.Job, run.ID, err.Error())
	}
	log, err := state.RunLog(run.ProjectID, run.ID)
	if err != nil {
		fail(err, nil)
		return
	}
	if err := state.SetRunLog(run.ID, log.Path()); err != nil {
		fail(err, log)
		return
	}
	lastSuccess, hasSuccess, err := state.LastSuccess(run.ProjectID, run.Job)
	if err != nil {
		fail(err, log)
		return
	}
	spec, err := app.RunSpecForExecution(project, job, options.Environment, run.AgentSessionID.String)
	if err != nil {
		fail(err, log)
		return
	}
	resultPath, err := state.PrepareResultPath(run.ID)
	if err != nil {
		fail(err, log)
		return
	}
	spec.Env = app.SetEnv(spec.Env, "NOON_RESULT_FILE", resultPath)
	if run.InputsJSON.Valid || len(job.Inputs) > 0 {
		runInputs, err := app.ParseInputsJSON(run.InputsJSON.String)
		if err != nil {
			fail(err, log)
			return
		}
		validatedInputs, err := app.ValidateJobInputs(job, runInputs)
		if err != nil {
			fail(err, log)
			return
		}
		spec.Env = app.ApplyInputEnv(spec.Env, validatedInputs)
	}
	spec.Env = app.SetEnv(spec.Env, "NOON_RUN_ID", strconv.FormatInt(run.ID, 10))
	spec.Env = app.SetEnv(spec.Env, "NOON_DEPTH", strconv.Itoa(run.Depth+1))
	if eventPath, ok := state.EventFilePath(run); ok {
		spec.Env = app.SetEnv(spec.Env, "NOON_EVENT_FILE", eventPath)
	}
	spec.Env = app.SetEnv(spec.Env, "NOON_TRIGGER", run.Trigger)
	scheduledAt := ""
	if run.ScheduledAt.Valid {
		if parsed, err := time.Parse(store.TimestampLayout, run.ScheduledAt.String); err == nil {
			scheduledAt = parsed.UTC().Format(time.RFC3339)
		}
	}
	spec.Env = app.SetEnv(spec.Env, "NOON_SCHEDULED_AT", scheduledAt)
	lastSuccessAt := ""
	if hasSuccess {
		if parsed, err := time.Parse(store.TimestampLayout, lastSuccess); err == nil {
			lastSuccessAt = parsed.UTC().Format(time.RFC3339Nano)
		}
	}
	spec.Env = app.SetEnv(spec.Env, "NOON_LAST_SUCCESS_AT", lastSuccessAt)
	spec.Log = log
	spec.KillGrace = options.KillGrace
	spec.ForceKill = forceKill
	spec.OnStart = func(_ int, pgid int, leaderStart string) error {
		return state.SetProcessIdentity(run.ID, pgid, leaderStart)
	}
	result := runner.Run(ctx, spec)
	cancelRequested, cancelCheckErr := state.CancellationRequested(run.ID)
	if cancelRequested {
		result.Cancelled = true
		result.ExitCode = 130
	}
	status := "succeeded"
	switch {
	case result.TimedOut:
		status = "timed_out"
	case result.Cancelled:
		status = control.stopStatus()
		if status == "" {
			status = "cancelled"
		}
	case job.NoopExitCode != 0 && result.StartError == nil && result.ExitCode == job.NoopExitCode:
		status = "noop"
	case result.ExitCode != 0:
		status = "failed"
	}
	logBytes, truncated, logErr := log.Close()
	errorMessage := ""
	if result.StartError != nil {
		errorMessage = result.StartError.Error()
	}
	if cancelCheckErr != nil {
		status = "failed"
		result.ExitCode = 125
		errorMessage = "check cancellation request: " + cancelCheckErr.Error()
	}
	if logErr != nil {
		if errorMessage != "" {
			errorMessage += "; "
		}
		errorMessage += "log write failed: " + logErr.Error()
	}
	resPath, resStatus, resErr := state.FinalizeResult(run.ID)
	hookResult, finishErr := app.FinishRunWithHookContext(shutdownCtx, state, run, project, job, spec.Env, options.PublicURL, store.Outcome{Status: status, FinishedAt: result.FinishedAt, ExitCode: &result.ExitCode, Signal: result.Signal, Error: errorMessage, LogPath: log.Path(), LogBytes: logBytes, LogTruncated: truncated, ResultPath: resPath, ResultStatus: resStatus, ResultError: resErr}, hookOptions)
	if finishErr != nil {
		logger.event("run finish error project=%q job=%q run=%d error=%q", project, run.Job, run.ID, finishErr.Error())
		return
	}
	if hookResult != nil {
		logger.event("run finished project=%q job=%q run=%d status=%s hook=%s", project, run.Job, run.ID, status, hookResult.Status)
	} else {
		logger.event("run finished project=%q job=%q run=%d status=%s", project, run.Job, run.ID, status)
	}
}

func drainFinished(completed <-chan int64, running map[int64]*runControl) {
	for {
		select {
		case id := <-completed:
			delete(running, id)
		default:
			return
		}
	}
}

func dispatchPendingHooks(ctx context.Context, state *store.Store, snapshot store.SchedulerSnapshot, configs map[int64]*projectConfig, options ServeOptions, pid int, identity string, forceKill <-chan struct{}, logger *schedulerLogger, wg *sync.WaitGroup) error {
	pending, err := state.PendingIncompleteHooks()
	if err != nil || len(pending) == 0 {
		return err
	}
	projects := make(map[int64]store.EnabledProject, len(snapshot.Projects))
	for _, project := range snapshot.Projects {
		projects[project.ID] = project
	}
	hookOptions := app.HookOptions{KillGrace: options.KillGrace, ForceKill: forceKill}
	for _, run := range pending {
		project, enabled := projects[run.ProjectID]
		if !enabled {
			if err := state.ClearPendingHook(run.ID, run.ProjectID, run.Job); err != nil {
				logger.event("clear pending hook error run=%d error=%q", run.ID, err.Error())
			}
			continue
		}
		cached := loadedConfig(project, configs)
		if cached == nil {
			continue
		}
		job, ok := cached.config.Jobs[run.Job]
		if !ok || (job.Shared && project.Approvals[run.Job] != job.Digest) || !app.HasIncompleteHook(job) {
			if err := state.ClearPendingHook(run.ID, run.ProjectID, run.Job); err != nil {
				logger.event("clear pending hook error run=%d error=%q", run.ID, err.Error())
			}
			continue
		}
		claimed, err := state.ClaimPendingHook(run.ID, pid, identity)
		if err != nil {
			logger.event("claim pending hook error project=%q job=%q run=%d error=%q", project.Path, run.Job, run.ID, err.Error())
			continue
		}
		if !claimed {
			continue
		}
		wg.Add(1)
		go func(run store.Run, projectPath string, job config.Job) {
			defer wg.Done()
			hookResult, hookErr := app.ExecutePendingIncompleteHook(ctx, state, run, projectPath, job, options.Environment, options.PublicURL, hookOptions)
			if hookErr != nil {
				logger.event("incomplete hook error project=%q job=%q run=%d error=%q", projectPath, run.Job, run.ID, hookErr.Error())
				return
			}
			if hookResult != nil {
				logger.event("incomplete hook finished project=%q job=%q run=%d status=%s hook=%s", projectPath, run.Job, run.ID, run.Status, hookResult.Status)
			}
		}(run, project.Path, job)
	}
	return nil
}
