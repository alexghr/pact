package agy

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/alexghr/pact/internal/docker"
)

const stateDir = "/home/pact/.gemini"
const loginFile = "antigravity-cli/antigravity-oauth-token"

// PrepareContainer mounts a fresh access-only snapshot over any retained login.
// The session owns the snapshot until the container is removed.
func PrepareContainer(config *docker.ContainerConfig, stateVolume string) (func() error, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	snapshot, err := snapshotLogin(filepath.Join(home, ".gemini", loginFile))
	if err != nil {
		return nil, err
	}

	target := stateDir + "/" + loginFile
	config.Mounts = append(config.Mounts,
		docker.Mount{Type: "volume", Source: stateVolume, Target: stateDir},
		docker.Mount{Type: "bind", Source: snapshot, Target: target, ReadOnly: true},
	)
	config.Env = append(config.Env, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1",
		"PACT_AGENT_STATE_DIR="+stateDir, "PACT_AGENT_AUTH_FILE="+target)
	return func() error { return os.Remove(snapshot) }, nil
}

func snapshotLogin(source string) (string, error) {
	data, err := os.ReadFile(source)
	if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("no file-based host Antigravity login; sign in on the daemon host with AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 agy")
	}
	if err != nil {
		return "", fmt.Errorf("read host Antigravity login: %w", err)
	}

	// Allowlist native fields: never forward refresh tokens or future secrets.
	var login struct {
		Method    string `json:"auth_method"`
		ProjectID string `json:"project_id,omitempty"`
		UserTier  string `json:"user_tier,omitempty"`
		Region    string `json:"region,omitempty"`
		Token     struct {
			Access string    `json:"access_token"`
			Type   string    `json:"token_type,omitempty"`
			Expiry time.Time `json:"expiry"`
		} `json:"token"`
	}
	if json.Unmarshal(data, &login) != nil {
		// A parse error (notably an invalid timestamp) can contain token values.
		return "", errors.New("cannot decode host Antigravity login")
	}
	switch login.Method {
	case "consumer":
	case "gcp":
		if login.ProjectID == "" || login.UserTier == "" {
			return "", errors.New("complete Antigravity Google Cloud sign-in on the host")
		}
	default:
		return "", errors.New("expected a personal or Google Cloud OAuth login from host Antigravity")
	}
	if login.Token.Access == "" || !login.Token.Expiry.After(time.Now()) {
		return "", errors.New("host Antigravity access token is missing or expired; renew it with AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1 agy on the host and retry")
	}

	file, err := os.CreateTemp("", "pact-agy-auth-*")
	if err != nil {
		return "", fmt.Errorf("create Antigravity login snapshot: %w", err)
	}
	if err := errors.Join(json.NewEncoder(file).Encode(login), file.Close()); err != nil {
		os.Remove(file.Name())
		return "", fmt.Errorf("write Antigravity login snapshot: %w", err)
	}
	return file.Name(), nil
}
