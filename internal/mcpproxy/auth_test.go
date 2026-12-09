package mcpproxy_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/mcpproxy"
)

func TestNewAuthenticatorAppliesHeaders(t *testing.T) {
	cfg := config.HostConfig{
		MCP: map[string]config.MCPServer{
			"github": {
				URL:   "https://api.githubcopilot.com/mcp/",
				Token: "secret-token",
				Headers: map[string]string{
					"X-MCP-Toolsets": "default,actions",
				},
			},
		},
	}

	auth, closeFn, err := mcpproxy.NewAuthenticator(cfg, "github")
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()

	req := httptest.NewRequest(http.MethodPost, "https://api.githubcopilot.com/mcp/", nil)
	if err := auth(req); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("X-MCP-Toolsets"); got != "default,actions" {
		t.Fatalf("X-MCP-Toolsets = %q, want %q", got, "default,actions")
	}
	if got := req.Header.Get("Authorization"); got != "Bearer secret-token" {
		t.Fatalf("Authorization = %q, want %q", got, "Bearer secret-token")
	}
}
