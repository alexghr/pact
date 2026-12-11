package claude

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"path/filepath"
	"time"

	"github.com/alexghr/pact/internal/oauth"
)

func startAuthProxy(configDir string, g grant, authURL string, env []string) (*oauth.Proxy, error) {
	// Claude updates credentials in place when it renews. Replace retained
	// state from the read-only seed, not the other way around.
	path := filepath.Join(configDir, credentialFile)
	if err := writeGrant(path, g); err != nil {
		return nil, err
	}

	client := oauth.NewHTTPClient(oauth.HTTPClientOptions{Timeout: 90 * time.Second, DisableProxy: true})
	return oauth.NewProxy(oauth.ProxyOptions{
		Host: "platform.claude.com", Path: "/v1/oauth/token",
		Match: func(contentType string, body []byte) bool { return matchesRefresh(g.RefreshToken, contentType, body) },
		Renew: func(ctx context.Context) (oauth.TokenResponse, error) {
			var tok oauth.TokenResponse
			current, err := readGrant(path)
			if err != nil {
				return tok, err
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, authURL, nil)
			if err != nil {
				return tok, err
			}
			req.Header.Set("Authorization", "Bearer "+g.RefreshToken)
			req.Header.Set(generationHeader, current.generation())
			resp, err := client.Do(req)
			if err != nil {
				return tok, err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return tok, errors.New("host Claude Code renewal unavailable")
			}
			err = json.NewDecoder(resp.Body).Decode(&tok)
			return tok, err
		},
	}, env)
}

func matchesRefresh(dummy, contentType string, body []byte) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "application/json" {
		return false
	}
	var refresh struct {
		GrantType    string `json:"grant_type"`
		RefreshToken string `json:"refresh_token"`
	}
	return json.Unmarshal(body, &refresh) == nil && refresh.GrantType == "refresh_token" &&
		subtle.ConstantTimeCompare([]byte(refresh.RefreshToken), []byte(dummy)) == 1
}
