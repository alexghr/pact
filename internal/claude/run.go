// Package claude adapts Pact sessions to Claude Code.
package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/alexghr/pact/internal/harness"
)

// Run supervises the native Claude Code TUI and its lifecycle hooks.
func Run(ctx context.Context, options harness.Options, bindingURL, authURL, configDir string) error {
	if authURL == "" {
		return errors.New("missing Claude Code refresh broker settings")
	}
	permissions, err := harness.CompilePermissions(options.Permissions)
	if err != nil {
		return err
	}
	workspace, err := os.Getwd()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(projectionFile)
	if err != nil {
		return err
	}
	var seed workerSeed
	if err := json.Unmarshal(data, &seed); err != nil {
		return err
	}
	if err := initializeState(configDir, workspace, seed); err != nil {
		return fmt.Errorf("initialize Claude Code state: %w", err)
	}
	instructions, err := os.ReadFile("/opt/pact/agent-instructions.md")
	if err != nil {
		return fmt.Errorf("read agent instructions: %w", err)
	}

	s := &supervisor{state: harness.ActivityUnknown, bindingURL: bindingURL, activityURL: options.ActivityURL,
		initialPrompt: options.Prompt, bound: options.BackendRef != "", permissions: permissions, stop: make(chan struct{})}
	socket, closeHooks, err := serveHooks(s)
	if err != nil {
		return err
	}
	defer closeHooks()

	bin, err := os.Executable()
	if err != nil {
		return err
	}
	args, err := buildArgs(options, strings.TrimSpace(string(instructions))+"\n\n"+options.SystemPrompt, bin, socket)
	if err != nil {
		return err
	}
	env := append(os.Environ(), "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_LOGIN_COMMAND=1")
	proxy, err := startAuthProxy(configDir, seed.OAuth, authURL, env)
	if err != nil {
		return err
	}
	defer proxy.Close()
	env = proxy.Env(env, true)
	loopCtx, cancel := context.WithCancel(ctx)
	var loop sync.WaitGroup
	runErr := harness.RunTerminalWithStop(ctx, s.stop, "claude", args, env, func(pid int) {
		s.sessionFile = filepath.Join(configDir, "sessions", fmt.Sprintf("%d.json", pid))
		loop.Go(func() { s.reportLoop(loopCtx) })
	})
	cancel()
	loop.Wait()

	// A quick native exit can precede the first heartbeat after a transcript
	// is written. Save the binding before returning to the daemon.
	finalCtx, finalCancel := context.WithTimeout(ctx, 2*time.Second)
	defer finalCancel()
	s.publishBinding(finalCtx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() == nil && s.state == harness.ActivityStopping && harness.IsIdleStopExit(runErr) {
		return s.turnErr
	}
	return runErr
}

// Refresh settings on resume, but seed Claude's mutable session state only once.
func initializeState(stateDir, workspace string, seed workerSeed) error {
	if stateDir == "" {
		return errors.New("CLAUDE_CONFIG_DIR is not set")
	}
	if err := os.Symlink("/etc/pact/skills", filepath.Join(stateDir, "skills")); err != nil && !os.IsExist(err) {
		return err
	}
	settingsPath := filepath.Join(stateDir, "settings.json")
	if seed.Settings != nil {
		if err := writeProfileJSON(settingsPath, seed.Settings); err != nil {
			return err
		}
	} else if err := os.Remove(settingsPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	file, err := os.OpenFile(filepath.Join(stateDir, ".claude.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if os.IsExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	config := seed.Config
	if config == nil {
		config = make(map[string]json.RawMessage)
	}
	config["hasCompletedOnboarding"] = json.RawMessage("true")
	projects, err := json.Marshal(map[string]map[string]bool{workspace: {"hasTrustDialogAccepted": true}})
	if err != nil {
		return errors.Join(err, file.Close())
	}
	config["projects"] = projects
	writeErr := json.NewEncoder(file).Encode(config)
	return errors.Join(writeErr, file.Close())
}

func buildArgs(options harness.Options, instructions, bin, socket string) ([]string, error) {
	bypass := !options.Permissions.HasAsk()
	overrides := map[string]any{"hooks": hookSettings(bin, socket, !bypass)}
	if bypass {
		// Apply on every launch, including resumes with an existing Claude profile.
		overrides["skipDangerousModePermissionPrompt"] = true
	}
	settings, err := json.Marshal(overrides)
	if err != nil {
		return nil, err
	}
	args := []string{"--settings", string(settings), "--setting-sources", "user",
		"--strict-mcp-config", "--append-system-prompt", instructions}
	if len(options.MCP) != 0 {
		servers := make(map[string]map[string]string, len(options.MCP))
		for name, endpoint := range options.MCP {
			servers[name] = map[string]string{"type": "http", "url": endpoint}
		}
		data, err := json.Marshal(map[string]any{"mcpServers": servers})
		if err != nil {
			return nil, err
		}
		args = append(args, "--mcp-config", string(data))
	}
	if bypass {
		args = append(args, "--dangerously-skip-permissions")
	} else {
		args = append(args, "--permission-mode", "default")
	}
	if options.Model != "" {
		args = append(args, "--model", options.Model)
	}
	if options.Effort != "" {
		args = append(args, "--effort", options.Effort)
	}
	if options.BackendRef != "" {
		args = append(args, "--resume", options.BackendRef)
	} else if options.Prompt != "" {
		args = append(args, "--", options.Prompt)
	}
	return args, nil
}
