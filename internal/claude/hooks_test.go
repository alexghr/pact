package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/alexghr/pact/internal/harness"
)

const firstSession = "00000000-0000-4000-8000-000000000001"

func sendHook(ctx context.Context, socket string, payload map[string]any) (string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	err = RunHook(ctx, []string{socket}, bytes.NewReader(body), &out)
	return out.String(), err
}

func TestHooksBindOnlyTheFirstDurableConversation(t *testing.T) {
	bindings := make(chan harness.Binding, 4)
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var binding harness.Binding
		if err := json.NewDecoder(r.Body).Decode(&binding); err != nil {
			t.Error(err)
		}
		bindings <- binding
		w.WriteHeader(http.StatusNoContent)
	}))
	defer bridge.Close()
	s := &supervisor{bindingURL: bridge.URL, initialPrompt: "review the code"}
	socket, cleanup, err := serveHooks(s)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	other := "00000000-0000-4000-8000-000000000002"
	dir := t.TempDir()
	emit := func(event, id string) {
		t.Helper()
		if _, err := sendHook(t.Context(), socket, map[string]any{
			"hook_event_name": event, "session_id": id, "transcript_path": filepath.Join(dir, id+".jsonl"),
			"prompt": s.initialPrompt,
		}); err != nil {
			t.Fatal(err)
		}
	}

	emit("SessionStart", firstSession)
	emit("UserPromptSubmit", firstSession)
	s.publishBinding(t.Context()) // Native hooks have run, but no file exists yet.
	if len(bindings) != 0 {
		t.Fatal("bound a conversation before its transcript existed")
	}
	for _, id := range []string{firstSession, other} {
		if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	emit("SessionStart", other) // /clear or /resume before the binding heartbeat.
	s.publishBinding(t.Context())
	s.publishBinding(t.Context())
	if len(bindings) != 1 {
		t.Fatalf("got %d bindings, want one", len(bindings))
	}
	if binding := <-bindings; binding.BackendRef != firstSession || !binding.InitialPrompt {
		t.Fatalf("binding = %+v, want first conversation with delivery confirmed", binding)
	}
}

func TestHooksDeclineIdleShutdownWhenANewTurnStarts(t *testing.T) {
	s := &supervisor{stop: make(chan struct{}), sessionFile: filepath.Join(t.TempDir(), "session.json")}
	setStatus := func(status string) {
		t.Helper()
		if err := writeProfileJSON(s.sessionFile, map[string]string{"sessionId": firstSession, "status": status}); err != nil {
			t.Fatal(err)
		}
	}
	socket, cleanup, err := serveHooks(s)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	emit := func(ctx context.Context, event string) error {
		_, err := sendHook(ctx, socket, map[string]any{"hook_event_name": event, "session_id": firstSession})
		return err
	}
	var offered atomic.Bool
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var activity harness.Activity
		if err := json.NewDecoder(r.Body).Decode(&activity); err != nil {
			t.Error(err)
		}
		if activity.State == harness.ActivityIdle && !offered.Swap(true) {
			if err := emit(r.Context(), "UserPromptSubmit"); err != nil {
				t.Error(err)
			}
		}
		_ = json.NewEncoder(w).Encode(harness.Control{Shutdown: activity.State == harness.ActivityIdle})
	}))
	defer bridge.Close()
	s.activityURL = bridge.URL

	if err := emit(t.Context(), "SessionStart"); err != nil {
		t.Fatal(err)
	}
	setStatus("idle")
	s.reportActivity(t.Context())
	if !offered.Load() {
		t.Fatal("initial idle session did not receive a shutdown offer")
	}
	select {
	case <-s.stop:
		t.Fatal("idle offer stopped a newly started turn")
	default:
	}
	// Another Stop hook blocks completion and Claude continues the same prompt.
	setStatus("busy")
	if err := emit(t.Context(), "Stop"); err != nil {
		t.Fatal(err)
	}
	s.reportActivity(t.Context())
	select {
	case <-s.stop:
		t.Fatal("Stop permitted shutdown during continued inference")
	default:
	}
	setStatus("idle")
	s.reportActivity(t.Context())
	select {
	case <-s.stop:
	default:
		t.Fatal("completed turn did not permit idle shutdown")
	}
	if err := emit(t.Context(), "SessionEnd"); err != nil {
		t.Fatalf("Claude could not finish idle shutdown: %v", err)
	}
	if err := emit(t.Context(), "UserPromptSubmit"); err == nil {
		t.Fatal("accepted a new turn during shutdown")
	}
}

func TestRetryOutcomeSurvivesClearBeforeHeartbeat(t *testing.T) {
	const nextSession = "00000000-0000-4000-8000-000000000002"
	for _, outcome := range []string{"Stop", "Interrupt"} {
		t.Run(outcome, func(t *testing.T) {
			s := &supervisor{sessionFile: filepath.Join(t.TempDir(), "session.json")}
			socket, cleanup, err := serveHooks(s)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			emit := func(event, session, prompt string) {
				t.Helper()
				if _, err := sendHook(t.Context(), socket, map[string]any{
					"hook_event_name": event, "session_id": session, "prompt_id": prompt,
				}); err != nil {
					t.Fatal(err)
				}
			}

			emit("SessionStart", firstSession, "")
			emit("UserPromptSubmit", firstSession, "original")
			emit("StopFailure", firstSession, "original")
			emit("UserPromptSubmit", firstSession, "retry")
			emit("Stop", firstSession, "retry")
			if outcome == "Interrupt" {
				// Another Stop hook continued the retry before it was interrupted.
				emit("Interrupt", firstSession, "retry")
			}
			emit("SessionEnd", firstSession, "")
			emit("SessionStart", nextSession, "")
			if err := writeProfileJSON(s.sessionFile, map[string]string{"sessionId": nextSession, "status": "idle"}); err != nil {
				t.Fatal(err)
			}

			s.mu.Lock()
			defer s.mu.Unlock()
			if state := s.activity(); state != harness.ActivityIdle {
				t.Fatalf("activity after /clear = %s, want idle", state)
			}
			wantFailure := outcome == "Interrupt"
			if (s.turnErr != nil) != wantFailure {
				t.Fatalf("idle exit error = %v, want failure: %t", s.turnErr, wantFailure)
			}
		})
	}
}

func TestHooksApplyPactPermissions(t *testing.T) {
	permissions, err := harness.CompilePermissions(harness.Permissions{
		MCP: harness.MCPPermissions{
			Ask: map[string][]string{"team__tools": {`^write$`}},
		},
		Commands: harness.CommandPermissions{
			Ask: []string{`^git push\b`},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	socket, cleanup, err := serveHooks(&supervisor{permissions: permissions})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for _, tc := range []struct {
		tool, server string
		input        any
		want         string
	}{
		{"mcp__team__tools__write", "team__tools", map[string]int{"command": 42}, "ask"},
		{"mcp__team__tools__read", "team__tools", map[string]int{"command": 42}, "allow"},
		{"mcp__team__tools__read", "", nil, "ask"},
		{"Bash", "", map[string]string{"command": "git push origin main"}, "ask"},
		{"Bash", "", map[string]string{"command": "git status"}, "allow"},
		{"Bash", "", map[string]int{"command": 42}, "ask"},
		{"Bash", "", nil, "ask"},
	} {
		payload := map[string]any{"hook_event_name": "PreToolUse", "session_id": firstSession, "tool_name": tc.tool}
		if tc.server != "" {
			payload["mcp_server"] = map[string]string{"name": tc.server}
		}
		if tc.input != nil {
			payload["tool_input"] = tc.input
		}
		out, err := sendHook(t.Context(), socket, payload)
		if err != nil {
			t.Fatal(err)
		}
		var reply struct {
			Output struct {
				Decision string `json:"permissionDecision"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal([]byte(out), &reply); err != nil || reply.Output.Decision != tc.want {
			t.Errorf("hook for %v returned %q, want %s", payload, out, tc.want)
		}
	}
}
