// Package daemon owns live sessions and their terminal attachments.
package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/session"
	"github.com/alexghr/pact/internal/state"
)

type request struct {
	Options    *session.Options    `json:"options,omitempty"`
	Setup      harness.Name        `json:"setup,omitempty"`
	SessionID  int64               `json:"sessionId,omitempty"`
	ResumeID   *int64              `json:"resumeId,omitempty"`
	ConfigPath string              `json:"configPath,omitempty"`
	Detach     bool                `json:"detach,omitempty"`
	Data       []byte              `json:"data,omitempty"`
	Size       docker.TerminalSize `json:"size"`
}

type response struct {
	SessionID int64  `json:"sessionId,omitempty"`
	Data      []byte `json:"data,omitempty"`
	Done      bool   `json:"done,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Serve owns all live sessions until cancellation.
func Serve(ctx context.Context, cfg config.HostConfig) error {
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
	store, err := session.OpenStore(ctx, cfg.DatabasePath)
	if err != nil {
		return err
	}
	defer store.Close()

	lock, err := lockCatalogue(store.Path())
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := session.RecoverExecutions(ctx, store); err != nil {
		return fmt.Errorf("reconcile executions: %w", err)
	}
	if err := store.RecoverInbox(ctx); err != nil {
		return fmt.Errorf("reconcile inbox items: %w", err)
	}

	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	var mu sync.Mutex
	sessions := make(map[int64]*liveSession)
	scheduler := inboxScheduler{
		startupCfg: cfg,
		store:      store,
		mu:         &mu,
		sessions:   sessions,
		workers:    &workers,
		wakeChief:  make(chan struct{}, 1),
		wakeWorker: make(chan struct{}, 1),
		wakeStaff:  make(chan struct{}, 1),
	}
	workers.Go(func() { scheduler.runChief(ctx) })
	workers.Go(func() { scheduler.runWorker(ctx) })
	workers.Go(func() { scheduler.runStaff(ctx) })
	onSessionDone := func() { signalWake(scheduler.wakeStaff) }
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	fmt.Fprintf(os.Stderr, "Pact daemon listening on %s\n", socket)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		workers.Go(func() {
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			defer stop()
			decoder, encoder := json.NewDecoder(conn), json.NewEncoder(conn)
			var req request
			if err := decoder.Decode(&req); err != nil {
				return
			}
			if req.Setup != "" {
				serveSetup(ctx, cfg, &workers, decoder, encoder, req)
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
					_ = encoder.Encode(response{Error: err.Error()})
					return
				}
			}
			// Serialize provisioning; the actual executions run independently.
			mu.Lock()
			id, current, err := provision(ctx, store, cfg, requested, sessions, &workers, req, onSessionDone)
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
func provision(ctx context.Context, store *state.Store, daemonCfg, requested config.HostConfig, sessions map[int64]*liveSession, workers *sync.WaitGroup, req request, onDone func()) (int64, *liveSession, error) {
	var run *session.Session
	var err error
	switch {
	case req.Options != nil:
		options := *req.Options
		if options.Backend == "" {
			options.Backend = requested.DefaultHarness
		}
		if options.Workspace != "" {
			staffCfg, cfgErr := resolveStaffConfig(daemonCfg, requested)
			if cfgErr != nil {
				return 0, nil, cfgErr
			}
			if len(staffCfg.Staff) > 0 {
				canonical, pathErr := config.CanonicalPath(options.Workspace)
				if pathErr != nil {
					return 0, nil, pathErr
				}
				if busyErr := checkStaffWorkspaceFree(ctx, store, staffCfg, sessions, canonical); busyErr != nil {
					return 0, nil, busyErr
				}
			}
		}
		run, err = newSessionRun(ctx, store, daemonCfg.WorkspaceRoot, options)
	case req.ResumeID != nil:
		saved, current, lookupErr := resumeTarget(ctx, store, sessions, *req.ResumeID)
		if lookupErr != nil || current != nil {
			return saved.ID, current, lookupErr
		}
		staffCfg, cfgErr := resolveStaffConfig(daemonCfg, requested)
		if cfgErr != nil {
			return 0, nil, cfgErr
		}
		if len(staffCfg.Staff) > 0 {
			if busyErr := checkStaffWorkspaceFree(ctx, store, staffCfg, sessions, saved.Workspace); busyErr != nil {
				return 0, nil, busyErr
			}
		}
		run, err = restoreSessionRun(ctx, store, saved.ID, req.ConfigPath)
	default:
		current := sessions[req.SessionID]
		if current != nil {
			select {
			case <-current.done:
				current = nil
			default:
			}
		}
		return req.SessionID, current, nil
	}
	if err != nil {
		return 0, nil, err
	}
	current := newLiveSession()
	current.id = run.Record.ID
	current.workspace = run.Record.Workspace
	current.onDone = onDone
	sessions[current.id] = current
	workers.Go(func() { startLiveSession(current, ctx, run, req.Size) })
	return current.id, current, nil
}

func resolveStaffConfig(daemonCfg, requested config.HostConfig) (config.HostConfig, error) {
	if daemonCfg.Path != "" && requested.Path == daemonCfg.Path {
		return requested, nil
	}
	return loadInboxConfig(daemonCfg)
}

func launchInboxSession(runCtx context.Context, store *state.Store, workspaceRoot string, mu *sync.Mutex, sessions map[int64]*liveSession, workers *sync.WaitGroup, opts session.Options) (*liveSession, error) {
	if err := runCtx.Err(); err != nil {
		return nil, err
	}
	if opts.Workspace != "" {
		if err := os.MkdirAll(opts.Workspace, 0o700); err != nil {
			return nil, fmt.Errorf("create inbox workspace: %w", err)
		}
	}
	mu.Lock()
	if err := runCtx.Err(); err != nil {
		mu.Unlock()
		return nil, err
	}
	run, err := newSessionRun(runCtx, store, workspaceRoot, opts)
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	current := newLiveSession()
	current.id = run.Record.ID
	current.workspace = run.Record.Workspace
	current.idleTimeout = automatedIdleTimeout
	sessions[current.id] = current
	mu.Unlock()

	workers.Go(func() { startLiveSession(current, runCtx, run, docker.TerminalSize{Rows: 24, Cols: 80}) })
	return current, nil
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

// Requires the daemon registry lock. Prevents starting or restoring another
// session on a configured staff workspace while that staff member is active.
func checkStaffWorkspaceFree(ctx context.Context, store *state.Store, cfg config.HostConfig, sessions map[int64]*liveSession, canonicalWorkspace string) error {
	name, ok := staffForWorkspace(cfg, canonicalWorkspace)
	if !ok {
		return nil
	}
	if activeID := activeWorkspaceSession(sessions, canonicalWorkspace); activeID != 0 {
		return fmt.Errorf("staff %q workspace is busy with active session %d; attach with pact attach %d or wait for it to stop", name, activeID, activeID)
	}
	running, err := store.HasRunningInbox(ctx, name)
	if err != nil {
		return err
	}
	if running {
		return fmt.Errorf("staff %q has a running inbox item; wait for it to finish before starting another session on this workspace", name)
	}
	unconfirmedID, err := store.UnconfirmedWorkspaceSession(ctx, canonicalWorkspace)
	if err != nil {
		return err
	}
	if unconfirmedID != 0 {
		return fmt.Errorf("staff %q workspace is blocked: %w", name, unconfirmedSession(ctx, store, unconfirmedID))
	}
	return nil
}

func serveSetup(ctx context.Context, cfg config.HostConfig, workers *sync.WaitGroup, decoder *json.Decoder, encoder *json.Encoder, req request) {
	if req.Options != nil || req.ResumeID != nil || req.SessionID != 0 || req.Detach {
		_ = encoder.Encode(response{Error: "setup must be an interactive standalone request"})
		return
	}
	if err := session.ValidateSetupBackend(req.Setup); err != nil {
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

	setupRun, err := session.NewSetup(runCtx, requested.HarnessStateRoot, req.Setup)
	if err != nil {
		_ = encoder.Encode(response{Error: err.Error()})
		return
	}

	current := newLiveSession()
	current.ephemeral = true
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
	logWriter         io.Writer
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
		input: make(chan []byte, 64), done: make(chan struct{}), shutdown: make(chan struct{}),
		activeCalls: make(map[uint64]activeCall),
		idleTimeout: manualIdleTimeout, shutdownTimeout: 20 * time.Second,
	}
}

func (s *liveSession) run(ctx context.Context, run *session.Session, size docker.TerminalSize) {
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
		s.mu.Lock()
		logOut := s.logWriter
		s.mu.Unlock()
		writeSessionLogs(logOut, []string{fmt.Sprintf("Pact session %d ended with error: %v (%s)", run.Record.ID, err, s.activitySummary())})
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
	err := s.runTerminal(ctx, size, false, setup.StartTerminal)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Pact %s setup ended with error: %v\n", setup.Backend, err)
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
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.client == updates {
			s.client = nil
			s.idleSince = time.Time{}
		}
		s.mu.Unlock()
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
