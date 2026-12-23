// Package daemon owns live sessions and their terminal attachments.
package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alexghr/pact/internal/chief"
	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/session"
	"github.com/alexghr/pact/internal/state"
)

type request struct {
	Options *session.Options `json:"options,omitempty"`
	// Older daemons ignore profileOptions and reject the request as an
	// unknown session instead of provisioning an ordinary session.
	ProfileOptions *session.Options    `json:"profileOptions,omitempty"`
	Staff          string              `json:"staff,omitempty"`
	Chief          bool                `json:"chief,omitempty"`
	Setup          harness.Name        `json:"setup,omitempty"`
	SessionID      int64               `json:"sessionId,omitempty"`
	ResumeID       *int64              `json:"resumeId,omitempty"`
	ConfigPath     string              `json:"configPath,omitempty"`
	Detach         bool                `json:"detach,omitempty"`
	Data           []byte              `json:"data,omitempty"`
	Size           docker.TerminalSize `json:"size"`
}

type response struct {
	SessionID int64  `json:"sessionId,omitempty"`
	Data      []byte `json:"data,omitempty"`
	Done      bool   `json:"done,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Serve owns all live sessions until cancellation.
func Serve(ctx context.Context, cfg config.HostConfig, logger *slog.Logger) error {
	logger = defaultLogger(logger)
	daemonLog := logger.With("component", "daemon")
	sessionLog := logger.With("component", "session")
	setupLog := logger.With("component", "setup")
	inboxLog := logger.With("component", "inbox")
	recoveryLog := logger.With("component", "recovery")

	socket, err := socketPath(true)
	if err != nil {
		return err
	}
	listener, err := listenDaemon(socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(socket, 0600); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	store, err := state.Open(ctx, cfg.DatabasePath)
	if err != nil {
		return err
	}
	defer store.Close()

	lock, err := lockCatalogue(store.Path())
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := session.RecoverExecutions(ctx, store, recoveryLog); err != nil {
		return fmt.Errorf("reconcile executions: %w", err)
	}
	if err := store.RecoverInbox(ctx); err != nil {
		return fmt.Errorf("reconcile inbox items: %w", err)
	}

	var workers sync.WaitGroup
	defer daemonLog.Info("daemon stopped")
	defer workers.Wait()
	defer cancel()
	var mu sync.Mutex
	sessions := make(map[int64]*liveSession)
	scheduler := inboxScheduler{
		startupCfg: cfg,
		store:      store,
		logger:     inboxLog,
		sessionLog: sessionLog,
		mu:         &mu,
		sessions:   sessions,
		workers:    &workers,
		wakeChief:  make(chan struct{}, 1),
		wakeStaff:  make(chan struct{}, 1),
	}
	workers.Go(func() { scheduler.runSchedules(ctx) })
	workers.Go(func() { scheduler.runChief(ctx) })
	workers.Go(func() { scheduler.runStaff(ctx) })
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	daemonLog.Info("daemon listening", "socket", socket, "database", store.Path(), "workspace_root", cfg.WorkspaceRoot)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				daemonLog.Info("daemon stopping")
				return nil
			}
			daemonLog.Error("daemon accept failed", "err", err)
			return err
		}
		workers.Go(func() {
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			defer stop()
			decoder, encoder := json.NewDecoder(conn), json.NewEncoder(conn)
			var req request
			if err := decoder.Decode(&req); err != nil {
				if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && ctx.Err() == nil {
					daemonLog.Debug("failed to decode client request", "err", err)
				}
				return
			}
			hasProfile := req.Staff != "" || req.Chief
			if req.ProfileOptions != nil {
				if !hasProfile || req.Options != nil || req.Setup != "" || req.ResumeID != nil || req.SessionID != 0 {
					_ = encoder.Encode(response{Error: "invalid profile start request"})
					return
				}
				req.Options = req.ProfileOptions
			} else if hasProfile {
				_ = encoder.Encode(response{Error: "staff and chief require a profile start request"})
				return
			}
			if req.Setup != "" {
				serveSetup(ctx, cfg, setupLog, &workers, decoder, encoder, req)
				return
			}
			if req.ResumeID != nil && req.Options != nil {
				_ = encoder.Encode(response{Error: "cannot start and resume a session together"})
				return
			}
			configPath := req.ConfigPath
			if req.Options != nil {
				configPath = req.Options.ConfigPath
			}
			var requested config.HostConfig
			if req.Options != nil || req.ResumeID != nil {
				var err error
				requested, err = validateSessionConfig(cfg, configPath)
				if err != nil {
					daemonLog.Debug("client config validation failed", "err", err)
					_ = encoder.Encode(response{Error: err.Error()})
					return
				}
			}
			// Serialize provisioning; the actual executions run independently.
			mu.Lock()
			id, current, err := scheduler.provision(ctx, requested, req)
			mu.Unlock()
			req.SessionID = id
			if err == nil && current != nil {
				current.mu.Lock()
				select {
				case <-current.done:
					current = nil
				default:
					err = current.openError()
				}
				current.mu.Unlock()
			}
			if err == nil && current == nil {
				err = closedSessionError(ctx, store, req.SessionID)
			}
			if err != nil {
				daemonLog.Debug("client request failed", "session_id", req.SessionID, "err", err)
				_ = encoder.Encode(response{Error: err.Error()})
				return
			}
			if err := encoder.Encode(response{SessionID: req.SessionID}); err != nil || req.Detach {
				return
			}
			if err := current.attach(ctx, decoder, encoder, req.Size); err != nil {
				_ = encoder.Encode(response{Error: err.Error()})
			}
		})
	}
}

// Called under the registry lock: a retry observes the committed identity even
// if the first connection disappeared during allocation or after launch.
func (s *inboxScheduler) provision(ctx context.Context, requested config.HostConfig, req request) (int64, *liveSession, error) {
	var run *session.Session
	var handler *chief.Handler
	var err error
	switch {
	case req.Options != nil:
		options, prepareErr := s.prepareStart(ctx, requested, req)
		if prepareErr != nil {
			return 0, nil, prepareErr
		}
		handler, _ = options.ExtraMCP[chief.MCPServerName].(*chief.Handler)
		run, err = newSessionRun(ctx, s.store, s.startupCfg.WorkspaceRoot, options)
	case req.ResumeID != nil:
		saved, current, lookupErr := resumeTarget(ctx, s.store, s.sessions, *req.ResumeID)
		if lookupErr != nil || current != nil {
			return saved.ID, current, lookupErr
		}
		profiles, cfgErr := s.profileConfig(requested)
		if cfgErr != nil {
			return 0, nil, cfgErr
		}
		if busyErr := checkProfileWorkspaceFree(ctx, s.store, profiles, s.sessions, saved.Workspace); busyErr != nil {
			return 0, nil, busyErr
		}
		run, err = restoreSessionRun(ctx, s.store, saved.ID, session.RestoreOptions{
			ConfigPath:  req.ConfigPath,
			Profile:     profileForWorkspace(profiles, saved.Workspace),
			Permissions: workspacePermissions(profiles, saved.Workspace),
		})
	default:
		id := req.SessionID
		if id == 0 {
			// Attach defaults to the session resume would select.
			last, lastErr := s.store.LastSession(ctx)
			if errors.Is(lastErr, sql.ErrNoRows) {
				return 0, nil, errors.New("no sessions to attach")
			}
			if lastErr != nil {
				return 0, nil, lastErr
			}
			id = last.ID
		}

		current := s.sessions[id]
		if current != nil {
			select {
			case <-current.done:
				current = nil
			default:
			}
		}
		return id, current, nil
	}
	if err != nil {
		return 0, nil, err
	}
	run.DaemonClaudeDir = s.startupCfg.ClaudeDir
	current := newLiveSession()
	current.id = run.Record.ID
	current.workspace = run.Record.Workspace
	current.onDone = func() {
		if handler != nil {
			handler.Close()
		}
		signalWake(s.wakeStaff)
		signalWake(s.wakeChief)
	}
	current.logger = sessionLogger(s.sessionLog, run.Record, 0, "")
	s.sessions[current.id] = current
	s.workers.Go(func() { startLiveSession(current, ctx, run, req.Size) })
	return current.id, current, nil
}

func (s *inboxScheduler) prepareStart(ctx context.Context, requested config.HostConfig, req request) (session.Options, error) {
	options := *req.Options
	useProfile := req.Staff != "" || req.Chief
	if (req.Staff != "" && req.Chief) || (useProfile && options.Workspace != "") {
		return session.Options{}, errors.New("--workspace, --staff, and --chief are mutually exclusive")
	}
	if !useProfile && options.Backend == "" {
		options.Backend = requested.DefaultHarness
	}
	if !useProfile && options.Workspace == "" {
		return options, nil
	}

	profiles, err := s.profileConfig(requested)
	if err != nil {
		return session.Options{}, err
	}
	if useProfile {
		if err := applyStartProfile(&options, profiles, req); err != nil {
			return session.Options{}, err
		}
	}
	workspace, err := config.CanonicalPath(options.Workspace)
	if err != nil {
		return session.Options{}, err
	}
	if err := checkProfileWorkspaceFree(ctx, s.store, profiles, s.sessions, workspace); err != nil {
		return session.Options{}, err
	}
	options.Profile = profileForWorkspace(profiles, workspace)
	options.Permissions = workspacePermissions(profiles, workspace)
	if useProfile {
		if err := os.MkdirAll(options.Workspace, 0o700); err != nil {
			return session.Options{}, fmt.Errorf("create profile workspace: %w", err)
		}
	}
	if req.Chief {
		handler := chief.NewHandler(s.chiefActions(ctx, profiles, state.InboxItem{}))
		options.ExtraMCP = map[string]http.Handler{chief.MCPServerName: handler}
	}
	return options, nil
}

func applyStartProfile(options *session.Options, cfg config.HostConfig, req request) error {
	target := req.Staff
	if req.Chief {
		if cfg.Chief == nil {
			return errors.New("--chief requires a configured chief profile")
		}
		target = state.InboxTargetChief
		options.Workspace = chiefWorkspacePath(cfg)
		options.Title = "Chief session"
		options.SystemPrompt = chief.InteractiveSystemPrompt(cfg.Chief.Prompt)
	} else {
		if err := config.ValidateStaffName(target); err != nil {
			return err
		}
		member, ok := cfg.Staff[target]
		if !ok {
			names := strings.Join(slices.Sorted(maps.Keys(cfg.Staff)), ", ")
			if names == "" {
				names = "(none)"
			}
			return fmt.Errorf("unknown staff %q (configured staff: %s)", target, names)
		}
		options.Workspace = staffWorkspacePath(cfg, target, member)
		options.Title = fmt.Sprintf("Staff %s session", target)
		options.SystemPrompt = strings.TrimSpace(member.Prompt)
	}
	var err error
	options.Backend, options.Model, options.Effort, err = cfg.ResolveTargetSettings(target, options.Backend, options.Model, options.Effort)
	return err
}

// Profiles and inbox routing come from the daemon's configuration, even when
// a client selects different per-session settings with --config.
func (s *inboxScheduler) profileConfig(requested config.HostConfig) (config.HostConfig, error) {
	if s.startupCfg.Path != "" && requested.Path == s.startupCfg.Path {
		return requested, nil
	}
	return loadInboxConfig(s.startupCfg)
}

func (s *inboxScheduler) launchInboxSession(runCtx context.Context, opts session.Options, target string) (*liveSession, error) {
	if err := runCtx.Err(); err != nil {
		return nil, err
	}
	if opts.Workspace != "" {
		if err := os.MkdirAll(opts.Workspace, 0o700); err != nil {
			return nil, fmt.Errorf("create inbox workspace: %w", err)
		}
	}
	s.mu.Lock()
	if err := runCtx.Err(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	run, err := newSessionRun(runCtx, s.store, s.startupCfg.WorkspaceRoot, opts)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	run.DaemonClaudeDir = s.startupCfg.ClaudeDir
	current := newLiveSession()
	current.id = run.Record.ID
	current.workspace = run.Record.Workspace
	current.idleTimeout = automatedIdleTimeout
	current.logger = sessionLogger(s.sessionLog, run.Record, opts.InboxItemID, target)
	s.sessions[current.id] = current
	s.mu.Unlock()

	s.workers.Go(func() { startLiveSession(current, runCtx, run, docker.TerminalSize{Rows: 24, Cols: 80}) })
	return current, nil
}

func sessionLogger(base *slog.Logger, rec state.Session, inboxID int64, target string) *slog.Logger {
	attrs := []any{
		"session_id", rec.ID,
		"execution_id", rec.ExecutionID,
		"backend", rec.Backend,
	}
	if inboxID > 0 {
		attrs = append(attrs, "inbox_id", inboxID)
	}
	if target != "" {
		attrs = append(attrs, "target", target)
		if target != state.InboxTargetChief && target != state.InboxTargetHuman {
			attrs = append(attrs, "staff", target)
		}
	}
	if base == nil {
		base = defaultLogger(nil).With("component", "session")
	}
	return base.With(attrs...)
}

func chiefWorkspacePath(cfg config.HostConfig) string {
	if cfg.Chief.Workspace != "" {
		return cfg.Chief.Workspace
	}
	return filepath.Join(cfg.WorkspaceRoot, "chief")
}

func staffWorkspacePath(cfg config.HostConfig, name string, profile config.Staff) string {
	if profile.Workspace != "" {
		return profile.Workspace
	}
	return filepath.Join(cfg.WorkspaceRoot, "staff", name)
}

func activeWorkspaceSession(sessions map[int64]*liveSession, canonicalWorkspace string) int64 {
	if canonicalWorkspace == "" {
		return 0
	}
	for id, s := range sessions {
		if s.workspace != canonicalWorkspace {
			continue
		}
		select {
		case <-s.done:
		default:
			return id
		}
	}
	return 0
}

func staffForWorkspace(cfg config.HostConfig, canonicalWorkspace string) (string, bool) {
	if canonicalWorkspace == "" || len(cfg.Staff) == 0 {
		return "", false
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Staff)) {
		canonical, err := config.CanonicalPath(staffWorkspacePath(cfg, name, cfg.Staff[name]))
		if err == nil && canonical == canonicalWorkspace {
			return name, true
		}
	}
	return "", false
}

func profileForWorkspace(cfg config.HostConfig, canonicalWorkspace string) string {
	if cfg.Chief != nil {
		workspace, err := config.CanonicalPath(chiefWorkspacePath(cfg))
		if err == nil && workspace == canonicalWorkspace {
			return state.InboxTargetChief
		}
	}
	name, _ := staffForWorkspace(cfg, canonicalWorkspace)
	return name
}

func workspacePermissions(cfg config.HostConfig, canonicalWorkspace string) *harness.Permissions {
	switch target := profileForWorkspace(cfg, canonicalWorkspace); target {
	case "":
		return nil
	case state.InboxTargetChief:
		return new(cfg.ChiefPermissions())
	default:
		return new(cfg.StaffPermissions(cfg.Staff[target]))
	}
}

// Requires the daemon registry lock. Prevents starting or restoring another
// session on a profile workspace while it is reserved or active.
func checkProfileWorkspaceFree(ctx context.Context, store *state.Store, cfg config.HostConfig, sessions map[int64]*liveSession, canonicalWorkspace string) error {
	target := profileForWorkspace(cfg, canonicalWorkspace)
	if target == "" {
		return nil
	}
	profile := "chief"
	if target != state.InboxTargetChief {
		profile = fmt.Sprintf("staff %q", target)
	}
	if activeID := activeWorkspaceSession(sessions, canonicalWorkspace); activeID != 0 {
		return fmt.Errorf("%s workspace is busy with active session %d; attach with pact attach %d or wait for it to stop", profile, activeID, activeID)
	}
	running, err := store.HasRunningInbox(ctx, target)
	if err != nil {
		return err
	}
	if running {
		return fmt.Errorf("%s has a running inbox item; wait for it to finish before starting another session on this workspace", profile)
	}
	unconfirmedID, err := store.UnconfirmedWorkspaceSession(ctx, canonicalWorkspace)
	if err != nil {
		return err
	}
	if unconfirmedID != 0 {
		return fmt.Errorf("%s workspace is blocked: %w", profile, unconfirmedSession(ctx, store, unconfirmedID))
	}
	return nil
}

func serveSetup(ctx context.Context, cfg config.HostConfig, logger *slog.Logger, workers *sync.WaitGroup, decoder *json.Decoder, encoder *json.Encoder, req request) {
	if req.Options != nil || req.ResumeID != nil || req.SessionID != 0 || req.Detach {
		_ = encoder.Encode(response{Error: "setup must be an interactive standalone request"})
		return
	}
	if err := req.Setup.ValidateSetup(); err != nil {
		_ = encoder.Encode(response{Error: err.Error()})
		return
	}
	requested, err := validateSessionConfig(cfg, req.ConfigPath)
	if err != nil {
		_ = encoder.Encode(response{Error: err.Error()})
		return
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	setupRun, err := session.NewSetup(runCtx, requested, req.Setup)
	if err != nil {
		_ = encoder.Encode(response{Error: err.Error()})
		return
	}

	current := newLiveSession()
	current.ephemeral = true
	current.logger = defaultLogger(logger).With("backend", setupRun.Backend)
	workers.Go(func() { current.runSetup(runCtx, setupRun, req.Size) })
	if err := encoder.Encode(response{}); err != nil {
		return
	}
	if err := current.attach(runCtx, decoder, encoder, req.Size); err != nil {
		_ = encoder.Encode(response{Error: err.Error()})
	}
}

func validateSessionConfig(daemon config.HostConfig, path string) (config.HostConfig, error) {
	requested, err := config.Load(path)
	if err != nil {
		return config.HostConfig{}, err
	}
	if requested.DatabasePath != daemon.DatabasePath || requested.WorkspaceRoot != daemon.WorkspaceRoot {
		return config.HostConfig{}, fmt.Errorf("daemon storage differs from %s; restart it with pact --config %q daemon", path, path)
	}
	if requested.ClaudeDir != daemon.ClaudeDir {
		return config.HostConfig{}, fmt.Errorf("harnessStateRoot/claude in %s resolves to a different directory than the daemon uses. Restart the daemon with pact --config %q daemon", path, path)
	}
	return requested, nil
}

// The caller serializes target selection with provisioning so concurrent resume
// requests reuse the same live run instead of restoring duplicate executions.
func resumeTarget(ctx context.Context, store *state.Store, sessions map[int64]*liveSession, id int64) (state.Session, *liveSession, error) {
	var saved state.Session
	var err error
	if id == 0 {
		saved, err = store.LastSession(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			err = errors.New("no sessions to resume")
		}
	} else {
		saved, err = store.Session(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			err = fmt.Errorf("unknown session %d", id)
		}
	}
	if err != nil {
		return state.Session{}, nil, err
	}
	current := sessions[saved.ID]
	if current != nil {
		select {
		case <-current.done:
			current = nil
		default:
		}
	}
	if current == nil {
		unfinished, err := store.HasUnfinishedExecution(ctx, saved.ID)
		if err != nil {
			return state.Session{}, nil, err
		}
		if unfinished {
			return saved, nil, unconfirmedSession(ctx, store, saved.ID)
		}
	}
	return saved, current, nil
}

func closedSessionError(ctx context.Context, store *state.Store, id int64) error {
	_, err := store.Session(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("unknown session %d", id)
	}
	if err != nil {
		return err
	}
	unfinished, err := store.HasUnfinishedExecution(ctx, id)
	if err != nil {
		return err
	}
	if unfinished {
		return unconfirmedSession(ctx, store, id)
	}
	return stoppedSession(id)
}

func unconfirmedSession(ctx context.Context, store *state.Store, id int64) error {
	blocking, ok, err := store.UnfinishedSessionExecution(ctx, id)
	if err != nil || !ok {
		return fmt.Errorf("session %d has an unconfirmed stop; check pact sessions show %d", id, id)
	}
	detail := ""
	if blocking.Error != "" {
		detail = ": " + blocking.Error
	}
	if !blocking.Engine.Valid || blocking.ContainerID == "" {
		return fmt.Errorf("session %d has an unconfirmed stop (execution %d%s); automatic restart recheck cannot clear a run without recorded Docker runtime metadata", id, blocking.ID, detail)
	}
	return fmt.Errorf("session %d has an unconfirmed stop (execution %d%s); check pact sessions show %d and resolve the old run on the original Docker engine before restarting the daemon", id, blocking.ID, detail, id)
}

type liveSession struct {
	mu        sync.Mutex
	id        int64
	workspace string
	onDone    func()
	ephemeral bool
	input     chan []byte
	output    []byte
	client    chan []byte
	ready     chan struct{}
	readyOnce sync.Once
	done      chan struct{}
	err       error
	container string
	size      docker.TerminalSize

	sequence          uint64
	revision          uint64
	lastState         harness.ActivityState
	lastDetail        string
	checkTimer        *time.Timer
	stopFailure       error
	nextCallID        uint64
	activeCalls       map[uint64]activeCall
	idleBlockedLogged bool
	idleSince         time.Time
	lastReport        time.Time
	idleTimeout       time.Duration
	shutdownTimeout   time.Duration
	checking          bool
	stopping          bool
	shutdown          chan struct{}
	logger            *slog.Logger
}

const (
	manualIdleTimeout    = 30 * time.Minute
	automatedIdleTimeout = 3 * time.Second
)

var (
	newSessionRun     = session.New
	restoreSessionRun = session.Restore
	startLiveSession  = (*liveSession).run
)

func newLiveSession() *liveSession {
	return &liveSession{
		input: make(chan []byte, 64), ready: make(chan struct{}), done: make(chan struct{}), shutdown: make(chan struct{}),
		activeCalls: make(map[uint64]activeCall),
		idleTimeout: manualIdleTimeout, shutdownTimeout: 20 * time.Second,
	}
}

func (s *liveSession) markReady() {
	if s.ready == nil {
		return
	}
	s.readyOnce.Do(func() { close(s.ready) })
}

func (s *liveSession) sessionLog() *slog.Logger {
	s.mu.Lock()
	logger := s.logger
	id := s.id
	s.mu.Unlock()
	if logger != nil {
		return logger
	}
	return defaultLogger(nil).With("component", "session", "session_id", id)
}

func (s *liveSession) run(ctx context.Context, run *session.Session, size docker.TerminalSize) {
	log := s.sessionLog()
	log.Info("session started", "workspace", run.Record.Workspace)

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	exited := make(chan struct{})
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		s.awaitShutdown(exited, cancel)
	}()
	err := s.runTerminal(ctx, size, true, run.StartTerminal)
	close(exited)
	<-shutdownDone
	s.mu.Lock()
	var stopReason state.StopReason
	if s.checking {
		stopReason = state.StopReasonDetachedIdle
		if !s.stopping {
			err = errors.Join(err, errors.New("native idle shutdown exited without acknowledgement"))
		}
	}
	s.mu.Unlock()
	err = errors.Join(err, run.Cleanup(err, stopReason))
	if err != nil {
		attrs := make([]slog.Attr, 0, 12)
		attrs = append(attrs, slog.Any("err", err))
		if stopReason != "" {
			attrs = append(attrs, slog.String("stop_reason", string(stopReason)))
		}
		attrs = append(attrs, s.activityAttrs()...)
		log.LogAttrs(context.Background(), slog.LevelError, "session ended with error", attrs...)
	} else {
		var attrs []slog.Attr
		if stopReason != "" {
			attrs = append(attrs, slog.String("stop_reason", string(stopReason)))
		}
		log.LogAttrs(context.Background(), slog.LevelInfo, "session ended", attrs...)
	}
	s.mu.Lock()
	s.err = err
	if s.checkTimer != nil {
		s.checkTimer.Stop()
	}
	close(s.done)
	s.mu.Unlock()
	if s.onDone != nil {
		s.onDone()
	}
}

func (s *liveSession) runSetup(ctx context.Context, setup *session.Setup, size docker.TerminalSize) {
	log := s.sessionLog()
	log.Info("setup started")
	err := s.runTerminal(ctx, size, false, setup.StartTerminal)
	setup.Close()
	if err != nil {
		log.Error("setup ended with error", "err", err)
	} else {
		log.Info("setup ended")
	}
	s.mu.Lock()
	s.container = ""
	s.err = err
	close(s.done)
	s.mu.Unlock()
}

func (s *liveSession) runTerminal(ctx context.Context, size docker.TerminalSize, trackActivity bool, start func(context.Context, session.Terminal) error) error {
	input, writer := io.Pipe()
	inputCtx, stopInput := context.WithCancel(ctx)
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		s.copyInput(inputCtx, writer)
	}()
	s.mu.Lock()
	s.size = size
	s.mu.Unlock()
	terminal := session.Terminal{
		Stdin: input, Stdout: s, Stderr: s, Size: size,
		Ready: func(id string) {
			s.mu.Lock()
			s.container = id
			size := s.size
			s.mu.Unlock()
			_ = docker.ResizeTerminal(ctx, id, size)
		},
	}
	if trackActivity {
		terminal.AgentReady = s.markReady
		terminal.Report, terminal.BeginCall = s.report, s.beginCall
	}
	err := start(ctx, terminal)
	_ = input.Close()
	stopInput()
	<-inputDone
	_ = writer.Close()
	return err
}

// Input delivery belongs to the session, not the connection reader. A stalled
// native stdin must not prevent the reader from noticing client disconnection.
func (s *liveSession) copyInput(ctx context.Context, writer io.Writer) {
	for {
		select {
		case data := <-s.input:
			if _, err := writer.Write(data); err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func (s *liveSession) Write(data []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.output = append(s.output, data...)
	// Retain the last 1 MiB of terminal bytes, not a complete screen snapshot.
	// Earlier screen content and setup sequences may be lost. Evaluate the
	// limit with long sessions and resizing: https://forge.alexghr.me/ag/pact/issues/133.
	const historyLimit = 1 << 20
	if len(s.output) > historyLimit {
		s.output = append([]byte(nil), s.output[len(s.output)-historyLimit:]...)
	}
	if s.client != nil {
		select {
		case s.client <- append([]byte(nil), data...):
		default:
			close(s.client)
			s.client = nil
		}
	}
	return len(data), nil
}

func (s *liveSession) attach(ctx context.Context, decoder *json.Decoder, encoder *json.Encoder, size docker.TerminalSize) error {
	s.mu.Lock()
	if s.ephemeral {
		select {
		case <-s.done:
			history := append([]byte(nil), s.output...)
			err := s.err
			s.mu.Unlock()
			if len(history) > 0 {
				if err := encoder.Encode(response{Data: history}); err != nil {
					return err
				}
			}
			result := response{Done: true}
			if err != nil {
				result.Error = err.Error()
			}
			return encoder.Encode(result)
		default:
		}
	} else if err := s.openError(); err != nil {
		s.mu.Unlock()
		return err
	}
	if s.client != nil {
		s.mu.Unlock()
		return errors.New("session already has an attached terminal")
	}
	s.idleSince = time.Time{}
	updates := make(chan []byte, 64)
	s.client = updates
	history := append([]byte(nil), s.output...)
	ephemeral := s.ephemeral
	s.mu.Unlock()
	if !ephemeral {
		s.sessionLog().Info("terminal attached")
	}
	defer func() {
		var detached bool
		s.mu.Lock()
		if s.client == updates {
			s.client = nil
			s.idleSince = time.Time{}
			detached = true
		}
		s.mu.Unlock()
		if detached && !ephemeral {
			s.sessionLog().Info("terminal detached")
		}
	}()
	if err := encoder.Encode(response{Data: history}); err != nil {
		return err
	}
	s.resize(ctx, size)
	disconnected := make(chan error, 1)
	go func() {
		for {
			var req request
			if err := decoder.Decode(&req); err != nil {
				disconnected <- err
				return
			}
			if req.Size.Rows > 0 && req.Size.Cols > 0 {
				s.resize(ctx, req.Size)
			}
			if len(req.Data) > 0 {
				select {
				case s.input <- req.Data:
				default:
					disconnected <- errors.New("terminal input overflow; reattach to continue")
					return
				}
			}
		}
	}()
	for {
		select {
		case data, ok := <-updates:
			if !ok {
				return errors.New("terminal output overflow; reattach to replay output")
			}
			if err := encoder.Encode(response{Data: data}); err != nil {
				return err
			}
		case <-s.done:
			// Drain output already queued before reporting the final outcome.
			for len(updates) > 0 {
				if err := encoder.Encode(response{Data: <-updates}); err != nil {
					return err
				}
			}
			result := response{Done: true}
			if s.err != nil {
				result.Error = s.err.Error()
			}
			return encoder.Encode(result)
		case <-ctx.Done():
			return nil
		case err := <-disconnected:
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
	}
}

// openError requires s.mu. Every open path, including detached resume, must
// respect the idle-stop reservation; attachment rechecks before admitting input.
func (s *liveSession) openError() error {
	select {
	case <-s.done:
		return stoppedSession(s.id)
	default:
	}
	if s.checking || s.stopping {
		return errors.Join(fmt.Errorf("session %d is stopping; retry pact resume %d after cleanup", s.id, s.id), s.stopFailure)
	}
	return nil
}

func stoppedSession(id int64) error {
	return fmt.Errorf("session %d is stopped; reopen it with pact resume %d", id, id)
}

func (s *liveSession) resize(ctx context.Context, size docker.TerminalSize) {
	s.mu.Lock()
	s.size = size
	id := s.container
	s.mu.Unlock()
	if id != "" {
		_ = docker.ResizeTerminal(ctx, id, size)
	}
}
