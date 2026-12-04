package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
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
	if err := stageConfig(configDir, instructions, skillsDir, mcp); err != nil {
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

	// Clearing MCP servers on a later execution must not retain old entries.
	if err := stageConfig(configDir, instructions, skillsDir, nil); err != nil {
		t.Fatal(err)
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
	if err := stageConfig(configDir, filepath.Join(base, "missing.md"), skillsDir, nil); err == nil {
		t.Fatal("missing instructions accepted")
	}
	if err := stageConfig(configDir, instructions, filepath.Join(base, "missing-skills"), nil); err == nil {
		t.Fatal("missing skills accepted")
	}
}
