package harness

import "strings"

// Options describes Pact's requested agent run before native translation.
type Options struct {
	Model        string            `json:"model"`
	Effort       string            `json:"effort,omitempty"`
	Prompt       string            `json:"prompt,omitempty"`
	SystemPrompt string            `json:"systemPrompt,omitempty"`
	BackendRef   string            `json:"backendRef,omitempty"`
	ActivityURL  string            `json:"activityURL,omitempty"`
	MCP          map[string]string `json:"mcp,omitempty"`
	Permissions  Permissions       `json:"permissions,omitzero"`
}

// AppendSystemPrompt joins base instructions with an optional extra section,
// separated by a blank line.
func AppendSystemPrompt(base, extra string) string {
	base = strings.TrimSpace(base)
	extra = strings.TrimSpace(extra)
	switch {
	case base == "":
		return extra
	case extra == "":
		return base
	default:
		return base + "\n\n" + extra
	}
}
