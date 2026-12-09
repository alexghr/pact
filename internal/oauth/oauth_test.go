package oauth

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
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

	"golang.org/x/oauth2"
)

func waitUntil(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !cond() {
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", desc)
		case <-ticker.C:
		}
	}
}

func TestLockFileExcludesContendersHonorsCancellationAndRejectsSymlinks(t *testing.T) {
	lockA := filepath.Join(t.TempDir(), "a", "auth.lock")
	lockB := filepath.Join(t.TempDir(), "b", "auth.lock")

	unlockA, err := LockFile(t.Context(), lockA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unlockA() })

	unlockB, err := LockFile(t.Context(), lockB)
	if err != nil {
		t.Fatalf("unrelated lock failed: %v", err)
	}
	_ = unlockB()

	canceledCtx, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	if u, err := LockFile(canceledCtx, lockA); !errors.Is(err, context.Canceled) {
		if u != nil {
			_ = u()
		}
		t.Fatalf("canceled LockFile err = %v, want context.Canceled", err)
	}

	waitCtx, cancelWait := context.WithTimeout(t.Context(), 2*lockRetryInterval)
	defer cancelWait()
	if u, err := LockFile(waitCtx, lockA); !errors.Is(err, context.DeadlineExceeded) {
		if u != nil {
			_ = u()
		}
		t.Fatalf("contended LockFile err = %v, want context.DeadlineExceeded", err)
	}

	releaseCtx, cancelRelease := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelRelease()
	done := make(chan error, 1)
	go func() {
		u, err := LockFile(releaseCtx, lockA)
		if err == nil {
			err = u()
		}
		done <- err
	}()
	_ = unlockA()
	if err := <-done; err != nil {
		t.Fatalf("contending LockFile failed after release: %v", err)
	}

	symDir := t.TempDir()
	target := filepath.Join(symDir, "real")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(symDir, "sym.lock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if u, err := LockFile(t.Context(), link); err == nil {
		_ = u()
		t.Fatal("LockFile accepted symlink target")
	}
}

func TestRefresherHandlerAndRefreshCoalesceBackoffAndDrain(t *testing.T) {
	var clockMu sync.Mutex
	currentTime := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return currentTime }
	advance := func(d time.Duration) { clockMu.Lock(); currentTime = currentTime.Add(d); clockMu.Unlock() }

	var storedMu sync.Mutex
	stored := &oauth2.Token{
		AccessToken: "stale-at", TokenType: "Bearer",
		RefreshToken: "host-refresh-secret", Expiry: now().Add(2 * time.Minute),
	}

	var refreshCalls atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var rotateNext atomic.Bool
	rotateNext.Store(true)

	r := NewRefresher(RefresherConfig{
		LockPath:     filepath.Join(t.TempDir(), "auth.lock"),
		Leeway:       5 * time.Minute,
		RetryBackoff: 30 * time.Second,
		Now:          now,
		Load: func(context.Context) (*oauth2.Token, error) {
			storedMu.Lock()
			defer storedMu.Unlock()
			cp := *stored
			return &cp, nil
		},
		Refresh: func(context.Context, *oauth2.Token) (*oauth2.Token, error) {
			refreshCalls.Add(1)
			entered <- struct{}{}
			<-release
			storedMu.Lock()
			defer storedMu.Unlock()
			if rotateNext.Load() {
				stored = &oauth2.Token{AccessToken: "fresh-at", RefreshToken: "host-refresh-2", Expiry: now().Add(time.Hour)}
			}
			cp := *stored
			return &cp, nil
		},
	})
	defer r.Close()

	srv := httptest.NewTLSServer(r.Handler("refresh unavailable"))
	defer srv.Close()

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	httpClient := NewHTTPClient(HTTPClientOptions{RootCAs: pool, DisableProxy: true})
	cfg := oauth2.Config{Endpoint: oauth2.Endpoint{TokenURL: srv.URL}}

	getResp, err := httpClient.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	getResp.Body.Close()
	if allow, cache := getResp.Header.Get("Allow"), getResp.Header.Get("Cache-Control"); getResp.StatusCode != http.StatusMethodNotAllowed || allow != http.MethodPost || cache != "no-store" {
		t.Fatalf("GET status=%d Allow=%q Cache-Control=%q, want 405, POST, no-store", getResp.StatusCode, allow, cache)
	}

	// 1. Concurrent callers coalesce onto one refresh; host refresh_token is never leaked.
	results := make(chan *oauth2.Token, 2)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	call := func() {
		defer wg.Done()
		tok, err := Refresh(t.Context(), httpClient, cfg, "dummy-rt")
		if err != nil {
			errs <- err
			return
		}
		results <- tok
	}
	go call()
	<-entered
	go call()
	waitUntil(t, "second caller to join active refresh", func() bool { return r.Waiters() >= 2 })
	close(release)
	wg.Wait()
	close(errs)
	close(results)
	for err := range errs {
		t.Fatal(err)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("refreshCalls = %d, want 1", refreshCalls.Load())
	}
	for tok := range results {
		if tok.AccessToken != "fresh-at" || tok.Type() != "Bearer" || tok.ExpiresIn != 3600 ||
			tok.RefreshToken == "host-refresh-secret" || tok.RefreshToken == "host-refresh-2" {
			t.Fatalf("unexpected token: %+v", tok)
		}
	}

	// 2. Unrotated refresh activates backoff; out-of-band fresh token recovers immediately.
	release = make(chan struct{})
	close(release)
	rotateNext.Store(false)
	storedMu.Lock()
	stored.Expiry = now().Add(time.Minute)
	storedMu.Unlock()

	if _, err := Refresh(t.Context(), httpClient, cfg, "dummy-rt"); err == nil {
		t.Fatal("unrotated refresh unexpectedly succeeded")
	}
	if _, err := Refresh(t.Context(), httpClient, cfg, "dummy-rt"); err == nil {
		t.Fatal("backoff call unexpectedly succeeded")
	}
	if refreshCalls.Load() != 2 {
		t.Fatalf("refreshCalls during backoff = %d, want 2", refreshCalls.Load())
	}

	storedMu.Lock()
	stored = &oauth2.Token{AccessToken: "recovered-at", TokenType: "Bearer", Expiry: now().Add(time.Hour)}
	storedMu.Unlock()
	if tok, err := Refresh(t.Context(), httpClient, cfg, "dummy-rt"); err != nil || tok.AccessToken != "recovered-at" || refreshCalls.Load() != 2 {
		t.Fatalf("recovery tok=%+v err=%v refreshCalls=%d", tok, err, refreshCalls.Load())
	}

	// 3. Blocked refresh survives caller cancel and Close rejects new callers while draining.
	advance(31 * time.Second)
	storedMu.Lock()
	stored.Expiry = now().Add(time.Minute)
	storedMu.Unlock()
	rotateNext.Store(true)
	release = make(chan struct{})
	for len(entered) > 0 {
		<-entered
	}

	reqCtx, cancelReq := context.WithCancel(t.Context())
	reqDone := make(chan error, 1)
	go func() { _, err := Refresh(reqCtx, httpClient, cfg, "dummy-rt"); reqDone <- err }()
	<-entered
	cancelReq()
	if err := <-reqDone; !errors.Is(err, context.Canceled) {
		close(release)
		t.Fatalf("canceled caller err = %v, want context.Canceled", err)
	}

	closed := make(chan struct{})
	go func() { r.Close(); close(closed) }()
	waitUntil(t, "Close to mark refresher closed", r.Closed)

	if _, err := Refresh(t.Context(), httpClient, cfg, "dummy-rt"); err == nil {
		close(release)
		t.Fatal("Refresh succeeded while Close was draining")
	} else if se, ok := errors.AsType[*StatusError](err); !ok || se.StatusCode != http.StatusServiceUnavailable {
		close(release)
		t.Fatalf("Refresh during Close err = %v, want 503 StatusError", err)
	}
	select {
	case <-closed:
		t.Fatal("Close returned while active refresh was still running")
	default:
	}
	close(release)
	<-closed
}

func TestRefreshNoRedirectTLSAndRedaction(t *testing.T) {
	var gotForm url.Values
	var redirectHit atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			gotForm = r.PostForm
			WriteTokenResponse(w, TokenResponse{AccessToken: "ok-at", TokenType: "Bearer", ExpiresIn: 120})
		case "/redirect":
			http.Redirect(w, r, "/followed", http.StatusFound)
		case "/followed":
			redirectHit.Store(true)
			WriteTokenResponse(w, TokenResponse{AccessToken: "bad", TokenType: "Bearer", ExpiresIn: 120})
		case "/error":
			WriteError(w, http.StatusBadRequest, "invalid_grant", "secret-upstream-detail")
		case "/badjson":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"leaked-secret",`))
		}
	}))
	defer srv.Close()

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	httpClient := NewHTTPClient(HTTPClientOptions{RootCAs: pool, DisableProxy: true})

	tok, err := Refresh(t.Context(), httpClient, oauth2.Config{
		ClientID: "client-1", Endpoint: oauth2.Endpoint{TokenURL: srv.URL + "/token"},
	}, "secret-rt")
	if err != nil || tok.AccessToken != "ok-at" || tok.ExpiresIn != 120 ||
		gotForm.Get("grant_type") != "refresh_token" || gotForm.Get("client_id") != "client-1" || gotForm.Get("refresh_token") != "secret-rt" {
		t.Fatalf("Refresh tok=%+v err=%v form=%v", tok, err, gotForm)
	}

	if _, err := Refresh(t.Context(), httpClient, oauth2.Config{Endpoint: oauth2.Endpoint{TokenURL: srv.URL + "/redirect"}}, "secret-rt"); err == nil {
		t.Fatal("redirect unexpectedly succeeded")
	} else if se, ok := errors.AsType[*StatusError](err); !ok || se.StatusCode != http.StatusFound || redirectHit.Load() {
		t.Fatalf("redirect err=%v followed=%v", err, redirectHit.Load())
	}

	for path, forbidden := range map[string]string{
		"/error?token=secret-query": "secret-upstream-detail",
		"/badjson":                  "leaked-secret",
	} {
		if _, err := Refresh(t.Context(), httpClient, oauth2.Config{Endpoint: oauth2.Endpoint{TokenURL: srv.URL + path}}, "secret-rt"); err == nil ||
			strings.Contains(err.Error(), forbidden) || strings.Contains(err.Error(), srv.URL) {
			t.Fatalf("%s err = %v", path, err)
		}
	}

	untrusted := NewHTTPClient(HTTPClientOptions{RootCAs: x509.NewCertPool(), DisableProxy: true})
	if _, err := Refresh(t.Context(), untrusted, oauth2.Config{Endpoint: oauth2.Endpoint{TokenURL: srv.URL + "/token?secret=1"}}, "secret-rt"); err == nil ||
		strings.Contains(err.Error(), srv.URL) || strings.Contains(err.Error(), "secret=1") {
		t.Fatalf("untrusted TLS err = %v", err)
	}

	raw, _ := json.Marshal(NewTokenResponse(&oauth2.Token{
		AccessToken: "at", RefreshToken: "must-not-serialize", Expiry: time.Now().Add(time.Minute),
	}, time.Now()))
	if strings.Contains(string(raw), "must-not-serialize") || strings.Contains(string(raw), "refresh_token") {
		t.Fatalf("TokenResponse leaked refresh_token: %s", raw)
	}
	noExpiry, _ := json.Marshal(TokenResponse{AccessToken: "at", TokenType: "Bearer", ExpiresIn: 60})
	if strings.Contains(string(noExpiry), "expiry") {
		t.Fatalf("TokenResponse serialized zero expiry: %s", noExpiry)
	}
}
