package harness

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestPermissionsValidate(t *testing.T) {
	valid := Permissions{
		MCP: MCPPermissions{
			Allow: map[string][]string{
				"forgejo": {`^(get|list)_.*$`},
				"alerts":  {`^send_message$`},
				"none":    {},
			},
			Ask: map[string][]string{
				"linear":  {`^(create|update)_`},
				"forgejo": {`^create_pull_request$`},
			},
		},
		Commands: CommandPermissions{
			Ask: []string{`^git\b.*\bpush\b`, `\bgraphene\s+submit\b`},
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid permissions rejected: %v", err)
	}

	for _, tt := range []struct {
		name   string
		prefix string
		perms  Permissions
		want   string
	}{
		{
			name:   "empty server name in allow",
			prefix: "permissions",
			perms:  Permissions{MCP: MCPPermissions{Allow: map[string][]string{"": {".*"}}}},
			want:   "permissions.mcp.allow: invalid server name",
		},
		{
			name:   "slash in server name",
			prefix: "permissions",
			perms:  Permissions{MCP: MCPPermissions{Allow: map[string][]string{"a/b": {".*"}}}},
			want:   "permissions.mcp.allow: invalid server name",
		},
		{
			name:   "empty mcp allow rule",
			prefix: "permissions",
			perms:  Permissions{MCP: MCPPermissions{Allow: map[string][]string{"forgejo": {""}}}},
			want:   "permissions.mcp.allow.forgejo[0]",
		},
		{
			name:   "invalid mcp allow regex",
			prefix: "chief.permissions",
			perms:  Permissions{MCP: MCPPermissions{Allow: map[string][]string{"alerts": {`^send$`, "["}}}},
			want:   "chief.permissions.mcp.allow.alerts[1]",
		},
		{
			name:   "empty mcp ask rule",
			prefix: "permissions",
			perms:  Permissions{MCP: MCPPermissions{Ask: map[string][]string{"linear": {""}}}},
			want:   "permissions.mcp.ask.linear[0]",
		},
		{
			name:   "invalid mcp ask regex",
			prefix: "permissions",
			perms:  Permissions{MCP: MCPPermissions{Ask: map[string][]string{"linear": {"("}}}},
			want:   "permissions.mcp.ask.linear[0]",
		},
		{
			name:   "empty ask command",
			prefix: "permissions",
			perms:  Permissions{Commands: CommandPermissions{Ask: []string{"   "}}},
			want:   "permissions.commands.ask[0]",
		},
		{
			name:   "invalid command regex",
			prefix: "staff.bob.permissions",
			perms:  Permissions{Commands: CommandPermissions{Ask: []string{`^git\b.*\bpush\b`, "["}}},
			want:   "staff.bob.permissions.commands.ask[1]",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.perms.ValidateAt(tt.prefix)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ValidateAt(%q) = %v, want error containing %q", tt.prefix, err, tt.want)
			}
		})
	}
}

func TestPermissionsResolveAndMarshal(t *testing.T) {
	base := Permissions{
		MCP: MCPPermissions{
			Allow: map[string][]string{"forgejo": {`^get_.*$`}},
			Ask:   map[string][]string{"forgejo": {`^create_.*$`}},
		},
		Commands: CommandPermissions{
			Ask: []string{`\bgit\b.*\bpush\b`},
		},
	}

	inherited := base.Resolve(Permissions{})
	if !slices.Equal(inherited.MCP.Allow["forgejo"], base.MCP.Allow["forgejo"]) ||
		!slices.Equal(inherited.MCP.Ask["forgejo"], base.MCP.Ask["forgejo"]) ||
		!slices.Equal(inherited.Commands.Ask, base.Commands.Ask) {
		t.Fatalf("omitted override did not inherit: %+v", inherited)
	}

	cleared := base.Resolve(Permissions{
		MCP:      MCPPermissions{Allow: map[string][]string{}, Ask: map[string][]string{}},
		Commands: CommandPermissions{Ask: []string{}},
	})
	if len(cleared.MCP.Allow) != 0 || cleared.HasAsk() {
		t.Fatalf("explicit empty override did not clear rules: %+v", cleared)
	}

	// Host-only MCP.Allow and empty ask slices must not flip HasAsk, and Allow
	// must not serialize into container harness options.
	allowOnly := Permissions{
		MCP: MCPPermissions{
			Allow: map[string][]string{"alerts": {`^send$`}},
			Ask:   map[string][]string{"alerts": {}},
		},
	}
	if allowOnly.HasAsk() {
		t.Fatal("allow-only permissions reported HasAsk() = true")
	}
	raw, err := json.Marshal(allowOnly)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "send") {
		t.Fatalf("host allowlist leaked into JSON: %s", raw)
	}
}

func TestPermissionMatcherEvaluation(t *testing.T) {
	matcher, err := CompilePermissions(Permissions{
		MCP: MCPPermissions{
			Allow: map[string][]string{
				"forgejo":  {`^(get|list)_.*$`},
				"alerts":   {`^send$`},
				"disabled": {},
			},
			Ask: map[string][]string{
				"linear": {`^create_`},
				"github": {`^create_pull_request$`},
			},
		},
		Commands: CommandPermissions{
			Ask: []string{`\bgit\b.*\bpush\b`, `\bgraphene\s+submit\b`},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		server string
		want   bool
	}{
		{"", false},
		{"forgejo", true},
		{"forgejo2", false},
		{"alerts", true},
		{"disabled", false},
		{"github", false},
	} {
		if got := matcher.AllowsMCPServer(tt.server); got != tt.want {
			t.Errorf("AllowsMCPServer(%q) = %t, want %t", tt.server, got, tt.want)
		}
	}

	for _, tt := range []struct {
		server, tool string
		want         bool
	}{
		{"", "get_issue", false},
		{"forgejo", "", false},
		{"forgejo", "get_issue", true},
		{"forgejo", "list_issues", true},
		{"forgejo", "delete_repo", false},
		{"alerts", "send", true},
		{"alerts", "send_bulk", false},
		{"disabled", "any", false},
		{"github", "get_issue", false},
	} {
		if got := matcher.AllowsMCP(tt.server, tt.tool); got != tt.want {
			t.Errorf("AllowsMCP(%q, %q) = %t, want %t", tt.server, tt.tool, got, tt.want)
		}
	}

	for _, tt := range []struct {
		cmd  string
		want PermissionDecision
	}{
		{"", PermissionAllow},
		{"git status", PermissionAllow},
		{"git push origin main", PermissionAsk},
		{"git -C /repo push origin main", PermissionAsk},
		{"echo ok && graphene submit", PermissionAsk},
	} {
		if got := matcher.EvaluateCommand(tt.cmd); got != tt.want {
			t.Errorf("EvaluateCommand(%q) = %q, want %q", tt.cmd, got, tt.want)
		}
	}

	for _, tt := range []struct {
		server, tool string
		want         PermissionDecision
	}{
		{"", "create_issue", PermissionAllow},
		{"linear", "", PermissionAllow},
		{"linear", "list_issues", PermissionAllow},
		{"linear", "create_issue", PermissionAsk},
		{"github", "create_pull_request", PermissionAsk},
		{"github", "create_pull_request_review", PermissionAllow},
	} {
		if got := matcher.EvaluateMCP(tt.server, tt.tool); got != tt.want {
			t.Errorf("EvaluateMCP(%q, %q) = %q, want %q", tt.server, tt.tool, got, tt.want)
		}
	}
}
