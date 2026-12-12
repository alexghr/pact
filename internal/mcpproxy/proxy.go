// Package mcpproxy enforces host-configured tool permissions before forwarding MCP.
package mcpproxy

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"

	"github.com/alexghr/pact/internal/httpproxy"
)

// New forwards Streamable HTTP MCP with a host-enforced tool predicate.
// It filters tool discovery on JSON and SSE responses and rejects disallowed
// tools/call requests with HTTP 403. A nil predicate denies all tools.
func New(endpoint string, authenticate httpproxy.Authenticator, allowTool func(string) bool) (http.Handler, error) {
	if allowTool == nil {
		allowTool = func(string) bool { return false }
	}
	proxy, err := httpproxy.NewHTTP(endpoint, authenticate)
	if err != nil {
		return nil, fmt.Errorf("url: %w", err)
	}
	proxy.ModifyResponse = func(resp *http.Response) error {
		return filterDiscovery(resp, allowTool)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			http.Error(w, "MCP does not support HTTP upgrades", http.StatusBadRequest)
			return
		}
		r = r.Clone(r.Context())
		r.Header.Set("Accept-Encoding", "identity")
		// MCP sends messages via POST; other methods manage streams and sessions.
		if r.Method != http.MethodPost {
			proxy.ServeHTTP(w, r)
			return
		}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		encoding := r.Header.Get("Content-Encoding")
		if err != nil || mediaType != "application/json" || (encoding != "" && encoding != "identity") {
			http.Error(w, "MCP messages require uncompressed application/json", http.StatusUnsupportedMediaType)
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		_ = r.Body.Close()
		if err != nil {
			status := http.StatusBadRequest
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, "cannot read MCP message (maximum 1 MiB)", status)
			return
		}
		var message struct {
			ID     jsontext.Value `json:"id"`
			Method string         `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments jsontext.Value `json:"arguments"`
			} `json:"params"`
		}
		if err := json.Unmarshal(data, &message); err != nil {
			http.Error(w, "expected a single MCP message object", http.StatusBadRequest)
			return
		}
		if message.Method == "tools/call" {
			name := message.Params.Name
			if name == "" {
				http.Error(w, "tools/call requires a tool name", http.StatusBadRequest)
				return
			}
			if !allowTool(name) {
				rpcError(w, message.ID, http.StatusForbidden, fmt.Sprintf("Pact denied tool %q: not allowed by permissions.mcp.allow", name))
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		proxy.ServeHTTP(w, r)
	}), nil
}

func rpcError(w http.ResponseWriter, id jsontext.Value, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, map[string]any{
		"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": -32000, "message": message},
	})
}
