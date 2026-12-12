package pi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/harness"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestPiMCPApprovals(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	home, workspace := t.TempDir(), t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", home)
	t.Setenv("NO_PROXY", "127.0.0.1")
	t.Setenv("PI_SKIP_VERSION_CHECK", "1")
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	calls := make(chan string, 8)
	for _, name := range []string{"read-value", "public"} {
		mcp.AddTool(server, &mcp.Tool{Name: name}, func(_ context.Context, _ *mcp.CallToolRequest, args struct {
			Key string `json:"key"`
		}) (*mcp.CallToolResult, any, error) {
			calls <- name + ":" + args.Key
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "MCP value"}}}, nil, nil
		})
	}
	endpoint := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(endpoint.Close)
	results := make(chan string, 8)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) == 0 {
			t.Errorf("invalid completion request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		last := request.Messages[len(request.Messages)-1]
		w.Header().Set("Content-Type", "text/event-stream")
		if last.Role == "user" {
			var content []struct{ Text string }
			if err := json.Unmarshal(last.Content, &content); err != nil || len(content) != 1 {
				t.Errorf("unexpected prompt content: %s", last.Content)
				return
			}
			name, key, _ := strings.Cut(content[0].Text, ":")
			alias := strings.ReplaceAll(name, "-", "_")
			arguments, _ := json.Marshal(map[string]string{"code": fmt.Sprintf(`text(await tools.mcp__test_server__%s({key: %q}));`, alias, key)})
			fmt.Fprintf(w, `data: {"id":"test","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":"codemode","arguments":%q}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n", key, arguments)
			return
		}
		results <- string(last.Content)
		fmt.Fprint(w, `data: {"id":"test","choices":[{"index":0,"delta":{"role":"assistant","content":"Done."},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(provider.Close)
	models := fmt.Sprintf(`{"providers":{"permission-test":{"baseUrl":%q,"api":"openai-completions","apiKey":"local","models":[{"id":"test","contextWindow":32768,"maxTokens":4096,"input":["text"]}]}}}`, provider.URL)
	if err := os.WriteFile(filepath.Join(home, "models.json"), []byte(models), 0600); err != nil {
		t.Fatal(err)
	}
	binding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(binding.Close)
	options := harness.Options{
		MCP: map[string]string{"test-server": endpoint.URL},
		Permissions: harness.Permissions{MCP: harness.MCPPermissions{
			// Go's POSIX character class and the original, non-sanitized MCP names.
			Ask: map[string][]string{"test-server": {`^read-[[:lower:]]+$`}},
		}},
	}
	extension, stopPermissions, err := PrepareExtension(t.TempDir(), options, binding.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stopPermissions)
	args := []string{"--model", "permission-test/test", "--tools", "+codemode", "--extension", extension}
	client := startPiRPC(t, ctx, workspace, append([]string{"--mode", "rpc"}, args...))

	assertResult := func(input, want string, executed bool) {
		t.Helper()
		select {
		case result := <-results:
			if !strings.Contains(result, want) {
				t.Fatalf("%s: tool result %q, want %q", input, result, want)
			}
		default:
			t.Fatalf("%s: model did not receive a tool result", input)
		}
		select {
		case call := <-calls:
			if !executed || call != input {
				t.Fatalf("%s: unexpected MCP execution %q", input, call)
			}
		default:
			if executed {
				t.Fatalf("%s: approved MCP tool did not run", input)
			}
		}
	}
	turn := func(input, choice, want string, prompt, executed bool) {
		t.Helper()
		client.onSelect = nil
		if prompt {
			client.onSelect = func(title string) string {
				if !strings.Contains(title, `"test-server/read-value"`) {
					t.Fatalf("approval did not identify the original MCP tool: %q", title)
				}
				client.onSelect = nil
				return choice
			}
		}
		if err := client.call(t, "prompt", map[string]any{"message": input}); err != "" {
			t.Fatal(err)
		}
		if client.onSelect != nil {
			t.Fatalf("%s: missing approval prompt", input)
		}
		assertResult(input, want, executed)
	}
	turn("public:unlisted", "", "MCP value", false, true)
	turn("read-value:once", "Allow once", "MCP value", true, true)
	turn("read-value:cancel", "", "not approved", true, false)
	turn("read-value:grant", "Allow for this session", "MCP value", true, true)
	turn("read-value:reuse", "", "MCP value", false, true)
	client.call(t, "new_session", nil)
	turn("read-value:after-new", "Deny", "not approved", true, false)

	// Print mode has no UI. A matching call must not reach the MCP server.
	command := exec.CommandContext(ctx, "pi", append(args, "--print", "read-value:headless")...)
	command.Dir = workspace
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("headless Pi: %v\n%s", err, output)
	}
	assertResult("read-value:headless", "requires an interactive UI", false)

	stopPermissions()
	turn("public:evaluator-down", "", "could not evaluate permissions", false, false)
	client.close(t)
}
