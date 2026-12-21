package agy

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/oauth"
	"golang.org/x/oauth2"
)

// AuthPath is the private hostbridge path serving host-locked access-token
// renewal for running Antigravity containers.
const AuthPath = "/harness/agy-auth"

const defaultRefreshBackoff = 30 * time.Second

// HostAuth coordinates live in-session Antigravity access-token renewal on the
// host. Concurrent requests coalesce in memory and serialize across sessions
// via <harnessDir>/auth.lock. Only short-lived access credentials cross the
// bridge; refresh tokens never leave the host.
type HostAuth struct {
	harnessDir     string
	expectedMethod authMethod
	runRefresh     func(context.Context, func(*docker.ContainerConfig)) error
	refresher      *oauth.Refresher
	handler        http.Handler
}

func newHostAuth(harnessDir string, expectedMethod authMethod, runRefresh func(context.Context, func(*docker.ContainerConfig)) error) *HostAuth {
	return newHostAuthWithClock(harnessDir, expectedMethod, runRefresh, nil)
}

func newHostAuthWithClock(harnessDir string, expectedMethod authMethod, runRefresh func(context.Context, func(*docker.ContainerConfig)) error, now func() time.Time) *HostAuth {
	h := &HostAuth{
		harnessDir:     harnessDir,
		expectedMethod: expectedMethod,
		runRefresh:     runRefresh,
	}
	h.refresher = oauth.NewRefresher(oauth.RefresherConfig{
		LockPath:     filepath.Join(harnessDir, "auth.lock"),
		Load:         h.loadToken,
		Refresh:      h.refreshToken,
		Leeway:       refreshLeeway,
		RetryBackoff: defaultRefreshBackoff,
		Timeout:      refreshTimeout + 10*time.Second,
		Now:          now,
	})
	h.handler = h.refresher.Handler("Host Antigravity could not renew OAuth credentials; run pact setup agy on the host and retry.")
	return h
}

func (h *HostAuth) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.handler.ServeHTTP(w, r) }

// Close rejects new renewal requests and waits for any active refresh to finish.
func (h *HostAuth) Close() { h.refresher.Close() }

func (h *HostAuth) readValidatedToken() (*oauth2.Token, error) {
	login, err := readHostLogin(filepath.Join(h.harnessDir, "antigravity-oauth-token"))
	if err != nil {
		return nil, err
	}
	if h.expectedMethod != "" && login.Method != h.expectedMethod {
		return nil, errors.New("host Antigravity auth method changed")
	}
	if _, err := readHostOnboarding(filepath.Join(h.harnessDir, onboardingFile), login.Method); err != nil {
		return nil, err
	}
	return &login.Token, nil
}

func (h *HostAuth) loadToken(context.Context) (*oauth2.Token, error) {
	return h.readValidatedToken()
}

func (h *HostAuth) refreshToken(ctx context.Context, current *oauth2.Token) (*oauth2.Token, error) {
	if current == nil || current.RefreshToken == "" || h.runRefresh == nil {
		return nil, errors.New("host Antigravity refresh is unavailable")
	}
	if err := refreshHostLogin(ctx, h.harnessDir, h.runRefresh, refreshTimeout); err != nil {
		return nil, err
	}
	tok, err := h.readValidatedToken()
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(filepath.Join(h.harnessDir, "antigravity-oauth-token"), 0o600); err != nil {
		return nil, err
	}
	return tok, nil
}
