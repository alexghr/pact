package claude

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/oauth"
)

func TestSubscriptionProjectionAndRenewalKeepRefreshTokenOnHost(t *testing.T) {
	root := t.TempDir()
	profile := profileDir(root)
	if err := os.Mkdir(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	expiresAt := time.Now().Add(48 * time.Hour).UnixMilli()
	writeLogin := func(access, refresh string) {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"claudeAiOauth": grant{AccessToken: access, RefreshToken: refresh,
				ExpiresAt: expiresAt, Scopes: []string{"user:inference"}},
			"mcpOAuth": "unrelated-host-secret",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(profile, credentialFile), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeLogin("original-access", "original-real-refresh")
	tokens := []string{"exec-a-dummy", "exec-b-dummy"}
	var servers []*HostAuth
	for _, dummy := range tokens {
		var container docker.ContainerConfig
		auth, cleanup, err := PrepareContainer(t.Context(), &container, "private-state", root, dummy, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cleanup() })
		t.Cleanup(auth.Close)
		servers = append(servers, auth)
		found := false
		for _, mount := range container.Mounts {
			if mount.Source == profile || mount.Source == root {
				t.Fatal("host credential directory mounted in worker")
			}
			if mount.Target != projectionFile {
				continue
			}
			data, err := os.ReadFile(mount.Source)
			if err != nil {
				t.Fatal(err)
			}
			var projected credentials
			if json.Unmarshal(data, &projected) != nil || !mount.ReadOnly || projected.OAuth.AccessToken != "original-access" ||
				projected.OAuth.RefreshToken != dummy || strings.Contains(string(data), "original-real-refresh") || strings.Contains(string(data), "unrelated-host-secret") {
				t.Fatal("worker projection is not an access-only snapshot")
			}
			if projected.OAuth.ExpiresAt != expiresAt {
				t.Fatal("worker did not receive the original token expiry")
			}
			found = true
		}
		if !found {
			t.Fatal("worker cannot read its projected credentials")
		}
	}
	request := func(server *HostAuth, bearer, access string, want int) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, AuthPath, nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set(generationHeader, grant{AccessToken: access}.generation())
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, req)
		resp := recorder.Result()
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("renewal status = %d, want %d", resp.StatusCode, want)
			return
		}
		if want == http.StatusOK {
			body, err := io.ReadAll(resp.Body)
			var tok oauth.TokenResponse
			if err != nil || json.Unmarshal(body, &tok) != nil || tok.AccessToken != "new-access" ||
				strings.Contains(string(body), "real-refresh") || strings.Contains(string(body), "refresh_token") {
				t.Error("worker did not receive only the latest access credential")
			}
			if tok.Expiry.UnixMilli() != expiresAt {
				t.Error("renewal changed the token expiry")
			}
		}
	}
	request(servers[0], tokens[1], "original-access", http.StatusUnauthorized)
	// A worker asking about the generation it already has must not get that
	// same access token back. Rapid repeat rotations are also throttled.
	request(servers[0], tokens[0], "original-access", http.StatusServiceUnavailable)
	// Another execution has already renewed the shared profile.
	writeLogin("new-access", "new-real-refresh")
	path := filepath.Join(profile, credentialFile)
	var workers sync.WaitGroup
	for i, server := range servers {
		workers.Go(func() { request(server, tokens[i], "original-access", http.StatusOK) })
	}
	workers.Wait()
	// The first reply was lost before Claude saved the new token.
	request(servers[0], tokens[0], "original-access", http.StatusOK)
	request(servers[0], tokens[0], "new-access", http.StatusServiceUnavailable)
	host, err := readGrant(path)
	if err != nil || host.AccessToken != "new-access" || host.RefreshToken != "new-real-refresh" {
		t.Fatal("replacement grant not saved on host")
	}
}
