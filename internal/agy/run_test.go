package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/harness"
)

func TestStageConfigRefreshesMCPInstructionsAndSkills(t *testing.T) {
	base := t.TempDir()
	configDir := filepath.Join(base, "config")
	instructions := filepath.Join(base, "agent-instructions.md")
	skillsDir := filepath.Join(base, "skills")
	if err := os.WriteFile(instructions, []byte("Follow Pact rules.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(skillsDir, "review-pr"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillsDir, "review-pr", "SKILL.md"), []byte("# review-pr\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pre-populate stale files/directories simulating a resumed session volume.
	if err := os.MkdirAll(filepath.Join(configDir, "skills", "stale"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "GEMINI.md"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "mcp_config.json"), []byte(`{"mcpServers":{"old":{"url":"http://stale"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	mcp := map[string]string{"forge": "http://127.0.0.1:8765/mcp/forge"}
	if err := stageConfig(configDir, instructions, skillsDir, "", mcp); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(configDir, "mcp_config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed mcpConfig
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.MCPServers) != 1 || parsed.MCPServers["forge"].URL != "http://127.0.0.1:8765/mcp/forge" {
		t.Fatalf("unexpected mcp_config.json: %s", data)
	}

	gotRules, err := os.ReadFile(filepath.Join(configDir, "GEMINI.md"))
	if err != nil || string(gotRules) != "Follow Pact rules.\n" {
		t.Fatalf("GEMINI.md content = %q, %v", gotRules, err)
	}
	gotSkill, err := os.ReadFile(filepath.Join(configDir, "skills", "review-pr", "SKILL.md"))
	if err != nil || string(gotSkill) != "# review-pr\n" {
		t.Fatalf("bundled skill unreadable through link: %q, %v", gotSkill, err)
	}

	// Extra system prompt writes a combined GEMINI.md file rather than a symlink.
	if err := stageConfig(configDir, instructions, skillsDir, "You are the Chief of Staff.", nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(configDir, "GEMINI.md"))
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("GEMINI.md with extra system prompt should be a regular file: %v, mode=%v", err, info.Mode())
	}
	combinedRules, err := os.ReadFile(filepath.Join(configDir, "GEMINI.md"))
	if err != nil || string(combinedRules) != "Follow Pact rules.\n\nYou are the Chief of Staff.\n" {
		t.Fatalf("combined GEMINI.md = %q, %v", combinedRules, err)
	}

	// Clearing MCP servers and extra system prompt restores the symlink and clears MCP entries.
	if err := stageConfig(configDir, instructions, skillsDir, "", nil); err != nil {
		t.Fatal(err)
	}
	info, err = os.Lstat(filepath.Join(configDir, "GEMINI.md"))
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("GEMINI.md without extra system prompt should be a symlink: %v, mode=%v", err, info.Mode())
	}
	emptyData, err := os.ReadFile(filepath.Join(configDir, "mcp_config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]map[string]any
	if err := json.Unmarshal(emptyData, &raw); err != nil || raw["mcpServers"] == nil || len(raw["mcpServers"]) != 0 {
		t.Fatalf("empty mcp_config.json must serialize empty object, got: %s", emptyData)
	}

	// Missing instructions or skills must fail closed.
	if err := stageConfig(configDir, filepath.Join(base, "missing.md"), skillsDir, "", nil); err == nil {
		t.Fatal("missing instructions accepted")
	}
	if err := stageConfig(configDir, instructions, filepath.Join(base, "missing-skills"), "", nil); err == nil {
		t.Fatal("missing skills accepted")
	}
}

func TestValidateSavedConversationAndResumeArgs(t *testing.T) {
	stateRoot := t.TempDir()
	convDir := filepath.Join(stateRoot, "antigravity-cli", "conversations")
	if err := os.MkdirAll(convDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(convDir, "empty.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(convDir, "saved-1.db"), []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"missing", "empty", "../escape", "sub/id", "."} {
		if err := validateSavedConversation(stateRoot, bad); err == nil {
			t.Fatalf("validateSavedConversation(%q) unexpectedly succeeded", bad)
		}
	}
	if err := validateSavedConversation(stateRoot, "saved-1"); err != nil {
		t.Fatalf("valid saved conversation rejected: %v", err)
	}
	if err := validateSavedConversation(stateRoot, ""); err != nil {
		t.Fatalf("empty backend ref rejected: %v", err)
	}

	resumedArgs := buildAgyArgs(harness.Options{BackendRef: "saved-1", Prompt: "do not replay"}, "")
	if !slices.Contains(resumedArgs, "--conversation") || slices.Contains(resumedArgs, "--prompt-interactive") {
		t.Fatalf("resumed args replayed prompt or omitted conversation: %v", resumedArgs)
	}
}

func TestWriteHooksConfigSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	if err := writeHooksConfig(path, "/usr/local/bin/pact-agent", "/tmp/pact agy/hook.sock"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]hookSpec
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	spec := parsed["pact"]
	if len(spec.SessionStart) != 1 || len(spec.PreInvocation) != 1 || len(spec.Stop) != 1 ||
		len(spec.PreToolUse) != 1 || len(spec.PreToolUse[0].Hooks) != 1 ||
		len(spec.PostToolUse) != 1 || len(spec.PostToolUse[0].Hooks) != 1 {
		t.Fatalf("unexpected hooks.json structure: %s", data)
	}
	if !strings.Contains(spec.SessionStart[0].Command, "'/tmp/pact agy/hook.sock'") {
		t.Fatalf("hook command did not quote socket path: %s", spec.SessionStart[0].Command)
	}
}

func TestSupervisorHooksBindingActivityAndIdleShutdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var (
		bindMu   sync.Mutex
		bindings []harness.Binding
	)
	bindingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b harness.Binding
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		bindMu.Lock()
		bindings = append(bindings, b)
		bindMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer bindingServer.Close()

	var (
		actMu        sync.Mutex
		activities   []harness.Activity
		holdNextIdle bool
		approveIdle  bool
		idleHeld     = make(chan struct{}, 1)
		releaseIdle  = make(chan struct{})
		stateCh      = make(chan harness.Activity, 64)
	)
	activityServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a harness.Activity
		if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		actMu.Lock()
		if len(activities) > 0 && a.Sequence <= activities[len(activities)-1].Sequence {
			actMu.Unlock()
			http.Error(w, "stale sequence", http.StatusConflict)
			return
		}
		activities = append(activities, a)
		hold := holdNextIdle && a.State == "idle"
		if hold {
			holdNextIdle = false
		}
		shutdown := approveIdle && a.State == "idle"
		actMu.Unlock()

		stateCh <- a

		if hold {
			idleHeld <- struct{}{}
			select {
			case <-releaseIdle:
			case <-ctx.Done():
				return
			}
			shutdown = true
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(harness.Control{Shutdown: shutdown})
	}))
	defer activityServer.Close()

	base := t.TempDir()
	stateRoot := filepath.Join(base, "state")
	instructions := filepath.Join(base, "agent-instructions.md")
	skillsDir := filepath.Join(base, "skills")
	onboarding := filepath.Join(base, "onboarding.json")
	if err := os.WriteFile(instructions, []byte("instructions"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(skillsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(onboarding, []byte("{\"consumerOnboardingComplete\":true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Real child subprocess that traps SIGTERM and exits 0 cleanly (matching agy).
	readyFile := filepath.Join(base, "child-ready")
	transitions := make(chan string, 32)
	runDone := make(chan error, 1)
	go func() {
		runDone <- runWithPaths(ctx, harness.Options{
			Prompt:      "Investigate failure",
			ActivityURL: activityServer.URL,
		}, bindingServer.URL, runPaths{
			stateDir:          stateRoot,
			instructionsPath:  instructions,
			skillsPath:        skillsDir,
			onboardingPath:    onboarding,
			command:           "sh",
			commandArgs:       []string{"-c", "trap 'kill $pid 2>/dev/null; exit 0' TERM; : > " + shellQuote(readyFile) + "; sleep 30 & pid=$!; wait $pid"},
			hookBinary:        "pact-agent",
			heartbeatInterval: 20 * time.Millisecond,
			onStateChange: func(state string) {
				transitions <- state
			},
		})
	}()

	// Wait for initial "unknown" heartbeat and discover the staged hook socket.
	awaitState := func(want string) harness.Activity {
		t.Helper()
		for {
			select {
			case a := <-stateCh:
				if a.State == want {
					return a
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for activity state %q", want)
				return harness.Activity{}
			}
		}
	}

	first := awaitState("unknown")
	if first.Revision != 1 {
		t.Fatalf("initial revision = %d, want 1", first.Revision)
	}

	hooksBytes, err := os.ReadFile(filepath.Join(stateRoot, "config", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hooks map[string]hookSpec
	if err := json.Unmarshal(hooksBytes, &hooks); err != nil {
		t.Fatal(err)
	}
	cmdParts := strings.Split(hooks["pact"].SessionStart[0].Command, "'")
	socketPath := cmdParts[len(cmdParts)-2]

	invokeHook := func(event, stdinJSON string) string {
		t.Helper()
		var out bytes.Buffer
		if err := RunHook(ctx, []string{event, socketPath}, strings.NewReader(stdinJSON), &out); err != nil {
			t.Fatalf("RunHook(%s): %v", event, err)
		}
		return strings.TrimSpace(out.String())
	}

	// Write-once SessionStart binding.
	if got := invokeHook("SessionStart", `{"conversationId":"conv-1"}`); got != "{}" {
		t.Fatalf("SessionStart reply = %q, want {}", got)
	}
	if got := invokeHook("SessionStart", `{"conversationId":"conv-2"}`); got != "{}" {
		t.Fatalf("second SessionStart reply = %q, want {}", got)
	}

	// PreInvocation for an unbound conversation does not confirm initialPrompt.
	if got := invokeHook("PreInvocation", `{"conversationId":"conv-2"}`); got != "{}" {
		t.Fatalf("PreInvocation reply = %q, want {}", got)
	}
	// First PreInvocation for bound conversation confirms initialPrompt once.
	if got := invokeHook("PreInvocation", `{"conversationId":"conv-1"}`); got != "{}" {
		t.Fatalf("PreInvocation reply = %q, want {}", got)
	}
	if got := invokeHook("PreInvocation", `{"conversationId":"conv-1"}`); got != "{}" {
		t.Fatalf("repeat PreInvocation reply = %q, want {}", got)
	}

	bindMu.Lock()
	gotBindings := append([]harness.Binding(nil), bindings...)
	bindMu.Unlock()
	wantBindings := []harness.Binding{
		{BackendRef: "conv-1", InitialPrompt: false},
		{BackendRef: "conv-1", InitialPrompt: true},
	}
	if !slices.Equal(gotBindings, wantBindings) {
		t.Fatalf("bindings = %+v, want %+v", gotBindings, wantBindings)
	}

	// PreToolUse returns allow decision; PostToolUse returns {}; both keep state working.
	if got := invokeHook("PreToolUse", `{"conversationId":"conv-1"}`); got != `{"decision":"allow"}` {
		t.Fatalf("PreToolUse reply = %q, want allow", got)
	}
	if got := invokeHook("PostToolUse", `{"conversationId":"conv-1"}`); got != "{}" {
		t.Fatalf("PostToolUse reply = %q, want {}", got)
	}

	// Stop with fullyIdle: false stays working.
	if got := invokeHook("Stop", `{"conversationId":"conv-1","fullyIdle":false}`); got != "{}" {
		t.Fatalf("Stop(fullyIdle=false) reply = %q, want {}", got)
	}
	awaitState("working")

	// Race guard: hold an idle reply, bump revision with PreToolUse, then send Shutdown: true.
	actMu.Lock()
	holdNextIdle = true
	actMu.Unlock()

	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		invokeHook("Stop", `{"conversationId":"conv-1","fullyIdle":true}`)
	}()

	select {
	case <-idleHeld:
	case <-ctx.Done():
		t.Fatal("idle report did not reach handler")
	}

	// Drain prior transitions before testing the idle/working race.
	for len(transitions) > 0 {
		<-transitions
	}

	// Fire new work while the idle reply is in flight.
	toolDone := make(chan struct{})
	go func() {
		defer close(toolDone)
		invokeHook("PreToolUse", `{"conversationId":"conv-1"}`)
	}()

	// Release the stale idle offer only after PreToolUse has updated supervisor state.
	select {
	case got := <-transitions:
		if got != "working" {
			t.Fatalf("unexpected transition %q while racing idle offer", got)
		}
	case <-ctx.Done():
		t.Fatal("PreToolUse did not transition supervisor to working")
	}
	close(releaseIdle)
	<-stopDone
	<-toolDone

	// Child must still be running and must have reported "working" without "stopping".
	select {
	case err := <-runDone:
		t.Fatalf("stale idle offer terminated running child: %v", err)
	default:
	}
	awaitState("working")

	// Wait for child to install its SIGTERM handler before approving idle shutdown.
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("child subprocess did not become ready")
		case <-time.After(5 * time.Millisecond):
		}
	}

	// Now approve shutdown on steady idle.
	actMu.Lock()
	approveIdle = true
	actMu.Unlock()

	invokeHook("Stop", `{"conversationId":"conv-1","fullyIdle":true}`)
	awaitState("stopping")

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("clean idle shutdown returned error: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("child did not exit after idle shutdown SIGTERM")
	}
}
