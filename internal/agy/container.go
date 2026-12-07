package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/alexghr/pact/internal/docker"
)

const (
	workspaceDir        = "/home/pact/workspace"
	stateDir            = "/home/pact/.gemini"
	cliStateDir         = stateDir + "/antigravity-cli"
	loginFile           = "antigravity-cli/antigravity-oauth-token"
	onboardingFile      = "cache/onboarding.json"
	settingsMountPath   = "/opt/pact/agy-settings.json"
	onboardingMountPath = "/opt/pact/agy-onboarding.json"
	setupSettingsJSON   = `{"trustedWorkspaces":["/home/pact/workspace"]}`
	refreshLeeway       = 5 * time.Minute
	refreshTimeout      = 60 * time.Second
	authLockRetry       = 25 * time.Millisecond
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
	Method    authMethod `json:"auth_method"`
	ProjectID string     `json:"project_id,omitempty"`
	UserTier  string     `json:"user_tier,omitempty"`
	Region    string     `json:"region,omitempty"`
	Token     struct {
		Access  string    `json:"access_token"`
		Type    string    `json:"token_type,omitempty"`
		Refresh string    `json:"refresh_token"`
		Expiry  time.Time `json:"expiry"`
	} `json:"token"`
}

type projectedLogin struct {
	Method    authMethod     `json:"auth_method"`
	ProjectID string         `json:"project_id,omitempty"`
	UserTier  string         `json:"user_tier,omitempty"`
	Region    string         `json:"region,omitempty"`
	Token     projectedToken `json:"token"`
}

type projectedToken struct {
	Access string    `json:"access_token"`
	Type   string    `json:"token_type,omitempty"`
	Expiry time.Time `json:"expiry"`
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
// container runner and mounts a fresh access-only token, onboarding marker,
// and settings snapshot over any retained session login.
func PrepareContainer(ctx context.Context, config *docker.ContainerConfig, stateVolume, harnessDir string, runRefresh func(context.Context, func(*docker.ContainerConfig)) error) (func() error, error) {
	unlock, err := lockAuth(ctx, harnessDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unlock() }()

	tokenPath := filepath.Join(harnessDir, "antigravity-oauth-token")
	login, err := readHostLogin(tokenPath)
	if err != nil {
		return nil, err
	}
	onboardingPath := filepath.Join(harnessDir, onboardingFile)
	onboarding, err := readHostOnboarding(onboardingPath, login.Method)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	if login.Token.Access == "" || !login.Token.Expiry.After(now.Add(refreshLeeway)) {
		if login.Token.Refresh != "" {
			if err := refreshHostLogin(ctx, harnessDir, runRefresh); err != nil {
				return nil, err
			}
			login, err = readHostLogin(tokenPath)
			if err != nil {
				return nil, err
			}
			if !onboarding.completeFor(login.Method) {
				return nil, errIncompleteOnboarding
			}
			if login.Token.Access == "" || !login.Token.Expiry.After(time.Now()) {
				return nil, errors.New("host Antigravity access token is still missing or expired after refresh; run pact setup agy and retry")
			}
			if err := os.Chmod(tokenPath, 0o600); err != nil {
				return nil, fmt.Errorf("chmod host Antigravity login: %w", err)
			}
		} else if login.Token.Access == "" || !login.Token.Expiry.After(now) {
			return nil, errors.New("host Antigravity access token is missing or expired and cannot be refreshed; run pact setup agy")
		}
	}

	snapshots, err := writeSnapshots(harnessDir, login, onboarding)
	if err != nil {
		return nil, err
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
	return func() error { return os.RemoveAll(snapshots) }, nil
}

func refreshHostLogin(ctx context.Context, harnessDir string, runRefresh func(context.Context, func(*docker.ContainerConfig)) error) (runErr error) {
	defer func() {
		runErr = errors.Join(runErr, cleanHarnessDir(harnessDir))
	}()
	refreshCtx, cancel := context.WithTimeout(ctx, refreshTimeout)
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

// Keep the lock sidecar in place: removing it could let concurrent processes
// lock different inodes for the same path. Closing the file releases flock.
// Each open file description receives an independent BSD flock, serializing
// concurrent goroutines and processes on the same directory without a global mutex.
func lockAuth(ctx context.Context, dir string) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("lock Antigravity auth: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create Antigravity state directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod Antigravity state directory: %w", err)
	}

	file, err := os.OpenFile(filepath.Join(dir, "auth.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open Antigravity auth lock: %w", err)
	}

	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()

	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				_ = file.Close()
				return nil, fmt.Errorf("lock Antigravity auth: %w", ctxErr)
			}
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = file.Close()
			return nil, fmt.Errorf("lock Antigravity auth: %w", err)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = file.Close()
			return nil, fmt.Errorf("lock Antigravity auth: %w", ctxErr)
		}
		if ticker == nil {
			ticker = time.NewTicker(authLockRetry)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, fmt.Errorf("lock Antigravity auth: %w", ctx.Err())
		case <-ticker.C:
		}
	}

	var once sync.Once
	return func() error {
		var closeErr error
		once.Do(func() {
			closeErr = file.Close()
		})
		return closeErr
	}, nil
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
	if login.Token.Access == "" || login.Token.Refresh == "" || !login.Token.Expiry.After(time.Now()) {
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

func readMirroredSettings(harnessDir string) ([]byte, error) {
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

	data, err := json.Marshal(settings)
	if err != nil {
		return nil, fmt.Errorf("encode Antigravity settings snapshot: %w", err)
	}
	return append(data, '\n'), nil
}

func writeSnapshots(harnessDir string, login hostLogin, onboarding onboardingStatus) (string, error) {
	// Allowlist native fields: never forward refresh tokens or future secrets.
	projected := projectedLogin{
		Method:    login.Method,
		ProjectID: login.ProjectID,
		UserTier:  login.UserTier,
		Region:    login.Region,
		Token: projectedToken{
			Access: login.Token.Access,
			Type:   login.Token.Type,
			Expiry: login.Token.Expiry,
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

	settings, err := readMirroredSettings(harnessDir)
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
