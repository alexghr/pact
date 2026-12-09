package pi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/alexghr/pact/internal/oauth"
)

const AuthPath = "/harness/openai-auth"

// HostAuth delegates renewal to native host Pi, which shares its credential
// lock with other Pact sessions and host Pi processes. Only access credentials
// cross the bridge.
type HostAuth struct {
	handler   http.Handler
	refresher *oauth.Coalescer[json.RawMessage]
}

func newHostAuth(dir string) *HostAuth {
	// Native Pi owns the cross-process lock. Do not back off between exports:
	// a subsequent request can retry immediately after a failed renewal.
	refresher := oauth.NewCoalescer(0, func(ctx context.Context) (json.RawMessage, error) {
		return openAICredential(ctx, dir)
	})
	handler := refresher.Handler(func(w http.ResponseWriter, credential json.RawMessage) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(credential)
	}, func(w http.ResponseWriter, err error) {
		if errors.Is(err, oauth.ErrClosed) {
			http.Error(w, "Host Pi authentication is unavailable", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "Host Pi could not renew OpenAI credentials. Check the host network and run pi auth check --provider openai on the host; reconnect ChatGPT with host Pi /login if needed, then retry here.", http.StatusServiceUnavailable)
	})
	return &HostAuth{handler: handler, refresher: refresher}
}

func (h *HostAuth) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.handler.ServeHTTP(w, r) }

// Close rejects new renewal requests and waits for any active export to finish.
func (h *HostAuth) Close() { h.refresher.Close() }

func openAICredential(ctx context.Context, dir string) (json.RawMessage, error) {
	for range 2 {
		command := exec.CommandContext(ctx, "pi", "auth", "print-bearer-token", "--provider", "openai", "--min-expiry", "10m")
		command.Dir = dir
		command.Env = append(os.Environ(), "PI_CODING_AGENT_DIR="+dir)
		command.WaitDelay = 2 * time.Second
		command.Stderr = io.Discard
		token, err := command.Output()
		if err != nil {
			return nil, err
		}

		// Export completes only after native Pi persists rotated credentials.
		data, err := authSnapshot(filepath.Join(dir, "auth.json"))
		if err != nil {
			continue
		}
		var projected map[string]json.RawMessage
		var credential struct {
			Type    credentialType
			Access  string
			Expires int64
		}
		if json.Unmarshal(data, &projected) != nil || json.Unmarshal(projected["openai"], &credential) != nil {
			continue
		}
		if credential.Type == credentialTypeOAuth && credential.Access != "" &&
			credential.Access == string(bytes.TrimSpace(token)) && credential.Expires > time.Now().Add(5*time.Minute).UnixMilli() {
			return projected["openai"], nil
		}
	}
	return nil, errors.New("could not export projected host Pi OpenAI credentials")
}
