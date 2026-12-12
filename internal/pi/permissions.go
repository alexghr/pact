package pi

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/alexghr/pact/internal/harness"
)

// servePermissions exposes read-only decisions for this Pi invocation. Even
// with host networking, it listens only on loopback with an unguessable path.
func servePermissions(permissions harness.Permissions) (string, func(), error) {
	if !permissions.HasAsk() {
		return "", func() {}, nil
	}
	matcher, err := harness.CompilePermissions(permissions)
	if err != nil {
		return "", nil, fmt.Errorf("compile Pi permissions: %w", err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("listen for Pi permission requests: %w", err)
	}
	path := "/" + rand.Text()
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			Command *string `json:"command"`
			Server  string  `json:"server"`
			Tool    string  `json:"tool"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&call); err != nil {
			http.Error(w, "invalid tool call", http.StatusBadRequest)
			return
		}
		var decision harness.PermissionDecision
		switch {
		case call.Command != nil && call.Server == "" && call.Tool == "":
			decision = matcher.EvaluateCommand(*call.Command)
		case call.Command == nil && call.Server != "" && call.Tool != "":
			decision = matcher.EvaluateMCP(call.Server, call.Tool)
		default:
			http.Error(w, "expected a command or an MCP server and tool", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(decision)
	})
	server := &http.Server{Handler: mux, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(listener)
	}()
	return "http://" + listener.Addr().String() + path, func() {
		_ = server.Close()
		<-done
	}, nil
}
