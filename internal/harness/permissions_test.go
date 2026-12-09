package harness

import (
	"strings"
	"testing"
)

func TestPermissionsValidate(t *testing.T) {
	valid := Permissions{
		Ask: PermissionRules{
			Commands: []string{`^git\b.*\bpush\b`, `\bgraphene\s+submit\b`},
			MCP:      []string{`^linear/(create|update)_`, `^forgejo/create_pull_request$`},
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid permissions rejected: %v", err)
	}

	for _, tt := range []struct {
		name  string
		perms Permissions
		want  string
	}{
		{
			name:  "empty ask command",
			perms: Permissions{Ask: PermissionRules{Commands: []string{"   "}}},
			want:  "permissions.ask.commands[0]",
		},
		{
			name:  "invalid command regex",
			perms: Permissions{Ask: PermissionRules{Commands: []string{`^git\b.*\bpush\b`, "["}}},
			want:  "permissions.ask.commands[1]",
		},
		{
			name:  "empty mcp rule",
			perms: Permissions{Ask: PermissionRules{MCP: []string{""}}},
			want:  "permissions.ask.mcp[0]",
		},
		{
			name:  "invalid mcp regex",
			perms: Permissions{Ask: PermissionRules{MCP: []string{"linear/("}}},
			want:  "permissions.ask.mcp[0]",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.perms.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestPermissionMatcherEvaluation(t *testing.T) {
	matcher, err := CompilePermissions(Permissions{
		Ask: PermissionRules{
			Commands: []string{`\bgit\b.*\bpush\b`, `\bgraphene\s+submit\b`},
			MCP:      []string{`^linear/create_`, `^github/create_pull_request$`},
		},
	})
	if err != nil {
		t.Fatal(err)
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
