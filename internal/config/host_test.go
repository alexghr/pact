package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		{"config/linked.json", "workspaces/config.json"},
		{"dangling", "missing"},
	} {
		if err := os.Symlink(filepath.Join(base, link.target), filepath.Join(base, link.path)); err != nil {
			t.Fatal(err)
		}
	}

	for _, tt := range []struct {
		name, workspaceRoot, databasePath, harnessStateRoot, defaultHarness, configFile, wantError string
	}{
		{"first launch", "../new/workspaces", "../state/store.sqlite", "../state/harness", "", "config.json", ""},
		{"relative paths", "managed", "state/store.sqlite", "state/harness", "agy", "config.json", ""},
		{"sibling with shared prefix", "../workspaces", "../workspaces-state/store.sqlite", "../workspaces-harness", "pi", "config.json", ""},
		{"nested database", "../workspaces", "../workspaces/new/store.sqlite", "../state/harness", "", "config.json", "must not contain databasePath"},
		{"database equals root", "../workspaces", "../workspaces", "../state/harness", "", "config.json", "must not contain databasePath"},
		{"nested harness state", "../workspaces", "../state/store.sqlite", "../workspaces/harness", "", "config.json", "must not contain harnessStateRoot"},
		{"harness state symlink", "../workspaces", "../state/store.sqlite", "../database-link/harness", "", "config.json", "must not contain harnessStateRoot"},
		{"invalid default harness", "../new/workspaces", "../state/store.sqlite", "../state/harness", "codex", "config.json", "invalid defaultHarness"},
		{"config directory", ".", "../state/store.sqlite", "../state/harness", "", "config.json", "must not contain config directory"},
		{"root symlink", "../config-link", "../state/store.sqlite", "../state/harness", "", "config.json", "must not contain config directory"},
		{"database parent symlink", "../workspaces", "../database-link/store.sqlite", "../state/harness", "", "config.json", "must not contain databasePath"},
		{"config file symlink", "../workspaces", "../state/store.sqlite", "../state/harness", "", "linked.json", "must not contain config file"},
		{"dangling root symlink", "../dangling", "../state/store.sqlite", "../state/harness", "", "config.json", "resolve workspaceRoot"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := HostConfig{
				DatabasePath:     tt.databasePath,
				WorkspaceRoot:    tt.workspaceRoot,
				HarnessStateRoot: tt.harnessStateRoot,
				DefaultHarness:   tt.defaultHarness,
			}
			data, err := json.Marshal(cfg)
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
				loaded.DefaultHarness != tt.defaultHarness {
				t.Fatalf("paths did not resolve against config directory: %+v", loaded)
			}
		})
	}

	t.Run("default harnessStateRoot", func(t *testing.T) {
		stateHome := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateHome)
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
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
			data, err := json.Marshal(tt.cfg)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(configDir, "config.json")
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
		inHarness   string
		inModel     string
		inEffort    string
		wantHarness string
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
			name:        "worker inherits defaultHarness",
			cfg:         HostConfig{DefaultHarness: "agy"},
			target:      "worker",
			wantHarness: "agy",
		},
		{
			name:        "worker falls back to pi when defaultHarness omitted",
			cfg:         HostConfig{},
			target:      "worker",
			wantHarness: "pi",
		},
		{
			name:        "worker keeps explicit overrides",
			cfg:         cfg,
			target:      "worker",
			inHarness:   "agy",
			inModel:     "gpt-6.2-sol",
			inEffort:    "high",
			wantHarness: "agy",
			wantModel:   "gpt-6.2-sol",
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
			target:    "worker",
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
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(configDir, "config.json")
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

	t.Run("empty staff map preserves anonymous mode", func(t *testing.T) {
		path := filepath.Join(configDir, "config.json")
		raw := `{"databasePath":"../state/store.sqlite","workspaceRoot":"../workspaces","harnessStateRoot":"../state/harness","staff":{}}`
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

	for _, reserved := range []string{"chief", "Chief", "worker", "WORKER", "human", "Human"} {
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
