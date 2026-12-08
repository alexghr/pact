// Package mcpoauth signs in to remote MCP servers and keeps OAuth grants on the host.
package mcpoauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/oauth"
	"github.com/alexghr/pact/internal/version"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

const (
	defaultCallbackPort   = 8766
	defaultHTTPTimeout    = 30 * time.Second
	defaultLoginTimeout   = 5 * time.Minute
	defaultRefreshLeeway  = 1 * time.Minute
	defaultRefreshBackoff = 15 * time.Second
	defaultRefreshTimeout = 30 * time.Second
)

var (
	errNoGrant       = errors.New("no OAuth grant; run pact mcp login for this server")
	errGrantMismatch = errors.New("OAuth grant does not match server configuration; run pact mcp login for this server")
)

// GrantStatus describes the current host-side OAuth grant for a server without
// exposing any secret material.
type GrantStatus struct {
	LoggedIn   bool
	ExpiresAt  time.Time
	HasRefresh bool
	Message    string
}

// Client manages host-side OAuth login, logout, status, and request
// authentication for one configured MCP server.
type Client struct {
	name      string
	path      string
	lockPath  string
	endpoint  string
	settings  config.MCPOAuth
	http      *http.Client
	refresher *oauth.Refresher
	now       func() time.Time
	leeway    time.Duration
}

type clientOptions struct {
	httpClient   *http.Client
	now          func() time.Time
	leeway       time.Duration
	retryBackoff time.Duration
}

type grant struct {
	Endpoint      string           `json:"endpoint"`
	BoundClientID string           `json:"boundClientId,omitempty"`
	BoundScopes   []string         `json:"boundScopes"`
	ClientID      string           `json:"clientId"`
	ClientSecret  string           `json:"clientSecret,omitempty"`
	TokenURL      string           `json:"tokenUrl"`
	Resource      string           `json:"resource,omitempty"`
	AuthStyle     oauth2.AuthStyle `json:"authStyle"`
	Token         *oauth2.Token    `json:"token"`
}

// New constructs a host OAuth client for mcp.<name> using cfg.OAuthDir.
func New(cfg config.HostConfig, name string) (*Client, error) {
	return newClient(cfg, name, clientOptions{})
}

func newClient(cfg config.HostConfig, name string, opts clientOptions) (*Client, error) {
	if err := config.ValidateMCPName(name); err != nil {
		return nil, err
	}
	server, ok := cfg.MCP[name]
	if !ok || server.OAuth == nil {
		return nil, errors.New("oauth is not configured")
	}
	if cfg.OAuthDir == "" {
		return nil, errors.New("oauthDir is required")
	}

	endpoint := server.URL
	if !isAllowedOAuthURLString(endpoint) {
		return nil, errors.New("OAuth requires an HTTPS endpoint (HTTP is allowed on loopback)")
	}

	settings := *server.OAuth
	if settings.CallbackPort < 0 || settings.CallbackPort > 65535 {
		return nil, errors.New("oauth.callbackPort must be between 0 and 65535")
	}
	if settings.ClientSecret != "" && settings.ClientSecretFile != "" {
		return nil, errors.New("oauth.clientSecret and oauth.clientSecretFile are mutually exclusive")
	}
	if (settings.ClientSecret != "" || settings.ClientSecretFile != "") && settings.ClientID == "" {
		return nil, errors.New("oauth.clientSecret and oauth.clientSecretFile require oauth.clientId")
	}
	if settings.CallbackPort == 0 {
		settings.CallbackPort = defaultCallbackPort
	}
	if settings.ClientInfo.Name == "" {
		settings.ClientInfo.Name = "pact"
	}
	if settings.ClientInfo.Version == "" {
		settings.ClientInfo.Version = version.Version
		if settings.ClientInfo.Version == "" {
			settings.ClientInfo.Version = "1"
		}
	}

	if err := os.MkdirAll(cfg.OAuthDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(cfg.OAuthDir, 0o700); err != nil {
		return nil, err
	}
	// Pin storage to its resolved host directory so a symlink swap cannot
	// redirect subsequent grant reads or writes.
	dir, err := filepath.EvalSymlinks(cfg.OAuthDir)
	if err != nil {
		return nil, err
	}

	baseHTTP := opts.httpClient
	if baseHTTP == nil {
		baseHTTP = oauth.NewHTTPClient(oauth.HTTPClientOptions{Timeout: defaultHTTPTimeout})
	}
	httpClient := *baseHTTP
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	httpClient.Transport = httpsOnlyTransport{base: baseHTTP.Transport}

	now := opts.now
	if now == nil {
		now = time.Now
	}
	leeway := opts.leeway
	if leeway <= 0 {
		leeway = defaultRefreshLeeway
	}
	retryBackoff := opts.retryBackoff
	if retryBackoff == 0 {
		retryBackoff = defaultRefreshBackoff
	} else if retryBackoff < 0 {
		retryBackoff = 0
	}

	grantPath := filepath.Join(dir, name+".json")
	c := &Client{
		name:     name,
		path:     grantPath,
		lockPath: grantPath + ".lock",
		endpoint: endpoint,
		settings: settings,
		http:     &httpClient,
		now:      now,
		leeway:   leeway,
	}
	c.refresher = oauth.NewRefresher(oauth.RefresherConfig{
		LockPath:     c.lockPath,
		Load:         c.loadToken,
		Refresh:      c.refreshToken,
		Leeway:       leeway,
		RetryBackoff: retryBackoff,
		Timeout:      defaultRefreshTimeout,
		Now:          now,
	})
	return c, nil
}

// Login runs interactive OAuth discovery, registration/pre-registration, PKCE,
// and authorization code exchange using a copy-paste redirect URL flow.
// It takes ownership of input and closes it on return.
func (c *Client) Login(ctx context.Context, input *os.File, output io.Writer) error {
	defer func() { _ = input.Close() }()

	ctx, cancel := context.WithTimeout(ctx, defaultLoginTimeout)
	defer cancel()

	var clientSecret string
	if c.settings.ClientID != "" {
		var err error
		clientSecret, err = c.resolveClientSecret()
		if err != nil {
			return err
		}
	}

	// Redirect destination only (no local listener) so login works identically
	// locally and over SSH / headless daemon hosts.
	redirect := fmt.Sprintf("http://127.0.0.1:%d/callback", c.settings.CallbackPort)

	var credentials *grant
	var resource string
	handlerCfg := &auth.AuthorizationCodeHandlerConfig{
		RedirectURL:         redirect,
		RequestRefreshToken: true,
		Client:              c.http,
		AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			u, err := url.Parse(args.URL)
			if err != nil || !isAllowedOAuthURL(u) {
				return nil, callbackError{"authorization URL must use HTTPS (HTTP is allowed on loopback)"}
			}
			resource = u.Query().Get("resource")
			return readCallback(ctx, input, args.URL, output)
		},
		NewTokenSource: func(_ context.Context, cfg *oauth2.Config, token *oauth2.Token) (oauth2.TokenSource, error) {
			storedSecret := ""
			if c.settings.ClientID == "" {
				storedSecret = cfg.ClientSecret
			}
			authStyle := cfg.Endpoint.AuthStyle
			if cfg.ClientSecret == "" {
				// Public clients identify themselves in the form body.
				authStyle = oauth2.AuthStyleInParams
			}
			credentials = &grant{
				Endpoint:      c.endpoint,
				BoundClientID: c.settings.ClientID,
				BoundScopes:   slices.Clone(c.settings.Scopes),
				ClientID:      cfg.ClientID,
				ClientSecret:  storedSecret,
				TokenURL:      cfg.Endpoint.TokenURL,
				Resource:      resource,
				AuthStyle:     authStyle,
				Token:         token,
			}
			return oauth2.StaticTokenSource(token), nil
		},
	}
	if c.settings.Scopes != nil {
		handlerCfg.ScopeFilter = func([]string) []string { return slices.Clone(c.settings.Scopes) }
	}
	if c.settings.ClientID != "" {
		handlerCfg.PreregisteredClient = &oauthex.ClientCredentials{ClientID: c.settings.ClientID}
		if clientSecret != "" {
			handlerCfg.PreregisteredClient.ClientSecretAuth = &oauthex.ClientSecretAuth{ClientSecret: clientSecret}
		}
	} else {
		handlerCfg.DynamicClientRegistrationConfig = &auth.DynamicClientRegistrationConfig{
			Metadata: &oauthex.ClientRegistrationMetadata{
				ClientName:              c.settings.ClientInfo.Name,
				RedirectURIs:            []string{redirect},
				TokenEndpointAuthMethod: "none",
				GrantTypes:              []string{"authorization_code", "refresh_token"},
				ResponseTypes:           []string{"code"},
			},
		}
	}

	handler, err := auth.NewAuthorizationCodeHandler(handlerCfg)
	if err != nil {
		return err
	}

	// Probe with initialize: some MCP servers authenticate POST but do not implement GET.
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    struct{}{},
			"clientInfo": map[string]string{
				"name":    c.settings.ClientInfo.Name,
				"version": c.settings.ClientInfo.Version,
			},
		},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("cannot contact MCP endpoint for OAuth discovery")
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusUnauthorized {
		return fmt.Errorf("MCP endpoint returned HTTP %d; expected an OAuth 401 challenge", resp.StatusCode)
	}

	if err := handler.Authorize(ctx, req, resp); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isCallbackError(err) {
			return err
		}
		// OAuth errors can contain token endpoint response bodies or client secrets.
		return errors.New("OAuth authorization failed; check provider registration, scopes, and consent, then retry")
	}
	if credentials == nil || !tokenUsableAt(credentials.Token, c.now(), 0) || !isAllowedOAuthURLString(credentials.TokenURL) {
		return errors.New("OAuth did not return a usable access token")
	}

	unlock, err := oauth.LockFile(ctx, c.lockPath)
	if err != nil {
		return err
	}
	defer func() { _ = unlock() }()
	return c.save(credentials)
}

// Authenticate applies a valid bearer token to r. Valid grants are read
// directly from atomic grant files without taking an exclusive lock; expiring
// or expired tokens coalesce in-process and serialize cross-process via
// internal/oauth.Refresher.
func (c *Client) Authenticate(r *http.Request) error {
	if c.refresher.Closed() {
		return oauth.ErrClosed
	}

	g, err := c.readGrant()
	if err != nil {
		return err
	}

	now := c.now()
	if tokenUsableAt(g.Token, now, c.leeway) {
		g.Token.SetAuthHeader(r)
		return nil
	}
	if g.Token.RefreshToken == "" {
		if g.Token.Expiry.After(now) {
			g.Token.SetAuthHeader(r)
			return nil
		}
		return errors.New("OAuth token expired; run pact mcp login for this server")
	}

	tok, err := c.refresher.Token(r.Context())
	if err != nil {
		return err
	}
	tok.SetAuthHeader(r)
	return nil
}

// Logout removes the local grant under lock. It does not revoke the grant at
// the upstream provider.
func (c *Client) Logout(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout)
	defer cancel()

	unlock, err := oauth.LockFile(ctx, c.lockPath)
	if err != nil {
		return err
	}
	defer func() { _ = unlock() }()

	if info, err := os.Lstat(c.path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("refusing to remove symlink OAuth grant")
	}
	if err := os.Remove(c.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Status reports the local grant state for this server without reading secrets
// into the returned summary.
func (c *Client) Status() GrantStatus {
	g, err := c.readGrant()
	if err != nil {
		return GrantStatus{Message: err.Error()}
	}
	now := c.now()
	hasRefresh := g.Token.RefreshToken != ""
	if !g.Token.Expiry.IsZero() && !g.Token.Expiry.After(now) {
		if hasRefresh {
			return GrantStatus{
				LoggedIn:   true,
				ExpiresAt:  g.Token.Expiry,
				HasRefresh: true,
				Message:    fmt.Sprintf("access token expired at %s (refresh token available)", g.Token.Expiry.UTC().Format(time.RFC3339)),
			}
		}
		return GrantStatus{
			ExpiresAt: g.Token.Expiry,
			Message:   fmt.Sprintf("expired at %s; run pact mcp login %s", g.Token.Expiry.UTC().Format(time.RFC3339), c.name),
		}
	}
	if g.Token.Expiry.IsZero() {
		return GrantStatus{
			LoggedIn:   true,
			HasRefresh: hasRefresh,
			Message:    "signed in (no expiry)",
		}
	}
	msg := fmt.Sprintf("signed in (expires %s", g.Token.Expiry.UTC().Format(time.RFC3339))
	if hasRefresh {
		msg += ", refresh token available)"
	} else {
		msg += ")"
	}
	return GrantStatus{
		LoggedIn:   true,
		ExpiresAt:  g.Token.Expiry,
		HasRefresh: hasRefresh,
		Message:    msg,
	}
}

// Close rejects new refresh calls immediately and waits for any active refresh
// to finish persisting.
func (c *Client) Close() { c.refresher.Close() }

func (c *Client) loadToken(context.Context) (*oauth2.Token, error) {
	g, err := c.readGrant()
	if err != nil {
		return nil, err
	}
	return g.Token, nil
}

func (c *Client) refreshToken(ctx context.Context, _ *oauth2.Token) (*oauth2.Token, error) {
	g, err := c.readGrant()
	if err != nil {
		return nil, err
	}
	if g.Token.RefreshToken == "" {
		return nil, errors.New("OAuth token expired; run pact mcp login for this server")
	}

	clientSecret := g.ClientSecret
	if c.settings.ClientID != "" {
		clientSecret, err = c.resolveClientSecret()
		if err != nil {
			return nil, err
		}
	}

	cfg := oauth2.Config{
		ClientID:     g.ClientID,
		ClientSecret: clientSecret,
		Endpoint: oauth2.Endpoint{
			TokenURL:  g.TokenURL,
			AuthStyle: g.AuthStyle,
		},
	}

	refreshHTTP := *c.http
	if g.Resource != "" {
		refreshHTTP.Transport = resourceTransport{base: c.http.Transport, resource: g.Resource}
	}

	tok, err := oauth.Refresh(ctx, &refreshHTTP, cfg, g.Token.RefreshToken)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return nil, ctx.Err()
		}
		return nil, errors.New("OAuth refresh failed; run pact mcp login for this server")
	}
	if tok.RefreshToken == "" {
		// Preserve existing refresh token when the provider omits rotation.
		tok.RefreshToken = g.Token.RefreshToken
	}

	g.Token = tok
	if err := c.save(g); err != nil {
		return nil, err
	}
	return tok, nil
}

func (c *Client) readGrant() (*grant, error) {
	file, err := os.OpenFile(c.path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errNoGrant
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, errors.New("refusing to follow symlink OAuth grant")
		}
		return nil, errors.New("cannot read OAuth grant")
	}
	defer func() { _ = file.Close() }()

	var g grant
	if err := json.NewDecoder(file).Decode(&g); err != nil {
		return nil, errors.New("invalid OAuth grant; run pact mcp login for this server")
	}
	if g.Token == nil || g.Token.AccessToken == "" || g.ClientID == "" || !isAllowedOAuthURLString(g.TokenURL) {
		return nil, errors.New("invalid OAuth grant; run pact mcp login for this server")
	}
	if !c.matchesConfig(&g) {
		return nil, errGrantMismatch
	}
	return &g, nil
}

func (c *Client) matchesConfig(g *grant) bool {
	if g.Endpoint != c.endpoint {
		return false
	}
	if g.BoundClientID != c.settings.ClientID {
		return false
	}
	if c.settings.ClientID != "" && g.ClientID != c.settings.ClientID {
		return false
	}
	if (g.BoundScopes == nil) != (c.settings.Scopes == nil) {
		return false
	}
	return slices.Equal(g.BoundScopes, c.settings.Scopes)
}

func (c *Client) save(g *grant) error {
	if info, err := os.Lstat(c.path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("refusing to overwrite symlink OAuth grant")
	}
	file, err := os.CreateTemp(filepath.Dir(c.path), ".oauth-*")
	if err != nil {
		return err
	}
	tmpPath := file.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	encodeErr := json.NewEncoder(file).Encode(g)
	if err := errors.Join(encodeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(tmpPath, c.path)
}

func (c *Client) resolveClientSecret() (string, error) {
	if c.settings.ClientSecret != "" {
		secret := strings.TrimSpace(c.settings.ClientSecret)
		if secret == "" || strings.ContainsAny(secret, "\r\n") {
			return "", errors.New("oauth.clientSecret must be nonempty and contain no line breaks")
		}
		return secret, nil
	}
	if c.settings.ClientSecretFile == "" {
		return "", nil
	}
	data, err := os.ReadFile(c.settings.ClientSecretFile)
	if err != nil {
		return "", errors.New("cannot read oauth.clientSecretFile")
	}
	secret := strings.TrimSpace(string(data))
	if secret == "" || strings.ContainsAny(secret, "\r\n") {
		return "", errors.New("oauth.clientSecretFile must be nonempty and contain no line breaks")
	}
	return secret, nil
}

func tokenUsableAt(tok *oauth2.Token, now time.Time, leeway time.Duration) bool {
	if tok == nil || tok.AccessToken == "" {
		return false
	}
	if tok.Expiry.IsZero() {
		return true
	}
	return oauth.TokenValidAt(tok, now, leeway)
}

func isAllowedOAuthURLString(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return isAllowedOAuthURL(u)
}

func isAllowedOAuthURL(u *url.URL) bool {
	if u == nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type httpsOnlyTransport struct {
	base http.RoundTripper
}

func (t httpsOnlyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !isAllowedOAuthURL(r.URL) {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, errors.New("OAuth requests require HTTPS (HTTP is allowed on loopback)")
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r)
}

// resourceTransport preserves the RFC 8707 resource parameter when golang.org/x/oauth2
// refreshes an access token (TokenSource does not support extra form parameters).
type resourceTransport struct {
	base     http.RoundTripper
	resource string
}

func (t resourceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	if t.resource == "" || r.Body == nil {
		return base.RoundTrip(r)
	}
	bodyBytes, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	values, err := url.ParseQuery(string(bodyBytes))
	if err != nil {
		return nil, err
	}
	values.Set("resource", t.resource)
	encoded := values.Encode()
	clone := r.Clone(r.Context())
	clone.Body = io.NopCloser(strings.NewReader(encoded))
	clone.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(encoded)), nil
	}
	clone.ContentLength = int64(len(encoded))
	return base.RoundTrip(clone)
}
