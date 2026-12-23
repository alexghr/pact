// Package session owns a Pact session's persistent resources and execution.
package session

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alexghr/pact/internal/agy"
	"github.com/alexghr/pact/internal/claude"
	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/gitbroker"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/hostbridge"
	"github.com/alexghr/pact/internal/images"
	"github.com/alexghr/pact/internal/pi"
	"github.com/alexghr/pact/internal/state"
	"github.com/alexghr/pact/internal/version"
)

var ErrStartupTimeout = errors.New("startup timed out")

const (
	startupPending int32 = iota
	startupReady
	startupEnded
)

type Capabilities = state.Capabilities

type Options struct {
	InboxItemID  int64                   `json:"-"`
	Profile      string                  `json:"-"`
	SystemPrompt string                  `json:"-"`
	ExtraMCP     map[string]http.Handler `json:"-"`
	Permissions  *harness.Permissions    `json:"-"`
	Workspace    string                  `json:"workspace,omitempty"`
	Title        string                  `json:"title"`
	Backend      harness.Name            `json:"backend,omitempty"`
	Model        string                  `json:"model"`
	Effort       string                  `json:"effort,omitempty"`
	Prompt       string                  `json:"prompt,omitempty"`
	ConfigPath   string                  `json:"configPath,omitempty"`
	Capabilities Capabilities            `json:"capabilities"`
}

type RestoreOptions struct {
	ConfigPath  string
	Profile     string
	Permissions *harness.Permissions
}

type Terminal struct {
	docker.Streams
	Size       docker.TerminalSize
	Ready      func(string)
	AgentReady func()
	Report     func(harness.Activity) (harness.Control, error)
	BeginCall  func(string) (func(), bool)
}

// Session represents one execution of retained Pact state. Cleanup removes
// temporary run resources; restoring creates another run using the same state.
type Session struct {
	Record                       state.Session
	DaemonClaudeDir              string
	store                        *state.Store
	nix                          Nix
	configPath                   string
	inboxItemID                  int64
	profile                      string
	prompt                       string
	systemPrompt                 string
	extraMCP                     map[string]http.Handler
	permissions                  *harness.Permissions
	bridge                       hostbridge.Bridge
	broker                       *gitbroker.Broker
	authClose                    func()
	mcpCleanup                   func()
	containerID                  string
	backendCleanup               func() error
	dindCleanup                  func() error
	cancel                       context.CancelCauseFunc
	hasActivityBridge            bool
	startupState                 atomic.Int32
	started, interrupted, closed bool
	cleanupErr                   error
}

func New(ctx context.Context, store *state.Store, workspaceRoot string, options Options) (*Session, error) {
	record, err := createRecord(ctx, store, workspaceRoot, options)
	if err != nil {
		return nil, err
	}
	s, err := prepare(ctx, store, record, options.ConfigPath, options.Profile, options.Permissions)
	if err != nil {
		return nil, err
	}
	s.inboxItemID = options.InboxItemID
	s.prompt = options.Prompt
	s.systemPrompt = options.SystemPrompt
	if len(options.ExtraMCP) > 0 {
		s.extraMCP = maps.Clone(options.ExtraMCP)
	}
	return s, nil
}

func Restore(ctx context.Context, store *state.Store, id int64, options RestoreOptions) (*Session, error) {
	record, err := restoreRecord(ctx, store, id)
	if err != nil {
		return nil, err
	}
	return prepare(ctx, store, record, options.ConfigPath, options.Profile, options.Permissions)
}

func prepare(ctx context.Context, store *state.Store, record state.Session, configPath, profile string, permissions *harness.Permissions) (*Session, error) {
	s := &Session{store: store, Record: record, configPath: configPath, profile: profile, permissions: permissions}
	var nixCfg config.Nix
	var err error
	if configPath != "" {
		var settings config.HostConfig
		settings, err = config.Load(configPath)
		nixCfg = settings.Nix
	}
	if err == nil {
		s.nix, err = prepareNix(ctx, nixCfg)
	}
	if err == nil {
		err = prepareStorage(ctx, store, record.Storage)
	}
	if err != nil {
		s.interrupted = isInterrupted(ctx)
		if cause := context.Cause(ctx); cause != nil && !errors.Is(err, cause) {
			err = errors.Join(err, cause)
		}
		return nil, fmt.Errorf("prepare session %d: %w", record.ID, errors.Join(err, s.Cleanup(err, "")))
	}
	s.Record.Storage.Provisioned = true
	return s, nil
}

func (s *Session) StartTerminal(ctx context.Context, terminal Terminal) (runErr error) {
	if s.closed || s.containerID != "" {
		return errors.New("session run has already started or ended")
	}
	parent := ctx
	ctx, s.cancel = context.WithCancelCause(ctx)
	markAgentReady, stopReadiness := s.configureReadiness(ctx, &terminal)
	defer func() {
		stopReadiness()
		s.interrupted = isInterrupted(parent)
		if cause := context.Cause(ctx); cause != nil && !errors.Is(runErr, cause) {
			runErr = errors.Join(runErr, cause)
		}
	}()
	settings, err := config.Load(s.configPath)
	if err != nil {
		return err
	}
	if err := prepareOAuthStorage(&settings, s.Record.Workspace); err != nil {
		return err
	}
	claudeDir, err := protectClaudeProfile(settings.HarnessStateRoot, s.Record.Workspace)
	if err != nil {
		return err
	}
	if claudeDir != s.DaemonClaudeDir {
		return errors.New("the Claude Code profile directory changed since daemon startup")
	}
	permissions := settings.Permissions
	if s.permissions != nil {
		permissions = *s.permissions
	}
	matcher, err := harness.CompilePermissions(permissions)
	if err != nil {
		return err
	}
	servers, mcpCleanup, err := mcpServers(settings, matcher)
	if err != nil {
		return err
	}
	s.mcpCleanup = mcpCleanup
	extraNames := slices.Sorted(maps.Keys(s.extraMCP))
	for _, name := range extraNames {
		servers = append(servers, hostbridge.Server{Path: "/harness/" + name, Handler: s.extraMCP[name]})
	}
	for i := range servers {
		servers[i].Handler = terminal.Service(ctx, servers[i].Handler)
	}
	if terminal.Report != nil {
		servers = append(servers, hostbridge.Server{Path: "/harness/activity", Handler: http.HandlerFunc(terminal.ServeActivity)})
	}
	s.broker, err = gitbroker.New(s.configPath)
	if err != nil {
		return err
	}
	image, err := images.BuildAgentImage(ctx)
	if err != nil {
		return err
	}
	agent := baseAgentContainer(image, s.nix)
	var auth interface {
		http.Handler
		Close()
	}
	// s.nix holds its daemon reservation until Cleanup finishes removing the
	// agent container and draining auth refreshes.
	runRefresh := func(ctx context.Context, configure func(*docker.ContainerConfig)) error {
		return runAgentCommand(ctx, image, s.nix, configure)
	}
	var authPath string
	switch s.Record.Backend {
	case harness.Pi:
		authPath = pi.AuthPath
		auth, s.backendCleanup, err = pi.PrepareContainer(&agent, s.Record.Storage.StateVolume)
	case harness.Agy:
		authPath = agy.AuthPath
		auth, s.backendCleanup, err = agy.PrepareContainer(ctx, &agent, s.Record.Storage.StateVolume,
			filepath.Join(settings.HarnessStateRoot, "agy"), permissions, runRefresh)
	case harness.Claude:
		authPath = claude.AuthPath
		auth, s.backendCleanup, err = claude.PrepareContainer(ctx, &agent, s.Record.Storage.StateVolume, claudeDir, rand.Text(), runRefresh)
	default:
		return fmt.Errorf("unsupported harness %q", s.Record.Backend)
	}
	if err != nil {
		return err
	}
	s.authClose = auth.Close
	servers = append(servers, hostbridge.Server{Path: authPath, Handler: auth},
		hostbridge.Server{Path: gitbroker.HandlerPath, Handler: s.broker},
		hostbridge.Server{Path: "/harness/binding", Handler: sessionBinding(s.store, s.Record.ExecutionID, markAgentReady)})
	s.bridge, err = hostbridge.Start(servers)
	if err != nil {
		return err
	}
	go func() {
		select {
		case err := <-s.bridge.Done():
			s.cancel(errors.Join(errors.New("host bridge stopped"), err))
		case <-ctx.Done():
		}
	}()
	agent.Mounts = append(agent.Mounts,
		docker.Mount{Type: docker.MountBind, Source: s.Record.Workspace, Target: "/home/pact/workspace"},
	)
	agent.Env = append(agent.Env,
		"PACT_GIT_NAME="+settings.Git.Name, "PACT_GIT_EMAIL="+settings.Git.Email,
		"PACT_GIT_URL="+s.bridge.AgentURL()+gitbroker.HandlerPath,
		"PACT_BINDING_URL="+s.bridge.AgentURL()+"/harness/binding",
		"PACT_AUTH_URL="+s.bridge.AgentURL()+authPath,
	)
	if len(settings.Pkgs) > 0 {
		agent.Env = append(agent.Env, "PACT_PKGS="+strings.Join(settings.Pkgs, " "))
	}
	bridgeConfig := s.bridge.ContainerConfig()
	for _, mount := range bridgeConfig.ReadOnlyMounts {
		agent.Mounts = append(agent.Mounts, docker.Mount{Type: docker.MountBind, Source: mount.Source, Target: mount.Target, ReadOnly: true})
	}
	agent.Env = append(agent.Env, bridgeConfig.Env...)
	capabilities := s.Record.Settings.Capabilities
	if capabilities.HostNetwork {
		agent.Network = "host"
	}
	if capabilities.DIND {
		var volume string
		volume, s.dindCleanup, err = startDIND(ctx, s.Record.Workspace)
		if err != nil {
			s.dindCleanup = nil
			return err
		}
		agent.Mounts = append(agent.Mounts, docker.Mount{Type: docker.MountVolume, Source: volume, Target: dindSocketDir})
		agent.Env = append(agent.Env, "DOCKER_HOST="+dindSocket)
	}
	systemPrompt, err := s.launchSystemPrompt(ctx)
	if err != nil {
		return err
	}
	options := harness.Options{
		Model: s.Record.Settings.Model, Effort: s.Record.Settings.Effort, Prompt: s.prompt,
		SystemPrompt: systemPrompt, BackendRef: s.Record.BackendRef, Permissions: permissions,
	}
	if len(settings.MCP) > 0 || len(s.extraMCP) > 0 {
		options.MCP = make(map[string]string, len(settings.MCP)+len(s.extraMCP))
		for name := range settings.MCP {
			if matcher.AllowsMCPServer(name) {
				options.MCP[name] = s.bridge.AgentURL() + "/mcp/" + name
			}
		}
		for _, name := range extraNames {
			options.MCP[name] = s.bridge.AgentURL() + "/harness/" + name
		}
	}
	if terminal.Report != nil {
		options.ActivityURL = s.bridge.AgentURL() + "/harness/activity"
	}
	request, err := json.Marshal(options)
	if err != nil {
		return err
	}
	agent.TTY, agent.Interactive = true, true
	agent.Command = []string{"pact-agent", string(s.Record.Backend), string(request)}
	err = s.runContainer(ctx, agent, terminal)
	if err == nil && s.inboxItemID > 0 && s.hasActivityBridge && s.startupState.Load() != startupReady && !isInterrupted(parent) {
		return errors.New("agent exited before reporting ready")
	}
	return err
}

func (s *Session) configureReadiness(ctx context.Context, terminal *Terminal) (func(), func()) {
	stopLatch := context.AfterFunc(ctx, func() {
		s.startupState.CompareAndSwap(startupPending, startupEnded)
	})
	markReady := func() {
		if ctx.Err() != nil {
			return
		}
		if s.startupState.CompareAndSwap(startupPending, startupReady) && terminal.AgentReady != nil {
			terminal.AgentReady()
		}
	}
	if terminal.Report != nil {
		s.hasActivityBridge = true
		report := terminal.Report
		terminal.Report = func(activity harness.Activity) (harness.Control, error) {
			if activity.State != harness.ActivityUnknown {
				markReady()
			}
			return report(activity)
		}
	}
	if terminal.BeginCall != nil {
		beginCall := terminal.BeginCall
		terminal.BeginCall = func(label string) (func(), bool) {
			markReady()
			return beginCall(label)
		}
	}
	stop := func() {
		stopLatch()
		s.startupState.CompareAndSwap(startupPending, startupEnded)
	}
	return markReady, stop
}

func (s *Session) launchSystemPrompt(ctx context.Context) (string, error) {
	profile := s.profile
	var inboxID int64
	if s.store != nil {
		inbox, ok, err := s.store.SessionInbox(ctx, s.Record.ID)
		if err != nil {
			return "", err
		}
		if ok {
			inboxID = inbox.ID
			if inbox.Target != "" && inbox.Target != state.InboxTargetHuman {
				profile = inbox.Target
			}
		}
	}
	return harness.AppendSystemPrompt(s.systemPrompt, sessionMetadataPrompt(s.Record, profile, inboxID)), nil
}

func sessionMetadataPrompt(record state.Session, profile string, inboxID int64) string {
	var b strings.Builder
	b.WriteString("# Pact session\n\n")
	fmt.Fprintf(&b, "- Session ID: %d\n", record.ID)
	fmt.Fprintf(&b, "- Resume: `pact resume %d`\n", record.ID)
	if record.Backend != "" {
		fmt.Fprintf(&b, "- Harness: %s\n", record.Backend)
	}
	switch profile {
	case "":
	case state.InboxTargetChief:
		b.WriteString("- Role: chief\n")
	default:
		fmt.Fprintf(&b, "- Staff: %s\n", profile)
	}
	if title := normalizeMetadataValue(record.Title); title != "" && title != "Untitled session" {
		fmt.Fprintf(&b, "- Title: %s\n", title)
	}
	if inboxID > 0 {
		fmt.Fprintf(&b, "- Inbox item: #%d\n", inboxID)
	}
	return strings.TrimRight(b.String(), "\n")
}

func normalizeMetadataValue(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func baseAgentContainer(image string, nix Nix) docker.ContainerConfig {
	uid, gid := strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid())
	agent := docker.ContainerConfig{
		Image: image,
		Env:   []string{"HOST_UID=" + uid, "HOST_GID=" + gid, "PACT_VERSION=" + version.Version},
	}
	configureStorage(nix, &agent)
	return agent
}

func runAgentCommand(ctx context.Context, image string, nix Nix, configure func(*docker.ContainerConfig)) (runErr error) {
	agent := baseAgentContainer(image, nix)
	configure(&agent)
	id, err := docker.CreateContainer(ctx, agent)
	if err != nil {
		return err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		runErr = errors.Join(runErr, docker.RemoveContainer(cleanupCtx, id, true, true))
	}()
	if err := docker.StartContainer(ctx, id); err != nil {
		return err
	}
	code, err := docker.WaitContainer(ctx, id)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("container exited with status %d", code)
	}
	return nil
}

func (s *Session) runContainer(ctx context.Context, config docker.ContainerConfig, terminal Terminal) error {
	engine, err := docker.EngineID(ctx)
	if err != nil {
		return err
	}
	s.containerID, err = docker.CreateContainer(ctx, config)
	if err != nil {
		return err
	}
	if err := s.store.RecordExecutionRuntime(ctx, s.Record.ExecutionID, engine, s.containerID); err != nil {
		return fmt.Errorf("record agent container: %w", err)
	}
	s.started, err = docker.AttachTerminal(ctx, s.containerID, terminal.Streams, terminal.Size, func() error {
		if err := s.store.StartExecution(ctx, s.Record.ExecutionID); err != nil {
			return err
		}
		terminal.Ready(s.containerID)
		return nil
	})
	return err
}

// Cleanup releases temporary resources and records the outcome. Persistent
// workspace files, agent state, and the shared service are retained. The caller
// supplies the run outcome and any requested stop reason.
func (s *Session) Cleanup(runErr error, stopReason state.StopReason) error {
	if s.closed {
		return s.cleanupErr
	}
	s.closed = true
	s.startupState.CompareAndSwap(startupPending, startupEnded)
	if s.cancel != nil {
		s.cancel(nil)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var removeErr error
	if s.containerID != "" {
		removeErr = docker.RemoveContainer(ctx, s.containerID, true, true)
		s.cleanupErr = removeErr
	}
	if s.dindCleanup != nil {
		s.cleanupErr = errors.Join(s.cleanupErr, s.dindCleanup())
	}
	// Revoke bridge access before draining refreshers and removing snapshots.
	if s.bridge != nil {
		s.cleanupErr = errors.Join(s.cleanupErr, s.bridge.Close())
	}
	if s.authClose != nil {
		s.authClose()
	}
	if s.mcpCleanup != nil {
		s.mcpCleanup()
	}
	if s.broker != nil {
		s.cleanupErr = errors.Join(s.cleanupErr, s.broker.Close())
	}
	if s.backendCleanup != nil {
		s.cleanupErr = errors.Join(s.cleanupErr, s.backendCleanup())
	}
	// Release the shared Nix reservation only after the agent container is
	// removed and any in-flight auth-refresh containers have drained.
	s.nix.close()
	outcome := errors.Join(runErr, s.cleanupErr)
	agentReady := s.startupState.Load() == startupReady
	if errors.Is(outcome, ErrStartupTimeout) {
		agentReady = false
	}
	if outcome == nil && s.inboxItemID > 0 && s.hasActivityBridge && !agentReady && removeErr == nil && !s.interrupted {
		outcome = errors.New("agent exited before reporting ready")
	}
	status := state.Succeeded
	if outcome != nil {
		agentStarted := s.started
		if s.hasActivityBridge {
			agentStarted = s.started && agentReady
		} else if errors.Is(outcome, ErrStartupTimeout) {
			agentStarted = false
		}
		if agentStarted {
			status = state.Failed
		} else {
			status = state.StartupFailed
		}
	}
	if removeErr != nil {
		status = state.StopUnconfirmed
	} else if s.interrupted {
		status = state.Interrupted
	}
	message := ""
	if outcome != nil {
		message = outcome.Error()
	}
	finishCtx, finishCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer finishCancel()
	s.cleanupErr = errors.Join(s.cleanupErr, s.store.FinishExecution(finishCtx, s.Record.ExecutionID, status, exitCode(outcome), message, stopReason))
	return s.cleanupErr
}

func isInterrupted(ctx context.Context) bool {
	return ctx.Err() != nil && !errors.Is(context.Cause(ctx), context.DeadlineExceeded)
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() > 0 {
		return exit.ExitCode()
	}
	return 1
}
