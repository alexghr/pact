// Package agy adapts Pact launch options to the Antigravity CLI.
package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/alexghr/pact/internal/harness"
)

const (
	instructionsPath = "/opt/pact/agent-instructions.md"
	bundledSkillsDir = "/etc/pact/skills"
)

type mcpConfig struct {
	MCPServers map[string]mcpServer `json:"mcpServers"`
}

type mcpServer struct {
	URL string `json:"url"`
}

func Run(ctx context.Context, options harness.Options) error {
	if err := stageOnboarding(stateDir, onboardingMountPath); err != nil {
		return err
	}
	if err := stageConfig(filepath.Join(stateDir, "config"), instructionsPath, bundledSkillsDir, options.MCP); err != nil {
		return err
	}

	// Container isolation enforces host filesystem and credential boundaries,
	// so agy runs unattended without pausing on interactive tool approvals.
	args := []string{"--dangerously-skip-permissions"}
	if options.Model != "" {
		args = append(args, "--model", options.Model)
	}
	if options.Effort != "" {
		args = append(args, "--effort", options.Effort)
	}
	if _, err := os.Stat(settingsMountPath); err == nil {
		args = append(args, "--settings", settingsMountPath)
	}
	if options.BackendRef != "" {
		args = append(args, "--conversation", options.BackendRef)
	} else if options.Prompt != "" {
		args = append(args, "--prompt-interactive", options.Prompt)
	}
	return harness.RunTerminal(ctx, "agy", args)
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

func stageConfig(configDir, instructions, skills string, mcpServers map[string]string) error {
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
	if err := replaceSymlink(instructions, filepath.Join(configDir, "GEMINI.md")); err != nil {
		return fmt.Errorf("link agent instructions: %w", err)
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
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode Antigravity MCP config: %w", err)
	}
	data = append(data, '\n')
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove stale Antigravity MCP config: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write Antigravity MCP config: %w", err)
	}
	return nil
}

func replaceSymlink(target, link string) error {
	if err := os.RemoveAll(link); err != nil {
		return err
	}
	return os.Symlink(target, link)
}
