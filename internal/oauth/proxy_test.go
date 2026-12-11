package oauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
	var hostRefreshCalls atomic.Int32
	var hostClosed atomic.Bool
	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hostClosed.Load() {
			http.Error(w, "closed", http.StatusServiceUnavailable)
			return
		}
		hostRefreshCalls.Add(1)
		WriteTokenResponse(w, TokenResponse{AccessToken: "renewed-at", TokenType: "Bearer", ExpiresIn: 3600})
	}))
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
	clientToBridge := NewHTTPClient(HTTPClientOptions{Timeout: time.Second, DisableProxy: true})
	proxy, err := newProxy(ProxyOptions{
		Host: "oauth2.googleapis.com", Path: "/token",
		Match: func(_ string, body []byte) bool {
			form, err := url.ParseQuery(string(body))
			return err == nil && form.Get("grant_type") == "refresh_token" && form.Get("refresh_token") == dummyRefresh
		},
		Renew: func(ctx context.Context) (TokenResponse, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, bridgeSrv.URL, nil)
			if err != nil {
				return TokenResponse{}, err
			}
			resp, err := clientToBridge.Do(req)
			if err != nil {
				return TokenResponse{}, err
			}
			defer resp.Body.Close()
			var out TokenResponse
			err = json.NewDecoder(resp.Body).Decode(&out)
			return out, err
		},
	}, nil, upstreamOAuth.URL, upstreamCertPEM)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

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
	var tok TokenResponse
	if resp.StatusCode != http.StatusOK || strings.Contains(string(body), "refresh_token") ||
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
	hostClosed.Store(true)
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
	proxy, err := newProxy(ProxyOptions{
		Host: "oauth2.googleapis.com", Path: "/token",
		Match: func(string, []byte) bool { return false },
		Renew: func(context.Context) (TokenResponse, error) { return TokenResponse{}, nil },
	}, nil, otherTLS.URL, unrelatedCA)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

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
