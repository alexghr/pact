package mcpoauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/oauth"
)

type oauthTestServer struct {
	server *httptest.Server

	mu                    sync.Mutex
	registeredClients     []map[string]any
	expectedChallenge     string
	expectedCode          string
	expectedClientID      string
	expectedClientSecret  string
	expectedResource      string
	nextAccessToken       string
	nextRefreshToken      string
	nextExpiresIn         int
	omitRefreshOnNext     bool
	tokenErrorStatus      int
	tokenErrorBody        string
	refreshCalls          int
	lastRefreshResource   string
	lastRefreshToken      string
	lastRefreshSecret     string
	lastRefreshAuthHeader string
	blockRefresh          chan struct{}
	refreshEntered        chan struct{}
}

func newOAuthTestServer(t *testing.T) *oauthTestServer {
	t.Helper()
	ts := &oauthTestServer{
		expectedCode:     "auth-code-secret-123",
		nextAccessToken:  "access-token-1",
		nextRefreshToken: "refresh-token-1",
		nextExpiresIn:    3600,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource"`, ts.server.URL))
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resource":              ts.server.URL + "/mcp",
			"authorization_servers": []string{ts.server.URL},
			"scopes_supported":      []string{"read", "write"},
		})
	})
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                         ts.server.URL,
			"authorization_endpoint":                         ts.server.URL + "/authorize",
			"token_endpoint":                                 ts.server.URL + "/token",
			"registration_endpoint":                          ts.server.URL + "/register",
			"response_types_supported":                       []string{"code"},
			"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":               []string{"S256"},
			"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_basic", "client_secret_post"},
			"scopes_supported":                               []string{"read", "write", "offline_access"},
			"authorization_response_iss_parameter_supported": true,
		})
	})
	mux.HandleFunc("POST /register", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		ts.mu.Lock()
		ts.registeredClients = append(ts.registeredClients, req)
		clientID := fmt.Sprintf("dcr-client-%d", len(ts.registeredClients))
		ts.expectedClientID = clientID
		ts.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"client_id":                  clientID,
			"client_name":                req["client_name"],
			"redirect_uris":              req["redirect_uris"],
			"grant_types":                req["grant_types"],
			"response_types":             req["response_types"],
			"token_endpoint_auth_method": req["token_endpoint_auth_method"],
		})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		ts.mu.Lock()
		errStatus := ts.tokenErrorStatus
		errBody := ts.tokenErrorBody
		ts.mu.Unlock()
		if errStatus != 0 {
			http.Error(w, errBody, errStatus)
			return
		}

		clientID, clientSecret, hasBasic := r.BasicAuth()
		if !hasBasic {
			clientID = r.PostForm.Get("client_id")
			clientSecret = r.PostForm.Get("client_secret")
		}

		grantType := r.PostForm.Get("grant_type")
		switch grantType {
		case "authorization_code":
			ts.mu.Lock()
			wantClient := ts.expectedClientID
			wantSecret := ts.expectedClientSecret
			wantCode := ts.expectedCode
			wantChallenge := ts.expectedChallenge
			wantResource := ts.expectedResource
			access := ts.nextAccessToken
			refresh := ts.nextRefreshToken
			expiresIn := ts.nextExpiresIn
			ts.mu.Unlock()

			if clientID != wantClient || clientSecret != wantSecret {
				http.Error(w, "client auth mismatch", http.StatusUnauthorized)
				return
			}
			if r.PostForm.Get("code") != wantCode {
				http.Error(w, "bad code", http.StatusBadRequest)
				return
			}
			verifier := r.PostForm.Get("code_verifier")
			sum := sha256.Sum256([]byte(verifier))
			gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
			if wantChallenge != "" && gotChallenge != wantChallenge {
				http.Error(w, "pkce mismatch", http.StatusBadRequest)
				return
			}
			if wantResource != "" && r.PostForm.Get("resource") != wantResource {
				http.Error(w, "resource mismatch", http.StatusBadRequest)
				return
			}

			resp := map[string]any{
				"access_token":  access,
				"token_type":    "Bearer",
				"expires_in":    expiresIn,
				"refresh_token": refresh,
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)

		case "refresh_token":
			ts.mu.Lock()
			entered := ts.refreshEntered
			block := ts.blockRefresh
			ts.mu.Unlock()

			if entered != nil {
				select {
				case entered <- struct{}{}:
				default:
				}
			}
			if block != nil {
				<-block
			}

			ts.mu.Lock()
			ts.refreshCalls++
			ts.lastRefreshResource = r.PostForm.Get("resource")
			ts.lastRefreshToken = r.PostForm.Get("refresh_token")
			ts.lastRefreshSecret = clientSecret
			ts.lastRefreshAuthHeader = r.Header.Get("Authorization")
			wantClient := ts.expectedClientID
			wantSecret := ts.expectedClientSecret
			access := ts.nextAccessToken
			refresh := ts.nextRefreshToken
			omitRefresh := ts.omitRefreshOnNext
			expiresIn := ts.nextExpiresIn
			ts.mu.Unlock()

			if clientID != wantClient || clientSecret != wantSecret {
				http.Error(w, "refresh client auth mismatch", http.StatusUnauthorized)
				return
			}
			resp := map[string]any{
				"access_token": access,
				"token_type":   "Bearer",
				"expires_in":   expiresIn,
			}
			if !omitRefresh && refresh != "" {
				resp["refresh_token"] = refresh
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)

		default:
			http.Error(w, "unsupported grant_type", http.StatusBadRequest)
		}
	})

	ts.server = httptest.NewServer(mux)
	t.Cleanup(ts.server.Close)
	ts.expectedResource = ts.server.URL + "/mcp"
	return ts
}

// driveLogin feeds one or more callback lines once Login prints the authorize URL.
func driveLogin(t *testing.T, ctx context.Context, client *Client, ts *oauthTestServer, buildLines func(authURL *url.URL) []string) (string, error) {
	t.Helper()
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inW.Close() }()

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	var outBuf bytes.Buffer
	outDone := make(chan struct{})
	urlReady := make(chan *url.URL, 1)
	go func() {
		defer close(outDone)
		buf := make([]byte, 4096)
		sentURL := false
		for {
			n, err := outR.Read(buf)
			if n > 0 {
				outBuf.Write(buf[:n])
				if !sentURL {
					for line := range strings.SplitSeq(outBuf.String(), "\n") {
						line = strings.TrimSpace(line)
						if strings.HasPrefix(line, ts.server.URL+"/authorize?") {
							if u, parseErr := url.Parse(line); parseErr == nil {
								sentURL = true
								urlReady <- u
								break
							}
						}
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()

	loginDone := make(chan error, 1)
	go func() {
		err := client.Login(ctx, inR, outW)
		_ = outW.Close()
		loginDone <- err
	}()

	select {
	case authURL := <-urlReady:
		ts.mu.Lock()
		ts.expectedChallenge = authURL.Query().Get("code_challenge")
		ts.mu.Unlock()
		for _, line := range buildLines(authURL) {
			if _, err := io.WriteString(inW, line+"\n"); err != nil {
				t.Fatalf("write callback line: %v", err)
			}
		}
		_ = inW.Close()
	case err := <-loginDone:
		<-outDone
		_ = outR.Close()
		return outBuf.String(), err
	case <-ctx.Done():
		t.Fatal("timed out waiting for authorize URL")
	}

	loginErr := <-loginDone
	<-outDone
	_ = outR.Close()
	return outBuf.String(), loginErr
}

func TestDCRLoginConcurrentRefreshRotationResourceAndBinding(t *testing.T) {
	ts := newOAuthTestServer(t)
	oauthDir := filepath.Join(t.TempDir(), "mcp-oauth")

	var clockMu sync.Mutex
	currentTime := time.Now().UTC().Truncate(time.Second)
	now := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return currentTime }
	advance := func(d time.Duration) { clockMu.Lock(); currentTime = currentTime.Add(d); clockMu.Unlock() }
	// golang.org/x/oauth2 computes Expiry from wall-clock time.Now() + expires_in,
	// so keep test expires_in aligned with the simulated clock.
	expiresInFromClock := func(ttl time.Duration) int {
		return max(int(time.Until(now().Add(ttl)).Seconds())+5, 60)
	}

	cfg := config.HostConfig{
		OAuthDir: oauthDir,
		MCP: map[string]config.MCPServer{
			"linear": {
				URL: ts.server.URL + "/mcp",
				OAuth: &config.MCPOAuth{
					CallbackPort: 8768,
					Scopes:       []string{"read"},
					ClientInfo:   config.MCPClientInfo{Name: "pact-test", Version: "1.2.3"},
				},
			},
		},
	}

	client, err := newClient(cfg, "linear", clientOptions{now: now, leeway: time.Minute, retryBackoff: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	if st := client.Status(); st.LoggedIn || !strings.Contains(st.Message, "no OAuth grant") {
		t.Fatalf("unexpected initial status: %+v", st)
	}

	// First paste an invalid URL with a secret code (must not be echoed), then the valid redirect URL.
	out, err := driveLogin(t, t.Context(), client, ts, func(authURL *url.URL) []string {
		q := authURL.Query()
		if q.Get("code_challenge_method") != "S256" {
			t.Errorf("missing S256 PKCE challenge: %s", authURL)
		}
		if q.Get("resource") != ts.server.URL+"/mcp" {
			t.Errorf("unexpected resource parameter: %q", q.Get("resource"))
		}
		if !strings.Contains(q.Get("scope"), "read") || !strings.Contains(q.Get("scope"), "offline_access") {
			t.Errorf("unexpected scopes: %q", q.Get("scope"))
		}
		redirect := q.Get("redirect_uri")
		bad := redirect + "?code=leaked-wrong-code&state=wrong-state"
		good := redirect + "?code=" + url.QueryEscape(ts.expectedCode) +
			"&state=" + url.QueryEscape(q.Get("state")) +
			"&iss=" + url.QueryEscape(ts.server.URL)
		return []string{bad, good}
	})
	if err != nil {
		t.Fatalf("Login() error = %v\noutput:\n%s", err, out)
	}
	if strings.Contains(out, "leaked-wrong-code") {
		t.Fatalf("Login output echoed pasted authorization code:\n%s", out)
	}

	// Check directory/file permissions and stable <name>.json filename.
	dirInfo, err := os.Stat(oauthDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("oauthDir mode = %v (err %v), want 0700", dirInfo.Mode().Perm(), err)
	}
	grantPath := filepath.Join(oauthDir, "linear.json")
	fileInfo, err := os.Stat(grantPath)
	if err != nil || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("grant file mode = %v (err %v), want 0600", fileInfo.Mode().Perm(), err)
	}

	// Fast path Authenticate without refreshing.
	req := httptest.NewRequest(http.MethodPost, ts.server.URL+"/mcp", nil)
	if err := client.Authenticate(req); err != nil {
		t.Fatalf("Authenticate() error = %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer access-token-1" {
		t.Fatalf("Authorization = %q, want Bearer access-token-1", got)
	}
	if st := client.Status(); !st.LoggedIn || !st.HasRefresh || strings.Contains(st.Message, "access-token-1") || strings.Contains(st.Message, "refresh-token-1") {
		t.Fatalf("unexpected logged-in status: %+v", st)
	}

	advance(59*time.Minute + 30*time.Second) // inside 1m leeway

	// Concurrent refresh rotation: 8 goroutines coalesce onto a single /token call,
	// preserving RFC 8707 resource and persisting rotated refresh token atomically.
	ts.mu.Lock()
	ts.nextAccessToken = "access-token-2"
	ts.nextRefreshToken = "refresh-token-2"
	ts.nextExpiresIn = expiresInFromClock(time.Hour)
	ts.refreshEntered = make(chan struct{}, 1)
	ts.blockRefresh = make(chan struct{})
	ts.mu.Unlock()

	const workers = 8
	var wg sync.WaitGroup
	errs := make([]error, workers)
	auths := make([]string, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodPost, ts.server.URL+"/mcp", nil)
			errs[idx] = client.Authenticate(r)
			auths[idx] = r.Header.Get("Authorization")
		}(i)
	}

	select {
	case <-ts.refreshEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for refresh call")
	}
	close(ts.blockRefresh)
	wg.Wait()

	for i := range workers {
		if errs[i] != nil || auths[i] != "Bearer access-token-2" {
			t.Fatalf("worker %d: err=%v auth=%q, want Bearer access-token-2", i, errs[i], auths[i])
		}
	}
	ts.mu.Lock()
	if ts.refreshCalls != 1 {
		t.Fatalf("refreshCalls = %d, want 1", ts.refreshCalls)
	}
	if ts.lastRefreshResource != ts.server.URL+"/mcp" {
		t.Fatalf("refresh resource = %q, want %q", ts.lastRefreshResource, ts.server.URL+"/mcp")
	}
	if ts.lastRefreshToken != "refresh-token-1" {
		t.Fatalf("refresh token sent = %q, want refresh-token-1", ts.lastRefreshToken)
	}
	ts.mu.Unlock()

	advance(2 * time.Hour)
	// Refresh when provider omits refresh_token: existing refresh-token-2 must be preserved.
	ts.mu.Lock()
	ts.nextAccessToken = "access-token-3"
	ts.nextRefreshToken = ""
	ts.nextExpiresIn = expiresInFromClock(time.Hour)
	ts.omitRefreshOnNext = true
	ts.blockRefresh = nil
	ts.refreshEntered = nil
	ts.mu.Unlock()

	req = httptest.NewRequest(http.MethodPost, ts.server.URL+"/mcp", nil)
	if err := client.Authenticate(req); err != nil {
		t.Fatalf("Authenticate() after omit-refresh error = %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer access-token-3" {
		t.Fatalf("Authorization = %q, want Bearer access-token-3", got)
	}

	advance(2 * time.Hour)
	// Next refresh proves refresh-token-2 was preserved across the previous response.
	ts.mu.Lock()
	ts.nextAccessToken = "access-token-4"
	ts.nextRefreshToken = "refresh-token-4"
	ts.nextExpiresIn = expiresInFromClock(time.Hour)
	ts.omitRefreshOnNext = false
	ts.mu.Unlock()

	req = httptest.NewRequest(http.MethodPost, ts.server.URL+"/mcp", nil)
	if err := client.Authenticate(req); err != nil {
		t.Fatalf("Authenticate() proving preserved refresh token error = %v", err)
	}
	ts.mu.Lock()
	if ts.lastRefreshToken != "refresh-token-2" {
		t.Fatalf("preserved refresh token sent = %q, want refresh-token-2", ts.lastRefreshToken)
	}
	ts.mu.Unlock()

	// Grant binding: changing callbackPort or clientInfo keeps the grant valid.
	cfgSameBinding := cfg
	cfgSameBinding.MCP = map[string]config.MCPServer{
		"linear": {
			URL: ts.server.URL + "/mcp",
			OAuth: &config.MCPOAuth{
				CallbackPort: 9999,
				Scopes:       []string{"read"},
				ClientInfo:   config.MCPClientInfo{Name: "other-name", Version: "9.9.9"},
			},
		},
	}
	clientSame, err := newClient(cfgSameBinding, "linear", clientOptions{now: now, leeway: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer clientSame.Close()
	req = httptest.NewRequest(http.MethodPost, ts.server.URL+"/mcp", nil)
	if err := clientSame.Authenticate(req); err != nil {
		t.Fatalf("non-binding config tweak invalidated grant: %v", err)
	}

	// Changing endpoint, clientId, or scopes must reject the grant.
	for _, tc := range []struct {
		name   string
		server config.MCPServer
	}{
		{
			name:   "changed endpoint",
			server: config.MCPServer{URL: ts.server.URL + "/mcp-v2", OAuth: &config.MCPOAuth{Scopes: []string{"read"}}},
		},
		{
			name:   "changed clientId",
			server: config.MCPServer{URL: ts.server.URL + "/mcp", OAuth: &config.MCPOAuth{ClientID: "prereg-id", Scopes: []string{"read"}}},
		},
		{
			name:   "changed scopes",
			server: config.MCPServer{URL: ts.server.URL + "/mcp", OAuth: &config.MCPOAuth{Scopes: []string{"read", "write"}}},
		},
		{
			name:   "omitted scopes",
			server: config.MCPServer{URL: ts.server.URL + "/mcp", OAuth: &config.MCPOAuth{}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mismatchCfg := config.HostConfig{
				OAuthDir: oauthDir,
				MCP:      map[string]config.MCPServer{"linear": tc.server},
			}
			c, err := newClient(mismatchCfg, "linear", clientOptions{now: now})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := c.Authenticate(httptest.NewRequest(http.MethodPost, tc.server.URL, nil)); !errors.Is(err, errGrantMismatch) {
				t.Fatalf("Authenticate() err = %v, want errGrantMismatch", err)
			}
		})
	}

	// Logout removes grant and immediately invalidates subsequent requests.
	if err := client.Logout(t.Context()); err != nil {
		t.Fatalf("Logout() error = %v", err)
	}
	if err := client.Authenticate(httptest.NewRequest(http.MethodPost, ts.server.URL+"/mcp", nil)); !errors.Is(err, errNoGrant) {
		t.Fatalf("Authenticate() after Logout err = %v, want errNoGrant", err)
	}
}

func TestPreregisteredClientSecretFileAndCloseDrain(t *testing.T) {
	ts := newOAuthTestServer(t)
	ts.mu.Lock()
	ts.expectedClientID = "pre-client-1"
	ts.expectedClientSecret = "secret-v1"
	ts.mu.Unlock()

	secretFile := filepath.Join(t.TempDir(), "client-secret")
	if err := os.WriteFile(secretFile, []byte("secret-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oauthDir := filepath.Join(t.TempDir(), "mcp-oauth")

	var clockMu sync.Mutex
	currentTime := time.Now().UTC().Truncate(time.Second)
	now := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return currentTime }
	advance := func(d time.Duration) { clockMu.Lock(); currentTime = currentTime.Add(d); clockMu.Unlock() }
	// golang.org/x/oauth2 computes Expiry from wall-clock time.Now() + expires_in,
	// so keep test expires_in aligned with the simulated clock.
	expiresInFromClock := func(ttl time.Duration) int {
		return max(int(time.Until(now().Add(ttl)).Seconds())+5, 60)
	}

	cfg := config.HostConfig{
		OAuthDir: oauthDir,
		MCP: map[string]config.MCPServer{
			"sentry": {
				URL: ts.server.URL + "/mcp",
				OAuth: &config.MCPOAuth{
					ClientID:         "pre-client-1",
					ClientSecretFile: secretFile,
				},
			},
		},
	}

	client, err := newClient(cfg, "sentry", clientOptions{now: now, leeway: time.Minute, retryBackoff: -1})
	if err != nil {
		t.Fatal(err)
	}

	_, err = driveLogin(t, t.Context(), client, ts, func(authURL *url.URL) []string {
		q := authURL.Query()
		return []string{
			q.Get("redirect_uri") + "?code=" + url.QueryEscape(ts.expectedCode) +
				"&state=" + url.QueryEscape(q.Get("state")) +
				"&iss=" + url.QueryEscape(ts.server.URL),
		}
	})
	if err != nil {
		t.Fatalf("pre-registered Login() error = %v", err)
	}

	// DCR must not be invoked for pre-registered clients, and file-backed secret must not be copied into grant JSON.
	ts.mu.Lock()
	if len(ts.registeredClients) != 0 {
		t.Fatalf("DCR called %d times for pre-registered client", len(ts.registeredClients))
	}
	ts.mu.Unlock()
	rawGrant, err := os.ReadFile(filepath.Join(oauthDir, "sentry.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawGrant), "secret-v1") {
		t.Fatalf("grant JSON stored file-backed client secret: %s", rawGrant)
	}

	// Rotate clientSecretFile and verify refresh picks up the rotated secret and Close drains in-flight refresh.
	if err := os.WriteFile(secretFile, []byte("secret-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	advance(2 * time.Hour)
	ts.mu.Lock()
	ts.expectedClientSecret = "secret-v2"
	ts.nextAccessToken = "access-v2"
	ts.nextRefreshToken = "refresh-v2"
	ts.nextExpiresIn = expiresInFromClock(time.Hour)
	ts.refreshEntered = make(chan struct{}, 1)
	ts.blockRefresh = make(chan struct{})
	ts.mu.Unlock()

	reqCtx, cancelReq := context.WithCancel(t.Context())
	authErrCh := make(chan error, 1)
	go func() {
		authErrCh <- client.Authenticate(httptest.NewRequest(http.MethodPost, ts.server.URL+"/mcp", nil).WithContext(reqCtx))
	}()

	select {
	case <-ts.refreshEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for refresh to start")
	}

	// Cancel caller and begin Close while refresh is still in flight; Close must wait until persistence finishes.
	cancelReq()
	if err := <-authErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller err = %v, want context.Canceled", err)
	}
	var closed atomic.Bool
	closeDone := make(chan struct{})
	go func() {
		client.Close()
		closed.Store(true)
		close(closeDone)
	}()

	// New requests after Close starts must fail immediately with oauth.ErrClosed.
	deadline := time.Now().Add(2 * time.Second)
	for !client.refresher.Closed() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err := client.Authenticate(httptest.NewRequest(http.MethodPost, ts.server.URL+"/mcp", nil)); !errors.Is(err, oauth.ErrClosed) {
		t.Fatalf("Authenticate after Close err = %v, want oauth.ErrClosed", err)
	}
	if closed.Load() {
		t.Fatal("Close returned while refresh was still in flight")
	}

	close(ts.blockRefresh)
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not finish after refresh unblocked")
	}

	// Verify rotated token was persisted even though the caller canceled.
	data, err := os.ReadFile(filepath.Join(oauthDir, "sentry.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "access-v2") || !strings.Contains(string(data), "refresh-v2") {
		t.Fatalf("in-flight refresh did not finish persisting: %s", data)
	}
	ts.mu.Lock()
	if ts.lastRefreshSecret != "secret-v2" {
		t.Fatalf("refresh used secret %q, want secret-v2", ts.lastRefreshSecret)
	}
	ts.mu.Unlock()
}

func TestSecurityValidationSymlinksRedirectsAndRedaction(t *testing.T) {
	oauthDir := filepath.Join(t.TempDir(), "mcp-oauth")

	// Config validation errors.
	for _, tc := range []struct {
		name    string
		srvName string
		server  config.MCPServer
		wantErr string
	}{
		{
			name:    "non-loopback http rejected",
			srvName: "remote",
			server:  config.MCPServer{URL: "http://mcp.example.com/mcp", OAuth: &config.MCPOAuth{}},
			wantErr: "HTTPS",
		},
		{
			name:    "mutually exclusive client secrets",
			srvName: "remote",
			server:  config.MCPServer{URL: "https://mcp.example.com/mcp", OAuth: &config.MCPOAuth{ClientID: "id", ClientSecret: "a", ClientSecretFile: "/tmp/b"}},
			wantErr: "mutually exclusive",
		},
		{
			name:    "clientSecretFile without clientId",
			srvName: "remote",
			server:  config.MCPServer{URL: "https://mcp.example.com/mcp", OAuth: &config.MCPOAuth{ClientSecretFile: "/tmp/b"}},
			wantErr: "require oauth.clientId",
		},
		{
			name:    "path traversal name rejected",
			srvName: "../escape",
			server:  config.MCPServer{URL: "https://mcp.example.com/mcp", OAuth: &config.MCPOAuth{}},
			wantErr: "invalid mcp server name",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(config.HostConfig{
				OAuthDir: oauthDir,
				MCP:      map[string]config.MCPServer{tc.srvName: tc.server},
			}, tc.srvName)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("New() err = %v, want %q", err, tc.wantErr)
			}
		})
	}

	// Redirect on MCP endpoint is not followed during discovery.
	t.Run("redirects rejected", func(t *testing.T) {
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://evil.example/mcp", http.StatusFound)
		}))
		defer redir.Close()

		c, err := New(config.HostConfig{
			OAuthDir: oauthDir,
			MCP:      map[string]config.MCPServer{"redir": {URL: redir.URL + "/mcp", OAuth: &config.MCPOAuth{}}},
		}, "redir")
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		inR, inW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = inW.Close() }()
		var out bytes.Buffer
		err = c.Login(t.Context(), inR, &out)
		if err == nil || !strings.Contains(err.Error(), "HTTP 302") {
			t.Fatalf("redirect Login() err = %v, want HTTP 302", err)
		}
	})

	// Symlinked grant file and symlinked lock file are rejected.
	t.Run("symlinks rejected", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "mcp-oauth")
		c, err := New(config.HostConfig{
			OAuthDir: dir,
			MCP:      map[string]config.MCPServer{"sym": {URL: "http://127.0.0.1:9999/mcp", OAuth: &config.MCPOAuth{}}},
		}, "sym")
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		realFile := filepath.Join(t.TempDir(), "real.json")
		if err := os.WriteFile(realFile, []byte(`{"endpoint":"http://127.0.0.1:9999/mcp","clientId":"id","tokenUrl":"http://127.0.0.1:9999/token","token":{"access_token":"tok"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realFile, filepath.Join(dir, "sym.json")); err != nil {
			t.Fatal(err)
		}
		if err := c.Authenticate(httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9999/mcp", nil)); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("symlink grant Authenticate err = %v, want symlink rejection", err)
		}
		if err := c.Logout(t.Context()); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("symlink grant Logout err = %v, want symlink rejection", err)
		}
		_ = os.Remove(filepath.Join(dir, "sym.json"))
		_ = os.Remove(filepath.Join(dir, "sym.json.lock"))

		lockTarget := filepath.Join(t.TempDir(), "real.lock")
		if err := os.WriteFile(lockTarget, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(lockTarget, filepath.Join(dir, "sym.json.lock")); err != nil {
			t.Fatal(err)
		}
		if err := c.Logout(t.Context()); err == nil {
			t.Fatal("symlink lock file was accepted")
		}
	})

	// Error redaction during both Login token exchange and refresh.
	t.Run("errors redact provider bodies and secrets", func(t *testing.T) {
		ts := newOAuthTestServer(t)
		ts.mu.Lock()
		ts.tokenErrorStatus = http.StatusBadRequest
		ts.tokenErrorBody = `{"error":"invalid_grant","error_description":"SUPER_SECRET_TOKEN_BODY"}`
		ts.mu.Unlock()

		dir := filepath.Join(t.TempDir(), "mcp-oauth")
		c, err := newClient(config.HostConfig{
			OAuthDir: dir,
			MCP:      map[string]config.MCPServer{"redacted": {URL: ts.server.URL + "/mcp", OAuth: &config.MCPOAuth{}}},
		}, "redacted", clientOptions{retryBackoff: -1})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		out, err := driveLogin(t, t.Context(), c, ts, func(authURL *url.URL) []string {
			q := authURL.Query()
			return []string{
				q.Get("redirect_uri") + "?code=" + url.QueryEscape(ts.expectedCode) +
					"&state=" + url.QueryEscape(q.Get("state")) +
					"&iss=" + url.QueryEscape(ts.server.URL),
			}
		})
		if err == nil {
			t.Fatal("expected Login error on HTTP 400 token response")
		}
		if strings.Contains(err.Error(), "SUPER_SECRET_TOKEN_BODY") || strings.Contains(err.Error(), ts.expectedCode) || strings.Contains(out, ts.expectedCode) {
			t.Fatalf("Login leaked secret material: err=%v out=%s", err, out)
		}

		// Also verify consent denied and refresh error redaction.
		_, denyErr := driveLogin(t, t.Context(), c, ts, func(authURL *url.URL) []string {
			q := authURL.Query()
			return []string{
				q.Get("redirect_uri") + "?error=access_denied&state=" + url.QueryEscape(q.Get("state")),
			}
		})
		if denyErr == nil || !strings.Contains(denyErr.Error(), "consent was denied") {
			t.Fatalf("consent denied err = %v, want consent denied", denyErr)
		}

		// Seed an expired grant and trigger refresh failure.
		seed := fmt.Sprintf(`{"endpoint":%q,"boundScopes":null,"clientId":"dcr-1","tokenUrl":%q,"resource":%q,"token":{"access_token":"old","refresh_token":"SECRET_REFRESH","expiry":"2020-01-01T00:00:00Z"}}`,
			ts.server.URL+"/mcp", ts.server.URL+"/token", ts.server.URL+"/mcp")
		if err := os.WriteFile(filepath.Join(dir, "redacted.json"), []byte(seed), 0o600); err != nil {
			t.Fatal(err)
		}
		refreshErr := c.Authenticate(httptest.NewRequest(http.MethodPost, ts.server.URL+"/mcp", nil))
		if refreshErr == nil {
			t.Fatal("expected refresh error")
		}
		if strings.Contains(refreshErr.Error(), "SUPER_SECRET_TOKEN_BODY") || strings.Contains(refreshErr.Error(), "SECRET_REFRESH") {
			t.Fatalf("refresh leaked secret material: %v", refreshErr)
		}
	})
}
