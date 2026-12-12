package session

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/harness"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func mustCompileMCPAllow(t *testing.T, allow map[string][]string) *harness.PermissionMatcher {
	t.Helper()
	matcher, err := harness.CompilePermissions(harness.Permissions{
		MCP: harness.MCPPermissions{Allow: allow},
	})
	if err != nil {
		t.Fatal(err)
	}
	return matcher
}

func TestMCPTokenRotationAndFailure(t *testing.T) {
	var authorizations []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorizations = append(authorizations, r.Header.Get("Authorization"))
		if r.Header.Get("Cookie") != "" {
			t.Error("client cookie reached upstream")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeToken := func(token string) {
		t.Helper()
		if err := os.WriteFile(tokenFile, []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeToken("first\n")
	servers, cleanup, err := mcpServers(config.HostConfig{MCP: map[string]config.MCPServer{"example": {
		URL: upstream.URL, TokenFile: tokenFile,
	}}}, mustCompileMCPAllow(t, map[string][]string{"example": {`^get_issue$`}}))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	proxy := httptest.NewServer(servers[0].Handler)
	defer proxy.Close()
	request := func(want int) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, proxy.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_issue"}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer client-token")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Cookie", "client=secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			t.Fatalf("status %d, want %d: %s", resp.StatusCode, want, body)
		}
	}
	request(http.StatusNoContent)
	writeToken("second\n")
	request(http.StatusNoContent)
	writeToken("\n")
	request(http.StatusBadGateway)
	writeToken("bad\ntoken")
	request(http.StatusBadGateway)
	if len(authorizations) != 2 || authorizations[0] != "Bearer first" || authorizations[1] != "Bearer second" {
		t.Fatalf("unexpected upstream authorizations: %v", authorizations)
	}

	// Auth precedence: oauth -> token -> tokenFile -> unauthenticated.
	oauthDir := t.TempDir()
	grantJSON := `{"endpoint":"` + upstream.URL + `","boundScopes":null,"clientId":"cid","tokenUrl":"` + upstream.URL + `/token","token":{"access_token":"oauth-tok","token_type":"Bearer"}}`
	if err := os.WriteFile(filepath.Join(oauthDir, "example.json"), []byte(grantJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name   string
		server config.MCPServer
		want   string
	}{
		{
			name:   "oauth beats token and tokenFile",
			server: config.MCPServer{URL: upstream.URL, OAuth: &config.MCPOAuth{}, Token: "literal", TokenFile: filepath.Join(t.TempDir(), "missing")},
			want:   "Bearer oauth-tok",
		},
		{
			name:   "token beats missing tokenFile",
			server: config.MCPServer{URL: upstream.URL, Token: "literal", TokenFile: filepath.Join(t.TempDir(), "missing")},
			want:   "Bearer literal",
		},
		{
			name:   "unauthenticated server omits Authorization",
			server: config.MCPServer{URL: upstream.URL},
			want:   "",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			servers, closeServers, err := mcpServers(config.HostConfig{
				OAuthDir: oauthDir,
				MCP:      map[string]config.MCPServer{"example": tt.server},
			}, mustCompileMCPAllow(t, map[string][]string{"example": {`.*`}}))
			if err != nil {
				t.Fatal(err)
			}
			defer closeServers()
			response := httptest.NewRecorder()
			servers[0].Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
			if response.Code != http.StatusNoContent || authorizations[len(authorizations)-1] != tt.want {
				t.Fatalf("got status %d auth %q, want 204 %q", response.Code, authorizations[len(authorizations)-1], tt.want)
			}
		})
	}
}

func TestMCPToolPermissions(t *testing.T) {
	var calls atomic.Int32
	var lastBody atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer host-token" {
			t.Error("missing host credentials")
		}
		if r.Header.Get("Mcp-Session-Id") != "session-1" {
			t.Error("session header was not preserved")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		lastBody.Store(string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Mcp-Session-Id", "session-1")
		if len(body) > 0 {
			_, _ = io.WriteString(w, "data: "+string(body)+"\n\n")
		}
	}))
	defer upstream.Close()

	call := func(name string) string {
		return `{"jsonrpc":"2.0","id":9007199254740993,"method":"tools/call","params":{"name":"` + name + `","arguments":{"text":"tools/call"}}}`
	}
	for _, tt := range []struct {
		name   string
		policy []string
		body   string
		method string
		status int
	}{
		{name: "first pattern", policy: []string{`^get_.*$`, `^list_.*$`}, body: call("get_issue"), status: http.StatusOK},
		{name: "second pattern", policy: []string{`^get_.*$`, `^list_.*$`}, body: call("list_issues"), status: http.StatusOK},
		{name: "write denied", policy: []string{`^get_.*$`, `^list_.*$`}, body: call("delete_issue"), status: http.StatusForbidden},
		{name: "case sensitive", policy: []string{`^get_.*$`}, body: call("GET_issue"), status: http.StatusForbidden},
		{name: "anchored name", policy: []string{`^get_issue$`}, body: call("get_issue_and_delete"), status: http.StatusForbidden},
		{name: "explicit allow all", policy: []string{".*"}, body: call("delete_issue"), status: http.StatusOK},
		{name: "initialize", policy: []string{`^get_.*$`}, body: `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, status: http.StatusOK},
		{name: "discovery", policy: []string{`^get_.*$`}, body: `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, status: http.StatusOK},
		{name: "notification", policy: []string{`^get_.*$`}, body: `{"jsonrpc":"2.0","method":"notifications/initialized"}`, status: http.StatusOK},
		{name: "client response", policy: []string{`^get_.*$`}, body: `{"jsonrpc":"2.0","id":"server-request","result":{"roots":[]}}`, status: http.StatusOK},
		{name: "event stream", policy: []string{`^get_.*$`}, method: http.MethodGet, status: http.StatusOK},
		{name: "session deletion", policy: []string{`^get_.*$`}, method: http.MethodDelete, status: http.StatusOK},
		{name: "oversized call", policy: []string{".*"}, body: `{"method":"tools/call","params":{"name":"get_issue","arguments":{"text":"` + strings.Repeat("x", 2<<20) + `"}}}`, status: http.StatusRequestEntityTooLarge},
		{name: "batch", policy: []string{`^get_.*$`}, body: `[` + call("get_issue") + `,` + call("delete_issue") + `]`, status: http.StatusBadRequest},
		{name: "trailing message", policy: []string{`^get_.*$`}, body: call("delete_issue") + call("get_issue"), status: http.StatusBadRequest},
		{name: "truncated message", policy: []string{`^get_.*$`}, body: `{"method":"tools/call"`, status: http.StatusBadRequest},
		{name: "missing name", policy: []string{".*"}, body: `{"method":"tools/call","params":{}}`, status: http.StatusBadRequest},
		{name: "non-string name", policy: []string{".*"}, body: `{"method":"tools/call","params":{"name":123}}`, status: http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			servers, cleanup, err := mcpServers(config.HostConfig{MCP: map[string]config.MCPServer{"example": {
				URL: upstream.URL, Token: "host-token",
			}}}, mustCompileMCPAllow(t, map[string][]string{"example": tt.policy}))
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			method := tt.method
			if method == "" {
				method = http.MethodPost
			}
			req := httptest.NewRequest(method, "/mcp/example", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Mcp-Session-Id", "session-1")
			response := httptest.NewRecorder()
			before := calls.Load()
			servers[0].Handler.ServeHTTP(response, req)
			if response.Code != tt.status {
				t.Fatalf("status %d, want %d: %s", response.Code, tt.status, response.Body)
			}
			if tt.status == http.StatusOK {
				wantBody := ""
				if tt.body != "" {
					wantBody = "data: " + tt.body + "\n\n"
				}
				if calls.Load() != before+1 || lastBody.Load() != tt.body || response.Body.String() != wantBody || response.Header().Get("Content-Type") != "text/event-stream" || response.Header().Get("Mcp-Session-Id") != "session-1" {
					t.Fatalf("MCP forwarding changed: header=%v body=%q upstream=%q", response.Header(), response.Body, lastBody.Load())
				}
			} else if calls.Load() != before {
				t.Fatal("rejected request reached upstream")
			}
			if tt.status == http.StatusForbidden {
				var result struct {
					ID    json.Number              `json:"id"`
					Error struct{ Message string } `json:"error"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.ID.String() != "9007199254740993" || !strings.Contains(result.Error.Message, "permissions.mcp.allow") {
					t.Fatalf("missing tool rejection or request ID: %s (%v)", response.Body, err)
				}
			}
		})
	}

	// Omitted or empty permissions.mcp.allow must not expose any configured server.
	for _, allow := range []map[string][]string{nil, {}, {"example": {}}} {
		servers, cleanup, err := mcpServers(config.HostConfig{MCP: map[string]config.MCPServer{"example": {
			URL: upstream.URL, Token: "host-token",
		}}}, mustCompileMCPAllow(t, allow))
		if err != nil {
			t.Fatal(err)
		}
		cleanup()
		if len(servers) != 0 {
			t.Fatalf("allow=%v exposed %d servers", allow, len(servers))
		}
	}
}

func TestMCPSessionAllowlist(t *testing.T) {
	for _, tt := range []struct {
		name         string
		jsonResponse bool
	}{
		{"json", true},
		{"event stream", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var executed atomic.Int32
			server := mcp.NewServer(&mcp.Implementation{Name: "alerts", Version: "1"}, nil)
			for _, name := range []string{"send", "send_bulk", "admin"} {
				mcp.AddTool(server, &mcp.Tool{Name: name}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
					executed.Add(1)
					return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "sent"}}}, nil, nil
				})
			}
			upstream := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
				return server
			}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: tt.jsonResponse}))
			defer upstream.Close()

			cfg := config.HostConfig{MCP: map[string]config.MCPServer{
				"alerts": {URL: upstream.URL},
				"other":  {URL: upstream.URL},
			}}
			for _, profile := range []struct {
				name         string
				allow        map[string][]string
				visible      []string
				callable     []string
				denied       []string
				otherExposed bool
			}{
				{
					name:     "exact tool",
					allow:    map[string][]string{"alerts": {`^send$`}},
					visible:  []string{"send"},
					callable: []string{"send"},
					denied:   []string{"send_bulk", "admin"},
				},
				{
					name:     "prefix regex",
					allow:    map[string][]string{"alerts": {`^send`}},
					visible:  []string{"send", "send_bulk"},
					callable: []string{"send", "send_bulk"},
					denied:   []string{"admin"},
				},
				{
					name:     "whole server",
					allow:    map[string][]string{"alerts": {`.*`}},
					visible:  []string{"admin", "send", "send_bulk"},
					callable: []string{"admin", "send", "send_bulk"},
				},
				{
					name:         "both servers",
					allow:        map[string][]string{"alerts": {`.*`}, "other": {`.*`}},
					visible:      []string{"admin", "send", "send_bulk"},
					callable:     []string{"admin", "send", "send_bulk"},
					otherExposed: true,
				},
				{
					name:  "explicitly empty",
					allow: map[string][]string{},
				},
				{
					name:  "omitted denies all",
					allow: nil,
				},
			} {
				t.Run(profile.name, func(t *testing.T) {
					servers, cleanup, err := mcpServers(cfg, mustCompileMCPAllow(t, profile.allow))
					if err != nil {
						t.Fatal(err)
					}
					defer cleanup()
					mux := http.NewServeMux()
					for _, route := range servers {
						mux.Handle(route.Path, route.Handler)
					}
					proxy := httptest.NewServer(mux)
					defer proxy.Close()
					connect := func(name string) (*mcp.ClientSession, error) {
						client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
						return client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: proxy.URL + "/mcp/" + name}, nil)
					}
					other, err := connect("other")
					if err == nil {
						other.Close()
					}
					if (err == nil) != profile.otherExposed {
						t.Fatalf("other server exposed = %t, error: %v", err == nil, err)
					}
					client, err := connect("alerts")
					if profile.visible == nil {
						if err == nil {
							client.Close()
							t.Fatal("disallowed allowlist exposed alerts")
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					defer client.Close()
					result, err := client.ListTools(t.Context(), nil)
					if err != nil {
						t.Fatal(err)
					}
					var names []string
					for _, tool := range result.Tools {
						names = append(names, tool.Name)
					}
					slices.Sort(names)
					if !slices.Equal(names, profile.visible) {
						t.Fatalf("tools = %v, want %v", names, profile.visible)
					}
					before := executed.Load()
					for _, name := range profile.denied {
						if _, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name}); err == nil {
							t.Errorf("disallowed tool %s was callable", name)
						}
					}
					if executed.Load() != before {
						t.Fatalf("denied tool executed upstream: %d -> %d", before, executed.Load())
					}
					for _, name := range profile.callable {
						resultCall, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name})
						if err != nil || resultCall.IsError {
							t.Fatalf("call %s = %v, %v", name, resultCall, err)
						}
					}
					if got := executed.Load() - before; got != int32(len(profile.callable)) {
						t.Fatalf("upstream executions = %d, want %d", got, len(profile.callable))
					}
				})
			}
		})
	}
}

func TestMCPDiscoveryReplay(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Last-Event-ID") != "previous" {
			t.Errorf("unexpected replay request %s %v", r.Method, r.Header)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "\xef\xbb\xbf: heartbeat\r\nid: page-two\r\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\r\n"+
			"data: \"result\":{\"tools\":[{\"name\":\"send\"},{\"name\":\"admin\"}],\"nextCursor\":\"page-three\"}}\r\n\r\n")
	}))
	defer upstream.Close()
	servers, cleanup, err := mcpServers(config.HostConfig{MCP: map[string]config.MCPServer{"alerts": {
		URL: upstream.URL,
	}}}, mustCompileMCPAllow(t, map[string][]string{"alerts": {`^send$`}}))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	req := httptest.NewRequest(http.MethodGet, "/mcp/alerts", nil)
	req.Header.Set("Last-Event-ID", "previous")
	resp := httptest.NewRecorder()
	servers[0].Handler.ServeHTTP(resp, req)
	body := resp.Body.String()
	if resp.Code != http.StatusOK || strings.Contains(body, "admin") || !strings.Contains(body, `"name":"send"`) ||
		!strings.Contains(body, "id: page-two\n") || !strings.Contains(body, `"nextCursor":"page-three"`) {
		t.Fatalf("incorrect replay: %d %s", resp.Code, body)
	}
}

func TestOAuthStorageOutsideWorkspace(t *testing.T) {
	workspace, host := t.TempDir(), t.TempDir()
	linkToHost := filepath.Join(workspace, "storage")
	if err := os.Symlink(host, linkToHost); err != nil {
		t.Fatal(err)
	}

	cfg := config.HostConfig{
		OAuthDir: linkToHost,
		MCP:      map[string]config.MCPServer{"example": {OAuth: &config.MCPOAuth{}}},
	}
	if err := prepareOAuthStorage(&cfg, workspace); err != nil {
		t.Fatal(err)
	}
	// Replacing an agent-owned symlink must not redirect future credential I/O.
	if err := os.Remove(linkToHost); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(workspace, linkToHost); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.OAuthDir, "grant"), []byte("host credential"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(host, "grant")); err != nil {
		t.Fatalf("credential write left the pinned host directory: %v", err)
	}

	// Non-existent oauthDir outside workspace is allowed so sessions can start
	// before pact mcp login and pick up grants on the next request.
	cfg.OAuthDir = filepath.Join(host, "not-yet-created")
	if err := prepareOAuthStorage(&cfg, workspace); err != nil {
		t.Fatalf("non-existent host oauthDir rejected: %v", err)
	}

	// Workspaces containing oauthDir (directly, nested, non-existent, or via symlink) are rejected.
	linkIntoWorkspace := filepath.Join(host, "escape")
	if err := os.Symlink(workspace, linkIntoWorkspace); err != nil {
		t.Fatal(err)
	}
	for _, badDir := range []string{
		workspace,
		filepath.Join(workspace, "mcp-oauth"),
		linkToHost,
		linkIntoWorkspace,
		filepath.Join(linkIntoWorkspace, "mcp-oauth"),
	} {
		cfg.OAuthDir = badDir
		if err := prepareOAuthStorage(&cfg, workspace); err == nil {
			t.Fatalf("workspace-contained OAuth directory %q was accepted", badDir)
		}
	}

	// Servers without OAuth skip the boundary check.
	nonOAuthCfg := config.HostConfig{
		OAuthDir: workspace,
		MCP:      map[string]config.MCPServer{"example": {URL: "http://127.0.0.1/mcp", Token: "tok"}},
	}
	if err := prepareOAuthStorage(&nonOAuthCfg, workspace); err != nil {
		t.Fatalf("non-OAuth MCP server rejected: %v", err)
	}
}
