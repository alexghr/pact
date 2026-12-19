package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

	// Re-staging a resumed session volume replaces GEMINI.md without duplicating
	// base instructions or session metadata.
	const sessionMeta = "# Pact session\n\n- Session ID: 42\n- Resume: `pact resume 42`"
	if err := stageConfig(configDir, instructions, skillsDir, sessionMeta, nil); err != nil {
		t.Fatal(err)
	}
	if err := stageConfig(configDir, instructions, skillsDir, sessionMeta, nil); err != nil {
		t.Fatal(err)
	}
	resumedRules, err := os.ReadFile(filepath.Join(configDir, "GEMINI.md"))
	if err != nil || string(resumedRules) != "Follow Pact rules.\n\n"+sessionMeta+"\n" {
		t.Fatalf("resumed GEMINI.md = %q, %v", resumedRules, err)
	}

	// Clearing MCP servers and extra system prompt restores the symlink and clears MCP entries.
	if err := stageConfig(configDir, instructions, skillsDir, " \n\t ", nil); err != nil {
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

	for _, bad := range []string{"missing", "empty", "../escape", "sub/id", "sub\\id", "/", "\\", ".", ".."} {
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
	if !slices.Contains(resumedArgs, "--dangerously-skip-permissions") {
		t.Fatalf("empty permissions should pass --dangerously-skip-permissions: %v", resumedArgs)
	}

	gatedArgs := buildAgyArgs(harness.Options{
		Permissions: harness.Permissions{Commands: harness.CommandPermissions{Ask: []string{"git push"}}},
	}, "")
	if slices.Contains(gatedArgs, "--dangerously-skip-permissions") {
		t.Fatalf("non-empty permissions must omit --dangerously-skip-permissions: %v", gatedArgs)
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
	bindings := newBindingRecorder(t)
	activities := newActivityRecorder(t)

	transitions := make(chan harness.ActivityState, 32)
	child := startSupervisedChild(t, ctx, cancel, harness.Options{Prompt: "Investigate failure"}, bindings.server.URL, activities,
		func(stateRoot string) { writeTestConversationDB(t, stateRoot, "conv-1", []byte("sqlite")) },
		nil,
		func(state harness.ActivityState) { transitions <- state },
	)

	first := activities.await(t, ctx, "initial unknown heartbeat", func(a harness.Activity) bool { return a.State == "unknown" })
	if first.Revision != 1 {
		t.Fatalf("initial revision = %d, want 1", first.Revision)
	}
	socketPath := readHookSocketPath(t, child.stateRoot)
	invokeHook := func(event, stdinJSON string) string {
		t.Helper()
		got, err := invokeHookErr(ctx, socketPath, event, stdinJSON)
		if err != nil {
			t.Fatalf("RunHook(%s): %v", event, err)
		}
		return got
	}

	// A child subagent hook arriving before root binds must not claim the
	// binding or mutate root state.
	if got := invokeHook("PreInvocation", `{"conversationId":"sub-early","rootConversationId":"conv-1"}`); got != "{}" {
		t.Fatalf("early child PreInvocation reply = %q, want {}", got)
	}
	if got := invokeHook("Stop", `{"conversationId":"sub-early","rootConversationId":"conv-1","fullyIdle":true}`); got != "{}" {
		t.Fatalf("early child Stop reply = %q, want {}", got)
	}
	if got := bindings.snapshot(); len(got) != 0 {
		t.Fatalf("early child hooks unexpectedly bound session: %+v", got)
	}
	if gotRev := activities.latestRevision(); gotRev != 1 {
		t.Fatalf("early child hooks mutated initial revision = %d, want 1", gotRev)
	}

	// Write-once SessionStart binding when a nonempty .db exists.
	if got := invokeHook("SessionStart", `{"conversationId":"conv-1"}`); got != "{}" {
		t.Fatalf("SessionStart reply = %q, want {}", got)
	}
	if got := invokeHook("SessionStart", `{"conversationId":"conv-2"}`); got != "{}" {
		t.Fatalf("second SessionStart reply = %q, want {}", got)
	}

	// PreInvocation for an unbound conversation does not confirm initialPrompt;
	// bound PreInvocation confirms once even with >1 MiB stdin.
	if got := invokeHook("PreInvocation", `{"conversationId":"conv-2"}`); got != "{}" {
		t.Fatalf("PreInvocation reply = %q, want {}", got)
	}
	largeBlob := strings.Repeat("x", (1<<20)+4096)
	if got := invokeHook("PreInvocation", `{"lastUserInput":"`+largeBlob+`","conversationId":"conv-1"}`); got != "{}" {
		t.Fatalf("large PreInvocation reply = %q, want {}", got)
	}
	if got := invokeHook("PreInvocation", `{"conversationId":"conv-1"}`); got != "{}" {
		t.Fatalf("repeat PreInvocation reply = %q, want {}", got)
	}
	wantBindings := []harness.Binding{
		{BackendRef: "conv-1", InitialPrompt: false},
		{BackendRef: "conv-1", InitialPrompt: true},
	}
	if got := bindings.snapshot(); !slices.Equal(got, wantBindings) {
		t.Fatalf("bindings = %+v, want %+v", got, wantBindings)
	}

	// PreToolUse returns auto_approve and PostToolUse returns {} even for payloads > 1 MiB.
	if got := invokeHook("PreToolUse", `{"toolCall":{"args":{"Content":"`+largeBlob+`"}}}`); got != `{"decision":"auto_approve"}` {
		t.Fatalf("large PreToolUse reply = %q, want auto_approve", got)
	}
	if got := invokeHook("PostToolUse", `{"toolCall":{"args":{"Content":"`+largeBlob+`"}}}`); got != "{}" {
		t.Fatalf("large PostToolUse reply = %q, want {}", got)
	}

	// Stop with fullyIdle: false bumps revision, preserves detail, and stays working.
	revBeforeStop := activities.latestRevision()
	if got := invokeHook("Stop", `{"conversationId":"conv-1","fullyIdle":false,"terminationReason":"NO_TOOL_CALL"}`); got != "{}" {
		t.Fatalf("Stop(fullyIdle=false) reply = %q, want {}", got)
	}
	afterPartialStop := activities.await(t, ctx, "post-Stop(fullyIdle=false)", func(a harness.Activity) bool {
		return a.Revision > revBeforeStop
	})
	if afterPartialStop.State != "working" || afterPartialStop.Detail != "Stop(fullyIdle=false, reason=NO_TOOL_CALL)" {
		t.Fatalf("Stop(fullyIdle=false) = %+v, want working with Stop detail", afterPartialStop)
	}

	// Child subagent hooks must not bind, mutate root state/revision, or trigger
	// idle shutdown, while PreToolUse still returns allow.
	revBeforeChild := activities.latestRevision()
	if got := invokeHook("SessionStart", `{"conversationId":"sub-1","rootConversationId":"conv-1"}`); got != "{}" {
		t.Fatalf("child SessionStart reply = %q, want {}", got)
	}
	if got := invokeHook("PreInvocation", `{"conversationId":"sub-1","rootConversationId":"conv-1"}`); got != "{}" {
		t.Fatalf("child PreInvocation reply = %q, want {}", got)
	}
	if got := invokeHook("PreToolUse", `{"toolCall":{"args":{"Content":"`+largeBlob+`"}},"conversationId":"sub-1","rootConversationId":"conv-1"}`); got != `{"decision":"auto_approve"}` {
		t.Fatalf("child PreToolUse reply = %q, want auto_approve", got)
	}
	if got := invokeHook("PostToolUse", `{"conversationId":"sub-1","rootConversationId":"conv-1"}`); got != "{}" {
		t.Fatalf("child PostToolUse reply = %q, want {}", got)
	}
	if got := invokeHook("Stop", `{"conversationId":"sub-1","rootConversationId":"conv-1","fullyIdle":true,"terminationReason":"NO_TOOL_CALL"}`); got != "{}" {
		t.Fatalf("child Stop reply = %q, want {}", got)
	}
	if got := invokeHook("Stop", `{"conversationId":"sub-2","fullyIdle":true}`); got != "{}" {
		t.Fatalf("unbound conversation Stop reply = %q, want {}", got)
	}
	if gotRev := activities.latestRevision(); gotRev != revBeforeChild {
		t.Fatalf("child/unbound hooks mutated root revision from %d to %d", revBeforeChild, gotRev)
	}
	if got := bindings.snapshot(); !slices.Equal(got, wantBindings) {
		t.Fatalf("child hooks altered bindings = %+v, want %+v", got, wantBindings)
	}

	// Race guard: hold an idle reply, bump revision with PreToolUse, then send Shutdown: true.
	activities.holdNextIdle()
	stopErr := make(chan error, 1)
	go func() {
		_, err := invokeHookErr(ctx, socketPath, "Stop", `{"conversationId":"conv-1","fullyIdle":true}`)
		stopErr <- err
	}()
	select {
	case <-activities.idleHeld:
	case <-ctx.Done():
		t.Fatal("idle report did not reach handler")
	}
	revAtIdle := activities.latestRevision()
	for len(transitions) > 0 {
		<-transitions
	}

	toolErr := make(chan error, 1)
	go func() {
		_, err := invokeHookErr(ctx, socketPath, "PreToolUse", `{"conversationId":"conv-1"}`)
		toolErr <- err
	}()
	select {
	case got := <-transitions:
		if got != "working" {
			t.Fatalf("unexpected transition %q while racing idle offer", got)
		}
	case <-ctx.Done():
		t.Fatal("PreToolUse did not transition supervisor to working")
	}
	activities.unblockIdle()
	if err := <-stopErr; err != nil {
		t.Fatalf("racing Stop hook failed: %v", err)
	}
	if err := <-toolErr; err != nil {
		t.Fatalf("racing PreToolUse hook failed: %v", err)
	}

	select {
	case err := <-child.done:
		child.joined = true
		t.Fatalf("stale idle offer terminated running child: %v", err)
	default:
	}
	activities.await(t, ctx, "post-race working state", func(a harness.Activity) bool {
		return a.Revision > revAtIdle && a.State == "working"
	})
	for _, a := range activities.snapshot() {
		if a.State == "stopping" {
			t.Fatalf("unexpected stopping activity before idle approval: %+v", a)
		}
	}

	waitForFile(t, ctx, child.readyFile)
	activities.setApproveIdle(true)
	invokeHook("Stop", `{"conversationId":"conv-1","fullyIdle":true}`)
	activities.await(t, ctx, "stopping acknowledgement", func(a harness.Activity) bool { return a.State == "stopping" })
	if err := child.wait(t, ctx); err != nil {
		t.Fatalf("clean idle shutdown returned error: %v", err)
	}
}

func TestSupervisorPromptlessIdleShutdownAndLazyBinding(t *testing.T) {
	cases := []struct {
		name         string
		backendRef   string
		createDB     bool
		invokeBefore string
		wantBindings []harness.Binding
	}{
		{name: "promptless start without nonempty db transitions to idle without binding"},
		{name: "cold resume transitions to idle on SessionStart", backendRef: "saved-1", createDB: true},
		{
			name:         "lazy db binds on first PreInvocation and SessionStart does not clobber working",
			invokeBefore: "conv-lazy",
			wantBindings: []harness.Binding{{BackendRef: "conv-lazy", InitialPrompt: false}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			bindings := newBindingRecorder(t)
			activities := newActivityRecorder(t)

			child := startSupervisedChild(t, ctx, cancel, harness.Options{BackendRef: tc.backendRef}, bindings.server.URL, activities,
				func(stateRoot string) {
					if tc.createDB {
						writeTestConversationDB(t, stateRoot, tc.backendRef, []byte("sqlite"))
					} else {
						writeTestConversationDB(t, stateRoot, "conv-empty", nil)
					}
				}, nil, nil)

			activities.await(t, ctx, "initial unknown heartbeat", func(a harness.Activity) bool { return a.State == "unknown" })
			waitForFile(t, ctx, child.readyFile)
			socketPath := readHookSocketPath(t, child.stateRoot)

			if tc.invokeBefore != "" {
				if _, err := invokeHookErr(ctx, socketPath, "PreInvocation", `{"conversationId":"`+tc.invokeBefore+`"}`); err != nil {
					t.Fatal(err)
				}
				working := activities.await(t, ctx, "working after PreInvocation", func(a harness.Activity) bool { return a.State == "working" })
				if _, err := invokeHookErr(ctx, socketPath, "SessionStart", `{"conversationId":"`+tc.invokeBefore+`"}`); err != nil {
					t.Fatal(err)
				}
				for _, a := range activities.snapshot() {
					if a.Revision > working.Revision && a.State == "idle" {
						t.Fatalf("SessionStart overwrote working with idle: %+v", a)
					}
				}
				activities.setApproveIdle(true)
				if _, err := invokeHookErr(ctx, socketPath, "Stop", `{"conversationId":"`+tc.invokeBefore+`","fullyIdle":true}`); err != nil {
					t.Fatal(err)
				}
			} else {
				activities.setApproveIdle(true)
				convID := tc.backendRef
				if convID == "" {
					convID = "conv-empty"
				}
				if _, err := invokeHookErr(ctx, socketPath, "SessionStart", `{"conversationId":"`+convID+`"}`); err != nil {
					t.Fatal(err)
				}
			}

			activities.await(t, ctx, "stopping acknowledgement", func(a harness.Activity) bool { return a.State == "stopping" })
			if err := child.wait(t, ctx); err != nil {
				t.Fatalf("idle shutdown returned error: %v", err)
			}
			if got := bindings.snapshot(); !slices.Equal(got, tc.wantBindings) {
				t.Fatalf("bindings = %+v, want %+v", got, tc.wantBindings)
			}
		})
	}
}

func TestSupervisorIdleShutdownExitStatuses(t *testing.T) {
	cases := []struct {
		name         string
		script       func(readyFile, termFile string) string
		cancelOnTerm bool
		wantErr      bool
	}{
		{
			name:   "default SIGTERM termination succeeds",
			script: func(readyFile, _ string) string { return ": > " + shellQuote(readyFile) + "; exec sleep 30" },
		},
		{
			name: "exit 143 after SIGTERM succeeds",
			script: func(readyFile, _ string) string {
				return "trap 'kill $pid 2>/dev/null; exit 143' TERM; : > " + shellQuote(readyFile) + "; sleep 30 & pid=$!; wait $pid"
			},
		},
		{
			name: "crash exit 1 during idle stop fails",
			script: func(readyFile, _ string) string {
				return "trap 'kill $pid 2>/dev/null; exit 1' TERM; : > " + shellQuote(readyFile) + "; sleep 30 & pid=$!; wait $pid"
			},
			wantErr: true,
		},
		{
			name: "parent cancellation is not masked as clean idle stop",
			script: func(readyFile, termFile string) string {
				return "trap 'if [ -e " + shellQuote(termFile) + " ]; then kill $pid 2>/dev/null; exit 0; fi; : > " + shellQuote(termFile) + "' TERM; : > " + shellQuote(readyFile) + "; sleep 30 & pid=$!; while ! wait $pid; do kill -0 $pid 2>/dev/null || break; done"
			},
			cancelOnTerm: true,
			wantErr:      true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			activities := newActivityRecorder(t)
			activities.setApproveIdle(true)

			termFile := filepath.Join(t.TempDir(), "term")
			child := startSupervisedChild(t, ctx, cancel, harness.Options{}, "", activities, nil,
				func(readyFile string) string { return tc.script(readyFile, termFile) }, nil)

			activities.await(t, ctx, "initial activity", func(harness.Activity) bool { return true })
			waitForFile(t, ctx, child.readyFile)
			if _, err := invokeHookErr(ctx, readHookSocketPath(t, child.stateRoot), "SessionStart", `{}`); err != nil {
				t.Fatalf("RunHook(SessionStart): %v", err)
			}
			if tc.cancelOnTerm {
				waitForFile(t, ctx, termFile)
				cancel()
			}

			waitCtx, waitCancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer waitCancel()
			err := child.wait(t, waitCtx)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tc.cancelOnTerm && !errors.Is(err, context.Canceled) {
					t.Fatalf("parent cancellation err = %v, want context.Canceled", err)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestSupervisorClosePreventsShutdownRaceAndAbortsStalledHooks(t *testing.T) {
	t.Run("manual exit racing daemon shutdown offer reports unknown not stopping", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		activities := newActivityRecorder(t)
		activities.holdNextIdle()

		var stopCalls atomic.Int32
		sup, err := newSupervisor(harness.Options{ActivityURL: activities.server.URL}, "", t.TempDir(), time.Hour, func() {
			stopCalls.Add(1)
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			activities.unblockIdle()
			sup.close()
		})
		sup.start(ctx)

		hookDone := make(chan error, 1)
		go func() {
			_, err := invokeHookErr(ctx, sup.socketPath, "SessionStart", `{}`)
			hookDone <- err
		}()
		select {
		case <-activities.idleHeld:
		case <-ctx.Done():
			t.Fatal("idle report did not reach activity server")
		}

		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			sup.close()
		}()
		for {
			sup.mu.Lock()
			closed := sup.closed
			sup.mu.Unlock()
			if closed {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("supervisor.close did not mark closed immediately")
			case <-time.After(time.Millisecond):
			}
		}
		activities.unblockIdle()

		select {
		case <-closeDone:
		case <-ctx.Done():
			t.Fatal("supervisor.close did not complete")
		}
		<-hookDone

		if sup.stoppedForIdle() || stopCalls.Load() != 0 {
			t.Fatalf("racing manual close triggered idle stop: stoppedForIdle=%v stopCalls=%d", sup.stoppedForIdle(), stopCalls.Load())
		}
		got := activities.snapshot()
		for _, a := range got {
			if a.State == "stopping" {
				t.Fatalf("manual exit sent stopping activity: %+v", got)
			}
		}
		if len(got) == 0 || got[len(got)-1].State != "unknown" {
			t.Fatalf("final activity = %+v, want trailing unknown", got)
		}
	})

	t.Run("timed-out hook handler is force-closed before socket cleanup", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		bindEntered := make(chan struct{}, 1)
		bindCanceled := make(chan struct{}, 1)
		releaseBind := make(chan struct{})
		bindingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Drain request body so net/http monitors client disconnect via r.Context().
			_, _ = io.Copy(io.Discard, r.Body)
			bindEntered <- struct{}{}
			select {
			case <-r.Context().Done():
				bindCanceled <- struct{}{}
			case <-releaseBind:
			}
		}))
		t.Cleanup(func() {
			close(releaseBind)
			bindingServer.Close()
		})

		stateRoot := t.TempDir()
		writeTestConversationDB(t, stateRoot, "conv-stalled", []byte("sqlite"))

		sup, err := newSupervisor(harness.Options{}, bindingServer.URL, stateRoot, time.Hour, nil)
		if err != nil {
			t.Fatal(err)
		}
		sup.shutdownGrace = 50 * time.Millisecond
		t.Cleanup(sup.close)
		sup.start(ctx)

		hookErr := make(chan error, 1)
		go func() {
			_, err := invokeHookErr(ctx, sup.socketPath, "SessionStart", `{"conversationId":"conv-stalled"}`)
			hookErr <- err
		}()
		select {
		case <-bindEntered:
		case <-ctx.Done():
			t.Fatal("stalled hook did not reach binding server")
		}

		closeStart := time.Now()
		sup.close()
		if elapsed := time.Since(closeStart); elapsed > 2*time.Second {
			t.Fatalf("supervisor.close waited %s on stalled hook handler", elapsed)
		}
		select {
		case <-bindCanceled:
		case <-ctx.Done():
			t.Fatal("supervisor.close did not cancel stalled binding request")
		}
		if err := <-hookErr; err == nil {
			t.Fatal("stalled hook unexpectedly succeeded after supervisor close")
		}
		if _, err := os.Stat(sup.socketDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("socketDir remained after close: %v", err)
		}
	})
}

type bindingRecorder struct {
	server *httptest.Server
	mu     sync.Mutex
	items  []harness.Binding
}

func newBindingRecorder(t *testing.T) *bindingRecorder {
	t.Helper()
	r := &bindingRecorder{}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var b harness.Binding
		if err := json.NewDecoder(req.Body).Decode(&b); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		r.items = append(r.items, b)
		r.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *bindingRecorder) snapshot() []harness.Binding {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]harness.Binding(nil), r.items...)
}

type activityRecorder struct {
	server      *httptest.Server
	mu          sync.Mutex
	items       []harness.Activity
	holdIdle    bool
	approveIdle bool
	idleHeld    chan struct{}
	releaseIdle chan struct{}
	releaseOnce sync.Once
	notify      chan struct{}
}

func newActivityRecorder(t *testing.T) *activityRecorder {
	t.Helper()
	r := &activityRecorder{
		idleHeld:    make(chan struct{}, 1),
		releaseIdle: make(chan struct{}),
		notify:      make(chan struct{}, 1),
	}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var a harness.Activity
		if err := json.NewDecoder(req.Body).Decode(&a); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		if len(r.items) > 0 && a.Sequence <= r.items[len(r.items)-1].Sequence {
			r.mu.Unlock()
			http.Error(w, "stale sequence", http.StatusConflict)
			return
		}
		r.items = append(r.items, a)
		hold := r.holdIdle && a.State == "idle"
		if hold {
			r.holdIdle = false
		}
		shutdown := r.approveIdle && a.State == "idle"
		r.mu.Unlock()

		select {
		case r.notify <- struct{}{}:
		default:
		}
		if hold {
			r.idleHeld <- struct{}{}
			select {
			case <-r.releaseIdle:
			case <-req.Context().Done():
				return
			}
			shutdown = true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(harness.Control{Shutdown: shutdown})
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *activityRecorder) unblockIdle()          { r.releaseOnce.Do(func() { close(r.releaseIdle) }) }
func (r *activityRecorder) setApproveIdle(v bool) { r.mu.Lock(); r.approveIdle = v; r.mu.Unlock() }
func (r *activityRecorder) holdNextIdle()         { r.mu.Lock(); r.holdIdle = true; r.mu.Unlock() }

func (r *activityRecorder) latestRevision() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.items) == 0 {
		return 0
	}
	return r.items[len(r.items)-1].Revision
}

func (r *activityRecorder) snapshot() []harness.Activity {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]harness.Activity(nil), r.items...)
}

func (r *activityRecorder) await(t *testing.T, ctx context.Context, desc string, match func(harness.Activity) bool) harness.Activity {
	t.Helper()
	for {
		r.mu.Lock()
		for _, a := range r.items {
			if match(a) {
				r.mu.Unlock()
				return a
			}
		}
		r.mu.Unlock()
		select {
		case <-r.notify:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", desc)
			return harness.Activity{}
		}
	}
}

type supervisedChild struct {
	stateRoot string
	readyFile string
	done      chan error
	joined    bool
}

func startSupervisedChild(t *testing.T, ctx context.Context, cancel context.CancelFunc, opts harness.Options, bindingURL string, activities *activityRecorder, setupDB func(stateRoot string), script func(readyFile string) string, onStateChange func(harness.ActivityState)) *supervisedChild {
	t.Helper()
	stateRoot, instructions, skillsDir, onboarding := prepareSupervisorFixture(t)
	if setupDB != nil {
		setupDB(stateRoot)
	}
	readyFile := filepath.Join(filepath.Dir(stateRoot), "child-ready")
	if script == nil {
		script = func(ready string) string {
			return "trap 'kill $pid 2>/dev/null; exit 0' TERM; : > " + shellQuote(ready) + "; sleep 30 & pid=$!; wait $pid"
		}
	}
	child := &supervisedChild{
		stateRoot: stateRoot,
		readyFile: readyFile,
		done:      make(chan error, 1),
	}
	t.Cleanup(func() {
		cancel()
		activities.unblockIdle()
		if !child.joined {
			<-child.done
		}
	})
	opts.ActivityURL = activities.server.URL
	go func() {
		child.done <- runWithPaths(ctx, opts, bindingURL, runPaths{
			stateDir:          stateRoot,
			instructionsPath:  instructions,
			skillsPath:        skillsDir,
			onboardingPath:    onboarding,
			command:           "sh",
			commandArgs:       []string{"-c", script(readyFile)},
			hookBinary:        "pact-agent",
			heartbeatInterval: 20 * time.Millisecond,
			onStateChange:     onStateChange,
		})
	}()
	return child
}

func (c *supervisedChild) wait(t *testing.T, ctx context.Context) error {
	t.Helper()
	select {
	case err := <-c.done:
		c.joined = true
		return err
	case <-ctx.Done():
		t.Fatal("child did not exit")
		return nil
	}
}

func writeTestConversationDB(t *testing.T, stateRoot, ref string, content []byte) {
	t.Helper()
	convDir := filepath.Join(stateRoot, "antigravity-cli", "conversations")
	if err := os.MkdirAll(convDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(convDir, ref+".db"), content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func prepareSupervisorFixture(t *testing.T) (stateRoot, instructions, skillsDir, onboarding string) {
	t.Helper()
	base := t.TempDir()
	stateRoot = filepath.Join(base, "state")
	instructions = filepath.Join(base, "agent-instructions.md")
	skillsDir = filepath.Join(base, "skills")
	onboarding = filepath.Join(base, "onboarding.json")
	if err := os.WriteFile(instructions, []byte("instructions"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(skillsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(onboarding, []byte("{\"consumerOnboardingComplete\":true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return stateRoot, instructions, skillsDir, onboarding
}

func readHookSocketPath(t *testing.T, stateRoot string) string {
	t.Helper()
	hooksBytes, err := os.ReadFile(filepath.Join(stateRoot, "config", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hooks map[string]hookSpec
	if err := json.Unmarshal(hooksBytes, &hooks); err != nil {
		t.Fatal(err)
	}
	cmdParts := strings.Split(hooks["pact"].SessionStart[0].Command, "'")
	return cmdParts[len(cmdParts)-2]
}

func waitForFile(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", path)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func invokeHookErr(ctx context.Context, socketPath, event, stdinJSON string) (string, error) {
	var out bytes.Buffer
	if err := RunHook(ctx, []string{event, socketPath}, strings.NewReader(stdinJSON), &out); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

func TestSupervisorPreToolUsePermissionsAndBlockedTransitions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	bindings := newBindingRecorder(t)
	activities := newActivityRecorder(t)

	perms := harness.Permissions{
		MCP: harness.MCPPermissions{
			Ask: map[string][]string{"linear": {`^create_`}},
		},
		Commands: harness.CommandPermissions{
			Ask: []string{`\bgit\b.*\bpush\b`},
		},
	}
	child := startSupervisedChild(t, ctx, cancel, harness.Options{Permissions: perms}, bindings.server.URL, activities, nil, nil, nil)
	activities.await(t, ctx, "initial unknown heartbeat", func(a harness.Activity) bool { return a.State == harness.ActivityUnknown })
	socketPath := readHookSocketPath(t, child.stateRoot)

	invoke := func(event, stdinJSON string) string {
		t.Helper()
		reply, err := invokeHookErr(ctx, socketPath, event, stdinJSON)
		if err != nil {
			t.Fatalf("RunHook(%s): %v", event, err)
		}
		return reply
	}
	parseDecision := func(raw string) hookDecision {
		t.Helper()
		var d hookDecision
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatalf("decode hook decision %q: %v", raw, err)
		}
		return d
	}

	// Bind root conversation on PreInvocation.
	_ = invoke("PreInvocation", `{"conversationId":"conv-1"}`)
	activities.await(t, ctx, "initial working", func(a harness.Activity) bool { return a.State == harness.ActivityWorking })

	// Unlisted command auto-approves and stays working.
	rev := activities.latestRevision()
	if d := parseDecision(invoke("PreToolUse", `{"conversationId":"conv-1","toolCall":{"name":"run_command","args":{"CommandLine":"git status"}}}`)); d.Decision != "auto_approve" {
		t.Fatalf("unlisted command decision = %+v, want auto_approve", d)
	}
	afterAllow := activities.await(t, ctx, "working after auto_approve", func(a harness.Activity) bool { return a.Revision > rev })
	if afterAllow.State != harness.ActivityWorking {
		t.Fatalf("state after auto_approve = %q, want working", afterAllow.State)
	}

	// Ask-matched command (with flag reordering) returns ask and transitions to blocked.
	rev = activities.latestRevision()
	if d := parseDecision(invoke("PreToolUse", `{"conversationId":"conv-1","toolCall":{"name":"run_command","args":{"CommandLine":"git -C repo push origin main"}}}`)); d.Decision != "ask" {
		t.Fatalf("ask command decision = %+v, want ask", d)
	}
	afterAsk := activities.await(t, ctx, "blocked on ask command", func(a harness.Activity) bool { return a.Revision > rev })
	if afterAsk.State != harness.ActivityBlocked || afterAsk.Detail != "PreToolUse(ask: run_command)" {
		t.Fatalf("state after ask command = %+v, want blocked with run_command detail", afterAsk)
	}

	// PostToolUse clears blocked back to working.
	rev = activities.latestRevision()
	_ = invoke("PostToolUse", `{"conversationId":"conv-1"}`)
	afterPost := activities.await(t, ctx, "working after PostToolUse", func(a harness.Activity) bool { return a.Revision > rev })
	if afterPost.State != harness.ActivityWorking {
		t.Fatalf("state after PostToolUse = %q, want working", afterPost.State)
	}

	// Ask-matched MCP tool returns ask and transitions to blocked; Stop clears to idle.
	rev = activities.latestRevision()
	if d := parseDecision(invoke("PreToolUse", `{"conversationId":"conv-1","toolCall":{"name":"call_mcp_tool","args":{"ServerName":"linear","ToolName":"create_issue"}}}`)); d.Decision != "ask" {
		t.Fatalf("ask mcp decision = %+v, want ask", d)
	}
	afterMCPAsk := activities.await(t, ctx, "blocked on ask mcp", func(a harness.Activity) bool { return a.Revision > rev })
	if afterMCPAsk.State != harness.ActivityBlocked || afterMCPAsk.Detail != "PreToolUse(ask: mcp:linear/create_issue)" {
		t.Fatalf("state after ask mcp = %+v, want blocked with mcp detail", afterMCPAsk)
	}
	rev = activities.latestRevision()
	_ = invoke("Stop", `{"conversationId":"conv-1","fullyIdle":true}`)
	afterStop := activities.await(t, ctx, "idle after Stop", func(a harness.Activity) bool { return a.Revision > rev })
	if afterStop.State != harness.ActivityIdle {
		t.Fatalf("state after Stop = %q, want idle", afterStop.State)
	}

	// Unlisted MCP tool auto-approves.
	if d := parseDecision(invoke("PreToolUse", `{"conversationId":"conv-1","toolCall":{"name":"call_mcp_tool","args":{"ServerName":"linear","ToolName":"list_issues"}}}`)); d.Decision != "auto_approve" {
		t.Fatalf("unlisted mcp decision = %+v, want auto_approve", d)
	}

	// Parallel sibling tool calls must not overwrite blocked while an ask call is still pending.
	rev = activities.latestRevision()
	if d := parseDecision(invoke("PreToolUse", `{"conversationId":"conv-1","toolCall":{"id":"call-ask","name":"call_mcp_tool","args":{"ServerName":"linear","ToolName":"create_issue"}}}`)); d.Decision != "ask" {
		t.Fatalf("parallel ask mcp decision = %+v, want ask", d)
	}
	activities.await(t, ctx, "blocked on parallel ask", func(a harness.Activity) bool { return a.Revision > rev && a.State == harness.ActivityBlocked })

	rev = activities.latestRevision()
	if d := parseDecision(invoke("PreToolUse", `{"conversationId":"conv-1","toolCall":{"id":"call-allow","name":"run_command","args":{"CommandLine":"git status"}}}`)); d.Decision != "auto_approve" {
		t.Fatalf("parallel sibling decision = %+v, want auto_approve", d)
	}
	afterSiblingPre := activities.await(t, ctx, "still blocked after sibling PreToolUse", func(a harness.Activity) bool { return a.Revision > rev })
	if afterSiblingPre.State != harness.ActivityBlocked || afterSiblingPre.Detail != "PreToolUse(ask: mcp:linear/create_issue)" {
		t.Fatalf("sibling PreToolUse cleared blocked: %+v", afterSiblingPre)
	}

	rev = activities.latestRevision()
	_ = invoke("PostToolUse", `{"conversationId":"conv-1","toolCall":{"id":"call-allow"}}`)
	afterSiblingPost := activities.await(t, ctx, "still blocked after sibling PostToolUse", func(a harness.Activity) bool { return a.Revision > rev })
	if afterSiblingPost.State != harness.ActivityBlocked {
		t.Fatalf("sibling PostToolUse cleared blocked: %+v", afterSiblingPost)
	}

	rev = activities.latestRevision()
	_ = invoke("PostToolUse", `{"conversationId":"conv-1","toolCall":{"id":"call-ask"}}`)
	afterAskPost := activities.await(t, ctx, "working after pending ask completes", func(a harness.Activity) bool { return a.Revision > rev })
	if afterAskPost.State != harness.ActivityWorking {
		t.Fatalf("state after pending ask PostToolUse = %q, want working", afterAskPost.State)
	}

	// Child subagent PreToolUse still enforces ask without mutating root revision.
	revBeforeChild := activities.latestRevision()
	if d := parseDecision(invoke("PreToolUse", `{"conversationId":"sub-1","rootConversationId":"conv-1","toolCall":{"name":"run_command","args":{"CommandLine":"git push origin main"}}}`)); d.Decision != "ask" {
		t.Fatalf("child ask command decision = %+v, want ask", d)
	}
	if got := activities.latestRevision(); got != revBeforeChild {
		t.Fatalf("child PreToolUse mutated root revision from %d to %d", revBeforeChild, got)
	}
}
