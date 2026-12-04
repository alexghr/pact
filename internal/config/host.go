// Package config loads the user's Pact settings without external dependencies.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type HostConfig struct {
	Git              Git                  `json:"git,omitzero"`
	MCP              map[string]MCPServer `json:"mcp,omitempty"`
	Approvals        Approvals            `json:"approvals,omitzero"`
	Chief            *Chief               `json:"chief,omitempty"`
	DatabasePath     string               `json:"databasePath"`
	WorkspaceRoot    string               `json:"workspaceRoot"`
	HarnessStateRoot string               `json:"harnessStateRoot,omitempty"`
	DefaultHarness   string               `json:"defaultHarness,omitempty"`
	Path             string               `json:"-"`
}

type Chief struct {
	Harness   string `json:"harness,omitempty"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
	Prompt    string `json:"prompt,omitempty"`
	Workspace string `json:"workspace,omitempty"`
}

type MCPServer struct {
	URL           string   `json:"url"`
	Token         string   `json:"token,omitempty"`
	TokenFile     string   `json:"tokenFile,omitempty"`
	AllowedTools  []string `json:"allowedTools,omitempty"`
	ApprovalTools []string `json:"approvalTools,omitempty"`
}

type Approvals struct {
	Socket         string `json:"socket"`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty"`
}

type Git struct {
	Name           string   `json:"name"`
	Email          string   `json:"email"`
	SSHKey         string   `json:"sshKey"`
	KnownHosts     string   `json:"knownHosts,omitempty"`
	AllowedRemotes []string `json:"allowedRemotes,omitempty"`
}

// RuntimeDir selects Pact's per-user directory under XDG_RUNTIME_DIR, falling
// back to the host temporary directory. Callers create and validate it as needed.
func RuntimeDir() string {
	root := os.Getenv("XDG_RUNTIME_DIR")
	if root == "" {
		root = os.TempDir()
	}
	return filepath.Join(root, fmt.Sprintf("pact-%d", os.Getuid()))
}

func DefaultHostPath() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "config.json"
		}
		dir = filepath.Join(home, ".config")
	}

	return filepath.Join(dir, "pact", "config.json")
}

func InitEmptyConfig(path string) error {
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	file, err := os.CreateTemp(dir, ".pact-config-*")
	if err != nil {
		return fmt.Errorf("create initial config: %w", err)
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(HostConfig{})
	if err := errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("write initial config: %w", err)
	}

	// Publish the complete file without overwriting a config created meanwhile.
	if err := os.Link(file.Name(), path); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("init config at %s: %w", path, err)
	}
	return nil
}

func Load(path string) (HostConfig, error) {
	if path == "" {
		return HostConfig{}, errors.New("empty config path")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return HostConfig{}, fmt.Errorf("open Pact config: %w", err)
	}
	var cfg HostConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return HostConfig{}, fmt.Errorf("decode Pact config %s: %w", path, err)
	}
	cfg.Path, err = filepath.Abs(path)
	if err != nil {
		return HostConfig{}, fmt.Errorf("resolve config path: %w", err)
	}
	if cfg.Git.SSHKey != "" {
		cfg.Git.SSHKey, err = resolvePath(path, cfg.Git.SSHKey)
		if err != nil {
			return HostConfig{}, fmt.Errorf("resolve git.sshKey: %w", err)
		}
	}
	if cfg.Git.KnownHosts != "" {
		cfg.Git.KnownHosts, err = resolvePath(path, cfg.Git.KnownHosts)
		if err != nil {
			return HostConfig{}, fmt.Errorf("resolve git.knownHosts: %w", err)
		}
	}
	if cfg.Approvals.Socket != "" {
		cfg.Approvals.Socket, err = resolvePath(path, cfg.Approvals.Socket)
		if err != nil {
			return HostConfig{}, fmt.Errorf("resolve approvals.socket: %w", err)
		}
	}
	for name, server := range cfg.MCP {
		if name == "pact_chief" {
			return HostConfig{}, errors.New("mcp.pact_chief is reserved")
		}
		if server.TokenFile == "" {
			continue
		}
		server.TokenFile, err = resolvePath(path, server.TokenFile)
		if err != nil {
			return HostConfig{}, fmt.Errorf("resolve mcp.%s.tokenFile: %w", name, err)
		}
		cfg.MCP[name] = server
	}

	switch cfg.DefaultHarness {
	case "", "pi", "agy":
	default:
		return HostConfig{}, fmt.Errorf("invalid defaultHarness %q (expected agy or pi)", cfg.DefaultHarness)
	}
	if cfg.Chief != nil {
		switch cfg.Chief.Harness {
		case "", "pi", "agy":
		default:
			return HostConfig{}, fmt.Errorf("invalid chief.harness %q (expected agy or pi)", cfg.Chief.Harness)
		}
	}

	if cfg.DatabasePath == "" || cfg.WorkspaceRoot == "" || cfg.HarnessStateRoot == "" {
		dir, err := defaultStateDir()
		if err != nil {
			return HostConfig{}, err
		}
		if cfg.DatabasePath == "" {
			cfg.DatabasePath = filepath.Join(dir, "store.sqlite")
		}
		if cfg.WorkspaceRoot == "" {
			cfg.WorkspaceRoot = filepath.Join(dir, "workspaces")
		}
		if cfg.HarnessStateRoot == "" {
			cfg.HarnessStateRoot = filepath.Join(dir, "harness")
		}
	}
	for _, setting := range []struct {
		name  string
		value *string
	}{
		{"databasePath", &cfg.DatabasePath},
		{"workspaceRoot", &cfg.WorkspaceRoot},
		{"harnessStateRoot", &cfg.HarnessStateRoot},
	} {
		*setting.value, err = resolvePath(path, *setting.value)
		if err != nil {
			return HostConfig{}, fmt.Errorf("resolve %s: %w", setting.name, err)
		}
	}
	if err := cfg.validatePaths(path); err != nil {
		return HostConfig{}, err
	}
	if cfg.Chief != nil {
		if cfg.Chief.Workspace == "" {
			cfg.Chief.Workspace = filepath.Join(cfg.WorkspaceRoot, "chief")
		} else {
			cfg.Chief.Workspace, err = resolvePath(path, cfg.Chief.Workspace)
			if err != nil {
				return HostConfig{}, fmt.Errorf("resolve chief.workspace: %w", err)
			}
		}
	}
	return cfg, nil
}

// ResolveTargetSettings resolves harness, model, and effort for an inbox target
// ("chief" or "worker"), applying config defaults while preserving explicit overrides.
func (cfg HostConfig) ResolveTargetSettings(target, harness, model, effort string) (string, string, string, error) {
	defaultHarness := cfg.DefaultHarness
	if defaultHarness == "" {
		defaultHarness = "pi"
	}

	harness = strings.TrimSpace(harness)
	model = strings.TrimSpace(model)
	effort = strings.TrimSpace(effort)

	switch target {
	case "chief":
		if cfg.Chief != nil {
			inheritModelAndEffort := harness == "" || cfg.Chief.Harness == "" || harness == cfg.Chief.Harness
			if harness == "" {
				harness = cfg.Chief.Harness
			}
			if inheritModelAndEffort {
				if model == "" {
					model = cfg.Chief.Model
				}
				if effort == "" {
					effort = cfg.Chief.Effort
				}
			}
		}
		if harness == "" {
			harness = defaultHarness
		}
	case "worker":
		if harness == "" {
			harness = defaultHarness
		}
	default:
		return "", "", "", fmt.Errorf("unknown inbox target %q (expected chief or worker)", target)
	}

	switch harness {
	case "pi", "agy":
	default:
		return "", "", "", fmt.Errorf("invalid harness %q (expected agy or pi)", harness)
	}
	return harness, model, effort, nil
}

func resolvePath(path, key string) (string, error) {
	if strings.HasPrefix(key, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		key = filepath.Join(home, key[2:])
	} else if !filepath.IsAbs(key) {
		key = filepath.Join(filepath.Dir(path), key)
	}
	return filepath.Abs(key)
}

func defaultStateDir() (string, error) {
	dir := os.Getenv("XDG_STATE_HOME")

	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("find catalogue home: %w", err)
		}
		dir = filepath.Join(home, ".local", "state")
	}

	if !filepath.IsAbs(dir) {
		return "", errors.New("catalogue state directory must be absolute")
	}

	return filepath.Join(dir, "pact"), nil
}

// Only the configured managed root is constrained. Operators choose what an
// explicit -w workspace exposes, including any host files inside it.
func (cfg HostConfig) validatePaths(configPath string) error {
	root, err := CanonicalPath(cfg.WorkspaceRoot)
	if err != nil {
		return fmt.Errorf("resolve workspaceRoot: %w", err)
	}
	for _, target := range []struct{ name, path string }{
		{"databasePath", cfg.DatabasePath},
		{"harnessStateRoot", cfg.HarnessStateRoot},
		{"config directory", filepath.Dir(configPath)},
		{"config file", configPath},
	} {
		path, err := CanonicalPath(target.path)
		if err != nil {
			return fmt.Errorf("resolve %s: %w", target.name, err)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." || filepath.IsLocal(rel) {
			return fmt.Errorf("workspaceRoot %s must not contain %s (%s)", root, target.name, path)
		}
	}
	return nil
}

// CanonicalPath resolves existing ancestors, including before the database or
// workspace root exists. A dangling symlink still returns an error.
func CanonicalPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(path); err == nil {
		return filepath.EvalSymlinks(path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	parent, err := CanonicalPath(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}
