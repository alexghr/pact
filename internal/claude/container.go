package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/oauth"
	"golang.org/x/oauth2"
)

const (
	stateDir       = "/home/pact/.claude"
	credentialFile = ".credentials.json"
	projectionFile = "/opt/pact/claude-auth.json"
)

type credentials struct {
	OAuth grant `json:"claudeAiOauth"`
}

// Only native subscription fields cross the worker boundary. The host's
// refresh token is replaced in every projection.
type grant struct {
	AccessToken      string   `json:"accessToken"`
	RefreshToken     string   `json:"refreshToken"`
	ExpiresAt        int64    `json:"expiresAt"`
	Scopes           []string `json:"scopes"`
	SubscriptionType string   `json:"subscriptionType,omitempty"`
	RateLimitTier    string   `json:"rateLimitTier,omitempty"`
}

func (g grant) token() *oauth2.Token {
	return &oauth2.Token{AccessToken: g.AccessToken, Expiry: time.UnixMilli(g.ExpiresAt)}
}

func readGrant(path string) (grant, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return grant{}, fmt.Errorf("open Claude Code credentials: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 1<<20))
	if err != nil {
		return grant{}, fmt.Errorf("read Claude Code credentials: %w", err)
	}
	var c credentials
	if json.Unmarshal(data, &c) != nil || c.OAuth.AccessToken == "" || c.OAuth.RefreshToken == "" ||
		c.OAuth.ExpiresAt <= 0 || !slices.Contains(c.OAuth.Scopes, "user:inference") {
		return grant{}, errors.New("expected a Claude Code subscription login with inference scope")
	}
	return c.OAuth, nil
}

func writeGrant(path string, g grant) error {
	return writeProfileJSON(path, credentials{OAuth: g})
}

func writeProfileJSON(path string, value any) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".pact-profile-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	writeErr := json.NewEncoder(file).Encode(value)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func profileDir(harnessDir string) string { return filepath.Join(harnessDir, "profile") }

func configureAuthContainer(c *docker.ContainerConfig, profile string, command ...string) {
	c.Mounts = append(c.Mounts,
		docker.Mount{Type: docker.MountTmpfs, Target: "/home/pact/workspace"},
		docker.Mount{Type: docker.MountBind, Source: profile, Target: stateDir})
	c.Env = append(c.Env, "CLAUDE_CONFIG_DIR="+stateDir)
	c.Command = command
}

// Setup lets native Claude Code sign in without an agent workspace or bridge.
func Setup(ctx context.Context, harnessDir string, run func(context.Context, func(*docker.ContainerConfig)) error) (runErr error) {
	unlock, err := oauth.LockFile(ctx, filepath.Join(harnessDir, "auth.lock"))
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, unlock()) }()
	profile := profileDir(harnessDir)
	if err := os.MkdirAll(profile, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(profile)
	if err != nil || !info.IsDir() {
		return errors.New("expected a real directory for the Claude Code profile")
	}
	if err := run(ctx, func(c *docker.ContainerConfig) {
		configureAuthContainer(c, profile, "claude")
	}); err != nil {
		return err
	}
	path := filepath.Join(profile, credentialFile)
	g, err := readGrant(path)
	if err != nil || !oauth.TokenValidAt(g.token(), time.Now(), 0) {
		return errors.New("incomplete Claude Code subscription login; run pact setup claude")
	}
	return os.Chmod(path, 0o600)
}

// PrepareContainer mounts a private snapshot of the setup preferences and worker login.
func PrepareContainer(ctx context.Context, c *docker.ContainerConfig, volume, harnessDir, dummy string, run func(context.Context, func(*docker.ContainerConfig)) error) (*HostAuth, func() error, error) {
	auth := newHostAuth(harnessDir, dummy, run)
	seed, err := auth.startupSeed(ctx)
	if err != nil {
		auth.Close()
		return nil, nil, fmt.Errorf("no usable Claude Code subscription login; run pact setup claude: %w", err)
	}
	file, err := os.CreateTemp("", "pact-claude-auth-*")
	if err != nil {
		auth.Close()
		return nil, nil, err
	}
	cleanup := func() error { return os.Remove(file.Name()) }
	writeErr := json.NewEncoder(file).Encode(seed)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		auth.Close()
		return nil, nil, errors.Join(err, cleanup())
	}
	c.Mounts = append(c.Mounts,
		docker.Mount{Type: docker.MountVolume, Source: volume, Target: stateDir},
		docker.Mount{Type: docker.MountBind, Source: file.Name(), Target: projectionFile, ReadOnly: true})
	c.Env = append(c.Env, "CLAUDE_CONFIG_DIR="+stateDir, "PACT_AGENT_STATE_DIR="+stateDir)
	return auth, cleanup, nil
}

// Only these two operator-controlled files accompany the projected login.
// The rest of the setup profile stays on the host.
type workerSeed struct {
	OAuth    grant                      `json:"claudeAiOauth"`
	Config   map[string]json.RawMessage `json:"config,omitempty"`
	Settings map[string]json.RawMessage `json:"settings"`
}

func readPreferences(profile, name string) (map[string]json.RawMessage, error) {
	file, err := os.OpenFile(filepath.Join(profile, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 8<<20 {
		return nil, fmt.Errorf("expected a regular Claude Code %s under 8 MiB", name)
	}
	data, err := io.ReadAll(io.LimitReader(file, 8<<20))
	if err != nil {
		return nil, err
	}
	var prefs map[string]json.RawMessage
	if json.Unmarshal(data, &prefs) != nil || prefs == nil {
		return nil, fmt.Errorf("invalid Claude Code %s", name)
	}
	return prefs, nil
}
