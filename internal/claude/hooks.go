package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alexghr/pact/internal/harness"
)

func hookSettings(bin, socket string, ask bool) map[string]any {
	hooks := make(map[string]any)
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "Stop", "StopFailure", "Interrupt", "SessionEnd", "PreToolUse"} {
		handler := map[string]any{"type": "command", "command": bin, "args": []string{"claude-hook", socket}, "timeout": 4}
		group := map[string]any{"hooks": []any{handler}}
		switch event {
		case "SessionStart":
			group["matcher"] = "startup|resume|clear"
		case "UserPromptSubmit":
			handler["onFailure"] = "block"
		case "PreToolUse":
			if !ask {
				continue
			}
			handler["onFailure"] = "block"
		}
		hooks[event] = []any{group}
	}
	return hooks
}

// RunHook forwards a native hook payload to the adapter supervising this TUI.
func RunHook(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) != 1 {
		return errors.New("expected Claude Code hook socket path")
	}
	client := http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", args[0])
		},
	}, CheckRedirect: noRedirect}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://pact/hook", in)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("native Claude Code hook rejected: %s", resp.Status)
	}
	_, err = io.Copy(out, resp.Body)
	return err
}

func serveHooks(s *supervisor) (string, func(), error) {
	dir, err := os.MkdirTemp("", "pact-claude-")
	if err != nil {
		return "", nil, err
	}
	socket := filepath.Join(dir, "hook.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /hook", s.handleHook)
	server := &http.Server{Handler: mux, ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return socket, func() {
		_ = server.Close()
		_ = listener.Close()
		_ = os.RemoveAll(dir)
	}, nil
}

// A hook provides the active native session ID and transcript path; only the first
// conversation may supply Pact's durable binding, even after /clear or /resume.
type hookEvent struct {
	Name       string          `json:"hook_event_name"`
	Session    string          `json:"session_id"`
	Transcript string          `json:"transcript_path"`
	Prompt     string          `json:"prompt"`
	PromptID   string          `json:"prompt_id"`
	Mode       string          `json:"permission_mode"`
	Tool       string          `json:"tool_name"`
	Background []struct{}      `json:"background_tasks"`
	Scheduled  []struct{}      `json:"session_crons"`
	ToolInput  json.RawMessage `json:"tool_input"`
	MCPServer  struct {
		Name string `json:"name"`
	} `json:"mcp_server"`
}

type supervisor struct {
	bindingURL, activityURL, initialPrompt string
	permissions                            *harness.PermissionMatcher
	stop                                   chan struct{}
	sessionFile                            string

	mu                                  sync.Mutex
	first, transcript, active, promptID string
	submitted, bound, sawStop           bool
	turnErr                             error
	state                               harness.ActivityState
	statusUpdatedAt                     int64
	revision                            uint64
	sequence                            uint64 // owned by reportLoop
}

func (s *supervisor) handleHook(w http.ResponseWriter, r *http.Request) {
	var e hookEvent
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&e) != nil || strings.TrimSpace(e.Session) == "" {
		http.Error(w, "invalid Claude Code hook", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == harness.ActivityStopping {
		// SIGTERM triggers SessionEnd. Acknowledge it without undoing shutdown.
		if e.Name == "SessionEnd" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, "execution is stopping", http.StatusConflict)
		return
	}
	if e.Name == "PreToolUse" {
		decision := s.toolDecision(e)
		// Leave interactive tools and plan-mode restrictions to Claude.
		interactive := e.Tool == "AskUserQuestion" || e.Tool == "ExitPlanMode" || e.Tool == "EnterPlanMode"
		if decision == harness.PermissionAllow && (e.Mode == "plan" || interactive) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if decision != harness.PermissionAllow {
			_, _ = io.WriteString(w, `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"ask","permissionDecisionReason":"Requires approval under Pact permissions.ask policy"}}`)
		} else {
			_, _ = io.WriteString(w, `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow"}}`)
		}
		return
	}
	if e.Name == "SessionStart" {
		if s.first == "" {
			s.first, s.transcript = e.Session, e.Transcript
		}
		// /clear and /resume can precede the first idle heartbeat after
		// a retry. Keep its Stop until Claude confirms idle.
		s.active, s.promptID = e.Session, ""
		s.transition(harness.ActivityIdle)
		if !s.bound && s.initialPrompt != "" && e.Session == s.first {
			s.transition(harness.ActivityUnknown)
		}
	}
	if e.Session == s.active {
		switch e.Name {
		case "UserPromptSubmit":
			s.promptID = e.PromptID
			s.sawStop = false
			s.transition(harness.ActivityWorking)
			if e.Session == s.first && s.initialPrompt != "" && strings.TrimSpace(e.Prompt) == strings.TrimSpace(s.initialPrompt) {
				s.submitted = true
			}
		case "Stop", "StopFailure", "Interrupt":
			// Interrupt can arrive asynchronously after the next submission.
			if e.PromptID != s.promptID {
				break
			}
			s.sawStop = e.Name == "Stop"
			if e.Name == "StopFailure" {
				s.turnErr = errors.New("last Claude Code turn failed (StopFailure)")
			}
			if len(e.Background) != 0 || len(e.Scheduled) != 0 {
				s.transition(harness.ActivityWorking)
			} else {
				s.transition(harness.ActivityIdle)
			}
		case "SessionEnd":
			s.active = ""
			s.transition(harness.ActivityUnknown)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *supervisor) toolDecision(e hookEvent) harness.PermissionDecision {
	// Request approval when we cannot identify a command or MCP target.
	if e.Tool == "" {
		return harness.PermissionAsk
	}
	if e.Tool == "Bash" {
		var input struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(e.ToolInput, &input) != nil || strings.TrimSpace(input.Command) == "" {
			return harness.PermissionAsk
		}
		return s.permissions.EvaluateCommand(input.Command)
	}
	if strings.HasPrefix(e.Tool, "mcp__") || e.MCPServer.Name != "" {
		tool, ok := strings.CutPrefix(e.Tool, "mcp__"+e.MCPServer.Name+"__")
		if !ok || e.MCPServer.Name == "" || tool == "" {
			return harness.PermissionAsk
		}
		return s.permissions.EvaluateMCP(e.MCPServer.Name, tool)
	}
	return harness.PermissionAllow
}

func (s *supervisor) transition(state harness.ActivityState) {
	s.state = state
	s.revision++
}

func (s *supervisor) reportLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.publishBinding(ctx)
			s.reportActivity(ctx)
		}
	}
}

func (s *supervisor) publishBinding(ctx context.Context) {
	s.mu.Lock()
	bound, ref, path, submitted := s.bound, s.first, s.transcript, s.submitted
	s.mu.Unlock()
	if s.bindingURL == "" || bound || ref == "" || filepath.Base(path) != ref+".jsonl" {
		return
	}
	// SessionStart and UserPromptSubmit both run before Claude creates a
	// transcript on a fresh conversation. Don't bind an unresumable session ID.
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return
	}
	if err := harness.PostBridge(ctx, s.bindingURL, 2*time.Second, harness.Binding{BackendRef: ref, InitialPrompt: submitted}, nil); err != nil {
		return
	}
	s.mu.Lock()
	s.bound = true
	s.mu.Unlock()
}

func (s *supervisor) reportActivity(ctx context.Context) {
	s.mu.Lock()
	if s.activityURL == "" || s.state == harness.ActivityStopping {
		s.mu.Unlock()
		return
	}
	state := s.activity()
	s.sequence++
	report := harness.Activity{Sequence: s.sequence, Revision: s.revision, State: state}
	s.mu.Unlock()
	var control harness.Control
	if err := harness.PostBridge(ctx, s.activityURL, 2*time.Second, report, &control); err != nil || !control.Shutdown || report.State != harness.ActivityIdle {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// New work can start while the daemon's offer is in flight.
	if s.activity() != harness.ActivityIdle || s.revision != report.Revision {
		return
	}
	s.sequence++
	report.Sequence, report.State = s.sequence, harness.ActivityStopping
	if err := harness.PostBridge(ctx, s.activityURL, 2*time.Second, report, nil); err == nil {
		s.transition(harness.ActivityStopping)
		close(s.stop)
	}
}

// Another Stop hook can continue inference without a new UserPromptSubmit.
// While supervising a child, confirm the hooks' idle state against Claude's
// own sessions/<pid>.json, e.g. {"sessionId":"…","status":"busy","statusUpdatedAt":1797112373869}.
// Called with mu held.
func (s *supervisor) activity() harness.ActivityState {
	if s.state != harness.ActivityIdle {
		return s.state
	}
	file, err := os.OpenFile(s.sessionFile, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return harness.ActivityUnknown
	}
	defer file.Close()
	var session struct {
		ID        string `json:"sessionId"`
		Status    string `json:"status"`
		UpdatedAt int64  `json:"statusUpdatedAt"`
	}
	if json.NewDecoder(io.LimitReader(file, 1<<20)).Decode(&session) != nil || session.ID != s.active {
		return harness.ActivityUnknown
	}
	// A complete busy/idle cycle can fall between two heartbeats.
	if session.UpdatedAt != s.statusUpdatedAt {
		s.statusUpdatedAt = session.UpdatedAt
		s.revision++
	}
	switch session.Status {
	case "idle":
		// Only a settled response clears a previous failure. A retry can
		// itself be interrupted after a Stop hook asks Claude to continue.
		if s.sawStop {
			s.turnErr = nil
		}
		return harness.ActivityIdle
	case "busy":
		return harness.ActivityWorking
	default:
		return harness.ActivityUnknown
	}
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
