package pi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

type credentialType string

const (
	credentialTypeAPIKey credentialType = "api_key"
	credentialTypeOAuth  credentialType = "oauth"
)

func (t credentialType) valid() bool {
	switch t {
	case credentialTypeAPIKey, credentialTypeOAuth:
		return true
	default:
		return false
	}
}

func parseCredentialType(raw string) (credentialType, error) {
	t := credentialType(raw)
	if !t.valid() {
		return "", errors.New("unsupported host Pi login credential type")
	}
	return t, nil
}

// authSnapshot excludes renewable credentials and unknown fields while keeping
// native expiry handling. OpenAI renewal is delegated to the host bridge.
func authSnapshot(source string) ([]byte, error) {
	data, err := os.ReadFile(source)
	if errors.Is(err, fs.ErrNotExist) {
		return []byte("{}"), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read host Pi login: %w", err)
	}

	var credentials map[string]json.RawMessage
	if json.Unmarshal(data, &credentials) != nil || credentials == nil {
		// Parser errors may include credential values. Never propagate them.
		return nil, errors.New("cannot decode host Pi login")
	}
	projected := make(map[string]any, len(credentials))
	for provider, raw := range credentials {
		var credential struct {
			Type          credentialType    `json:"type"`
			Key           string            `json:"key,omitempty"`
			Env           map[string]string `json:"env,omitempty"`
			Access        string            `json:"access,omitempty"`
			Expires       int64             `json:"expires,omitempty"`
			ClientID      string            `json:"clientId,omitempty"`
			Scopes        []string          `json:"scopes,omitempty"`
			EnterpriseURL string            `json:"enterpriseUrl,omitempty"`
		}
		if json.Unmarshal(raw, &credential) != nil {
			return nil, errors.New("cannot decode host Pi login credential")
		}
		credType, err := parseCredentialType(string(credential.Type))
		if err != nil {
			return nil, err
		}
		switch credType {
		case credentialTypeAPIKey:
			projected[provider] = struct {
				Type credentialType    `json:"type"`
				Key  string            `json:"key,omitempty"`
				Env  map[string]string `json:"env,omitempty"`
			}{Type: credType, Key: credential.Key, Env: credential.Env}
		case credentialTypeOAuth:
			projected[provider] = struct {
				Type          credentialType `json:"type"`
				Access        string         `json:"access"`
				Refresh       string         `json:"refresh"`
				Expires       int64          `json:"expires"`
				ClientID      string         `json:"clientId,omitempty"`
				Scopes        []string       `json:"scopes,omitempty"`
				EnterpriseURL string         `json:"enterpriseUrl,omitempty"`
			}{Type: credType, Access: credential.Access, Expires: credential.Expires,
				ClientID: credential.ClientID, Scopes: credential.Scopes, EnterpriseURL: credential.EnterpriseURL}
		}
	}
	return json.Marshal(projected)
}
