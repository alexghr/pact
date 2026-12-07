package agy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/oauth"
)

func newProxyTestClient(t *testing.T, proxyAddr string, rootPEM []byte) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(rootPEM) {
		t.Fatal("failed to parse CA bundle")
	}
	proxyURL, err := url.Parse("http://" + proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	t.Cleanup(client.CloseIdleConnections)
	return client
}

func TestOAuthProxyInterceptsDummyRefreshAndForwardsOtherRequests(t *testing.T) {
	harnessDir := filepath.Join(t.TempDir(), "agy")
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	if err := writeHostAuthToken(harnessDir, authMethodConsumer, "expiring-at", "real-host-rt", now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	writeOnboardingFile(t, harnessDir, `{"consumerOnboardingComplete":true}`)

	var hostRefreshCalls atomic.Int32
	hostAuth := newHostAuthWithClock(harnessDir, authMethodConsumer, func(context.Context, func(*docker.ContainerConfig)) error {
		hostRefreshCalls.Add(1)
		return writeHostAuthToken(harnessDir, authMethodConsumer, "renewed-at", "real-host-rt", now.Add(time.Hour))
	}, func() time.Time { return now })
	defer hostAuth.Close()

	bridgeSrv := httptest.NewServer(hostAuth)
	defer bridgeSrv.Close()

	var upstreamHits atomic.Int32
	var redirectFollowed atomic.Bool
	upstreamOAuth := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/redirect-target", http.StatusFound)
			return
		case "/redirect-target":
			redirectFollowed.Store(true)
			return
		case "/close-delimited":
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\nclose-delimited-ok")
			_ = rw.Flush()
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"upstream_path": r.URL.Path, "upstream_body": string(body)})
	}))
	defer upstreamOAuth.Close()

	upstreamCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstreamOAuth.Certificate().Raw})
	dummyRefresh := "pact-refresh-test-dummy"
	proxy, err := newOAuthProxyWithOptions(bridgeSrv.URL, dummyRefresh, oauthProxyOptions{
		upstreamBaseURL: upstreamOAuth.URL,
		systemCABundle:  upstreamCertPEM,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()

	bundleBytes, err := os.ReadFile(proxy.caBundlePath)
	if err != nil {
		t.Fatal(err)
	}
	client := newProxyTestClient(t, proxy.addr, bundleBytes)

	// 1. Dummy refresh_token is intercepted and answered by HostAuth without leaking real refresh_token.
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {dummyRefresh}, "client_id": {"client-123"}}
	resp, err := client.PostForm("https://oauth2.googleapis.com/token", form)
	if err != nil {
		t.Fatalf("dummy refresh failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var tok oauth.TokenResponse
	if resp.StatusCode != http.StatusOK || strings.Contains(string(body), "real-host-rt") || strings.Contains(string(body), "refresh_token") ||
		json.Unmarshal(body, &tok) != nil || tok.AccessToken != "renewed-at" || tok.TokenType != "Bearer" || tok.ExpiresIn != 3600 {
		t.Fatalf("unexpected dummy refresh: status=%d tok=%+v body=%s", resp.StatusCode, tok, body)
	}
	if hostRefreshCalls.Load() != 1 || upstreamHits.Load() != 0 {
		t.Fatalf("hostRefreshCalls=%d upstreamHits=%d, want 1 and 0", hostRefreshCalls.Load(), upstreamHits.Load())
	}

	// 2. Non-dummy /token, non-/token paths, redirects, and close-delimited Connection: close pass through via system CA pool.
	otherResp, err := client.PostForm("https://oauth2.googleapis.com/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"unrelated-rt"}})
	if err != nil {
		t.Fatalf("non-dummy pass-through failed: %v", err)
	}
	otherBody, _ := io.ReadAll(otherResp.Body)
	otherResp.Body.Close()
	if otherResp.StatusCode != http.StatusOK || !strings.Contains(string(otherBody), "unrelated-rt") || upstreamHits.Load() != 1 {
		t.Fatalf("non-dummy pass-through: status=%d hits=%d body=%s", otherResp.StatusCode, upstreamHits.Load(), otherBody)
	}

	infoResp, err := client.Get("https://oauth2.googleapis.com/tokeninfo")
	if err != nil {
		t.Fatalf("tokeninfo failed: %v", err)
	}
	infoBody, _ := io.ReadAll(infoResp.Body)
	infoResp.Body.Close()
	if infoResp.StatusCode != http.StatusOK || !strings.Contains(string(infoBody), "/tokeninfo") {
		t.Fatalf("tokeninfo: status=%d body=%s", infoResp.StatusCode, infoBody)
	}

	redirResp, err := client.Get("https://oauth2.googleapis.com/redirect")
	if err != nil {
		t.Fatalf("redirect failed: %v", err)
	}
	redirResp.Body.Close()
	if redirResp.StatusCode != http.StatusFound || redirectFollowed.Load() {
		t.Fatalf("redirect: status=%d followed=%v", redirResp.StatusCode, redirectFollowed.Load())
	}

	closeResp, err := client.Get("https://oauth2.googleapis.com/close-delimited")
	if err != nil {
		t.Fatalf("close-delimited failed: %v", err)
	}
	closeBody, err := io.ReadAll(closeResp.Body)
	closeResp.Body.Close()
	if err != nil || closeResp.StatusCode != http.StatusOK || string(closeBody) != "close-delimited-ok" {
		t.Fatalf("close-delimited: status=%d body=%q err=%v", closeResp.StatusCode, closeBody, err)
	}

	// 3. HostAuth unavailable returns 503 OAuth error without leaking bridge URL.
	hostAuth.Close()
	failResp, err := client.PostForm("https://oauth2.googleapis.com/token", form)
	if err != nil {
		t.Fatalf("503 refresh error: %v", err)
	}
	failBody, _ := io.ReadAll(failResp.Body)
	failResp.Body.Close()
	if failResp.StatusCode != http.StatusServiceUnavailable || strings.Contains(string(failBody), bridgeSrv.URL) {
		t.Fatalf("503 response: status=%d body=%s", failResp.StatusCode, failBody)
	}
}

func TestOAuthProxyRejectsUntrustedUpstreamAndTunnelsOtherHosts(t *testing.T) {
	otherTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "end-to-end-tls-ok")
	}))
	defer otherTLS.Close()

	// Supply a system CA bundle that does NOT trust otherTLS.
	unrelatedCA, _, err := generateEphemeralCerts("unrelated.invalid")
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := newOAuthProxyWithOptions("http://127.0.0.1:1/unused", "pact-refresh-dummy", oauthProxyOptions{
		upstreamBaseURL: otherTLS.URL,
		systemCABundle:  unrelatedCA,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()

	// 1. MITM target forwarding to an untrusted upstream fails TLS verification with 502.
	bundleBytes, err := os.ReadFile(proxy.caBundlePath)
	if err != nil {
		t.Fatal(err)
	}
	mitmClient := newProxyTestClient(t, proxy.addr, bundleBytes)
	badResp, err := mitmClient.Get("https://oauth2.googleapis.com/tokeninfo")
	if err != nil {
		t.Fatalf("untrusted upstream request failed: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("untrusted upstream status = %d, want 502", badResp.StatusCode)
	}

	// 2. Non-target HTTPS host tunnels raw TCP preserving end-to-end TLS (client trusts ONLY otherTLS).
	otherCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: otherTLS.Certificate().Raw})
	tunnelClient := newProxyTestClient(t, proxy.addr, otherCertPEM)
	resp, err := tunnelClient.Get(otherTLS.URL + "/check")
	if err != nil {
		t.Fatalf("CONNECT tunnel failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "end-to-end-tls-ok" ||
		resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 || !resp.TLS.PeerCertificates[0].Equal(otherTLS.Certificate()) {
		t.Fatalf("CONNECT tunnel did not preserve end-to-end TLS: status=%d body=%q", resp.StatusCode, body)
	}

	// 3. Non-CONNECT plain HTTP requests must be rejected with 405.
	conn, err := net.Dial("tcp", proxy.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n")
	rawResp, _ := io.ReadAll(conn)
	if !strings.HasPrefix(string(rawResp), "HTTP/1.1 405 ") {
		t.Fatalf("non-CONNECT response = %q, want 405", rawResp)
	}
}

func TestRunWithPathsWiresOAuthProxyEnvCleansCADirAndSkipsWithoutDummyRefresh(t *testing.T) {
	systemCA, _, err := generateEphemeralCerts("system.invalid")
	if err != nil {
		t.Fatal(err)
	}
	systemCAPath := filepath.Join(t.TempDir(), "system-ca.crt")
	if err := os.WriteFile(systemCAPath, systemCA, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", systemCAPath)
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "http://stale-proxy:9999")
	t.Setenv("NO_PROXY", "corp.internal,127.0.0.1")

	dumpEnv := func(t *testing.T, tokenJSON string) map[string]string {
		t.Helper()
		stateRoot, instructions, skillsDir, onboarding := prepareSupervisorFixture(t)
		tokenPath := filepath.Join(stateRoot, loginFile)
		if err := os.MkdirAll(filepath.Dir(tokenPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tokenPath, []byte(tokenJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		outFile := filepath.Join(t.TempDir(), "env.txt")
		script := `printf 'HTTPS_PROXY=%s\nhttps_proxy=%s\nSSL_CERT_FILE=%s\nNO_PROXY=%s\nCA_EXISTS=%s\n' ` +
			`"$HTTPS_PROXY" "$https_proxy" "$SSL_CERT_FILE" "$NO_PROXY" "$(test -f "$SSL_CERT_FILE" && echo yes || echo no)" > ` + shellQuote(outFile)
		if err := runWithPaths(t.Context(), harness.Options{}, "", runPaths{
			stateDir: stateRoot, instructionsPath: instructions, skillsPath: skillsDir, onboardingPath: onboarding,
			authURL: "http://127.0.0.1:1/harness/agy-auth", command: "sh", commandArgs: []string{"-c", script},
			hookBinary: "pact-agent", heartbeatInterval: time.Hour,
		}); err != nil {
			t.Fatalf("runWithPaths failed: %v", err)
		}
		raw, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatal(err)
		}
		got := make(map[string]string)
		for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				got[k] = v
			}
		}
		return got
	}

	withDummy := dumpEnv(t, `{"auth_method":"consumer","token":{"access_token":"at","refresh_token":"pact-refresh-abc","expiry":"2099-01-01T00:00:00Z"}}`)
	if !strings.HasPrefix(withDummy["HTTPS_PROXY"], "http://127.0.0.1:") ||
		withDummy["https_proxy"] != withDummy["HTTPS_PROXY"] ||
		withDummy["CA_EXISTS"] != "yes" || withDummy["SSL_CERT_FILE"] == systemCAPath ||
		withDummy["NO_PROXY"] != "corp.internal,127.0.0.1,localhost,::1,host.docker.internal" {
		t.Fatalf("unexpected proxy child env: %+v", withDummy)
	}
	if _, err := os.Stat(filepath.Dir(withDummy["SSL_CERT_FILE"])); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("proxy caDir survived runWithPaths exit: %v", err)
	}

	withoutDummy := dumpEnv(t, `{"auth_method":"consumer","token":{"access_token":"at","expiry":"2099-01-01T00:00:00Z"}}`)
	if withoutDummy["HTTPS_PROXY"] != "" || withoutDummy["https_proxy"] != "http://stale-proxy:9999" ||
		withoutDummy["SSL_CERT_FILE"] != systemCAPath || withoutDummy["NO_PROXY"] != "corp.internal,127.0.0.1" {
		t.Fatalf("proxy modified env without dummy refresh_token: %+v", withoutDummy)
	}
}
