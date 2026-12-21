package claude

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/oauth"
)

// AuthPath is the private bridge endpoint for Claude Code token renewal.
const AuthPath = "/harness/claude-auth"

const (
	generationHeader      = "X-Pact-Claude-Token-SHA256"
	refreshLeeway         = 5 * time.Minute
	refreshCooldown       = 15 * time.Second
	liveRefreshTimeout    = 80 * time.Second
	startupRefreshTimeout = 15 * time.Minute
)

// HostAuth compares the shared login with the generation Claude has actually
// saved. A completed renewal job does not imply the response reached Claude.
type HostAuth struct {
	dummy string
	renew func(context.Context) (workerSeed, error)
	jobs  *oauth.Coalescer[workerSeed]
}

type workerGenerationKey struct{}

func (h *HostAuth) Close() { h.jobs.Close() }

// startupSeed loads or renews credentials before a worker container starts,
// using a startup-sized timeout so cold agent environment builds can finish.
func (h *HostAuth) startupSeed(ctx context.Context) (workerSeed, error) {
	startupCtx, cancel := context.WithTimeout(ctx, startupRefreshTimeout)
	defer cancel()
	return h.renew(startupCtx)
}

func (h *HostAuth) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+h.dummy)) != 1 {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	generation := r.Header.Get(generationHeader)
	if generation == "" {
		http.Error(w, "missing Claude Code token generation", http.StatusBadRequest)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), workerGenerationKey{}, generation))
	unavailable := func(w http.ResponseWriter, _ error) {
		oauth.WriteError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "host Claude Code token renewal failed; retry or run pact setup claude")
	}
	h.jobs.Handler(func(w http.ResponseWriter, seed workerSeed) {
		g := seed.OAuth
		// A concurrent request can join a job started for an older generation.
		if g.generation() == generation {
			unavailable(w, oauth.ErrBackoff)
			return
		}
		response := oauth.NewTokenResponse(g.token(), time.Now())
		response.Scope = strings.Join(g.Scopes, " ")
		oauth.WriteTokenResponse(w, response)
	}, unavailable).ServeHTTP(w, r)
}

func newHostAuth(harnessDir, dummy string, run func(context.Context, func(*docker.ContainerConfig)) error) *HostAuth {
	var lastFailure time.Time
	profile := profileDir(harnessDir)
	path := filepath.Join(profile, credentialFile)
	h := &HostAuth{dummy: dummy}
	// Read preferences only for the initial launch, under the same lock as the login.
	project := func(g grant, initial bool) (workerSeed, error) {
		g.RefreshToken = dummy
		seed := workerSeed{OAuth: g}
		if initial {
			var err error
			seed.Config, err = readPreferences(profile, ".claude.json")
			if err != nil {
				return workerSeed{}, err
			}
			seed.Settings, err = readPreferences(profile, "settings.json")
			if err != nil {
				return workerSeed{}, err
			}
		}
		return seed, nil
	}
	h.renew = func(ctx context.Context) (result workerSeed, renewErr error) {
		unlock, err := oauth.LockFile(ctx, filepath.Join(harnessDir, "auth.lock"))
		if err != nil {
			return workerSeed{}, err
		}
		defer func() { renewErr = errors.Join(renewErr, unlock()) }()
		g, err := readGrant(path)
		if err != nil {
			return workerSeed{}, err
		}

		now := time.Now()
		generation, _ := ctx.Value(workerGenerationKey{}).(string)
		if oauth.TokenValidAt(g.token(), now, refreshLeeway) {
			if g.generation() != generation {
				return project(g, generation == "")
			}

			// A worker cannot use repeated 401-style requests to rotate a grant
			// immediately after it was saved. The timestamp is shared by peers.
			info, err := os.Stat(path)
			if err != nil {
				return workerSeed{}, err
			}
			if now.Sub(info.ModTime()) < refreshCooldown {
				return workerSeed{}, oauth.ErrBackoff
			}
		}
		if !lastFailure.IsZero() && now.Sub(lastFailure) < refreshCooldown {
			return workerSeed{}, oauth.ErrBackoff
		}

		if run == nil {
			return workerSeed{}, errors.New("cannot renew Claude Code credentials")
		}
		lastFailure = now
		if err := run(ctx, func(c *docker.ContainerConfig) {
			configureAuthContainer(c, profile, "claude", "auth", "status", "--text")
		}); err != nil {
			return workerSeed{}, err
		}
		// A successful status check can leave a still-valid grant unchanged.
		renewed, err := readGrant(path)
		if err != nil {
			return workerSeed{}, err
		}
		if !oauth.TokenValidAt(renewed.token(), time.Now(), refreshLeeway) ||
			renewed.AccessToken == g.AccessToken || renewed.generation() == generation {
			return workerSeed{}, errors.New("expected a new valid Claude Code access token")
		}
		lastFailure = time.Time{}
		return project(renewed, generation == "")
	}
	h.jobs = oauth.NewCoalescer(liveRefreshTimeout, h.renew)
	return h
}

func (g grant) generation() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(g.AccessToken)))
}
