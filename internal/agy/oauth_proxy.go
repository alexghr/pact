package agy

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/alexghr/pact/internal/oauth"
	"golang.org/x/oauth2"
)

func newOAuthProxy(authURL, dummyRefresh string, env []string) (*oauth.Proxy, error) {
	client := oauth.NewHTTPClient(oauth.HTTPClientOptions{DisableProxy: true, DisableKeepAlives: true})
	return oauth.NewProxy(oauth.ProxyOptions{
		Host: "oauth2.googleapis.com",
		Path: "/token",
		Match: func(_ string, body []byte) bool {
			form, err := url.ParseQuery(string(body))
			return err == nil && form.Get("grant_type") == "refresh_token" &&
				subtle.ConstantTimeCompare([]byte(form.Get("refresh_token")), []byte(dummyRefresh)) == 1
		},
		Renew: func(ctx context.Context) (oauth.TokenResponse, error) {
			ctx, cancel := context.WithTimeout(ctx, refreshTimeout+15*time.Second)
			defer cancel()
			tok, err := oauth.Refresh(ctx, client, oauth2.Config{
				Endpoint: oauth2.Endpoint{TokenURL: authURL},
			}, dummyRefresh)
			if err != nil {
				return oauth.TokenResponse{}, err
			}
			return oauth.TokenResponse{AccessToken: tok.AccessToken, TokenType: tok.Type(), ExpiresIn: tok.ExpiresIn}, nil
		},
	}, env)
}

func readProjectedRefreshToken(baseStateDir string) string {
	data, err := os.ReadFile(filepath.Join(baseStateDir, loginFile))
	if err != nil {
		return ""
	}
	var login projectedLogin
	if json.Unmarshal(data, &login) != nil {
		return ""
	}
	return login.Token.RefreshToken
}
