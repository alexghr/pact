package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/oauth"
)

func writeHostAuthToken(harnessDir string, method authMethod, access, refresh string, expiry time.Time) error {
	if err := os.MkdirAll(harnessDir, 0o700); err != nil {
		return err
	}
	payload := map[string]any{
		"auth_method": method,
		"private":     "host-secret",
		"token": map[string]any{
			"access_token":  access,
			"token_type":    "Bearer",
			"refresh_token": refresh,
			"expiry":        expiry.UTC().Format(time.RFC3339),
		},
	}
	if method == authMethodGCP {
		payload["project_id"] = "proj-1"
		payload["user_tier"] = "standard-tier"
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(harnessDir, "antigravity-oauth-token"), data, 0o600)
}

func TestHostAuthRenewsExcludesSecretsAndPinsMethod(t *testing.T) {
	harnessDir := filepath.Join(t.TempDir(), "agy")
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	if err := writeHostAuthToken(harnessDir, authMethodConsumer, "expiring-at", "real-refresh-secret", now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	writeOnboardingFile(t, harnessDir, `{"consumerOnboardingComplete":true}`)

	var refreshCalls atomic.Int32
	var failRefresh atomic.Bool
	h := newHostAuthWithClock(harnessDir, authMethodConsumer, func(context.Context, func(*docker.ContainerConfig)) error {
		refreshCalls.Add(1)
		if failRefresh.Load() {
			return errors.New("refresh failed")
		}
		if err := writeHostAuthToken(harnessDir, authMethodConsumer, "fresh-at", "real-refresh-secret", now.Add(time.Hour)); err != nil {
			return err
		}
		// Simulate agy usage leaving looser permissions; HostAuth must tighten to 0600.
		return os.Chmod(filepath.Join(harnessDir, "antigravity-oauth-token"), 0o644)
	}, func() time.Time { return now })
	defer h.Close()

	srv := httptest.NewServer(h)
	defer srv.Close()

	// 1. Renews expiring token, tightens permissions to 0600, and excludes host secrets.
	resp, err := http.Post(srv.URL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d cache=%q, want 200 no-store", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	if bytes.Contains(body, []byte("real-refresh-secret")) || bytes.Contains(body, []byte("host-secret")) {
		t.Fatalf("response leaked host secret: %s", body)
	}
	var tok oauth.TokenResponse
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken != "fresh-at" || tok.TokenType != "Bearer" || tok.ExpiresIn != 3600 {
		t.Fatalf("unexpected token: %+v (%s)", tok, body)
	}
	if info, err := os.Stat(filepath.Join(harnessDir, "antigravity-oauth-token")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token permissions after refresh = %v, %v; want 0600", info, err)
	}

	// 2. Follow-up while fresh serves immediately without re-running agy usage.
	resp, err = http.Post(srv.URL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || refreshCalls.Load() != 1 {
		t.Fatalf("fresh follow-up status=%d refreshCalls=%d, want 200 and 1", resp.StatusCode, refreshCalls.Load())
	}

	// 3. Operator recovery (pact setup agy) succeeds immediately even during failure backoff.
	failRefresh.Store(true)
	if err := writeHostAuthToken(harnessDir, authMethodConsumer, "expiring-2", "rt", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	resp, err = http.Post(srv.URL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("failed refresh status = %d, want 503", resp.StatusCode)
	}
	if err := writeHostAuthToken(harnessDir, authMethodConsumer, "setup-fresh", "rt-2", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	resp, err = http.Post(srv.URL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || refreshCalls.Load() != 2 {
		t.Fatalf("setup recovery status=%d refreshCalls=%d, want 200 and 2", resp.StatusCode, refreshCalls.Load())
	}

	// 4. auth_method mismatch fails closed without invoking refresh.
	if err := writeHostAuthToken(harnessDir, authMethodGCP, "gcp-at", "gcp-rt", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	writeOnboardingFile(t, harnessDir, `{"consumerOnboardingComplete":true,"enterpriseOnboardingComplete":true}`)
	respMismatch, err := http.Post(srv.URL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	respMismatch.Body.Close()
	if respMismatch.StatusCode != http.StatusServiceUnavailable || refreshCalls.Load() != 2 {
		t.Fatalf("method mismatch status=%d refreshCalls=%d, want 503 and 2", respMismatch.StatusCode, refreshCalls.Load())
	}
}
