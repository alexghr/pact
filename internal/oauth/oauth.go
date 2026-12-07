// Package oauth provides shared OAuth2 helpers, safe HTTP client setup,
// POSIX file locking, and serialized token refresh coordination built on
// golang.org/x/oauth2 for Pact's host auth bridges.
package oauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

const defaultRefreshTimeout = 60 * time.Second

// ErrClosed is returned when Token is called after Close.
var ErrClosed = errors.New("oauth refresher closed")

// ErrBackoff is returned when a refresh is suppressed during failure backoff.
var ErrBackoff = errors.New("oauth refresh in backoff")

// TokenResponse is an RFC 6749 §5.1 access-token response payload. It never
// carries a refresh token.
type TokenResponse struct {
	AccessToken string    `json:"access_token"`
	TokenType   string    `json:"token_type"`
	ExpiresIn   int64     `json:"expires_in"`
	Expiry      time.Time `json:"expiry,omitzero"`
}

// ErrorResponse is an RFC 6749 §5.2 OAuth2 error payload.
type ErrorResponse struct {
	Error       string `json:"error"`
	Description string `json:"error_description,omitempty"`
}

// TokenValidAt reports whether tok has a non-empty access token clearing now+leeway.
func TokenValidAt(tok *oauth2.Token, now time.Time, leeway time.Duration) bool {
	return tok != nil && tok.AccessToken != "" && tok.Expiry.After(now.Add(leeway))
}

// NewTokenResponse converts tok into an allowlisted access-token wire payload
// with host-relative expires_in seconds (omitting refresh_token).
func NewTokenResponse(tok *oauth2.Token, now time.Time) TokenResponse {
	return TokenResponse{
		AccessToken: tok.AccessToken,
		TokenType:   tok.Type(),
		ExpiresIn:   max(int64(math.Ceil(tok.Expiry.Sub(now).Seconds())), 1),
		Expiry:      tok.Expiry,
	}
}

// WriteTokenResponse writes an RFC 6749 §5.1 JSON access-token response.
func WriteTokenResponse(w http.ResponseWriter, resp TokenResponse) {
	body, err := json.Marshal(resp)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "server_error", "failed to encode token response")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// WriteError writes an RFC 6749 §5.2 JSON error response.
func WriteError(w http.ResponseWriter, status int, code, description string) {
	body, err := json.Marshal(ErrorResponse{Error: code, Description: description})
	if err != nil {
		http.Error(w, code, status)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// HTTPClientOptions configures a safe OAuth HTTP client.
type HTTPClientOptions struct {
	Timeout           time.Duration
	RootCAs           *x509.CertPool
	DisableProxy      bool
	DisableKeepAlives bool
}

// NewHTTPClient builds a no-redirect TLS 1.2+ HTTP client preserving
// DefaultTransport timeouts.
func NewHTTPClient(opts HTTPClientOptions) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if opts.DisableProxy {
		tr.Proxy = nil
	}
	if opts.DisableKeepAlives {
		tr.DisableKeepAlives = true
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: opts.RootCAs}
	if tr.TLSClientConfig != nil {
		tlsCfg = tr.TLSClientConfig.Clone()
		tlsCfg.MinVersion = tls.VersionTLS12
		if opts.RootCAs != nil {
			tlsCfg.RootCAs = opts.RootCAs
		}
	}
	tr.TLSClientConfig = tlsCfg
	return &http.Client{
		Timeout:       opts.Timeout,
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// StatusError reports a non-2xx HTTP status from a token endpoint without
// echoing response bodies or URLs.
type StatusError struct{ StatusCode int }

func (e *StatusError) Error() string {
	return fmt.Sprintf("oauth token endpoint returned HTTP %d", e.StatusCode)
}

// Refresh exchanges refreshToken against cfg.Endpoint.TokenURL via
// golang.org/x/oauth2, returning redacted errors without bodies, secrets, or URLs.
func Refresh(ctx context.Context, httpClient *http.Client, cfg oauth2.Config, refreshToken string) (*oauth2.Token, error) {
	if cfg.Endpoint.TokenURL == "" || refreshToken == "" {
		return nil, errors.New("oauth refresh requires token URL and refresh token")
	}
	if cfg.Endpoint.AuthStyle == oauth2.AuthStyleAutoDetect && cfg.ClientSecret == "" {
		cfg.Endpoint.AuthStyle = oauth2.AuthStyleInParams
	}
	if httpClient != nil {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, httpClient)
	}
	tok, err := cfg.TokenSource(ctx, &oauth2.Token{RefreshToken: refreshToken}).Token()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if re, ok := errors.AsType[*oauth2.RetrieveError](err); ok && re.Response != nil {
			return nil, &StatusError{StatusCode: re.Response.StatusCode}
		}
		return nil, errors.New("oauth token request failed")
	}
	if tok == nil || tok.AccessToken == "" {
		return nil, errors.New("invalid oauth token response")
	}
	return tok, nil
}

// RefresherConfig configures a serialized OAuth token Refresher.
type RefresherConfig struct {
	LockPath     string
	Load         func(context.Context) (*oauth2.Token, error)
	Refresh      func(context.Context, *oauth2.Token) (*oauth2.Token, error)
	Leeway       time.Duration
	RetryBackoff time.Duration
	Timeout      time.Duration
	Now          func() time.Time
}

type refreshJob struct {
	done    chan struct{}
	token   *oauth2.Token
	err     error
	waiters int
}

// Refresher coordinates OAuth token renewal with in-process coalescing,
// optional cross-process LockFile serialization, detached refresh execution,
// failure backoff with immediate fresh-token recovery, and Close draining.
type Refresher struct {
	cfg          RefresherConfig
	mu           sync.Mutex
	active       *refreshJob
	lastFailedAt time.Time
	closed       bool
}

// NewRefresher constructs a Refresher from cfg.
func NewRefresher(cfg RefresherConfig) *Refresher {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultRefreshTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Refresher{cfg: cfg}
}

// Token returns a fresh token, coalescing concurrent callers onto one job.
// Canceling ctx releases the caller without aborting an in-flight refresh.
func (r *Refresher) Token(ctx context.Context) (*oauth2.Token, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, ErrClosed
	}
	job := r.active
	if job == nil {
		job = &refreshJob{done: make(chan struct{})}
		r.active = job
		go r.runJob(job)
	}
	job.waiters++
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		job.waiters--
		r.mu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-job.done:
		return job.token, job.err
	}
}

func (r *Refresher) runJob(job *refreshJob) {
	// Detach from caller cancellation so a rotated refresh token finishes persisting.
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.Timeout)
	defer cancel()

	tok, err, recordFailure := r.renew(ctx)

	r.mu.Lock()
	if err == nil {
		r.lastFailedAt = time.Time{}
	} else if recordFailure {
		r.lastFailedAt = r.cfg.Now()
	}
	job.token, job.err = tok, err
	r.active = nil
	close(job.done)
	r.mu.Unlock()
}

func (r *Refresher) renew(ctx context.Context) (*oauth2.Token, error, bool) {
	if r.cfg.Load == nil {
		return nil, errors.New("oauth token loader is not configured"), true
	}
	if r.cfg.LockPath != "" {
		unlock, err := LockFile(ctx, r.cfg.LockPath)
		if err != nil {
			return nil, err, true
		}
		defer func() { _ = unlock() }()
	}

	tok, err := r.cfg.Load(ctx)
	if err != nil {
		return nil, err, true
	}
	now := r.cfg.Now()
	if TokenValidAt(tok, now, r.cfg.Leeway) {
		return tok, nil, false
	}

	r.mu.Lock()
	lastFailed := r.lastFailedAt
	r.mu.Unlock()
	if r.cfg.RetryBackoff > 0 && !lastFailed.IsZero() && now.Sub(lastFailed) < r.cfg.RetryBackoff {
		return nil, ErrBackoff, false
	}
	if r.cfg.Refresh == nil {
		return nil, errors.New("oauth token refresh is not configured"), true
	}

	tok, err = r.cfg.Refresh(ctx, tok)
	if err != nil {
		return nil, err, true
	}
	if !TokenValidAt(tok, r.cfg.Now(), r.cfg.Leeway) {
		return nil, errors.New("refreshed oauth token does not clear expiry leeway"), true
	}
	return tok, nil, false
}

// Handler returns a POST-only HTTP handler serving allowlisted TokenResponse
// JSON from this Refresher with Cache-Control: no-store.
func (r *Refresher) Handler(unavailableError string) http.Handler {
	if unavailableError == "" {
		unavailableError = "OAuth token refresh unavailable"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		tok, err := r.Token(req.Context())
		if err != nil {
			if req.Context().Err() != nil && errors.Is(err, req.Context().Err()) {
				return
			}
			WriteError(w, http.StatusServiceUnavailable, "temporarily_unavailable", unavailableError)
			return
		}
		WriteTokenResponse(w, NewTokenResponse(tok, r.cfg.Now()))
	})
}

// Close rejects new Token calls immediately and waits for any active refresh.
func (r *Refresher) Close() {
	r.mu.Lock()
	r.closed = true
	job := r.active
	r.mu.Unlock()
	if job != nil {
		<-job.done
	}
}

// Closed reports whether Close has been called.
func (r *Refresher) Closed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// Waiters reports how many callers are currently awaiting an in-flight refresh.
func (r *Refresher) Waiters() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		return 0
	}
	return r.active.waiters
}
