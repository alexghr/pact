package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alexghr/pact/internal/harness"
	"go.yaml.in/yaml/v4"
)

func TestWorkspaceRootLayout(t *testing.T) {
	base := t.TempDir()
	configDir := filepath.Join(base, "config")
	for _, dir := range []string{"config", "workspaces"} {
		if err := os.Mkdir(filepath.Join(base, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, link := range []struct{ path, target string }{
		{"config-link", "config"},
		{"database-link", "workspaces"},
		{"config/linked.yaml", "workspaces/config.yaml"},
		{"dangling", "missing"},
	} {
		if err := os.Symlink(filepath.Join(base, link.target), filepath.Join(base, link.path)); err != nil {
			t.Fatal(err)
		}
	}

	for _, tt := range []struct {
		name, workspaceRoot, databasePath, harnessStateRoot, oauthDir string
		defaultHarness                                                harness.Name
		configFile, wantError                                         string
	}{
		{"first launch", "../new/workspaces", "../state/store.sqlite", "../state/harness", "../state/mcp-oauth", "", "config.yaml", ""},
		{"relative paths", "managed", "state/store.sqlite", "state/harness", "state/mcp-oauth", "agy", "config.yaml", ""},
		{"sibling with shared prefix", "../workspaces", "../workspaces-state/store.sqlite", "../workspaces-harness", "../workspaces-oauth", "pi", "config.yaml", ""},
		{"nested database", "../workspaces", "../workspaces/new/store.sqlite", "../state/harness", "../state/mcp-oauth", "", "config.yaml", "must not contain databasePath"},
		{"database equals root", "../workspaces", "../workspaces", "../state/harness", "../state/mcp-oauth", "", "config.yaml", "must not contain databasePath"},
		{"nested harness state", "../workspaces", "../state/store.sqlite", "../workspaces/harness", "../state/mcp-oauth", "", "config.yaml", "must not contain harnessStateRoot"},
		{"harness state symlink", "../workspaces", "../state/store.sqlite", "../database-link/harness", "../state/mcp-oauth", "", "config.yaml", "must not contain harnessStateRoot"},
		{"nested oauth dir", "../workspaces", "../state/store.sqlite", "../state/harness", "../workspaces/mcp-oauth", "", "config.yaml", "must not contain oauthDir"},
		{"oauth dir symlink", "../workspaces", "../state/store.sqlite", "../state/harness", "../database-link/mcp-oauth", "", "config.yaml", "must not contain oauthDir"},
		{"invalid default harness", "../new/workspaces", "../state/store.sqlite", "../state/harness", "../state/mcp-oauth", "codex", "config.yaml", "invalid defaultHarness"},
		{"config directory", ".", "../state/store.sqlite", "../state/harness", "../state/mcp-oauth", "", "config.yaml", "must not contain config directory"},
		{"root symlink", "../config-link", "../state/store.sqlite", "../state/harness", "../state/mcp-oauth", "", "config.yaml", "must not contain config directory"},
		{"database parent symlink", "../workspaces", "../database-link/store.sqlite", "../state/harness", "../state/mcp-oauth", "", "config.yaml", "must not contain databasePath"},
		{"config file symlink", "../workspaces", "../state/store.sqlite", "../state/harness", "../state/mcp-oauth", "", "linked.yaml", "must not contain config file"},
		{"dangling root symlink", "../dangling", "../state/store.sqlite", "../state/harness", "../state/mcp-oauth", "", "config.yaml", "resolve workspaceRoot"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := HostConfig{
				DatabasePath:     tt.databasePath,
				WorkspaceRoot:    tt.workspaceRoot,
				HarnessStateRoot: tt.harnessStateRoot,
				OAuthDir:         tt.oauthDir,
				DefaultHarness:   tt.defaultHarness,
			}
			data, err := yaml.Dump(cfg)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(configDir, tt.configFile)
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}

			loaded, err := Load(path)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("Load() error = %v, want %q", err, tt.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if loaded.DatabasePath != filepath.Join(configDir, tt.databasePath) ||
				loaded.WorkspaceRoot != filepath.Join(configDir, tt.workspaceRoot) ||
				loaded.HarnessStateRoot != filepath.Join(configDir, tt.harnessStateRoot) ||
				loaded.OAuthDir != filepath.Join(configDir, tt.oauthDir) ||
				loaded.DefaultHarness != tt.defaultHarness {
				t.Fatalf("paths did not resolve against config directory: %+v", loaded)
			}
		})
	}

	t.Run("default harnessStateRoot", func(t *testing.T) {
		stateHome := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateHome)
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := InitEmptyConfig(path); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(stateHome, "pact", "harness")
		if loaded.HarnessStateRoot != want {
			t.Fatalf("HarnessStateRoot = %q, want %q", loaded.HarnessStateRoot, want)
		}
		wantOAuth := filepath.Join(stateHome, "pact", "mcp-oauth")
		if loaded.OAuthDir != wantOAuth {
			t.Fatalf("OAuthDir = %q, want %q", loaded.OAuthDir, wantOAuth)
		}
		if loaded.Chief != nil {
			t.Fatalf("Chief = %+v, want nil", loaded.Chief)
		}
		if loaded.Path != path {
			t.Fatalf("Path = %q, want %q", loaded.Path, path)
		}
	})
}

func TestChiefConfigValidationAndPaths(t *testing.T) {
	base := t.TempDir()
	configDir := filepath.Join(base, "config")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	t.Setenv("HOME", home)

	for _, tt := range []struct {
		name          string
		cfg           HostConfig
		wantWorkspace string
		wantError     string
	}{
		{
			name: "default chief workspace",
			cfg: HostConfig{
				DatabasePath:     "../state/store.sqlite",
				WorkspaceRoot:    "../workspaces",
				HarnessStateRoot: "../state/harness",
				Chief:            &Chief{},
			},
			wantWorkspace: filepath.Join(base, "workspaces", "chief"),
		},
		{
			name: "relative chief workspace and agy harness",
			cfg: HostConfig{
				DatabasePath:     "../state/store.sqlite",
				WorkspaceRoot:    "../workspaces",
				HarnessStateRoot: "../state/harness",
				Chief: &Chief{
					Harness:   "agy",
					Model:     "gemini-3",
					Effort:    "low",
					Prompt:    "Be concise.",
					Workspace: "../chief-desk",
				},
			},
			wantWorkspace: filepath.Join(base, "chief-desk"),
		},
		{
			name: "home-relative chief workspace and pi harness",
			cfg: HostConfig{
				DatabasePath:     "../state/store.sqlite",
				WorkspaceRoot:    "../workspaces",
				HarnessStateRoot: "../state/harness",
				Chief: &Chief{
					Harness:   "pi",
					Workspace: "~/chief",
				},
			},
			wantWorkspace: filepath.Join(home, "chief"),
		},
		{
			name: "invalid chief harness",
			cfg: HostConfig{
				DatabasePath:     "../state/store.sqlite",
				WorkspaceRoot:    "../workspaces",
				HarnessStateRoot: "../state/harness",
				Chief:            &Chief{Harness: "codex"},
			},
			wantError: "invalid chief.harness",
		},
		{
			name: "zero chief maxDispatchesPerTurn rejected",
			cfg: HostConfig{
				DatabasePath:     "../state/store.sqlite",
				WorkspaceRoot:    "../workspaces",
				HarnessStateRoot: "../state/harness",
				Chief:            &Chief{MaxDispatchesPerTurn: new(0)},
			},
			wantError: "invalid chief.maxDispatchesPerTurn",
		},
		{
			name: "negative chief maxHumanMessagesPerTurn rejected",
			cfg: HostConfig{
				DatabasePath:     "../state/store.sqlite",
				WorkspaceRoot:    "../workspaces",
				HarnessStateRoot: "../state/harness",
				Chief:            &Chief{MaxHumanMessagesPerTurn: new(-1)},
			},
			wantError: "invalid chief.maxHumanMessagesPerTurn",
		},
		{
			name: "custom chief per-turn caps",
			cfg: HostConfig{
				DatabasePath:     "../state/store.sqlite",
				WorkspaceRoot:    "../workspaces",
				HarnessStateRoot: "../state/harness",
				Chief: &Chief{
					MaxDispatchesPerTurn:    new(5),
					MaxHumanMessagesPerTurn: new(2),
				},
			},
			wantWorkspace: filepath.Join(base, "workspaces", "chief"),
		},
		{
			name: "reserved pact_chief mcp server",
			cfg: HostConfig{
				DatabasePath:     "../state/store.sqlite",
				WorkspaceRoot:    "../workspaces",
				HarnessStateRoot: "../state/harness",
				MCP:              map[string]MCPServer{"pact_chief": {URL: "http://127.0.0.1:8080/mcp", Token: "secret"}},
			},
			wantError: "mcp.pact_chief is reserved",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data, err := yaml.Dump(tt.cfg)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(configDir, "config.yaml")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			loaded, err := Load(path)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("Load() error = %v, want %q", err, tt.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if loaded.Chief == nil || loaded.Chief.Workspace != tt.wantWorkspace {
				t.Fatalf("Chief = %+v, want workspace %q", loaded.Chief, tt.wantWorkspace)
			}
			wantMaxDispatches := DefaultChiefMaxDispatchesPerTurn
			if tt.cfg.Chief != nil && tt.cfg.Chief.MaxDispatchesPerTurn != nil {
				wantMaxDispatches = *tt.cfg.Chief.MaxDispatchesPerTurn
			}
			wantMaxHuman := DefaultChiefMaxHumanMessagesPerTurn
			if tt.cfg.Chief != nil && tt.cfg.Chief.MaxHumanMessagesPerTurn != nil {
				wantMaxHuman = *tt.cfg.Chief.MaxHumanMessagesPerTurn
			}
			if loaded.Chief.EffectiveMaxDispatchesPerTurn() != wantMaxDispatches ||
				loaded.Chief.EffectiveMaxHumanMessagesPerTurn() != wantMaxHuman {
				t.Fatalf("Chief caps = (%d, %d), want (%d, %d)",
					loaded.Chief.EffectiveMaxDispatchesPerTurn(), loaded.Chief.EffectiveMaxHumanMessagesPerTurn(),
					wantMaxDispatches, wantMaxHuman)
			}
			if loaded.Path != path {
				t.Fatalf("Path = %q, want %q", loaded.Path, path)
			}
		})
	}
}

func TestResolveTargetSettings(t *testing.T) {
	cfg := HostConfig{
		DefaultHarness: "pi",
		Chief: &Chief{
			Harness: "agy",
			Model:   "gemini-fast",
			Effort:  "low",
		},
		Staff: map[string]Staff{
			"bob": {
				Harness: "pi",
				Model:   "gpt-5",
				Effort:  "high",
			},
			"lexy": {
				Model:  "gpt-default",
				Effort: "medium",
			},
		},
	}

	for _, tt := range []struct {
		name        string
		cfg         HostConfig
		target      string
		inHarness   harness.Name
		inModel     string
		inEffort    string
		wantHarness harness.Name
		wantModel   string
		wantEffort  string
		wantError   string
	}{
		{
			name:        "chief inherits config defaults",
			cfg:         cfg,
			target:      "chief",
			wantHarness: "agy",
			wantModel:   "gemini-fast",
			wantEffort:  "low",
		},
		{
			name:        "chief overrides model and preserves effort",
			cfg:         cfg,
			target:      "chief",
			inModel:     "gemini-pro",
			wantHarness: "agy",
			wantModel:   "gemini-pro",
			wantEffort:  "low",
		},
		{
			name:        "chief harness override drops incompatible chief model and effort",
			cfg:         cfg,
			target:      "chief",
			inHarness:   "pi",
			wantHarness: "pi",
		},
		{
			name:        "chief falls back to defaultHarness when chief harness omitted",
			cfg:         HostConfig{DefaultHarness: "agy", Chief: &Chief{Model: "m1", Effort: "high"}},
			target:      "chief",
			wantHarness: "agy",
			wantModel:   "m1",
			wantEffort:  "high",
		},
		{
			name:        "staff inherits staff defaults",
			cfg:         cfg,
			target:      "bob",
			wantHarness: "pi",
			wantModel:   "gpt-5",
			wantEffort:  "high",
		},
		{
			name:        "staff falls back to pi when defaultHarness omitted",
			cfg:         HostConfig{Staff: map[string]Staff{"lexy": {Model: "gpt-default", Effort: "medium"}}},
			target:      "lexy",
			wantHarness: "pi",
			wantModel:   "gpt-default",
			wantEffort:  "medium",
		},
		{
			name:        "staff falls back to defaultHarness and inherits model and effort",
			cfg:         cfg,
			target:      "lexy",
			wantHarness: "pi",
			wantModel:   "gpt-default",
			wantEffort:  "medium",
		},
		{
			name:        "staff overrides model while preserving compatible effort",
			cfg:         cfg,
			target:      "bob",
			inModel:     "gpt-5-mini",
			wantHarness: "pi",
			wantModel:   "gpt-5-mini",
			wantEffort:  "high",
		},
		{
			name:        "staff harness override drops incompatible staff model and effort",
			cfg:         cfg,
			target:      "bob",
			inHarness:   "agy",
			wantHarness: "agy",
		},
		{
			name:        "staff harness override drops implicit-harness staff model and effort",
			cfg:         cfg,
			target:      "lexy",
			inHarness:   "agy",
			wantHarness: "agy",
		},
		{
			name:        "staff harness override keeps explicit model and effort",
			cfg:         cfg,
			target:      "bob",
			inHarness:   "agy",
			inModel:     "gemini-pro",
			inEffort:    "low",
			wantHarness: "agy",
			wantModel:   "gemini-pro",
			wantEffort:  "low",
		},
		{
			name:      "invalid harness rejected",
			cfg:       cfg,
			target:    "bob",
			inHarness: "codex",
			wantError: "invalid harness",
		},
		{
			name:      "unknown target rejected",
			cfg:       cfg,
			target:    "human",
			wantError: "unknown inbox target",
		},
		{
			name:      "unconfigured staff target rejected",
			cfg:       cfg,
			target:    "sam",
			wantError: "unknown inbox target",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, m, e, err := tt.cfg.ResolveTargetSettings(tt.target, tt.inHarness, tt.inModel, tt.inEffort)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("ResolveTargetSettings() error = %v, want %q", err, tt.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if h != tt.wantHarness || m != tt.wantModel || e != tt.wantEffort {
				t.Fatalf("ResolveTargetSettings() = (%q, %q, %q), want (%q, %q, %q)", h, m, e, tt.wantHarness, tt.wantModel, tt.wantEffort)
			}
		})
	}
}

func TestStaffConfigValidationAndPaths(t *testing.T) {
	base := t.TempDir()
	configDir := filepath.Join(base, "config")
	realDir := filepath.Join(base, "real-ws")
	for _, dir := range []string{configDir, realDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	linkDir := filepath.Join(base, "link-ws")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	t.Setenv("HOME", home)

	writeAndLoad := func(t *testing.T, cfg HostConfig) (HostConfig, error) {
		t.Helper()
		if cfg.DatabasePath == "" {
			cfg.DatabasePath = "../state/store.sqlite"
		}
		if cfg.WorkspaceRoot == "" {
			cfg.WorkspaceRoot = "../workspaces"
		}
		if cfg.HarnessStateRoot == "" {
			cfg.HarnessStateRoot = "../state/harness"
		}
		data, err := yaml.Dump(cfg)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(configDir, "config.yaml")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}

	t.Run("valid staff defaults and paths", func(t *testing.T) {
		loaded, err := writeAndLoad(t, HostConfig{
			Chief: &Chief{},
			Staff: map[string]Staff{
				"bob": {
					Description: "Owns project Foo backend",
					Harness:     "pi",
					Model:       "gpt-5",
					Effort:      "high",
					Prompt:      "Keep diffs minimal.",
				},
				"lexy_qa-1": {
					Description: "Owns QA and tests",
					Harness:     "agy",
					Workspace:   "../custom-lexy",
				},
				"sam": {
					Workspace: "~/sam-work",
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := loaded.Staff["bob"].Workspace; got != filepath.Join(base, "workspaces", "staff", "bob") {
			t.Fatalf("bob workspace = %q", got)
		}
		if got := loaded.Staff["lexy_qa-1"].Workspace; got != filepath.Join(base, "custom-lexy") {
			t.Fatalf("lexy_qa-1 workspace = %q", got)
		}
		if got := loaded.Staff["sam"].Workspace; got != filepath.Join(home, "sam-work") {
			t.Fatalf("sam workspace = %q", got)
		}
		if loaded.Staff["bob"].Description != "Owns project Foo backend" || loaded.Staff["bob"].Prompt != "Keep diffs minimal." {
			t.Fatalf("bob fields lost: %+v", loaded.Staff["bob"])
		}
	})

	t.Run("empty staff map loads cleanly", func(t *testing.T) {
		path := filepath.Join(configDir, "config.yaml")
		raw := "databasePath: ../state/store.sqlite\nworkspaceRoot: ../workspaces\nharnessStateRoot: ../state/harness\nstaff: {}\n"
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(loaded.Staff) != 0 {
			t.Fatalf("Staff = %+v, want empty", loaded.Staff)
		}
	})

	for _, badName := range []string{"", ".", "..", "../escape", "a/b", `a\b`, ".hidden", "-bad", "bob smith"} {
		t.Run("invalid name "+badName, func(t *testing.T) {
			_, err := writeAndLoad(t, HostConfig{
				Staff: map[string]Staff{badName: {}},
			})
			if err == nil || !strings.Contains(err.Error(), "invalid staff name") {
				t.Fatalf("Load() error = %v, want invalid staff name", err)
			}
		})
	}

	for _, reserved := range []string{"chief", "Chief", "human", "Human"} {
		t.Run("reserved name "+reserved, func(t *testing.T) {
			_, err := writeAndLoad(t, HostConfig{
				Staff: map[string]Staff{reserved: {}},
			})
			if err == nil || !strings.Contains(err.Error(), "is reserved") {
				t.Fatalf("Load() error = %v, want reserved staff name", err)
			}
		})
	}

	for _, tt := range []struct {
		name      string
		cfg       HostConfig
		wantError string
	}{
		{
			name:      "case-insensitive duplicate staff name",
			cfg:       HostConfig{Staff: map[string]Staff{"bob": {}, "Bob": {}}},
			wantError: "duplicate staff name",
		},
		{
			name:      "invalid staff harness",
			cfg:       HostConfig{Staff: map[string]Staff{"bob": {Harness: "codex"}}},
			wantError: "invalid staff.bob.harness",
		},
		{
			name: "duplicate explicit workspaces",
			cfg: HostConfig{
				Staff: map[string]Staff{
					"bob":  {Workspace: "../shared"},
					"lexy": {Workspace: "../shared"},
				},
			},
			wantError: "duplicates staff.bob.workspace",
		},
		{
			name: "explicit workspace collides with default staff workspace",
			cfg: HostConfig{
				Staff: map[string]Staff{
					"bob":  {},
					"lexy": {Workspace: "../workspaces/staff/bob"},
				},
			},
			wantError: "duplicates staff.bob.workspace",
		},
		{
			name: "symlink workspace collision",
			cfg: HostConfig{
				Staff: map[string]Staff{
					"bob":  {Workspace: realDir},
					"lexy": {Workspace: linkDir},
				},
			},
			wantError: "duplicates staff.bob.workspace",
		},
		{
			name: "staff workspace collides with chief workspace",
			cfg: HostConfig{
				Chief: &Chief{},
				Staff: map[string]Staff{"bob": {Workspace: "../workspaces/chief"}},
			},
			wantError: "must not match chief.workspace",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := writeAndLoad(t, tt.cfg)
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("Load() error = %v, want %q", err, tt.wantError)
			}
		})
	}
}

func TestLoadYAML(t *testing.T) {
	t.Run("multiline block scalar prompts and comments", func(t *testing.T) {
		stateHome := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateHome)

		configDir := t.TempDir()
		path := filepath.Join(configDir, "config.yaml")
		raw := `# Host configuration
defaultHarness: pi

chief:
  harness: agy
  model: gemini-fast
  effort: low
  prompt: |-
    Triage incoming items.

    - Dispatch concrete tasks to staff.
    - Ask the operator when requirements are ambiguous.

staff:
  bob:
    description: Backend engineer
    prompt: |
      Keep diffs minimal.
      Include targeted tests.

mcp:
  forgejo:
    url: http://127.0.0.1:3000/mcp
    tokenFile: forgejo-token
  linear:
    url: https://mcp.linear.app/mcp
    oauth:
      clientId: linear-client
      clientSecretFile: linear-secret
      callbackPort: 8767
      scopes:
        - read
      clientInfo:
        name: custom-pact
        version: 2.0.0

permissions:
  mcp:
    allow:
      forgejo:
        - '^(get|list)_.*$'
`
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}

		loaded, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		wantChiefPrompt := "Triage incoming items.\n\n- Dispatch concrete tasks to staff.\n- Ask the operator when requirements are ambiguous."
		if loaded.Chief == nil || loaded.Chief.Prompt != wantChiefPrompt {
			t.Fatalf("Chief.Prompt = %q, want %q", loaded.Chief.Prompt, wantChiefPrompt)
		}
		wantBobPrompt := "Keep diffs minimal.\nInclude targeted tests.\n"
		if got := loaded.Staff["bob"].Prompt; got != wantBobPrompt {
			t.Fatalf("Staff[bob].Prompt = %q, want %q", got, wantBobPrompt)
		}
		if got := loaded.Permissions.MCP.Allow["forgejo"]; len(got) != 1 || got[0] != "^(get|list)_.*$" {
			t.Fatalf("Permissions.MCP.Allow[forgejo] = %q", got)
		}
		if got := loaded.MCP["forgejo"].TokenFile; got != filepath.Join(configDir, "forgejo-token") {
			t.Fatalf("MCP[forgejo].TokenFile = %q", got)
		}
		linear := loaded.MCP["linear"]
		if linear.OAuth == nil || linear.OAuth.ClientID != "linear-client" ||
			linear.OAuth.ClientSecretFile != filepath.Join(configDir, "linear-secret") ||
			linear.OAuth.CallbackPort != 8767 ||
			len(linear.OAuth.Scopes) != 1 || linear.OAuth.Scopes[0] != "read" ||
			linear.OAuth.ClientInfo.Name != "custom-pact" || linear.OAuth.ClientInfo.Version != "2.0.0" {
			t.Fatalf("MCP[linear].OAuth = %+v", linear.OAuth)
		}
	})

	t.Run("invalid mcp server names rejected", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		for _, bad := range []string{"../escape", "a/b", "has space", ".hidden"} {
			path := filepath.Join(t.TempDir(), "config.yaml")
			raw := "mcp:\n  " + `"` + bad + `"` + ":\n    url: https://mcp.example.com/mcp\n"
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "invalid mcp server name") {
				t.Fatalf("Load() for %q error = %v, want invalid mcp server name", bad, err)
			}
		}
	})

	t.Run("trigger match keeps integers exact", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		path := filepath.Join(t.TempDir(), "config.yaml")
		yaml := "triggers:\n  pulls:\n    source: forge\n    kind: pull.opened\n    match: {number: 9007199254740993, repository: ag/pact, draft: false}\n"
		if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		match := cfg.Triggers["pulls"].Match
		if !MatchFields(match, map[string]any{"number": json.Number("9007199254740993"), "repository": "ag/pact", "draft": false}) ||
			MatchFields(match, map[string]any{"number": json.Number("9007199254740992"), "repository": "ag/pact", "draft": false}) {
			t.Fatalf("match = %#v", match)
		}
	})

	t.Run("triggers reject unsupported definitions", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		for name, trigger := range map[string]string{
			"unknown field":     "source: forge\n    kind: review.submitted\n    target: bob",
			"missing kind":      "source: forge",
			"bad source":        "source: Forge\n    kind: review.submitted",
			"nested match":      "source: forge\n    kind: review.submitted\n    match: {pull: {number: 1}}",
			"list match":        "source: forge\n    kind: review.submitted\n    match: {labels: [bug]}",
			"null match":        "source: forge\n    kind: review.submitted\n    match: {repository: null}",
			"float match":       "source: forge\n    kind: review.submitted\n    match: {number: 1.5}",
			"inf match":         "source: forge\n    kind: review.submitted\n    match: {number: .inf}",
			"huge match":        "source: forge\n    kind: review.submitted\n    match: {number: 9223372036854775808}",
			"long prompt":       "source: forge\n    kind: review.submitted\n    prompt: " + strings.Repeat("x", MaxTriggerPromptRunes+1),
			"event harness":     "source: forge\n    kind: review.submitted\n    harness: pi",
			"reserved kind":     "source: forge\n    kind: staff.ended",
			"bad cron":          "cron: \"0 24 * * *\"\n    timezone: UTC\n    prompt: Tidy.",
			"short cron":        "cron: \"0 7 * *\"\n    timezone: UTC\n    prompt: Tidy.",
			"never cron":        "cron: \"0 7 30 2 *\"\n    timezone: UTC\n    prompt: Tidy.",
			"no timezone":       "cron: \"30 7 * * *\"\n    prompt: Tidy.",
			"local timezone":    "cron: \"30 7 * * *\"\n    timezone: Local\n    prompt: Tidy.",
			"unknown timezone":  "cron: \"30 7 * * *\"\n    timezone: Mars/Olympus\n    prompt: Tidy.",
			"no instruction":    "cron: \"30 7 * * *\"\n    timezone: UTC",
			"schedule and kind": "cron: \"30 7 * * *\"\n    timezone: UTC\n    prompt: Tidy.\n    source: forge\n    kind: review.submitted",
			"bad harness":       "cron: \"30 7 * * *\"\n    timezone: UTC\n    prompt: Tidy.\n    harness: emacs",
		} {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("triggers:\n  reviews:\n    "+trigger+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil {
				t.Errorf("%s: Load() accepted the trigger", name)
			}
		}
	})

	t.Run("empty and comment-only files load defaults", func(t *testing.T) {
		stateHome := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateHome)

		for _, tt := range []struct {
			name    string
			content string
		}{
			{"empty", ""},
			{"whitespace and comments", "# Pact configuration\n\n  # indented comment\n"},
			{"explicit single document markers", "---\ndefaultHarness: pi\n...\n"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
				loaded, err := Load(path)
				if err != nil {
					t.Fatalf("Load() error = %v", err)
				}
				if loaded.DatabasePath != filepath.Join(stateHome, "pact", "store.sqlite") {
					t.Fatalf("DatabasePath = %q", loaded.DatabasePath)
				}
			})
		}
	})

	t.Run("InitEmptyConfig preserves existing file", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := InitEmptyConfig(path); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err != nil {
			t.Fatalf("Load() after InitEmptyConfig: %v", err)
		}
		if err := os.WriteFile(path, []byte("defaultHarness: agy\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := InitEmptyConfig(path); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if loaded.DefaultHarness != "agy" {
			t.Fatalf("DefaultHarness = %q, want agy", loaded.DefaultHarness)
		}
	})

	t.Run("top-level $schema accepted in YAML and JSON", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		for _, tt := range []struct {
			name, content string
			want          harness.Name
		}{
			{"yaml", "$schema: https://raw.githubusercontent.com/alexghr/pact/main/config.schema.json\ndefaultHarness: claude\n", harness.Claude},
			{"json", `{"$schema": "./config.schema.json", "defaultHarness": "agy"}`, harness.Agy},
			{"schema only", "$schema: ./config.schema.json\n", ""},
		} {
			t.Run(tt.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
				loaded, err := Load(path)
				if err != nil {
					t.Fatalf("Load() error = %v", err)
				}
				if loaded.DefaultHarness != tt.want {
					t.Fatalf("DefaultHarness = %q, want %q", loaded.DefaultHarness, tt.want)
				}
			})
		}
	})

	for _, tt := range []struct {
		name      string
		content   string
		wantError string
	}{
		{
			name:      "unknown top-level key",
			content:   "default_harness: pi\n",
			wantError: "not found",
		},
		{
			name:      "unknown nested chief key",
			content:   "chief:\n  unknownField: true\n",
			wantError: "not found",
		},
		{
			name:      "unknown nested staff key",
			content:   "staff:\n  bob:\n    unknownField: true\n",
			wantError: "not found",
		},
		{
			name:      "duplicate top-level key",
			content:   "defaultHarness: pi\ndefaultHarness: agy\n",
			wantError: "already defined",
		},
		{
			name:      "duplicate nested map key",
			content:   "mcp:\n  forgejo:\n    url: http://127.0.0.1:3000/mcp\n  forgejo:\n    url: http://127.0.0.1:4000/mcp\n",
			wantError: "already defined",
		},
		{
			name:      "multiple documents",
			content:   "defaultHarness: pi\n---\ndefaultHarness: agy\n",
			wantError: "multiple YAML documents",
		},
		{
			name:      "trailing empty document",
			content:   "defaultHarness: pi\n---\n",
			wantError: "multiple YAML documents",
		},
		{
			name:      "trailing invalid document",
			content:   "defaultHarness: pi\n---\n[invalid\n",
			wantError: "decode Pact config",
		},
		{
			name:      "non-mapping root",
			content:   "- pi\n- agy\n",
			wantError: "decode Pact config",
		},
		{
			name:      "removed approvals config rejected",
			content:   "approvals:\n  socket: approvals.sock\n",
			wantError: "not found",
		},
		{
			name:      "removed mcp allowedTools rejected",
			content:   "mcp:\n  forgejo:\n    url: http://127.0.0.1:3000/mcp\n    allowedTools:\n      - '.*'\n",
			wantError: "not found",
		},
		{
			name:      "invalid chief permissions regex",
			content:   "chief:\n  permissions:\n    mcp:\n      allow:\n        alerts:\n          - \"[\"\n",
			wantError: "chief.permissions.mcp.allow.alerts[0]",
		},
		{
			name:      "invalid staff permissions regex",
			content:   "staff:\n  bob:\n    permissions:\n      mcp:\n        ask:\n          forgejo:\n            - \"[\"\n",
			wantError: "staff.bob.permissions.mcp.ask.forgejo[0]",
		},
		{
			name:      "duplicate top-level $schema rejected",
			content:   "$schema: a\n$schema: b\n",
			wantError: "already defined",
		},
		{
			name:      "non-string $schema rejected",
			content:   "$schema:\n  - a\n",
			wantError: "cannot construct",
		},
		{
			name:      "nested $schema rejected",
			content:   "chief:\n  $schema: https://example.com/schema.json\n",
			wantError: "not found",
		},
		{
			name:      "unsupported permissions deny rejected",
			content:   "permissions:\n  deny:\n    commands:\n      - \"rm\"\n",
			wantError: "not found",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("Load() error = %v, want substring %q", err, tt.wantError)
			}
		})
	}
}

func TestPkgsConfigValidation(t *testing.T) {
	t.Run("valid attrpaths preserve order", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		path := filepath.Join(t.TempDir(), "config.yaml")
		content := "pkgs:\n  - nodejs_24\n  - corepack\n  - kubernetes-helm\n  - opentofu\n  - python3Packages.pytest\n  - openssl.bin\n  - _1password-cli\n  - gtk+3\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"nodejs_24",
			"corepack",
			"kubernetes-helm",
			"opentofu",
			"python3Packages.pytest",
			"openssl.bin",
			"_1password-cli",
			"gtk+3",
		}
		if !slices.Equal(cfg.Pkgs, want) {
			t.Fatalf("Pkgs = %v, want %v", cfg.Pkgs, want)
		}
	})

	t.Run("empty list accepted", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("pkgs: []\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Pkgs) != 0 {
			t.Fatalf("Pkgs = %v, want empty", cfg.Pkgs)
		}
	})

	for _, tt := range []struct {
		name      string
		content   string
		wantError string
	}{
		{
			name:      "empty entry",
			content:   "pkgs:\n  - \"\"\n",
			wantError: "pkgs[0]: package name must not be empty",
		},
		{
			name:      "whitespace in entry",
			content:   "pkgs:\n  - \"nodejs_24 corepack\"\n",
			wantError: "pkgs[0]: invalid nixpkgs attribute path",
		},
		{
			name:      "flake prefix",
			content:   "pkgs:\n  - nixpkgs#nodejs_24\n",
			wantError: "pkgs[0]: invalid nixpkgs attribute path",
		},
		{
			name:      "leading dot",
			content:   "pkgs:\n  - .jq\n",
			wantError: "pkgs[0]: invalid nixpkgs attribute path",
		},
		{
			name:      "trailing dot",
			content:   "pkgs:\n  - jq.\n",
			wantError: "pkgs[0]: invalid nixpkgs attribute path",
		},
		{
			name:      "empty segment",
			content:   "pkgs:\n  - python3Packages..pytest\n",
			wantError: "pkgs[0]: invalid nixpkgs attribute path",
		},
		{
			name:      "leading hyphen",
			content:   "pkgs:\n  - --impure\n",
			wantError: "pkgs[0]: invalid nixpkgs attribute path",
		},
		{
			name:      "nested segment leading hyphen",
			content:   "pkgs:\n  - python3Packages.-pytest\n",
			wantError: "pkgs[0]: invalid nixpkgs attribute path",
		},
		{
			name:      "path separator",
			content:   "pkgs:\n  - ./flake\n",
			wantError: "pkgs[0]: invalid nixpkgs attribute path",
		},
		{
			name:      "duplicate entry",
			content:   "pkgs:\n  - opentofu\n  - corepack\n  - opentofu\n",
			wantError: "duplicate pkgs[2] \"opentofu\"",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("Load() error = %v, want substring %q", err, tt.wantError)
			}
		})
	}
}

func TestNixConfigValidation(t *testing.T) {
	validKey1 := "cache.example.com-1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	validKey2 := "devenv.cachix.org-1:w1cLUi8dv3hnoSPGAuibQv+f9TZLr6cv/Hm9XgU50cw="
	validKeyUnpadded := "main:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"

	t.Run("valid substituters and trusted public keys preserve order", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		path := filepath.Join(t.TempDir(), "config.yaml")
		content := "nix:\n" +
			"  substituters:\n" +
			"    - https://cache.example.com/main\n" +
			"    - https://devenv.cachix.org\n" +
			"    - https://cache.example.com/alt?priority=30\n" +
			"    - http://127.0.0.1:8080/cache\n" +
			"    - http://[::1]:8080/cache\n" +
			"  trustedPublicKeys:\n" +
			"    - " + validKey1 + "\n" +
			"    - " + validKey2 + "\n" +
			"    - " + validKeyUnpadded + "\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		wantSubs := []string{
			"https://cache.example.com/main",
			"https://devenv.cachix.org",
			"https://cache.example.com/alt?priority=30",
			"http://127.0.0.1:8080/cache",
			"http://[::1]:8080/cache",
		}
		wantKeys := []string{validKey1, validKey2, validKeyUnpadded}
		if !slices.Equal(cfg.Nix.Substituters, wantSubs) {
			t.Fatalf("Nix.Substituters = %v, want %v", cfg.Nix.Substituters, wantSubs)
		}
		if !slices.Equal(cfg.Nix.TrustedPublicKeys, wantKeys) {
			t.Fatalf("Nix.TrustedPublicKeys = %v, want %v", cfg.Nix.TrustedPublicKeys, wantKeys)
		}
	})

	t.Run("netrcFile resolves relative and home paths and rejects workspaceRoot containment", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_STATE_HOME", t.TempDir())

		cfgDir := t.TempDir()
		cfgPath := filepath.Join(cfgDir, "config.yaml")
		if err := os.WriteFile(cfgPath, []byte("nix:\n  netrcFile: netrc\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(cfgPath)
		if err != nil {
			t.Fatalf("Load(relative netrcFile) error = %v", err)
		}
		if want := filepath.Join(cfgDir, "netrc"); cfg.Nix.NetrcFile != want {
			t.Fatalf("Nix.NetrcFile = %q, want %q", cfg.Nix.NetrcFile, want)
		}

		if err := os.WriteFile(cfgPath, []byte("nix:\n  netrcFile: ~/.config/nix/netrc\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err = Load(cfgPath)
		if err != nil {
			t.Fatalf("Load(home netrcFile) error = %v", err)
		}
		if want := filepath.Join(home, ".config", "nix", "netrc"); cfg.Nix.NetrcFile != want {
			t.Fatalf("Nix.NetrcFile = %q, want %q", cfg.Nix.NetrcFile, want)
		}

		wsRoot := t.TempDir()
		inside := filepath.Join(wsRoot, "netrc")
		if err := os.WriteFile(inside, []byte("machine cache.example.com\npassword tok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		linkOutside := filepath.Join(t.TempDir(), "netrc-link")
		if err := os.Symlink(inside, linkOutside); err != nil {
			t.Fatal(err)
		}
		for _, candidate := range []string{inside, linkOutside} {
			content := "workspaceRoot: " + wsRoot + "\nnix:\n  netrcFile: " + candidate + "\n"
			if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(cfgPath); err == nil || !strings.Contains(err.Error(), "nix.netrcFile") {
				t.Fatalf("Load(netrcFile=%s inside workspaceRoot) error = %v, want nix.netrcFile containment error", candidate, err)
			}
		}
	})

	for _, tt := range []struct {
		name    string
		content string
	}{
		{name: "empty nix object", content: "nix: {}\n"},
		{name: "empty lists", content: "nix:\n  substituters: []\n  trustedPublicKeys: []\n"},
		{name: "substituter without key", content: "nix:\n  substituters:\n    - https://mirror.example.com\n"},
		{name: "key without substituter", content: "nix:\n  trustedPublicKeys:\n    - " + validKey1 + "\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err != nil {
				t.Fatalf("Load() error = %v", err)
			}
		})
	}

	for _, tt := range []struct {
		name         string
		content      string
		wantError    string
		forbidOutput []string
	}{
		{
			name:      "empty substituter",
			content:   "nix:\n  substituters:\n    - \"\"\n",
			wantError: "nix.substituters[0]: substituter URL must not be empty",
		},
		{
			name:         "file scheme substituter",
			content:      "nix:\n  substituters:\n    - file:///tmp/cache\n",
			wantError:    "nix.substituters[0]: invalid substituter URL",
			forbidOutput: []string{"file:///tmp/cache"},
		},
		{
			name:         "ssh scheme substituter",
			content:      "nix:\n  substituters:\n    - ssh://builder@host\n",
			wantError:    "nix.substituters[0]: invalid substituter URL",
			forbidOutput: []string{"builder@host"},
		},
		{
			name:      "missing host",
			content:   "nix:\n  substituters:\n    - https://:443/main\n",
			wantError: "nix.substituters[0]: invalid substituter URL",
		},
		{
			name:      "opaque URL",
			content:   "nix:\n  substituters:\n    - https:cache.example.com/main\n",
			wantError: "nix.substituters[0]: invalid substituter URL",
		},
		{
			name:         "userinfo credentials rejected without leaking secret",
			content:      "nix:\n  substituters:\n    - https://cacheuser:super-secret-pass@cache.example.com/main\n",
			wantError:    "nix.substituters[0]: invalid substituter URL",
			forbidOutput: []string{"cacheuser", "super-secret-pass", "cache.example.com"},
		},
		{
			name:         "fragment rejected without leaking query token",
			content:      "nix:\n  substituters:\n    - https://cache.example.com/main?token=topsecret#frag\n",
			wantError:    "nix.substituters[0]: invalid substituter URL",
			forbidOutput: []string{"topsecret", "cache.example.com", "frag"},
		},
		{
			name:      "trailing hash comment rejected",
			content:   "nix:\n  substituters:\n    - https://cache.example.com/main#\n",
			wantError: "nix.substituters[0]: invalid substituter URL",
		},
		{
			name:         "whitespace injection in substituter",
			content:      "nix:\n  substituters:\n    - \"https://cache.example.com https://evil.example.com\"\n",
			wantError:    "nix.substituters[0]: invalid substituter URL",
			forbidOutput: []string{"evil.example.com"},
		},
		{
			name:         "newline injection in substituter",
			content:      "nix:\n  substituters:\n    - \"https://cache.example.com\\ntrusted-users = *\"\n",
			wantError:    "nix.substituters[0]: invalid substituter URL",
			forbidOutput: []string{"trusted-users"},
		},
		{
			name:         "duplicate substituter omits URL",
			content:      "nix:\n  substituters:\n    - https://cache.example.com/main?token=dupsecret\n    - https://cache.example.com/main?token=dupsecret\n",
			wantError:    "duplicate nix.substituters[1] (matches nix.substituters[0])",
			forbidOutput: []string{"dupsecret", "cache.example.com"},
		},
		{
			name:      "empty trusted public key",
			content:   "nix:\n  trustedPublicKeys:\n    - \"\"\n",
			wantError: "nix.trustedPublicKeys[0]: trusted public key must not be empty",
		},
		{
			name:         "missing colon in key",
			content:      "nix:\n  trustedPublicKeys:\n    - AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n",
			wantError:    "nix.trustedPublicKeys[0]: invalid trusted public key",
			forbidOutput: []string{"AAAAAAAAAAA"},
		},
		{
			name:      "empty key name",
			content:   "nix:\n  trustedPublicKeys:\n    - \":AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\"\n",
			wantError: "nix.trustedPublicKeys[0]: invalid trusted public key",
		},
		{
			name:      "empty key material",
			content:   "nix:\n  trustedPublicKeys:\n    - \"main:\"\n",
			wantError: "nix.trustedPublicKeys[0]: invalid trusted public key",
		},
		{
			name:      "whitespace in key name",
			content:   "nix:\n  trustedPublicKeys:\n    - \"main key:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\"\n",
			wantError: "nix.trustedPublicKeys[0]: invalid trusted public key",
		},
		{
			name:      "hash comment in key name",
			content:   "nix:\n  trustedPublicKeys:\n    - \"main#comment:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\"\n",
			wantError: "nix.trustedPublicKeys[0]: invalid trusted public key",
		},
		{
			name:      "newline injection in key base64",
			content:   "nix:\n  trustedPublicKeys:\n    - \"main:AAAAAAAAAAAAAAAAAAAAAA\\nAAAAAAAAAAAAAAAAAAAAA=\"\n",
			wantError: "nix.trustedPublicKeys[0]: invalid trusted public key",
		},
		{
			name:         "invalid base64",
			content:      "nix:\n  trustedPublicKeys:\n    - \"main:not-base64-secret!!!\"\n",
			wantError:    "nix.trustedPublicKeys[0]: invalid trusted public key",
			forbidOutput: []string{"not-base64-secret"},
		},
		{
			name:         "short decoded key length",
			content:      "nix:\n  trustedPublicKeys:\n    - \"main:AAAA\"\n",
			wantError:    "nix.trustedPublicKeys[0]: invalid trusted public key",
			forbidOutput: []string{"AAAA"},
		},
		{
			name:         "pasted 64-byte Nix private key rejected without leaking secret",
			content:      "nix:\n  trustedPublicKeys:\n    - \"cache.example.com-1:c2VjcmV0LWtleS1tYXRlcmlhbC1zaG91bGQtbmV2ZXItbGVhay0xMjM0NTY3ODkwMTIzNDU2Nzg5MDEyMzQ1Ng==\"\n",
			wantError:    "nix.trustedPublicKeys[0]: invalid trusted public key",
			forbidOutput: []string{"cache.example.com-1", "c2VjcmV0LWtleS1tYXRlcmlhb"},
		},
		{
			name:         "pasted PEM private key rejected without leaking secret",
			content:      "nix:\n  trustedPublicKeys:\n    - \"-----BEGIN PRIVATE KEY-----\\nSUPERSECRETKEYBODY\\n-----END PRIVATE KEY-----\"\n",
			wantError:    "nix.trustedPublicKeys[0]: invalid trusted public key",
			forbidOutput: []string{"BEGIN PRIVATE KEY", "SUPERSECRETKEYBODY"},
		},
		{
			name:         "duplicate identical trusted public key",
			content:      "nix:\n  trustedPublicKeys:\n    - " + validKey1 + "\n    - " + validKey1 + "\n",
			wantError:    "duplicate nix.trustedPublicKeys[1] key name (matches nix.trustedPublicKeys[0]; key rotation requires distinct names)",
			forbidOutput: []string{"AAAAAAAAAAA"},
		},
		{
			name: "distinct keys sharing the same key name rejected",
			content: "nix:\n  trustedPublicKeys:\n" +
				"    - cache.example.com-1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n" +
				"    - cache.example.com-1:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB=\n",
			wantError:    "duplicate nix.trustedPublicKeys[1] key name (matches nix.trustedPublicKeys[0]; key rotation requires distinct names)",
			forbidOutput: []string{"AAAAAAAAAAA", "BBBBBBBBBBB"},
		},
		{
			name:      "unknown field under nix",
			content:   "nix:\n  unknownField: true\n",
			wantError: "not found",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("Load() error = %v, want substring %q", err, tt.wantError)
			}
			for _, secret := range tt.forbidOutput {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("Load() error leaked rejected input %q: %v", secret, err)
				}
			}
		})
	}
}
