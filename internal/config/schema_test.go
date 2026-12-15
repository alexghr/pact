package config

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alexghr/pact/internal/harness"
	"github.com/google/jsonschema-go/jsonschema"
	"go.yaml.in/yaml/v4"
)

func loadConfigSchema(t *testing.T) (*jsonschema.Schema, *jsonschema.Resolved) {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("..", "..", "config.schema.json"))
	if err != nil {
		t.Fatalf("read config.schema.json: %v", err)
	}
	var root jsonschema.Schema
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("unmarshal config.schema.json: %v", err)
	}
	resolved, err := root.Resolve(nil)
	if err != nil {
		t.Fatalf("resolve config.schema.json: %v", err)
	}
	return &root, resolved
}

func TestConfigSchemaCoversHostConfig(t *testing.T) {
	root, _ := loadConfigSchema(t)

	// Verify every exported YAML field on HostConfig and its nested structs
	// matches the schema's properties, types, descriptions, and harness enums.
	checkStructSchema(t, root, root, reflect.TypeFor[HostConfig](), "root")

	// Verify schema limits and defaults stay aligned with Go constants.
	chief := followRef(t, root, root.Properties["chief"])
	assertJSONDefaultInt(t, chief.Properties["maxDispatchesPerTurn"], DefaultChiefMaxDispatchesPerTurn, "chief.maxDispatchesPerTurn")
	assertJSONDefaultInt(t, chief.Properties["maxHumanMessagesPerTurn"], DefaultChiefMaxHumanMessagesPerTurn, "chief.maxHumanMessagesPerTurn")

	eventTrigger := root.Definitions["eventTrigger"]
	scheduleTrigger := root.Definitions["scheduleTrigger"]
	for _, tc := range []struct {
		path string
		s    *jsonschema.Schema
		want int
	}{
		{"triggers.propertyNames", root.Properties["triggers"].PropertyNames, MaxTriggerNameLen},
		{"eventTrigger.source", eventTrigger.Properties["source"], MaxEventNameLen},
		{"eventTrigger.kind", eventTrigger.Properties["kind"], MaxEventNameLen},
		{"eventTrigger.note", eventTrigger.Properties["note"], MaxTriggerNoteRunes},
		{"scheduleTrigger.note", scheduleTrigger.Properties["note"], MaxTriggerNoteRunes},
	} {
		if tc.s == nil || tc.s.MaxLength == nil || *tc.s.MaxLength != tc.want {
			t.Fatalf("%s.maxLength does not match %d", tc.path, tc.want)
		}
	}
}

func TestConfigSchemaValidation(t *testing.T) {
	_, resolved := loadConfigSchema(t)

	fullYAML := `# yaml-language-server: $schema=../../config.schema.json
$schema: https://forge.alexghr.me/ag/pact/raw/branch/main/config.schema.json
defaultHarness: pi
databasePath: ../state/store.sqlite
workspaceRoot: ../workspaces
harnessStateRoot: ../state/harness
oauthDir: ../state/mcp-oauth
git:
  name: Pact Agent
  email: agent@example.com
  sshKey: ~/.ssh/pact_ed25519
  knownHosts: ~/.ssh/known_hosts
  allowedRemotes:
    - ssh://forgejo@forge.example.com/team/project
    - git@github.com:team/library.git
mcp:
  forgejo:
    url: http://127.0.0.1:3000/mcp
    tokenFile: forgejo-token
    headers: {X-MCP-Toolsets: "default,actions"}
  linear:
    url: https://mcp.linear.app/mcp
    oauth:
      clientId: linear-client
      clientSecretFile: linear-secret
      callbackPort: 8767
      scopes: [read]
      clientInfo: {name: custom-pact, version: 2.0.0}
  public:
    url: https://mcp.example.com/mcp
    oauth: {}
permissions:
  mcp:
    allow: &default_mcp
      forgejo: ['^(get|list)_.*$']
      linear: ['^(list|create)_.*$']
    ask: {linear: ['^create_']}
  commands:
    ask: ['\bgit\b.*\bpush\b']
chief:
  harness: agy
  model: gemini-fast
  effort: low
  maxDispatchesPerTurn: 4
  maxHumanMessagesPerTurn: 2
  workspace: ../chief-desk
  prompt: |-
    Triage incoming items concisely.
  permissions:
    mcp: {allow: {forgejo: ['^(get|list)_.*$']}}
staff:
  bob:
    description: Backend engineer
    harness: claude
    model: sonnet
    effort: custom-future-level
    prompt: Keep diffs minimal.
    permissions:
      mcp:
        allow:
          <<: *default_mcp
          forgejo: ['.*']
      commands: {ask: []}
  amy: {}
triggers:
  pactReviews:
    source: private-forge
    kind: review.changes_requested
    match: {repository: ag/pact, draft: false, number: 42}
    note: Decide whether the review needs follow-up.
  deskMaintenance:
    cron: "30 7 * * 1-5"
    timezone: Europe/London
    note: Tidy the desk notes.
    harness: pi
    model: gpt-5
    effort: low
    disabled: true
`
	for _, tt := range []struct {
		name, filename, raw string
	}{
		{"full YAML config", "config.yaml", fullYAML},
		{"minimal JSON config", "config.json", `{"$schema": "./config.schema.json", "defaultHarness": "claude", "chief": {}}`},
	} {
		t.Run("accepts "+tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			configDir := filepath.Join(t.TempDir(), "config")
			if err := os.Mkdir(configDir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(configDir, tt.filename)
			if err := os.WriteFile(path, []byte(tt.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err != nil {
				t.Fatalf("config.Load() error = %v", err)
			}
			if err := resolved.Validate(yamlToJSONValue(t, tt.raw)); err != nil {
				t.Fatalf("schema Validate() error = %v", err)
			}
		})
	}

	for _, tt := range []struct {
		name, raw string
	}{
		{"unknown top-level key", "default_harness: pi\n"},
		{"unknown chief key", "chief: {unknownField: true}\n"},
		{"invalid harness", "defaultHarness: codex\n"},
		{"zero maxDispatchesPerTurn", "chief: {maxDispatchesPerTurn: 0}\n"},
		{"reserved mcp name", "mcp: {pact_chief: {url: 'https://example.com/mcp'}}\n"},
		{"mcp missing url", "mcp: {forgejo: {token: secret}}\n"},
		{"mcp Authorization header", "mcp: {forgejo: {url: 'https://example.com/mcp', headers: {Authorization: 'Bearer x'}}}\n"},
		{"oauth secret without clientId", "mcp: {linear: {url: 'https://mcp.linear.app/mcp', oauth: {clientSecret: s}}}\n"},
		{"oauth mutually exclusive secrets", "mcp: {linear: {url: 'https://mcp.linear.app/mcp', oauth: {clientId: c, clientSecret: s, clientSecretFile: f}}}\n"},
		{"git sshKey without identity", "git: {sshKey: ~/.ssh/id_ed25519}\n"},
		{"git non-SSH remote", "git: {allowedRemotes: ['https://github.com/team/repo.git']}\n"},
		{"reserved staff name case-insensitive", "staff: {Human: {}}\n"},
		{"empty permission regex", "permissions: {commands: {ask: ['   ']}}\n"},
		{"event trigger with schedule fields", "triggers: {t: {source: forge, kind: review.submitted, harness: pi}}\n"},
		{"event trigger reserved kind", "triggers: {t: {source: forge, kind: schedule.due}}\n"},
		{"event trigger nested match", "triggers: {t: {source: forge, kind: review.submitted, match: {pull: {number: 1}}}}\n"},
		{"schedule non-5-field cron", "triggers: {t: {cron: '@daily', timezone: UTC, note: Tidy.}}\n"},
		{"schedule Local timezone", "triggers: {t: {cron: '30 7 * * 1-5', timezone: Local, note: Tidy.}}\n"},
		{"schedule missing note", "triggers: {t: {cron: '30 7 * * 1-5', timezone: UTC}}\n"},
		{"mixed event and schedule trigger", "triggers: {t: {cron: '30 7 * * 1-5', timezone: UTC, note: Tidy., source: forge, kind: ci.failed}}\n"},
	} {
		t.Run("rejects "+tt.name, func(t *testing.T) {
			if err := resolved.Validate(yamlToJSONValue(t, tt.raw)); err == nil {
				t.Fatalf("schema Validate() accepted invalid config: %s", tt.raw)
			}
		})
	}
}

func yamlToJSONValue(t *testing.T, raw string) any {
	t.Helper()

	var decoded any
	if err := yaml.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var value any
	if err := json.Unmarshal(encoded, &value); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	return value
}

func checkStructSchema(t *testing.T, root, s *jsonschema.Schema, typ reflect.Type, path string) {
	t.Helper()

	props := collectObjectProperties(t, root, s)
	seen := make(map[string]bool, len(props))

	for field := range typ.Fields() {
		if !field.IsExported() {
			continue
		}
		yamlTag, ok := field.Tag.Lookup("yaml")
		if !ok || yamlTag == "-" {
			continue
		}
		name, _, _ := strings.Cut(yamlTag, ",")
		if name == "" {
			t.Fatalf("%s.%s has empty yaml tag", path, field.Name)
		}
		seen[name] = true

		propSchemas, ok := props[name]
		if !ok {
			t.Errorf("missing schema property %s.%s (Go field %s.%s)", path, name, typ.Name(), field.Name)
			continue
		}
		for _, propSchema := range propSchemas {
			if propSchema.Description == "" && followRef(t, root, propSchema).Description == "" {
				t.Errorf("%s.%s is missing a description", path, name)
			}
			checkFieldSchema(t, root, propSchema, field.Type, path+"."+name)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(props)) {
		if !seen[name] {
			t.Errorf("schema property %s.%s has no matching YAML field on %s", path, name, typ.Name())
		}
	}
}

func checkFieldSchema(t *testing.T, root, s *jsonschema.Schema, typ reflect.Type, path string) {
	t.Helper()

	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}

	if typ == reflect.TypeFor[harness.Name]() {
		enum := collectEnum(t, root, s)
		want := make([]string, 0, len(harness.Names()))
		for _, name := range harness.Names() {
			want = append(want, string(name))
		}
		if !slices.Equal(enum, want) {
			t.Errorf("%s enum = %v, want %v", path, enum, want)
		}
		return
	}

	eff := effectiveSchema(t, root, s)
	switch typ.Kind() {
	case reflect.String:
		assertSchemaType(t, root, eff, "string", path)
	case reflect.Bool:
		assertSchemaType(t, root, eff, "boolean", path)
	case reflect.Int, reflect.Int64:
		assertSchemaType(t, root, eff, "integer", path)
	case reflect.Slice:
		assertSchemaType(t, root, eff, "array", path)
		if eff.Items == nil {
			t.Errorf("%s array schema is missing items", path)
			return
		}
		checkFieldSchema(t, root, eff.Items, typ.Elem(), path+"[]")
	case reflect.Map:
		assertSchemaType(t, root, eff, "object", path)
		if eff.AdditionalProperties == nil {
			t.Errorf("%s map schema is missing additionalProperties", path)
			return
		}
		if typ.Elem().Kind() != reflect.Interface {
			checkFieldSchema(t, root, eff.AdditionalProperties, typ.Elem(), path+".*")
		}
	case reflect.Struct:
		checkStructSchema(t, root, s, typ, path)
	default:
		t.Fatalf("%s has unsupported Go kind %s", path, typ.Kind())
	}
}

func collectObjectProperties(t *testing.T, root, s *jsonschema.Schema) map[string][]*jsonschema.Schema {
	t.Helper()

	s = followRef(t, root, s)
	out := make(map[string][]*jsonschema.Schema)
	for name, prop := range s.Properties {
		out[name] = append(out[name], prop)
	}
	for _, sub := range slices.Concat(s.AllOf, s.OneOf) {
		for name, props := range collectObjectProperties(t, root, sub) {
			out[name] = append(out[name], props...)
		}
	}
	return out
}

func collectEnum(t *testing.T, root, s *jsonschema.Schema) []string {
	t.Helper()

	s = effectiveSchema(t, root, s)
	out := make([]string, 0, len(s.Enum))
	for _, v := range s.Enum {
		str, ok := v.(string)
		if !ok {
			t.Fatalf("non-string enum value %#v", v)
		}
		out = append(out, str)
	}
	return out
}

func assertSchemaType(t *testing.T, root, s *jsonschema.Schema, want, path string) {
	t.Helper()

	if s.Type == want || slices.Contains(s.Types, want) {
		return
	}
	if len(s.AnyOf) > 0 {
		for _, branch := range s.AnyOf {
			eff := effectiveSchema(t, root, branch)
			if eff.Type != want && !slices.Contains(eff.Types, want) {
				t.Errorf("%s anyOf branch has type %q/%v, want %q", path, eff.Type, eff.Types, want)
			}
		}
		return
	}
	t.Errorf("%s schema type = %q/%v, want %q", path, s.Type, s.Types, want)
}

func effectiveSchema(t *testing.T, root, s *jsonschema.Schema) *jsonschema.Schema {
	t.Helper()

	s = followRef(t, root, s)
	if s.Type == "" && len(s.Types) == 0 && len(s.AnyOf) == 0 && len(s.Enum) == 0 && len(s.AllOf) == 1 {
		return effectiveSchema(t, root, s.AllOf[0])
	}
	return s
}

func followRef(t *testing.T, root, s *jsonschema.Schema) *jsonschema.Schema {
	t.Helper()

	if s == nil {
		t.Fatal("nil schema")
	}
	for s.Ref != "" {
		name, ok := strings.CutPrefix(s.Ref, "#/definitions/")
		if !ok {
			t.Fatalf("unexpected $ref %q", s.Ref)
		}
		target, ok := root.Definitions[name]
		if !ok {
			t.Fatalf("missing definition %q", name)
		}
		s = target
	}
	return s
}

func assertJSONDefaultInt(t *testing.T, s *jsonschema.Schema, want int, path string) {
	t.Helper()

	if s == nil || len(s.Default) == 0 {
		t.Fatalf("%s missing default", path)
	}
	var got int
	if err := json.Unmarshal(s.Default, &got); err != nil {
		t.Fatalf("%s default %s: %v", path, s.Default, err)
	}
	if got != want {
		t.Fatalf("%s default = %d, want %d", path, got, want)
	}
}
