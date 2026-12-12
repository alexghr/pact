package harness

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Permissions configures MCP access and interactive confirmation prompts.
// MCP.Allow is enforced on the host (deny-by-default); MCP.Ask and
// Commands.Ask are best-effort harness-enforced confirmation prompts.
type Permissions struct {
	MCP      MCPPermissions     `yaml:"mcp,omitempty" json:"mcp,omitzero"`
	Commands CommandPermissions `yaml:"commands,omitempty" json:"commands,omitzero"`
}

// MCPPermissions maps configured MCP server names to Go regular expressions
// matched against upstream tool names. Allow is enforced on the host and
// omitted from container options; Ask triggers interactive confirmation in the
// harness.
type MCPPermissions struct {
	Allow map[string][]string `yaml:"allow,omitempty" json:"-"`
	Ask   map[string][]string `yaml:"ask,omitempty" json:"ask,omitempty"`
}

// CommandPermissions configures Go regular expressions matching raw shell
// command lines.
type CommandPermissions struct {
	Ask []string `yaml:"ask,omitempty" json:"ask,omitempty"`
}

// PermissionDecision is the evaluated outcome for an interactive harness gate.
type PermissionDecision string

const (
	PermissionAllow PermissionDecision = "allow"
	PermissionAsk   PermissionDecision = "ask"
)

// HasAsk reports whether any interactive confirmation rules are configured.
func (p Permissions) HasAsk() bool {
	if len(p.Commands.Ask) > 0 {
		return true
	}
	for _, patterns := range p.MCP.Ask {
		if len(patterns) > 0 {
			return true
		}
	}
	return false
}

// Resolve applies non-nil rule sets from override on top of p. Omitted fields
// inherit from p; explicit empty maps ({}) or slices ([]) clear that field for
// the role.
func (p Permissions) Resolve(override Permissions) Permissions {
	resolved := p
	if override.MCP.Allow != nil {
		resolved.MCP.Allow = override.MCP.Allow
	}
	if override.MCP.Ask != nil {
		resolved.MCP.Ask = override.MCP.Ask
	}
	if override.Commands.Ask != nil {
		resolved.Commands.Ask = override.Commands.Ask
	}
	return resolved
}

// Validate checks that all configured permission rules are non-empty, valid
// Go regular expressions.
func (p Permissions) Validate() error {
	return p.ValidateAt("permissions")
}

// ValidateAt validates all configured rules using prefix in error messages.
func (p Permissions) ValidateAt(prefix string) error {
	if _, err := compileServerRegexMap(prefix+".mcp.allow", p.MCP.Allow); err != nil {
		return err
	}
	if _, err := compileServerRegexMap(prefix+".mcp.ask", p.MCP.Ask); err != nil {
		return err
	}
	if _, err := compileRegexList(prefix+".commands.ask", p.Commands.Ask); err != nil {
		return err
	}
	return nil
}

func compileServerRegexMap(prefix string, rules map[string][]string) (map[string][]*regexp.Regexp, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	compiled := make(map[string][]*regexp.Regexp, len(rules))
	for _, server := range slices.Sorted(maps.Keys(rules)) {
		if strings.TrimSpace(server) == "" || strings.ContainsAny(server, "/ \t\r\n") {
			return nil, fmt.Errorf("%s: invalid server name %q", prefix, server)
		}
		list, err := compileRegexList(prefix+"."+server, rules[server])
		if err != nil {
			return nil, err
		}
		if len(list) > 0 {
			compiled[server] = list
		}
	}
	return compiled, nil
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

// PermissionMatcher evaluates tool and command calls against compiled rules.
type PermissionMatcher struct {
	allowMCP    map[string][]*regexp.Regexp
	askMCP      map[string][]*regexp.Regexp
	askCommands []*regexp.Regexp
}

// CompilePermissions validates and compiles Permissions for fast evaluation.
func CompilePermissions(p Permissions) (*PermissionMatcher, error) {
	allowMCP, err := compileServerRegexMap("permissions.mcp.allow", p.MCP.Allow)
	if err != nil {
		return nil, err
	}
	askMCP, err := compileServerRegexMap("permissions.mcp.ask", p.MCP.Ask)
	if err != nil {
		return nil, err
	}
	askCommands, err := compileRegexList("permissions.commands.ask", p.Commands.Ask)
	if err != nil {
		return nil, err
	}
	return &PermissionMatcher{
		allowMCP:    allowMCP,
		askMCP:      askMCP,
		askCommands: askCommands,
	}, nil
}

// AllowsMCPServer reports whether server has any permissions.mcp.allow rules.
func (m *PermissionMatcher) AllowsMCPServer(server string) bool {
	return m != nil && len(m.allowMCP[server]) > 0
}

// AllowsMCP reports whether tool matches any permissions.mcp.allow regex for
// server. Omitted or empty allow rules deny all tools.
func (m *PermissionMatcher) AllowsMCP(server, tool string) bool {
	if m == nil || server == "" || tool == "" {
		return false
	}
	return slices.ContainsFunc(m.allowMCP[server], func(re *regexp.Regexp) bool {
		return re.MatchString(tool)
	})
}

// EvaluateCommand returns PermissionAsk when cmd matches any configured
// permissions.commands.ask regex, or PermissionAllow otherwise.
func (m *PermissionMatcher) EvaluateCommand(cmd string) PermissionDecision {
	if m == nil || strings.TrimSpace(cmd) == "" {
		return PermissionAllow
	}
	if slices.ContainsFunc(m.askCommands, func(re *regexp.Regexp) bool {
		return re.MatchString(cmd)
	}) {
		return PermissionAsk
	}
	return PermissionAllow
}

// EvaluateMCP returns PermissionAsk when tool matches any permissions.mcp.ask
// regex for server, or PermissionAllow otherwise.
func (m *PermissionMatcher) EvaluateMCP(server, tool string) PermissionDecision {
	if m == nil || server == "" || tool == "" {
		return PermissionAllow
	}
	if slices.ContainsFunc(m.askMCP[server], func(re *regexp.Regexp) bool {
		return re.MatchString(tool)
	}) {
		return PermissionAsk
	}
	return PermissionAllow
}
