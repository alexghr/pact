package agy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/oauth"
	"golang.org/x/oauth2"
)

const (
	workspaceDir          = "/home/pact/workspace"
	stateDir              = "/home/pact/.gemini"
	cliStateDir           = stateDir + "/antigravity-cli"
	loginFile             = "antigravity-cli/antigravity-oauth-token"
	onboardingFile        = "cache/onboarding.json"
	settingsMountPath     = "/opt/pact/agy-settings.json"
	onboardingMountPath   = "/opt/pact/agy-onboarding.json"
	setupSettingsJSON     = `{"trustedWorkspaces":["/home/pact/workspace"]}`
	dummyRefreshPrefix    = "pact-refresh-"
	refreshLeeway         = 5 * time.Minute
	refreshTimeout        = 60 * time.Second
	startupRefreshTimeout = 15 * time.Minute
)

var errIncompleteOnboarding = errors.New("incomplete Antigravity onboarding; run pact setup agy and complete onboarding before exiting")

type authMethod string

const (
	authMethodConsumer authMethod = "consumer"
	authMethodGCP      authMethod = "gcp"
)

func (m authMethod) valid() bool {
	switch m {
	case authMethodConsumer, authMethodGCP:
		return true
	default:
		return false
	}
}

func parseAuthMethod(raw string) (authMethod, error) {
	method := authMethod(raw)
	if !method.valid() {
		return "", errors.New("expected a personal or Google Cloud OAuth login from host Antigravity")
	}
	return method, nil
}

type hostLogin struct {
	Method    authMethod   `json:"auth_method"`
	ProjectID string       `json:"project_id,omitempty"`
	UserTier  string       `json:"user_tier,omitempty"`
	Region    string       `json:"region,omitempty"`
	Token     oauth2.Token `json:"token"`
}

type projectedLogin struct {
	Method    authMethod   `json:"auth_method"`
	ProjectID string       `json:"project_id,omitempty"`
	UserTier  string       `json:"user_tier,omitempty"`
	Region    string       `json:"region,omitempty"`
	Token     oauth2.Token `json:"token"`
}

// onboardingStatus mirrors agy's cache/onboarding.json schema.
type onboardingStatus struct {
	OnboardingComplete           bool `json:"onboardingComplete"`
	ConsumerOnboardingComplete   bool `json:"consumerOnboardingComplete"`
	EnterpriseOnboardingComplete bool `json:"enterpriseOnboardingComplete"`
}

func (s onboardingStatus) completeFor(method authMethod) bool {
	var ok bool
	switch method {
	case authMethodConsumer:
		ok = s.ConsumerOnboardingComplete || s.OnboardingComplete
	case authMethodGCP:
		ok = s.EnterpriseOnboardingComplete
	default:
		ok = false
	}
	return ok
}

// Setup runs interactive agy login and onboarding under the host auth lock
// using the caller's container runner and stores host-only OAuth credentials
// and onboarding state under harnessDir.
func Setup(ctx context.Context, harnessDir string, run func(context.Context, func(*docker.ContainerConfig)) error) (runErr error) {
	unlock, err := lockAuth(ctx, harnessDir)
	if err != nil {
		return err
	}
	defer func() {
		runErr = errors.Join(runErr, cleanHarnessDir(harnessDir), unlock())
	}()

	// Pre-trust the ephemeral setup workspace so agy does not prompt for trust
	// on an empty tmpfs after login and onboarding finish.
	if err := run(ctx, func(cfg *docker.ContainerConfig) {
		configureAuthContainer(cfg, harnessDir, "agy", "--settings", setupSettingsJSON)
	}); err != nil {
		return err
	}

	tokenPath := filepath.Join(harnessDir, "antigravity-oauth-token")
	login, err := validateSetupLogin(tokenPath)
	if err != nil {
		return err
	}
	if err := os.Chmod(tokenPath, 0o600); err != nil {
		return err
	}

	onboardingPath := filepath.Join(harnessDir, onboardingFile)
	if _, err := readHostOnboarding(onboardingPath, login.Method); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Dir(onboardingPath), 0o700); err != nil {
		return err
	}
	return os.Chmod(onboardingPath, 0o600)
}

// PrepareContainer refreshes host credentials when needed using the caller's
// container runner, mounts a fresh access-only token (with a per-session dummy
// refresh token when host renewal is available), onboarding marker, and
// settings snapshot over any retained session login. The caller closes HostAuth
// and removes the snapshots with the returned cleanup function.
func PrepareContainer(ctx context.Context, config *docker.ContainerConfig, stateVolume, harnessDir string, permissions harness.Permissions, runRefresh func(context.Context, func(*docker.ContainerConfig)) error) (*HostAuth, func() error, error) {
	if err := permissions.Validate(); err != nil {
		return nil, nil, err
	}
	unlock, err := lockAuth(ctx, harnessDir)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = unlock() }()

	tokenPath := filepath.Join(harnessDir, "antigravity-oauth-token")
	login, err := readHostLogin(tokenPath)
	if err != nil {
		return nil, nil, err
	}
	onboardingPath := filepath.Join(harnessDir, onboardingFile)
	onboarding, err := readHostOnboarding(onboardingPath, login.Method)
	if err != nil {
		return nil, nil, err
	}

	now := time.Now()
	if !oauth.TokenValidAt(&login.Token, now, refreshLeeway) {
		if login.Token.RefreshToken != "" {
			if err := refreshHostLogin(ctx, harnessDir, runRefresh, startupRefreshTimeout); err != nil {
				return nil, nil, err
			}
			login, err = readHostLogin(tokenPath)
			if err != nil {
				return nil, nil, err
			}
			if !onboarding.completeFor(login.Method) {
				return nil, nil, errIncompleteOnboarding
			}
			if !oauth.TokenValidAt(&login.Token, time.Now(), 0) {
				return nil, nil, errors.New("host Antigravity access token is still missing or expired after refresh; run pact setup agy and retry")
			}
			if err := os.Chmod(tokenPath, 0o600); err != nil {
				return nil, nil, fmt.Errorf("chmod host Antigravity login: %w", err)
			}
		} else if !oauth.TokenValidAt(&login.Token, now, 0) {
			return nil, nil, errors.New("host Antigravity access token is missing or expired and cannot be refreshed; run pact setup agy")
		}
	}

	snapshots, err := writeSnapshots(harnessDir, login, onboarding, permissions)
	if err != nil {
		return nil, nil, err
	}

	target := stateDir + "/" + loginFile
	config.Mounts = append(config.Mounts,
		docker.Mount{Type: docker.MountVolume, Source: stateVolume, Target: stateDir},
		docker.Mount{Type: docker.MountBind, Source: filepath.Join(snapshots, "antigravity-oauth-token"), Target: target, ReadOnly: true},
		docker.Mount{Type: docker.MountBind, Source: filepath.Join(snapshots, "settings.json"), Target: settingsMountPath, ReadOnly: true},
		docker.Mount{Type: docker.MountBind, Source: filepath.Join(snapshots, "onboarding.json"), Target: onboardingMountPath, ReadOnly: true},
	)
	config.Env = append(config.Env, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1",
		"PACT_AGENT_STATE_DIR="+stateDir, "PACT_AGENT_AUTH_FILE="+target)
	return newHostAuth(harnessDir, login.Method, runRefresh), func() error { return os.RemoveAll(snapshots) }, nil
}

func refreshHostLogin(ctx context.Context, harnessDir string, runRefresh func(context.Context, func(*docker.ContainerConfig)) error, timeout time.Duration) (runErr error) {
	defer func() {
		runErr = errors.Join(runErr, cleanHarnessDir(harnessDir))
	}()
	refreshCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := runRefresh(refreshCtx, func(cfg *docker.ContainerConfig) {
		configureAuthContainer(cfg, harnessDir, "agy", "usage")
	}); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(refreshCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("refresh host Antigravity login timed out: %w", context.DeadlineExceeded)
		}
		return errors.New("refresh host Antigravity login failed; run pact setup agy and retry")
	}
	return nil
}

func configureAuthContainer(cfg *docker.ContainerConfig, harnessDir string, command ...string) {
	cfg.Mounts = append(cfg.Mounts,
		docker.Mount{Type: docker.MountTmpfs, Target: workspaceDir},
		docker.Mount{Type: docker.MountTmpfs, Target: stateDir + "/config"},
		docker.Mount{Type: docker.MountBind, Source: harnessDir, Target: cliStateDir},
	)
	cfg.Env = append(cfg.Env,
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1",
		"PACT_AGENT_STATE_DIR="+stateDir,
		// Prune the host-owned harness dir from entrypoint chown while still chowning stateDir and config.
		"PACT_AGENT_AUTH_FILE="+cliStateDir,
	)
	cfg.Command = command
}

func lockAuth(ctx context.Context, dir string) (func() error, error) {
	return oauth.LockFile(ctx, filepath.Join(dir, "auth.lock"))
}

func cleanHarnessDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read Antigravity state directory: %w", err)
	}
	var removeErr error
	for _, entry := range entries {
		switch entry.Name() {
		case "auth.lock", "antigravity-oauth-token", "settings.json":
			continue
		case "cache":
			removeErr = errors.Join(removeErr, cleanCacheDir(filepath.Join(dir, "cache")))
		default:
			removeErr = errors.Join(removeErr, os.RemoveAll(filepath.Join(dir, entry.Name())))
		}
	}
	return removeErr
}

func cleanCacheDir(cacheDir string) error {
	info, err := os.Lstat(cacheDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat Antigravity cache directory: %w", err)
	}
	if !info.IsDir() {
		return os.Remove(cacheDir)
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return fmt.Errorf("read Antigravity cache directory: %w", err)
	}

	var removeErr error
	keptOnboarding := false
	for _, entry := range entries {
		if entry.Name() == "onboarding.json" && entry.Type().IsRegular() {
			keptOnboarding = true
			continue
		}
		removeErr = errors.Join(removeErr, os.RemoveAll(filepath.Join(cacheDir, entry.Name())))
	}
	if !keptOnboarding && removeErr == nil {
		removeErr = os.Remove(cacheDir)
	}
	return removeErr
}

func readHostLogin(source string) (hostLogin, error) {
	data, err := os.ReadFile(source)
	if errors.Is(err, fs.ErrNotExist) {
		return hostLogin{}, errors.New("no host Antigravity login found; run pact setup agy")
	}
	if err != nil {
		return hostLogin{}, fmt.Errorf("read host Antigravity login: %w", err)
	}

	var login hostLogin
	if json.Unmarshal(data, &login) != nil {
		// A parse error (notably an invalid timestamp) can contain token values.
		return hostLogin{}, errors.New("cannot decode host Antigravity login")
	}
	method, err := parseAuthMethod(string(login.Method))
	if err != nil {
		return hostLogin{}, err
	}
	login.Method = method
	if login.Method == authMethodGCP && (login.ProjectID == "" || login.UserTier == "") {
		return hostLogin{}, errors.New("complete Antigravity Google Cloud sign-in with pact setup agy")
	}
	return login, nil
}

func validateSetupLogin(source string) (hostLogin, error) {
	login, err := readHostLogin(source)
	if err != nil {
		return hostLogin{}, err
	}
	if !oauth.TokenValidAt(&login.Token, time.Now(), 0) || login.Token.RefreshToken == "" {
		return hostLogin{}, errors.New("incomplete or expired Antigravity login; rerun pact setup agy")
	}
	return login, nil
}

func readHostOnboarding(source string, method authMethod) (onboardingStatus, error) {
	data, err := os.ReadFile(source)
	if errors.Is(err, fs.ErrNotExist) {
		return onboardingStatus{}, errIncompleteOnboarding
	}
	if err != nil {
		return onboardingStatus{}, fmt.Errorf("read host Antigravity onboarding state: %w", err)
	}

	var status onboardingStatus
	if json.Unmarshal(data, &status) != nil {
		return onboardingStatus{}, errors.New("cannot decode host Antigravity onboarding state; rerun pact setup agy")
	}
	if !status.completeFor(method) {
		return onboardingStatus{}, errIncompleteOnboarding
	}
	return status, nil
}

func readMirroredSettings(harnessDir string, permissions harness.Permissions) ([]byte, error) {
	if err := permissions.Validate(); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(harnessDir, "settings.json"))
	if errors.Is(err, fs.ErrNotExist) {
		raw = nil
	} else if err != nil {
		return nil, fmt.Errorf("read host Antigravity settings: %w", err)
	}

	settings := make(map[string]json.RawMessage)
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &settings); err != nil || settings == nil {
			return nil, errors.New("cannot decode host Antigravity settings")
		}
	}

	var trusted []string
	if existing, ok := settings["trustedWorkspaces"]; ok {
		trimmed := bytes.TrimSpace(existing)
		if len(trimmed) > 0 && string(trimmed) != "null" {
			if err := json.Unmarshal(trimmed, &trusted); err != nil {
				return nil, errors.New("cannot decode host Antigravity trustedWorkspaces")
			}
		}
	}
	if !slices.Contains(trusted, workspaceDir) {
		trusted = append(trusted, workspaceDir)
	}
	trustedBytes, err := json.Marshal(trusted)
	if err != nil {
		return nil, fmt.Errorf("encode Antigravity trustedWorkspaces: %w", err)
	}
	settings["trustedWorkspaces"] = trustedBytes

	if permissions.HasAsk() {
		configureInteractivePermissionsSettings(settings)
	}

	data, err := json.Marshal(settings)
	if err != nil {
		return nil, fmt.Errorf("encode Antigravity settings snapshot: %w", err)
	}
	return append(data, '\n'), nil
}

func configureInteractivePermissionsSettings(settings map[string]json.RawMessage) {
	// PreToolUse owns interactive ask/auto_approve gating; keep non-gated
	// edits, external file access, and artifact reviews unattended while
	// clearing any host toolPermission override (such as "strict").
	settings["agentMode"] = json.RawMessage(`"accept-edits"`)
	settings["allowNonWorkspaceAccess"] = json.RawMessage(`true`)
	settings["artifactReviewPolicy"] = json.RawMessage(`"always-proceed"`)
	delete(settings, "toolPermission")
}

func writeSnapshots(harnessDir string, login hostLogin, onboarding onboardingStatus, permissions harness.Permissions) (string, error) {
	// Allowlist native fields: never forward real refresh tokens or future secrets.
	// Project a per-session dummy refresh token when host renewal is available so
	// agy triggers standard OAuth refresh calls intercepted by pact-agent.
	var dummyRefresh string
	if login.Token.RefreshToken != "" {
		dummyRefresh = dummyRefreshPrefix + rand.Text()
	}
	projected := projectedLogin{
		Method:    login.Method,
		ProjectID: login.ProjectID,
		UserTier:  login.UserTier,
		Region:    login.Region,
		Token: oauth2.Token{
			AccessToken:  login.Token.AccessToken,
			TokenType:    login.Token.TokenType,
			RefreshToken: dummyRefresh,
			Expiry:       login.Token.Expiry,
		},
	}
	tokenBytes, err := json.Marshal(projected)
	if err != nil {
		return "", fmt.Errorf("encode Antigravity login snapshot: %w", err)
	}

	onboardingBytes, err := json.Marshal(onboarding)
	if err != nil {
		return "", fmt.Errorf("encode Antigravity onboarding snapshot: %w", err)
	}
	onboardingBytes = append(onboardingBytes, '\n')

	settings, err := readMirroredSettings(harnessDir, permissions)
	if err != nil {
		return "", err
	}

	dir, err := os.MkdirTemp("", "pact-agy-*")
	if err != nil {
		return "", fmt.Errorf("create Antigravity snapshots: %w", err)
	}
	for name, data := range map[string][]byte{
		"antigravity-oauth-token": tokenBytes,
		"onboarding.json":         onboardingBytes,
		"settings.json":           settings,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("write Antigravity snapshot: %w", err)
		}
	}
	return dir, nil
}
