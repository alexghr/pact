// Package config loads Pact host and agent settings.
package config

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	// Schedule timezones must resolve on hosts without a zoneinfo database.
	_ "time/tzdata"
	"unicode"
	"unicode/utf8"

	"github.com/alexghr/pact/internal/harness"
	"github.com/robfig/cron/v3"
	"go.yaml.in/yaml/v4"
)

type HostConfig struct {
	// Schema is an optional JSON Schema reference accepted for editor tooling.
	// Pact ignores its value.
	Schema           string               `yaml:"$schema,omitempty"`
	Git              Git                  `yaml:"git,omitempty"`
	MCP              map[string]MCPServer `yaml:"mcp,omitempty"`
	Permissions      harness.Permissions  `yaml:"permissions,omitempty"`
	Chief            *Chief               `yaml:"chief,omitempty"`
	Staff            map[string]Staff     `yaml:"staff,omitempty"`
	Triggers         map[string]Trigger   `yaml:"triggers,omitempty"`
	Pkgs             []string             `yaml:"pkgs,omitempty"`
	Nix              Nix                  `yaml:"nix,omitempty"`
	DatabasePath     string               `yaml:"databasePath,omitempty"`
	WorkspaceRoot    string               `yaml:"workspaceRoot,omitempty"`
	HarnessStateRoot string               `yaml:"harnessStateRoot,omitempty"`
	ClaudeDir        string               `yaml:"-"`
	OAuthDir         string               `yaml:"oauthDir,omitempty"`
	DefaultHarness   harness.Name         `yaml:"defaultHarness,omitempty"`
	Path             string               `yaml:"-"`
}

const (
	DefaultChiefMaxDispatchesPerTurn    = 3
	DefaultChiefMaxHumanMessagesPerTurn = 1
)

type Chief struct {
	Permissions             harness.Permissions `yaml:"permissions,omitempty"`
	Harness                 harness.Name        `yaml:"harness,omitempty"`
	Model                   string              `yaml:"model,omitempty"`
	Effort                  string              `yaml:"effort,omitempty"`
	Prompt                  string              `yaml:"prompt,omitempty"`
	Workspace               string              `yaml:"workspace,omitempty"`
	MaxDispatchesPerTurn    *int                `yaml:"maxDispatchesPerTurn,omitempty"`
	MaxHumanMessagesPerTurn *int                `yaml:"maxHumanMessagesPerTurn,omitempty"`
}

func (c *Chief) EffectiveMaxDispatchesPerTurn() int {
	if c == nil || c.MaxDispatchesPerTurn == nil {
		return DefaultChiefMaxDispatchesPerTurn
	}
	return *c.MaxDispatchesPerTurn
}

func (c *Chief) EffectiveMaxHumanMessagesPerTurn() int {
	if c == nil || c.MaxHumanMessagesPerTurn == nil {
		return DefaultChiefMaxHumanMessagesPerTurn
	}
	return *c.MaxHumanMessagesPerTurn
}

type Staff struct {
	Permissions harness.Permissions `yaml:"permissions,omitempty"`
	Description string              `yaml:"description,omitempty"`
	Harness     harness.Name        `yaml:"harness,omitempty"`
	Model       string              `yaml:"model,omitempty"`
	Effort      string              `yaml:"effort,omitempty"`
	Prompt      string              `yaml:"prompt,omitempty"`
	Workspace   string              `yaml:"workspace,omitempty"`
}

// Trigger brings something to Chief's attention. An event trigger selects
// events published by one source: an event matches when its source and kind
// are equal and each match field equals the payload's top-level field of that
// name. A schedule queues its prompt for Chief at the times a cron expression
// selects in a time zone, optionally with Chief execution settings:
//
//	pactReviews:
//	  source: private-forge
//	  kind: review.changes_requested
//	  match: {repository: ag/pact}
//	  prompt: Decide whether the review needs follow-up.
//	deskMaintenance:
//	  cron: "30 7 * * 1-5"
//	  timezone: Europe/London
//	  prompt: Tidy the desk notes.
//	  effort: low
type Trigger struct {
	Source   string         `yaml:"source,omitempty"`
	Kind     string         `yaml:"kind,omitempty"`
	Match    map[string]any `yaml:"match,omitempty"`
	Cron     string         `yaml:"cron,omitempty"`
	Timezone string         `yaml:"timezone,omitempty"`
	Harness  harness.Name   `yaml:"harness,omitempty"`
	Model    string         `yaml:"model,omitempty"`
	Effort   string         `yaml:"effort,omitempty"`
	Prompt   string         `yaml:"prompt,omitempty"`
	Disabled bool           `yaml:"disabled,omitempty"`
	schedule cron.Schedule
}

// NextOccurrence returns the next scheduled instant after now, or zero for
// disabled triggers and event subscriptions.
func (t Trigger) NextOccurrence(now time.Time) time.Time {
	if t.Disabled || t.schedule == nil {
		return time.Time{}
	}
	return t.schedule.Next(now)
}

const (
	MaxTriggerNameLen     = 32
	MaxTriggerPromptRunes = 4000
	// MaxEventNameLen bounds event kind and source names.
	MaxEventNameLen = 64
)

type MCPServer struct {
	URL       string            `yaml:"url"`
	Token     string            `yaml:"token,omitempty"`
	TokenFile string            `yaml:"tokenFile,omitempty"`
	OAuth     *MCPOAuth         `yaml:"oauth,omitempty"`
	Headers   map[string]string `yaml:"headers,omitempty"`
}

type MCPOAuth struct {
	ClientInfo       MCPClientInfo `yaml:"clientInfo,omitempty"`
	ClientID         string        `yaml:"clientId,omitempty"`
	ClientSecret     string        `yaml:"clientSecret,omitempty"`
	ClientSecretFile string        `yaml:"clientSecretFile,omitempty"`
	CallbackPort     int           `yaml:"callbackPort,omitempty"`
	Scopes           []string      `yaml:"scopes,omitempty"`
}

type MCPClientInfo struct {
	Name    string `yaml:"name,omitempty"`
	Version string `yaml:"version,omitempty"`
}

type Git struct {
	Name           string   `yaml:"name"`
	Email          string   `yaml:"email"`
	SSHKey         string   `yaml:"sshKey"`
	KnownHosts     string   `yaml:"knownHosts,omitempty"`
	AllowedRemotes []string `yaml:"allowedRemotes,omitempty"`
}

// Nix configures additional binary caches for Pact's shared pact-nix daemon
// and agent sessions, extending Nix's built-in cache.nixos.org defaults.
type Nix struct {
	Substituters      []string `yaml:"substituters,omitempty"`
	TrustedPublicKeys []string `yaml:"trustedPublicKeys,omitempty"`
	NetrcFile         string   `yaml:"netrcFile,omitempty"`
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
			return "config.yaml"
		}
		dir = filepath.Join(home, ".config")
	}

	return filepath.Join(dir, "pact", "config.yaml")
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
	if err := file.Close(); err != nil {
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
	cfg, err := decodeHostConfig(data)
	if err != nil {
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
	if err := cfg.Permissions.Validate(); err != nil {
		return HostConfig{}, err
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.MCP)) {
		if err := ValidateMCPName(name); err != nil {
			return HostConfig{}, err
		}
		server := cfg.MCP[name]
		if server.TokenFile != "" {
			server.TokenFile, err = resolvePath(path, server.TokenFile)
			if err != nil {
				return HostConfig{}, fmt.Errorf("resolve mcp.%s.tokenFile: %w", name, err)
			}
		}
		if server.OAuth != nil && server.OAuth.ClientSecretFile != "" {
			server.OAuth.ClientSecretFile, err = resolvePath(path, server.OAuth.ClientSecretFile)
			if err != nil {
				return HostConfig{}, fmt.Errorf("resolve mcp.%s.oauth.clientSecretFile: %w", name, err)
			}
		}
		for _, header := range slices.Sorted(maps.Keys(server.Headers)) {
			if strings.TrimSpace(header) == "" || strings.ContainsAny(header, ":\r\n \t") {
				return HostConfig{}, fmt.Errorf("invalid mcp.%s.headers key %q", name, header)
			}
			if strings.ContainsAny(server.Headers[header], "\r\n") {
				return HostConfig{}, fmt.Errorf("invalid mcp.%s.headers[%q] value (must not contain line breaks)", name, header)
			}
			if strings.EqualFold(header, "Authorization") {
				return HostConfig{}, fmt.Errorf("mcp.%s.headers must not set Authorization", name)
			}
		}
		cfg.MCP[name] = server
	}

	if cfg.DefaultHarness != "" && !cfg.DefaultHarness.Valid() {
		return HostConfig{}, fmt.Errorf("invalid defaultHarness %q (expected agy or pi)", cfg.DefaultHarness)
	}
	if cfg.Chief != nil {
		if err := cfg.Chief.Permissions.ValidateAt("chief.permissions"); err != nil {
			return HostConfig{}, err
		}
		if cfg.Chief.Harness != "" && !cfg.Chief.Harness.Valid() {
			return HostConfig{}, fmt.Errorf("invalid chief.harness %q (expected agy or pi)", cfg.Chief.Harness)
		}
		if cfg.Chief.MaxDispatchesPerTurn != nil && *cfg.Chief.MaxDispatchesPerTurn < 1 {
			return HostConfig{}, fmt.Errorf("invalid chief.maxDispatchesPerTurn %d (must be at least 1)", *cfg.Chief.MaxDispatchesPerTurn)
		}
		if cfg.Chief.MaxHumanMessagesPerTurn != nil && *cfg.Chief.MaxHumanMessagesPerTurn < 1 {
			return HostConfig{}, fmt.Errorf("invalid chief.maxHumanMessagesPerTurn %d (must be at least 1)", *cfg.Chief.MaxHumanMessagesPerTurn)
		}
	}

	staffNames := slices.Sorted(maps.Keys(cfg.Staff))
	seenStaffNames := make(map[string]string, len(staffNames))
	for _, name := range staffNames {
		if err := ValidateStaffName(name); err != nil {
			return HostConfig{}, err
		}
		lower := strings.ToLower(name)
		if existing, exists := seenStaffNames[lower]; exists {
			return HostConfig{}, fmt.Errorf("duplicate staff name %q (conflicts with %q)", name, existing)
		}
		seenStaffNames[lower] = name
		member := cfg.Staff[name]
		if err := member.Permissions.ValidateAt("staff." + name + ".permissions"); err != nil {
			return HostConfig{}, err
		}
		if member.Harness != "" && !member.Harness.Valid() {
			return HostConfig{}, fmt.Errorf("invalid staff.%s.harness %q (expected agy or pi)", name, member.Harness)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(cfg.Triggers)) {
		trigger, err := validateTrigger(name, cfg.Triggers[name])
		if err != nil {
			return HostConfig{}, err
		}
		cfg.Triggers[name] = trigger
	}

	seenPkgs := make(map[string]struct{}, len(cfg.Pkgs))
	for i, pkg := range cfg.Pkgs {
		if err := ValidatePkg(pkg); err != nil {
			return HostConfig{}, fmt.Errorf("pkgs[%d]: %w", i, err)
		}
		if _, exists := seenPkgs[pkg]; exists {
			return HostConfig{}, fmt.Errorf("duplicate pkgs[%d] %q", i, pkg)
		}
		seenPkgs[pkg] = struct{}{}
	}

	seenSubstituters := make(map[string]int, len(cfg.Nix.Substituters))
	for i, raw := range cfg.Nix.Substituters {
		if err := ValidateNixSubstituter(raw); err != nil {
			return HostConfig{}, fmt.Errorf("nix.substituters[%d]: %w", i, err)
		}
		if prev, exists := seenSubstituters[raw]; exists {
			return HostConfig{}, fmt.Errorf("duplicate nix.substituters[%d] (matches nix.substituters[%d])", i, prev)
		}
		seenSubstituters[raw] = i
	}

	seenPublicKeyNames := make(map[string]int, len(cfg.Nix.TrustedPublicKeys))
	for i, key := range cfg.Nix.TrustedPublicKeys {
		if err := ValidateNixPublicKey(key); err != nil {
			return HostConfig{}, fmt.Errorf("nix.trustedPublicKeys[%d]: %w", i, err)
		}
		name, _, _ := strings.Cut(key, ":")
		if prev, exists := seenPublicKeyNames[name]; exists {
			return HostConfig{}, fmt.Errorf("duplicate nix.trustedPublicKeys[%d] key name (matches nix.trustedPublicKeys[%d]; key rotation requires distinct names)", i, prev)
		}
		seenPublicKeyNames[name] = i
	}

	if cfg.Nix.NetrcFile != "" {
		cfg.Nix.NetrcFile, err = resolvePath(path, cfg.Nix.NetrcFile)
		if err != nil {
			return HostConfig{}, fmt.Errorf("resolve nix.netrcFile: %w", err)
		}
	}

	if cfg.DatabasePath == "" || cfg.WorkspaceRoot == "" || cfg.HarnessStateRoot == "" || cfg.OAuthDir == "" {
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
		if cfg.OAuthDir == "" {
			cfg.OAuthDir = filepath.Join(dir, "mcp-oauth")
		}
	}
	for _, setting := range []struct {
		name  string
		value *string
	}{
		{"databasePath", &cfg.DatabasePath},
		{"workspaceRoot", &cfg.WorkspaceRoot},
		{"harnessStateRoot", &cfg.HarnessStateRoot},
		{"oauthDir", &cfg.OAuthDir},
	} {
		*setting.value, err = resolvePath(path, *setting.value)
		if err != nil {
			return HostConfig{}, fmt.Errorf("resolve %s: %w", setting.name, err)
		}
	}
	if err := cfg.validatePaths(path); err != nil {
		return HostConfig{}, err
	}
	// Pin the resolved directory even before setup creates the profile. A
	// later config load may follow a different harness root or symlink.
	cfg.ClaudeDir, err = CanonicalPath(filepath.Join(cfg.HarnessStateRoot, "claude"))
	if err != nil {
		return HostConfig{}, fmt.Errorf("resolve Claude Code profile root: %w", err)
	}
	var chiefWorkspace string
	if cfg.Chief != nil {
		if cfg.Chief.Workspace == "" {
			cfg.Chief.Workspace = filepath.Join(cfg.WorkspaceRoot, "chief")
		} else {
			cfg.Chief.Workspace, err = resolvePath(path, cfg.Chief.Workspace)
			if err != nil {
				return HostConfig{}, fmt.Errorf("resolve chief.workspace: %w", err)
			}
		}
		chiefWorkspace, err = CanonicalPath(cfg.Chief.Workspace)
		if err != nil {
			return HostConfig{}, fmt.Errorf("resolve chief.workspace: %w", err)
		}
	}

	seenWorkspaces := make(map[string]string, len(staffNames))
	for _, name := range staffNames {
		member := cfg.Staff[name]
		if member.Workspace == "" {
			member.Workspace = filepath.Join(cfg.WorkspaceRoot, "staff", name)
		} else {
			member.Workspace, err = resolvePath(path, member.Workspace)
			if err != nil {
				return HostConfig{}, fmt.Errorf("resolve staff.%s.workspace: %w", name, err)
			}
		}
		canonical, err := CanonicalPath(member.Workspace)
		if err != nil {
			return HostConfig{}, fmt.Errorf("resolve staff.%s.workspace: %w", name, err)
		}
		if chiefWorkspace != "" && canonical == chiefWorkspace {
			return HostConfig{}, fmt.Errorf("staff.%s.workspace must not match chief.workspace (%s)", name, canonical)
		}
		if other, exists := seenWorkspaces[canonical]; exists {
			return HostConfig{}, fmt.Errorf("staff.%s.workspace duplicates staff.%s.workspace (%s)", name, other, canonical)
		}
		seenWorkspaces[canonical] = name
		cfg.Staff[name] = member
	}
	return cfg, nil
}

func decodeHostConfig(data []byte) (HostConfig, error) {
	loader, err := yaml.NewLoader(bytes.NewReader(data), yaml.WithKnownFields(), yaml.WithUniqueKeys())
	if err != nil {
		return HostConfig{}, err
	}

	var cfg HostConfig
	if err := loader.Load(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return HostConfig{}, nil
		}
		return HostConfig{}, err
	}

	var extra yaml.Node
	if err := loader.Load(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return HostConfig{}, err
		}
		return HostConfig{}, errors.New("multiple YAML documents are not supported")
	}

	return cfg, nil
}

// EffectiveDefaultHarness returns DefaultHarness, falling back to harness.Pi.
func (cfg HostConfig) EffectiveDefaultHarness() harness.Name {
	if cfg.DefaultHarness != "" {
		return cfg.DefaultHarness
	}
	return harness.Pi
}

// ChiefPermissions returns the effective permissions for Chief sessions.
func (cfg HostConfig) ChiefPermissions() harness.Permissions {
	if cfg.Chief == nil {
		return cfg.Permissions
	}
	return cfg.Permissions.Resolve(cfg.Chief.Permissions)
}

// StaffPermissions returns the effective permissions for the given staff member.
func (cfg HostConfig) StaffPermissions(member Staff) harness.Permissions {
	return cfg.Permissions.Resolve(member.Permissions)
}

// ResolveTargetSettings resolves harness, model, and effort for an inbox target
// ("chief" or a configured staff name), applying config defaults while
// preserving explicit overrides.
func (cfg HostConfig) ResolveTargetSettings(target string, overrideHarness harness.Name, model, effort string) (harness.Name, string, string, error) {
	defaultHarness := cfg.EffectiveDefaultHarness()

	resolved := harness.Name(strings.TrimSpace(string(overrideHarness)))
	model = strings.TrimSpace(model)
	effort = strings.TrimSpace(effort)

	switch target {
	case "chief":
		if cfg.Chief != nil {
			resolved, model, effort = applyProfileDefaults(resolved, model, effort, cfg.Chief.Harness, cfg.Chief.Model, cfg.Chief.Effort, defaultHarness)
		} else if resolved == "" {
			resolved = defaultHarness
		}
	default:
		member, ok := cfg.Staff[target]
		if !ok {
			return "", "", "", fmt.Errorf("unknown inbox target %q (expected chief or configured staff)", target)
		}
		resolved, model, effort = applyProfileDefaults(resolved, model, effort, member.Harness, member.Model, member.Effort, defaultHarness)
	}

	if !resolved.Valid() {
		return "", "", "", fmt.Errorf("invalid harness %q (expected agy or pi)", resolved)
	}
	return resolved, model, effort, nil
}

func applyProfileDefaults(overrideHarness harness.Name, model, effort string, profileHarness harness.Name, profileModel, profileEffort string, defaultHarness harness.Name) (harness.Name, string, string) {
	effectiveProfileHarness := profileHarness
	if effectiveProfileHarness == "" {
		effectiveProfileHarness = defaultHarness
	}
	if overrideHarness == "" {
		overrideHarness = effectiveProfileHarness
	}
	if overrideHarness == effectiveProfileHarness {
		if model == "" {
			model = profileModel
		}
		if effort == "" {
			effort = profileEffort
		}
	}
	return overrideHarness, model, effort
}

var (
	pkgNamePattern     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_+-]*(\.[A-Za-z0-9_][A-Za-z0-9_+-]*)*$`)
	mcpNamePattern     = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	staffNamePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	triggerNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	eventNamePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
)

// ValidatePkg reports whether name is a valid nixpkgs attribute path
// (dot-separated segments of ASCII letters, digits, '_', '-', or '+', each
// starting with a letter, digit, or '_').
func ValidatePkg(name string) error {
	if name == "" {
		return errors.New("package name must not be empty")
	}
	if !pkgNamePattern.MatchString(name) {
		return fmt.Errorf("invalid nixpkgs attribute path %q (expected dot-separated segments of ASCII letters, digits, '_', '-', or '+', without flake prefixes)", name)
	}
	return nil
}

// ValidateNixSubstituter reports whether raw is an absolute HTTP(S) Nix binary
// cache URL without whitespace, control characters, userinfo, or '#' fragments.
// Errors omit raw so rejected credentials cannot reach running agents on live
// config reloads.
func ValidateNixSubstituter(raw string) error {
	if raw == "" {
		return errors.New("substituter URL must not be empty")
	}
	if strings.Contains(raw, "#") || hasSpaceOrControl(raw) {
		return errors.New("invalid substituter URL (must be an absolute HTTP(S) URL without whitespace, control characters, userinfo, or '#')")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return errors.New("invalid substituter URL (must be an absolute HTTP(S) URL without whitespace, control characters, userinfo, or '#')")
	}
	return nil
}

// ValidateNixPublicKey reports whether key has the Nix public key format
// "<name>:<base64>" encoding a 32-byte Ed25519 public key without whitespace,
// control characters, or '#' comments. Errors omit key so rejected private key
// material cannot reach running agents on live config reloads.
func ValidateNixPublicKey(key string) error {
	if key == "" {
		return errors.New("trusted public key must not be empty")
	}
	if strings.Contains(key, "#") || hasSpaceOrControl(key) {
		return errors.New("invalid trusted public key (expected <name>:<base64> without whitespace, control characters, or '#')")
	}
	name, encoded, ok := strings.Cut(key, ":")
	if !ok || name == "" || encoded == "" {
		return errors.New("invalid trusted public key (expected <name>:<base64>)")
	}
	var decoded []byte
	var err error
	if strings.Contains(encoded, "=") {
		decoded, err = base64.StdEncoding.DecodeString(encoded)
	} else {
		decoded, err = base64.RawStdEncoding.DecodeString(encoded)
	}
	if err != nil || len(decoded) != ed25519.PublicKeySize {
		return errors.New("invalid trusted public key (expected base64-encoded 32-byte Ed25519 public key)")
	}
	return nil
}

func hasSpaceOrControl(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0
}

// ValidateMCPName reports whether name is a valid, non-reserved MCP server
// identifier (ASCII letters, digits, '-' or '_').
func ValidateMCPName(name string) error {
	if name == "pact_chief" || name == "pact_staff" {
		return fmt.Errorf("mcp.%s is reserved", name)
	}
	if !mcpNamePattern.MatchString(name) {
		return fmt.Errorf("invalid mcp server name %q (expected ASCII letters, digits, '-' or '_')", name)
	}
	return nil
}

// ValidateStaffName reports whether name is a valid, non-reserved staff
// identifier (ASCII letters, digits, '-' or '_', starting with an ASCII letter
// or digit, and not matching the built-in targets "chief" or "human").
func ValidateStaffName(name string) error {
	if !staffNamePattern.MatchString(name) {
		return fmt.Errorf("invalid staff name %q (expected ASCII letters, digits, '-' or '_', starting with letter or digit)", name)
	}
	switch strings.ToLower(name) {
	case "chief", "human":
		return fmt.Errorf("staff name %q is reserved", name)
	}
	return nil
}

// validateTrigger checks a trigger and normalizes its match values.
func validateTrigger(name string, trigger Trigger) (Trigger, error) {
	if len(name) > MaxTriggerNameLen || !triggerNamePattern.MatchString(name) {
		return Trigger{}, fmt.Errorf("invalid trigger name %q (expected 1-%d ASCII letters, digits, '-' or '_', starting with letter or digit)", name, MaxTriggerNameLen)
	}

	trigger.Prompt = strings.TrimSpace(trigger.Prompt)
	if !utf8.ValidString(trigger.Prompt) || utf8.RuneCountInString(trigger.Prompt) > MaxTriggerPromptRunes {
		return Trigger{}, fmt.Errorf("triggers.%s.prompt must be UTF-8 of at most %d characters", name, MaxTriggerPromptRunes)
	}
	if trigger.Cron != "" {
		return validateSchedule(name, trigger)
	}
	// Event data never selects execution settings.
	if trigger.Timezone != "" || trigger.Harness != "" || trigger.Model != "" || trigger.Effort != "" {
		return Trigger{}, fmt.Errorf("triggers.%s: timezone, harness, model and effort apply only to schedules", name)
	}

	if !ValidEventName(trigger.Source) {
		return Trigger{}, fmt.Errorf("invalid triggers.%s.source %q (expected 1-%d lowercase letters, digits, '.', '_' or '-', starting with a letter or digit)", name, trigger.Source, MaxEventNameLen)
	}
	if !ValidEventName(trigger.Kind) {
		return Trigger{}, fmt.Errorf("invalid triggers.%s.kind %q (expected 1-%d lowercase letters, digits, '.', '_' or '-', starting with a letter or digit)", name, trigger.Kind, MaxEventNameLen)
	}
	if ReservedEventKind(trigger.Kind) {
		return Trigger{}, fmt.Errorf("triggers.%s.kind %q is reserved for Pact", name, trigger.Kind)
	}

	match, err := NormalizeMatch(trigger.Match)
	if err != nil {
		return Trigger{}, fmt.Errorf("triggers.%s.match: %w", name, err)
	}
	trigger.Match = match
	return trigger, nil
}

// validateSchedule checks a schedule and normalizes the spacing of its cron
// expression.
func validateSchedule(name string, trigger Trigger) (Trigger, error) {
	if trigger.Source != "" || trigger.Kind != "" || len(trigger.Match) > 0 {
		return Trigger{}, fmt.Errorf("triggers.%s: a schedule cannot also select events (source, kind or match)", name)
	}

	// Local would make occurrences depend on the host's TZ setting.
	if trigger.Timezone == "" || trigger.Timezone == "Local" {
		return Trigger{}, fmt.Errorf("triggers.%s.timezone is required (an IANA name such as Europe/London, or UTC)", name)
	}
	loc, err := time.LoadLocation(trigger.Timezone)
	if err != nil {
		return Trigger{}, fmt.Errorf("invalid triggers.%s.timezone %q: %w", name, trigger.Timezone, err)
	}
	trigger.Cron = strings.Join(strings.Fields(trigger.Cron), " ")
	trigger.schedule, err = parseCron(trigger.Cron, loc)
	if err != nil {
		return Trigger{}, fmt.Errorf("invalid triggers.%s.cron %q: %w", name, trigger.Cron, err)
	}
	if trigger.schedule.Next(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)).IsZero() {
		return Trigger{}, fmt.Errorf("invalid triggers.%s.cron %q: it never runs", name, trigger.Cron)
	}

	if trigger.Prompt == "" {
		return Trigger{}, fmt.Errorf("triggers.%s.prompt is required for a schedule; it is Chief's instruction", name)
	}
	if trigger.Harness != "" && !trigger.Harness.Valid() {
		return Trigger{}, fmt.Errorf("invalid triggers.%s.harness %q (expected agy, claude, or pi)", name, trigger.Harness)
	}
	trigger.Model = strings.TrimSpace(trigger.Model)
	trigger.Effort = strings.TrimSpace(trigger.Effort)
	return trigger, nil
}

// NormalizeMatch checks payload match values and returns them as strings,
// booleans or int64 integers. Integers compare exactly, so large IDs never
// collide; fractional and non-finite numbers are rejected.
func NormalizeMatch(match map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(match))
	for field, value := range match {
		if strings.TrimSpace(field) == "" {
			return nil, errors.New("empty field name")
		}
		switch v := value.(type) {
		case string, bool, int64:
			out[field] = v
		case int:
			out[field] = int64(v)
		case uint64:
			if v > math.MaxInt64 {
				return nil, fmt.Errorf("%s: integer out of range; use a string", field)
			}
			out[field] = int64(v)
		case json.Number:
			n, err := strconv.ParseInt(string(v), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%s: %s is not an integer in range; use a string", field, v)
			}
			out[field] = n
		default:
			return nil, fmt.Errorf("%s: must be a string, integer or boolean", field)
		}
	}
	return out, nil
}

// MatchFields reports whether every normalized match value equals the payload
// field of that name. Payload numbers must be decoded as json.Number; an
// integer matches only a number written as that exact integer.
func MatchFields(match, payload map[string]any) bool {
	for field, want := range match {
		got, ok := payload[field]
		if !ok {
			return false
		}
		switch want := want.(type) {
		case int64:
			number, isNumber := got.(json.Number)
			if !isNumber {
				return false
			}
			n, err := strconv.ParseInt(string(number), 10, 64)
			if err != nil || n != want {
				return false
			}
		default:
			if got != want {
				return false
			}
		}
	}
	return true
}

// ReservedEventKind reports whether kind is one Pact records for its own
// deliveries. They never come from a connector, so Chief can trust their
// provenance, and no trigger or watch can select them.
func ReservedEventKind(kind string) bool {
	switch kind {
	case "schedule.due", "timer.due", "staff.ended":
		return true
	}
	return false
}

// ValidEventName accepts event kind and source names such as "ci.failed" or
// "home-ci".
func ValidEventName(name string) bool {
	return len(name) <= MaxEventNameLen && eventNamePattern.MatchString(name)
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
	targets := []struct{ name, path string }{
		{"databasePath", cfg.DatabasePath},
		{"harnessStateRoot", cfg.HarnessStateRoot},
		{"oauthDir", cfg.OAuthDir},
		{"config directory", filepath.Dir(configPath)},
		{"config file", configPath},
	}
	if cfg.Nix.NetrcFile != "" {
		targets = append(targets, struct{ name, path string }{"nix.netrcFile", cfg.Nix.NetrcFile})
	}
	for _, target := range targets {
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
