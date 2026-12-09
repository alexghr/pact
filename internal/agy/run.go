// Package agy adapts Pact launch options to the Antigravity CLI.
package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alexghr/pact/internal/harness"
)

const (
	instructionsPath  = "/opt/pact/agent-instructions.md"
	bundledSkillsDir  = "/etc/pact/skills"
	heartbeatInterval = time.Second
)

type runPaths struct {
	stateDir          string
	instructionsPath  string
	skillsPath        string
	settingsPath      string
	onboardingPath    string
	authURL           string
	command           string
	commandArgs       []string
	hookBinary        string
	heartbeatInterval time.Duration
	onStateChange     func(harness.ActivityState)
}

type mcpConfig struct {
	MCPServers map[string]mcpServer `json:"mcpServers"`
}

type mcpServer struct {
	URL string `json:"url"`
}

type hookHandler struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

type toolHookGroup struct {
	Matcher string        `json:"matcher"`
	Hooks   []hookHandler `json:"hooks"`
}

type hookSpec struct {
	SessionStart  []hookHandler   `json:"SessionStart"`
	PreInvocation []hookHandler   `json:"PreInvocation"`
	PreToolUse    []toolHookGroup `json:"PreToolUse"`
	PostToolUse   []toolHookGroup `json:"PostToolUse"`
	Stop          []hookHandler   `json:"Stop"`
}

// Run supervises Antigravity on the container PTY, staging per-execution config
// and forwarding lifecycle hooks to Pact's binding and activity endpoints.
func Run(ctx context.Context, options harness.Options, bindingURL, authURL string) error {
	return runWithPaths(ctx, options, bindingURL, runPaths{
		stateDir:          stateDir,
		instructionsPath:  instructionsPath,
		skillsPath:        bundledSkillsDir,
		settingsPath:      settingsMountPath,
		onboardingPath:    onboardingMountPath,
		authURL:           authURL,
		command:           "agy",
		hookBinary:        executablePath(),
		heartbeatInterval: heartbeatInterval,
	})
}

func runWithPaths(ctx context.Context, options harness.Options, bindingURL string, paths runPaths) error {
	if err := validateSavedConversation(paths.stateDir, options.BackendRef); err != nil {
		return err
	}
	if err := stageOnboarding(paths.stateDir, paths.onboardingPath); err != nil {
		return err
	}

	idleStop := make(chan struct{})
	var stopOnce sync.Once
	requestIdleStop := func() {
		stopOnce.Do(func() { close(idleStop) })
	}

	sup, err := newSupervisor(options, bindingURL, paths.stateDir, paths.heartbeatInterval, requestIdleStop)
	if err != nil {
		return err
	}
	sup.onStateChange = paths.onStateChange

	configDir := filepath.Join(paths.stateDir, "config")
	if err := stageConfig(configDir, paths.instructionsPath, paths.skillsPath, options.SystemPrompt, options.MCP); err != nil {
		sup.close()
		return err
	}
	if err := writeHooksConfig(filepath.Join(configDir, "hooks.json"), paths.hookBinary, sup.socketPath); err != nil {
		sup.close()
		return err
	}

	var childEnv []string
	if paths.authURL != "" {
		if dummyRefresh := readProjectedRefreshToken(paths.stateDir); dummyRefresh != "" {
			baseEnv := os.Environ()
			proxy, err := newOAuthProxy(paths.authURL, dummyRefresh, baseEnv)
			if err != nil {
				sup.close()
				return err
			}
			defer proxy.close()
			childEnv = proxyChildEnv(baseEnv, proxy.addr, proxy.caBundlePath)
		}
	}

	sup.start(ctx)

	args := paths.commandArgs
	if len(args) == 0 {
		args = buildAgyArgs(options, paths.settingsPath)
	}
	runErr := harness.RunTerminalWithStop(ctx, idleStop, paths.command, args, childEnv)
	sup.close()

	if ctx.Err() == nil && sup.stoppedForIdle() && isIdleStopExit(runErr) {
		return nil
	}
	return runErr
}

func isIdleStopExit(err error) bool {
	if err == nil {
		return true
	}
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return false
	}
	if exitErr.ExitCode() == 128+int(syscall.SIGTERM) {
		return true
	}
	if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
		return status.Signaled() && status.Signal() == syscall.SIGTERM
	}
	return false
}

func buildAgyArgs(options harness.Options, settingsPath string) []string {
	var args []string
	// Keep --dangerously-skip-permissions when no permissions rules are
	// configured so unattended setups have zero behavior change.
	if options.Permissions.Empty() {
		args = append(args, "--dangerously-skip-permissions")
	}
	if options.Model != "" {
		args = append(args, "--model", options.Model)
	}
	if options.Effort != "" {
		args = append(args, "--effort", options.Effort)
	}
	if settingsPath != "" {
		if _, err := os.Stat(settingsPath); err == nil {
			args = append(args, "--settings", settingsPath)
		}
	}
	if options.BackendRef != "" {
		args = append(args, "--conversation", options.BackendRef)
	} else if options.Prompt != "" {
		args = append(args, "--prompt-interactive", options.Prompt)
	}
	return args
}

func validateSavedConversation(baseStateDir, ref string) error {
	if ref == "" {
		return nil
	}
	if ref == "." || ref == ".." || strings.ContainsAny(ref, "/\\") || filepath.Base(ref) != ref {
		return fmt.Errorf("saved Antigravity conversation %q is invalid", ref)
	}
	path := filepath.Join(baseStateDir, "antigravity-cli", "conversations", ref+".db")
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("open saved Antigravity conversation: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("saved Antigravity conversation %q is not a nonempty file", ref)
	}
	return nil
}

// stageOnboarding copies the host-mirrored onboarding marker into the session
// volume so agy skips first-run onboarding while keeping cache/ writable.
func stageOnboarding(baseStateDir, source string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("read Antigravity onboarding snapshot: %w", err)
	}
	target := filepath.Join(baseStateDir, "antigravity-cli", onboardingFile)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return fmt.Errorf("create Antigravity cache directory: %w", err)
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove stale Antigravity onboarding state: %w", err)
	}
	if err := os.WriteFile(target, data, 0o600); err != nil {
		return fmt.Errorf("write Antigravity onboarding state: %w", err)
	}
	return nil
}

func stageConfig(configDir, instructions, skills, extraSystemPrompt string, mcpServers map[string]string) error {
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return fmt.Errorf("create Antigravity config directory: %w", err)
	}
	if err := writeMCPConfig(filepath.Join(configDir, "mcp_config.json"), mcpServers); err != nil {
		return err
	}
	if _, err := os.Stat(instructions); err != nil {
		return fmt.Errorf("stat agent instructions: %w", err)
	}
	if _, err := os.Stat(skills); err != nil {
		return fmt.Errorf("stat bundled skills: %w", err)
	}
	geminiPath := filepath.Join(configDir, "GEMINI.md")
	if extraSystemPrompt == "" {
		if err := replaceSymlink(instructions, geminiPath); err != nil {
			return fmt.Errorf("link agent instructions: %w", err)
		}
	} else {
		base, err := os.ReadFile(instructions)
		if err != nil {
			return fmt.Errorf("read agent instructions: %w", err)
		}
		combined := strings.TrimRight(string(base), "\n") + "\n\n" + strings.TrimSpace(extraSystemPrompt) + "\n"
		if err := os.RemoveAll(geminiPath); err != nil {
			return fmt.Errorf("remove stale agent instructions: %w", err)
		}
		if err := os.WriteFile(geminiPath, []byte(combined), 0o600); err != nil {
			return fmt.Errorf("write agent instructions: %w", err)
		}
	}
	if err := replaceSymlink(skills, filepath.Join(configDir, "skills")); err != nil {
		return fmt.Errorf("link bundled skills: %w", err)
	}
	return nil
}

func writeMCPConfig(path string, servers map[string]string) error {
	cfg := mcpConfig{MCPServers: make(map[string]mcpServer, len(servers))}
	for name, url := range servers {
		cfg.MCPServers[name] = mcpServer{URL: url}
	}
	return writeJSONFile(path, "Antigravity MCP config", cfg)
}

func writeHooksConfig(path, hookBinary, socketPath string) error {
	handler := func(event hookEvent) hookHandler {
		cmd := shellQuote(hookBinary) + " 'agy-hook' " + shellQuote(string(event)) + " " + shellQuote(socketPath)
		return hookHandler{Type: "command", Command: cmd, Timeout: 10}
	}
	hooks := map[string]hookSpec{
		"pact": {
			SessionStart:  []hookHandler{handler(hookSessionStart)},
			PreInvocation: []hookHandler{handler(hookPreInvocation)},
			PreToolUse:    []toolHookGroup{{Matcher: "", Hooks: []hookHandler{handler(hookPreToolUse)}}},
			PostToolUse:   []toolHookGroup{{Matcher: "", Hooks: []hookHandler{handler(hookPostToolUse)}}},
			Stop:          []hookHandler{handler(hookStop)},
		},
	}
	return writeJSONFile(path, "Antigravity hooks config", hooks)
}

func writeJSONFile(path, label string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", label, err)
	}
	data = append(data, '\n')
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove stale %s: %w", label, err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", label, err)
	}
	return nil
}

func replaceSymlink(target, link string) error {
	if err := os.RemoveAll(link); err != nil {
		return err
	}
	return os.Symlink(target, link)
}

func executablePath() string {
	path, err := os.Executable()
	if err != nil || path == "" {
		return "pact-agent"
	}
	return path
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
