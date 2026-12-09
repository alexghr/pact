package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/alexghr/pact/internal/harness"
)

type hookEvent string

const (
	hookSessionStart  hookEvent = "SessionStart"
	hookPreInvocation hookEvent = "PreInvocation"
	hookPreToolUse    hookEvent = "PreToolUse"
	hookPostToolUse   hookEvent = "PostToolUse"
	hookStop          hookEvent = "Stop"
)

func (e hookEvent) valid() bool {
	switch e {
	case hookSessionStart, hookPreInvocation, hookPreToolUse, hookPostToolUse, hookStop:
		return true
	default:
		return false
	}
}

func parseHookEvent(raw string) (hookEvent, error) {
	event := hookEvent(raw)
	if !event.valid() {
		return "", fmt.Errorf("unsupported hook event %q", raw)
	}
	return event, nil
}

// hookPayload is the normalized event sent from `pact-agent agy-hook` to the
// supervisor's local Unix socket, e.g.:
//
//	{"event":"Stop","conversationId":"ec33ebf9-0cba-4100-8142-c61503f6c587","fullyIdle":true,"terminationReason":"NO_TOOL_CALL"}
type hookPayload struct {
	Event              hookEvent `json:"event"`
	ConversationID     string    `json:"conversationId,omitempty"`
	RootConversationID string    `json:"rootConversationId,omitempty"`
	FullyIdle          bool      `json:"fullyIdle,omitempty"`
	TerminationReason  string    `json:"terminationReason,omitempty"`
	Error              string    `json:"error,omitempty"`
	ToolCallID         string    `json:"toolCallId,omitempty"`
	ToolName           string    `json:"toolName,omitempty"`
	CommandLine        string    `json:"commandLine,omitempty"`
	MCPServer          string    `json:"mcpServer,omitempty"`
	MCPTool            string    `json:"mcpTool,omitempty"`
}

type hookDecision struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

// RunHook forwards one Antigravity lifecycle hook event over the supervisor's
// local Unix socket and writes the expected JSON hook reply to out.
func RunHook(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) != 2 {
		return errors.New("expected hook event and supervisor socket path")
	}
	event, err := parseHookEvent(args[0])
	if err != nil {
		return err
	}
	socketPath := args[1]

	payload := hookPayload{Event: event}
	if err := decodeHookPayload(in, &payload); err != nil {
		return err
	}
	payload.Event = event

	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	hookCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are not allowed")
		},
	}
	req, err := http.NewRequestWithContext(hookCtx, http.MethodPost, "http://pact/hook", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("send hook event %s: %w", event, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return fmt.Errorf("read hook response %s: %w", event, err)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("supervisor rejected hook event %s: %s", event, resp.Status)
	}

	reply := "{}\n"
	if event == hookPreToolUse {
		if trimmed := bytes.TrimSpace(respBody); len(trimmed) > 0 {
			reply = string(trimmed) + "\n"
		} else {
			reply = "{\"decision\":\"auto_approve\"}\n"
		}
	}
	_, err = io.WriteString(out, reply)
	return err
}

// decodeHookPayload streams top-level hook metadata from stdin while skipping
// large fields such as tool inputs/outputs without buffering them.
func decodeHookPayload(in io.Reader, payload *hookPayload) error {
	dec := jsontext.NewDecoder(in)
	tok, err := dec.ReadToken()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("decode hook payload: %w", err)
	}
	if tok.Kind() != '{' {
		return fmt.Errorf("decode hook payload: expected JSON object, got %v", tok.Kind())
	}
	for dec.PeekKind() != '}' {
		keyTok, err := dec.ReadToken()
		if err != nil {
			return fmt.Errorf("decode hook payload: %w", err)
		}
		switch keyTok.String() {
		case "conversationId":
			if err := readOptionalString(dec, &payload.ConversationID); err != nil {
				return err
			}
		case "rootConversationId":
			if err := readOptionalString(dec, &payload.RootConversationID); err != nil {
				return err
			}
		case "fullyIdle":
			if err := readOptionalBool(dec, &payload.FullyIdle); err != nil {
				return err
			}
		case "terminationReason":
			if err := readOptionalString(dec, &payload.TerminationReason); err != nil {
				return err
			}
		case "error":
			if err := readOptionalString(dec, &payload.Error); err != nil {
				return err
			}
		case "toolCall":
			if payload.Event == hookPreToolUse || payload.Event == hookPostToolUse {
				if err := decodeToolCall(dec, payload); err != nil {
					return err
				}
			} else if err := dec.SkipValue(); err != nil {
				return fmt.Errorf("decode hook payload: %w", err)
			}
		default:
			if err := dec.SkipValue(); err != nil {
				return fmt.Errorf("decode hook payload: %w", err)
			}
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return fmt.Errorf("decode hook payload: %w", err)
	}
	if _, err := io.Copy(io.Discard, in); err != nil {
		return fmt.Errorf("drain hook payload: %w", err)
	}
	return nil
}

func readOptionalString(dec *jsontext.Decoder, dst *string) error {
	if dec.PeekKind() != '"' {
		if err := dec.SkipValue(); err != nil {
			return fmt.Errorf("decode hook payload: %w", err)
		}
		return nil
	}
	tok, err := dec.ReadToken()
	if err != nil {
		return fmt.Errorf("decode hook payload: %w", err)
	}
	*dst = tok.String()
	return nil
}

func readOptionalBool(dec *jsontext.Decoder, dst *bool) error {
	kind := dec.PeekKind()
	if kind != 't' && kind != 'f' {
		if err := dec.SkipValue(); err != nil {
			return fmt.Errorf("decode hook payload: %w", err)
		}
		return nil
	}
	tok, err := dec.ReadToken()
	if err != nil {
		return fmt.Errorf("decode hook payload: %w", err)
	}
	*dst = tok.Bool()
	return nil
}

// decodeToolCall streams PreToolUse/PostToolUse's toolCall object, extracting
// only the fields needed for permission matching and pending-ask tracking while
// skipping large argument values.
func decodeToolCall(dec *jsontext.Decoder, payload *hookPayload) error {
	if dec.PeekKind() != '{' {
		if err := dec.SkipValue(); err != nil {
			return fmt.Errorf("decode hook payload: %w", err)
		}
		return nil
	}
	if _, err := dec.ReadToken(); err != nil {
		return fmt.Errorf("decode hook payload: %w", err)
	}
	for dec.PeekKind() != '}' {
		keyTok, err := dec.ReadToken()
		if err != nil {
			return fmt.Errorf("decode hook payload: %w", err)
		}
		switch keyTok.String() {
		case "id":
			if err := readOptionalString(dec, &payload.ToolCallID); err != nil {
				return err
			}
		case "name":
			if payload.Event == hookPreToolUse {
				if err := readOptionalString(dec, &payload.ToolName); err != nil {
					return err
				}
			} else if err := dec.SkipValue(); err != nil {
				return fmt.Errorf("decode hook payload: %w", err)
			}
		case "args":
			if payload.Event == hookPreToolUse {
				if err := decodeToolArgs(dec, payload); err != nil {
					return err
				}
			} else if err := dec.SkipValue(); err != nil {
				return fmt.Errorf("decode hook payload: %w", err)
			}
		default:
			if err := dec.SkipValue(); err != nil {
				return fmt.Errorf("decode hook payload: %w", err)
			}
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return fmt.Errorf("decode hook payload: %w", err)
	}
	return nil
}

func decodeToolArgs(dec *jsontext.Decoder, payload *hookPayload) error {
	if dec.PeekKind() != '{' {
		if err := dec.SkipValue(); err != nil {
			return fmt.Errorf("decode hook payload: %w", err)
		}
		return nil
	}
	if _, err := dec.ReadToken(); err != nil {
		return fmt.Errorf("decode hook payload: %w", err)
	}
	for dec.PeekKind() != '}' {
		keyTok, err := dec.ReadToken()
		if err != nil {
			return fmt.Errorf("decode hook payload: %w", err)
		}
		switch keyTok.String() {
		case "CommandLine":
			if err := readOptionalString(dec, &payload.CommandLine); err != nil {
				return err
			}
		case "ServerName":
			if err := readOptionalString(dec, &payload.MCPServer); err != nil {
				return err
			}
		case "ToolName":
			if err := readOptionalString(dec, &payload.MCPTool); err != nil {
				return err
			}
		default:
			if err := dec.SkipValue(); err != nil {
				return fmt.Errorf("decode hook payload: %w", err)
			}
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return fmt.Errorf("decode hook payload: %w", err)
	}
	return nil
}

const serverShutdownGrace = 2 * time.Second

type supervisor struct {
	stateDir          string
	bindingURL        string
	activityURL       string
	initialPrompt     string
	permissions       *harness.PermissionMatcher
	heartbeatInterval time.Duration
	shutdownGrace     time.Duration
	stopChild         func()
	client            *http.Client

	socketDir    string
	socketPath   string
	listener     net.Listener
	server       *http.Server
	cancelServer context.CancelFunc

	// Lock ordering: reportMu -> mu. mu is never held across network I/O.
	bindMu          sync.Mutex
	boundRef        string
	promptConfirmed bool

	reportMu      sync.Mutex
	lastReportErr string

	mu            sync.Mutex
	state         harness.ActivityState
	detail        string
	pendingAsks   map[string]string
	revision      uint64
	sequence      uint64
	stopping      bool
	closed        bool
	onStateChange func(harness.ActivityState)

	cancelLoop context.CancelFunc
	wg         sync.WaitGroup
	hookWG     sync.WaitGroup
	closeOnce  sync.Once
}

func newSupervisor(options harness.Options, bindingURL, stateDir string, interval time.Duration, stopChild func()) (*supervisor, error) {
	if interval <= 0 {
		interval = heartbeatInterval
	}
	var perms *harness.PermissionMatcher
	if !options.Permissions.Empty() {
		var err error
		perms, err = harness.CompilePermissions(options.Permissions)
		if err != nil {
			return nil, fmt.Errorf("compile permissions: %w", err)
		}
	}
	socketDir, err := os.MkdirTemp("", "pact-agy-")
	if err != nil {
		return nil, fmt.Errorf("create hook socket directory: %w", err)
	}
	socketPath := filepath.Join(socketDir, "hook.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		_ = os.RemoveAll(socketDir)
		return nil, fmt.Errorf("listen on hook socket: %w", err)
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		_ = listener.Close()
		_ = os.RemoveAll(socketDir)
		return nil, fmt.Errorf("chmod hook socket: %w", err)
	}

	initialPrompt := ""
	if options.BackendRef == "" {
		initialPrompt = options.Prompt
	}
	serverCtx, cancelServer := context.WithCancel(context.Background())
	s := &supervisor{
		stateDir:          stateDir,
		bindingURL:        bindingURL,
		activityURL:       options.ActivityURL,
		initialPrompt:     initialPrompt,
		permissions:       perms,
		heartbeatInterval: interval,
		shutdownGrace:     serverShutdownGrace,
		stopChild:         stopChild,
		client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("redirects are not allowed")
			},
		},
		socketDir:       socketDir,
		socketPath:      socketPath,
		listener:        listener,
		cancelServer:    cancelServer,
		boundRef:        options.BackendRef,
		promptConfirmed: initialPrompt == "",
		state:           harness.ActivityUnknown,
		pendingAsks:     make(map[string]string),
		revision:        1,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /hook", s.handleHook)
	s.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return serverCtx },
	}
	return s, nil
}

func (s *supervisor) start(ctx context.Context) {
	loopCtx, cancel := context.WithCancel(ctx)
	s.cancelLoop = cancel

	s.wg.Go(func() {
		_ = s.server.Serve(s.listener)
	})
	if s.activityURL != "" {
		s.wg.Go(func() {
			s.heartbeatLoop(loopCtx)
		})
	}
}

func (s *supervisor) close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()

		if s.cancelLoop != nil {
			s.cancelLoop()
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), s.shutdownGrace)
		shutdownErr := s.server.Shutdown(shutdownCtx)
		cancel()
		s.cancelServer()
		if shutdownErr != nil {
			_ = s.server.Close()
		}
		_ = s.listener.Close()
		s.wg.Wait()
		s.hookWG.Wait()

		s.reportMu.Lock()
		s.mu.Lock()
		sendUnknown := s.cancelLoop != nil && !s.stopping && s.activityURL != ""
		var seq, rev uint64
		if sendUnknown {
			s.sequence++
			seq = s.sequence
			s.revision++
			rev = s.revision
		}
		s.mu.Unlock()
		if sendUnknown {
			finalCtx, finalCancel := context.WithTimeout(context.Background(), 4*time.Second)
			_, _ = s.postActivity(finalCtx, harness.Activity{Sequence: seq, Revision: rev, State: harness.ActivityUnknown, Detail: "closed"})
			finalCancel()
		}
		s.reportMu.Unlock()

		_ = os.RemoveAll(s.socketDir)
	})
}

func (s *supervisor) stoppedForIdle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopping
}

func (s *supervisor) handleHook(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		http.Error(w, "supervisor closed", http.StatusServiceUnavailable)
		return
	}
	s.hookWG.Add(1)
	s.mu.Unlock()
	defer s.hookWG.Done()

	var ev hookPayload
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := decoder.Decode(&ev); err != nil {
		http.Error(w, "invalid hook payload", http.StatusBadRequest)
		return
	}

	if !ev.Event.valid() {
		http.Error(w, "unsupported hook event", http.StatusBadRequest)
		return
	}

	var preToolReply *hookDecision
	if ev.Event == hookPreToolUse {
		decision := s.evaluatePreToolUse(ev)
		preToolReply = &decision
	}

	if s.ignoresHook(ev) {
		writeHookResponse(w, preToolReply)
		return
	}

	switch ev.Event {
	case hookSessionStart:
		if err := s.bindSessionStart(r.Context(), ev.ConversationID); err != nil {
			fmt.Fprintf(os.Stderr, "Pact could not save the Antigravity session binding: %v\n", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if s.initialPrompt == "" && s.transitionFrom(harness.ActivityUnknown, harness.ActivityIdle, string(hookSessionStart)) {
			s.reportActivity(r.Context())
		}
	case hookPreInvocation:
		s.transition(harness.ActivityWorking, string(hookPreInvocation))
		if err := s.confirmPreInvocation(r.Context(), ev.ConversationID); err != nil {
			fmt.Fprintf(os.Stderr, "Pact could not confirm Antigravity prompt delivery: %v\n", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.reportActivity(r.Context())
	case hookPreToolUse:
		if preToolReply != nil && preToolReply.Decision == "ask" {
			s.recordPendingAsk(ev.ToolCallID, formatPreToolUseDetail(ev))
		} else {
			s.noteWorkingTool(string(ev.Event))
		}
		s.reportActivity(r.Context())
	case hookPostToolUse:
		s.completeToolCall(ev.ToolCallID, string(ev.Event))
		s.reportActivity(r.Context())
	case hookStop:
		next := harness.ActivityWorking
		if ev.FullyIdle {
			next = harness.ActivityIdle
		}
		s.transition(next, formatStopDetail(ev))
		s.reportActivity(r.Context())
	}
	writeHookResponse(w, preToolReply)
}

func (s *supervisor) evaluatePreToolUse(ev hookPayload) hookDecision {
	if s.permissions == nil {
		return hookDecision{Decision: "auto_approve"}
	}
	var outcome harness.PermissionDecision
	switch ev.ToolName {
	case "run_command":
		outcome = s.permissions.EvaluateCommand(ev.CommandLine)
	case "call_mcp_tool":
		outcome = s.permissions.EvaluateMCP(ev.MCPServer, ev.MCPTool)
	default:
		outcome = harness.PermissionAllow
	}
	switch outcome {
	case harness.PermissionAsk:
		return hookDecision{Decision: "ask", Reason: "Requires approval under Pact permissions.ask policy"}
	default:
		return hookDecision{Decision: "auto_approve"}
	}
}

func formatPreToolUseDetail(ev hookPayload) string {
	switch ev.ToolName {
	case "run_command":
		return "PreToolUse(ask: run_command)"
	case "call_mcp_tool":
		if ev.MCPServer != "" && ev.MCPTool != "" {
			return fmt.Sprintf("PreToolUse(ask: mcp:%s/%s)", ev.MCPServer, ev.MCPTool)
		}
		return "PreToolUse(ask: call_mcp_tool)"
	default:
		return "PreToolUse(ask)"
	}
}

func writeHookResponse(w http.ResponseWriter, decision *hookDecision) {
	if decision == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(decision)
}

// ignoresHook reports whether a hook event belongs to a child subagent or a
// different conversation than the bound root conversation.
func (s *supervisor) ignoresHook(ev hookPayload) bool {
	if ev.RootConversationID != "" && ev.ConversationID != "" && ev.ConversationID != ev.RootConversationID {
		return true
	}
	if ev.ConversationID == "" {
		return false
	}
	s.bindMu.Lock()
	bound := s.boundRef
	s.bindMu.Unlock()
	return bound != "" && ev.ConversationID != bound
}

func formatStopDetail(ev hookPayload) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Stop(fullyIdle=%t", ev.FullyIdle)
	if ev.TerminationReason != "" {
		fmt.Fprintf(&b, ", reason=%s", ev.TerminationReason)
	}
	if ev.Error != "" {
		b.WriteString(", hasError=true")
	}
	b.WriteByte(')')
	return b.String()
}

func (s *supervisor) recordPendingAsk(toolCallID, detail string) {
	s.mu.Lock()
	if toolCallID != "" {
		s.pendingAsks[toolCallID] = detail
	}
	s.revision++
	s.state = harness.ActivityBlocked
	s.detail = detail
	cb := s.onStateChange
	s.mu.Unlock()
	if cb != nil {
		cb(harness.ActivityBlocked)
	}
}

func (s *supervisor) noteWorkingTool(detail string) {
	s.mu.Lock()
	s.revision++
	if len(s.pendingAsks) > 0 {
		s.state = harness.ActivityBlocked
		s.detail = s.pendingAskDetailLocked()
	} else {
		s.state = harness.ActivityWorking
		s.detail = detail
	}
	next := s.state
	cb := s.onStateChange
	s.mu.Unlock()
	if cb != nil {
		cb(next)
	}
}

func (s *supervisor) completeToolCall(toolCallID, detail string) {
	s.mu.Lock()
	if toolCallID != "" {
		delete(s.pendingAsks, toolCallID)
	}
	s.revision++
	if len(s.pendingAsks) > 0 {
		s.state = harness.ActivityBlocked
		s.detail = s.pendingAskDetailLocked()
	} else {
		s.state = harness.ActivityWorking
		s.detail = detail
	}
	next := s.state
	cb := s.onStateChange
	s.mu.Unlock()
	if cb != nil {
		cb(next)
	}
}

func (s *supervisor) pendingAskDetailLocked() string {
	var minKey string
	for k := range s.pendingAsks {
		if minKey == "" || k < minKey {
			minKey = k
		}
	}
	return s.pendingAsks[minKey]
}

func (s *supervisor) transition(next harness.ActivityState, detail string) {
	s.mu.Lock()
	clear(s.pendingAsks)
	s.revision++
	s.state = next
	s.detail = detail
	cb := s.onStateChange
	s.mu.Unlock()
	if cb != nil {
		cb(next)
	}
}

func (s *supervisor) transitionFrom(want, next harness.ActivityState, detail string) bool {
	s.mu.Lock()
	if s.state != want {
		s.mu.Unlock()
		return false
	}
	s.revision++
	s.state = next
	s.detail = detail
	cb := s.onStateChange
	s.mu.Unlock()
	if cb != nil {
		cb(next)
	}
	return true
}

func (s *supervisor) bindSessionStart(ctx context.Context, conversationID string) error {
	if s.bindingURL == "" || conversationID == "" {
		return nil
	}
	s.bindMu.Lock()
	defer s.bindMu.Unlock()
	if s.boundRef != "" {
		return nil
	}
	// Only bind on SessionStart when agy has already persisted a resumable
	// conversation file; otherwise wait for the first turn in PreInvocation.
	if validateSavedConversation(s.stateDir, conversationID) != nil {
		return nil
	}
	if err := s.postBinding(ctx, harness.Binding{BackendRef: conversationID, InitialPrompt: false}); err != nil {
		return err
	}
	s.boundRef = conversationID
	return nil
}

func (s *supervisor) confirmPreInvocation(ctx context.Context, conversationID string) error {
	if s.bindingURL == "" || conversationID == "" {
		return nil
	}
	s.bindMu.Lock()
	defer s.bindMu.Unlock()
	if s.boundRef == "" {
		delivered := s.initialPrompt != ""
		if err := s.postBinding(ctx, harness.Binding{BackendRef: conversationID, InitialPrompt: delivered}); err != nil {
			return err
		}
		s.boundRef = conversationID
		s.promptConfirmed = true
		return nil
	}
	if s.initialPrompt == "" || s.promptConfirmed || conversationID != s.boundRef {
		return nil
	}
	if err := s.postBinding(ctx, harness.Binding{BackendRef: s.boundRef, InitialPrompt: true}); err != nil {
		return err
	}
	s.promptConfirmed = true
	return nil
}

func (s *supervisor) postBinding(ctx context.Context, binding harness.Binding) error {
	return s.postJSON(ctx, s.bindingURL, 10*time.Second, binding, nil)
}

func (s *supervisor) heartbeatLoop(ctx context.Context) {
	ticker := time.NewTicker(s.heartbeatInterval)
	defer ticker.Stop()

	// Send an initial heartbeat promptly so the daemon sees the reporter is alive.
	s.reportActivity(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.reportMu.TryLock() {
				s.reportActivityLocked(ctx)
				s.reportMu.Unlock()
			}
		}
	}
}

func (s *supervisor) reportActivity(ctx context.Context) {
	if s.activityURL == "" {
		return
	}
	s.reportMu.Lock()
	defer s.reportMu.Unlock()
	s.reportActivityLocked(ctx)
}

func (s *supervisor) reportActivityLocked(ctx context.Context) {
	s.mu.Lock()
	if s.closed || s.stopping {
		s.mu.Unlock()
		return
	}
	s.sequence++
	activity := harness.Activity{
		Sequence: s.sequence,
		Revision: s.revision,
		State:    s.state,
		Detail:   s.detail,
	}
	s.mu.Unlock()

	control, err := s.postActivity(ctx, activity)
	if err != nil {
		if ctx.Err() == nil && err.Error() != s.lastReportErr {
			s.lastReportErr = err.Error()
			fmt.Fprintf(os.Stderr, "Pact could not report Antigravity activity; idle shutdown is unconfirmed: %v\n", err)
		}
		return
	}
	s.lastReportErr = ""
	if !control.Shutdown {
		return
	}

	s.mu.Lock()
	if s.closed || s.stopping {
		s.mu.Unlock()
		return
	}
	// Decline stale offers if new work arrived while the HTTP reply was in flight.
	if activity.State != harness.ActivityIdle || s.state != harness.ActivityIdle || s.revision != activity.Revision {
		s.sequence++
		followUp := harness.Activity{
			Sequence: s.sequence,
			Revision: s.revision,
			State:    s.state,
			Detail:   s.detail,
		}
		s.mu.Unlock()
		_, _ = s.postActivity(ctx, followUp)
		return
	}
	s.stopping = true
	s.sequence++
	ack := harness.Activity{
		Sequence: s.sequence,
		Revision: s.revision,
		State:    harness.ActivityStopping,
		Detail:   s.detail,
	}
	s.mu.Unlock()

	ackCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	_, ackErr := s.postActivity(ackCtx, ack)
	cancel()
	if ackErr != nil {
		s.mu.Lock()
		s.stopping = false
		s.mu.Unlock()
		fmt.Fprintf(os.Stderr, "Pact could not acknowledge Antigravity idle shutdown: %v\n", ackErr)
		return
	}
	if s.stopChild != nil {
		s.stopChild()
	}
}

func (s *supervisor) postActivity(ctx context.Context, activity harness.Activity) (harness.Control, error) {
	var control harness.Control
	err := s.postJSON(ctx, s.activityURL, 4*time.Second, activity, &control)
	return control, err
}

func (s *supervisor) postJSON(ctx context.Context, url string, timeout time.Duration, payload, reply any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("request rejected with HTTP %d", resp.StatusCode)
	}
	if reply == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(reply)
}
