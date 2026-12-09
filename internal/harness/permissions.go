package harness

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Permissions configures best-effort harness-enforced interactive ask gates.
// Hard security boundaries stay on the host (mcp.<name>.allowedTools,
// git.allowedRemotes, and upstream IAM/RBAC).
type Permissions struct {
	Ask PermissionRules `yaml:"ask,omitempty" json:"ask,omitzero"`
}

// PermissionRules lists Go regular expressions for one permission tier.
// Commands match against the raw command line; MCP rules match against
// "<server>/<tool>".
type PermissionRules struct {
	Commands []string `yaml:"commands,omitempty" json:"commands,omitempty"`
	MCP      []string `yaml:"mcp,omitempty" json:"mcp,omitempty"`
}

// PermissionDecision is the evaluated outcome for a tool call.
type PermissionDecision string

const (
	PermissionAllow PermissionDecision = "allow"
	PermissionAsk   PermissionDecision = "ask"
)

// Empty reports whether no command or MCP rules are configured.
func (r PermissionRules) Empty() bool {
	return len(r.Commands) == 0 && len(r.MCP) == 0
}

// Empty reports whether no permission rules are configured.
func (p Permissions) Empty() bool {
	return p.Ask.Empty()
}

// Validate checks that all configured permission rules are non-empty, valid
// Go regular expressions.
func (p Permissions) Validate() error {
	return validateRegexRules("permissions.ask", p.Ask)
}

func validateRegexRules(prefix string, rules PermissionRules) error {
	if _, err := compileRegexList(prefix+".commands", rules.Commands); err != nil {
		return err
	}
	if _, err := compileRegexList(prefix+".mcp", rules.MCP); err != nil {
		return err
	}
	return nil
}

func compileRegexList(prefix string, patterns []string) ([]*regexp.Regexp, error) {
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for i, pattern := range patterns {
		if strings.TrimSpace(pattern) == "" {
			return nil, fmt.Errorf("%s[%d]: %w", prefix, i, errors.New("rule must not be empty"))
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("%s[%d]: %w", prefix, i, err)
		}
		compiled = append(compiled, re)
	}
	return compiled, nil
}

// PermissionMatcher evaluates tool calls against compiled Permissions rules.
type PermissionMatcher struct {
	askCommands []*regexp.Regexp
	askMCP      []*regexp.Regexp
}

// CompilePermissions validates and compiles Permissions for fast evaluation.
func CompilePermissions(p Permissions) (*PermissionMatcher, error) {
	commands, err := compileRegexList("permissions.ask.commands", p.Ask.Commands)
	if err != nil {
		return nil, err
	}
	mcp, err := compileRegexList("permissions.ask.mcp", p.Ask.MCP)
	if err != nil {
		return nil, err
	}
	return &PermissionMatcher{askCommands: commands, askMCP: mcp}, nil
}

// EvaluateCommand returns PermissionAsk when cmd matches any configured
// permissions.ask.commands regex, or PermissionAllow otherwise.
func (m *PermissionMatcher) EvaluateCommand(cmd string) PermissionDecision {
	if m == nil || strings.TrimSpace(cmd) == "" {
		return PermissionAllow
	}
	for _, re := range m.askCommands {
		if re.MatchString(cmd) {
			return PermissionAsk
		}
	}
	return PermissionAllow
}

// EvaluateMCP returns PermissionAsk when "<server>/<tool>" matches any
// configured permissions.ask.mcp regex, or PermissionAllow otherwise.
func (m *PermissionMatcher) EvaluateMCP(server, tool string) PermissionDecision {
	if m == nil || server == "" || tool == "" {
		return PermissionAllow
	}
	target := server + "/" + tool
	for _, re := range m.askMCP {
		if re.MatchString(target) {
			return PermissionAsk
		}
	}
	return PermissionAllow
}
