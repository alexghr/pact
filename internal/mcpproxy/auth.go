package mcpproxy

import (
	"errors"
	"maps"
	"net/http"
	"os"
	"strings"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/httpproxy"
	"github.com/alexghr/pact/internal/mcpoauth"
)

// NewAuthenticator selects OAuth, a literal token, or a token file in that order.
// Credential files and OAuth grants are read per request so login, logout, and
// token rotation take effect in running sessions. The returned close function
// drains any active OAuth refresh and is always non-nil.
func NewAuthenticator(cfg config.HostConfig, name string) (httpproxy.Authenticator, func(), error) {
	server, ok := cfg.MCP[name]
	if !ok {
		return nil, nil, errors.New("unknown MCP server")
	}

	auth, closeFn, err := newAuthFunc(cfg, name, server)
	if err != nil {
		return nil, nil, err
	}
	if len(server.Headers) == 0 {
		return auth, closeFn, nil
	}

	headers := maps.Clone(server.Headers)
	return func(r *http.Request) error {
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		if auth != nil {
			return auth(r)
		}
		return nil
	}, closeFn, nil
}

func newAuthFunc(cfg config.HostConfig, name string, server config.MCPServer) (httpproxy.Authenticator, func(), error) {
	if server.OAuth != nil {
		client, err := mcpoauth.New(cfg, name)
		if err != nil {
			return nil, nil, err
		}
		return client.Authenticate, client.Close, nil
	}
	if server.Token != "" {
		token, err := cleanToken(server.Token)
		if err != nil {
			return nil, nil, err
		}
		return func(r *http.Request) error {
			r.Header.Set("Authorization", "Bearer "+token)
			return nil
		}, func() {}, nil
	}
	if server.TokenFile != "" {
		readToken := func() (string, error) {
			data, err := os.ReadFile(server.TokenFile)
			if err != nil {
				return "", errors.New("cannot read tokenFile")
			}
			return cleanToken(string(data))
		}
		if _, err := readToken(); err != nil {
			return nil, nil, err
		}
		return func(r *http.Request) error {
			token, err := readToken()
			if err != nil {
				return err
			}
			r.Header.Set("Authorization", "Bearer "+token)
			return nil
		}, func() {}, nil
	}
	return nil, func() {}, nil
}

func cleanToken(raw string) (string, error) {
	token := strings.TrimSpace(raw)
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return "", errors.New("token must be nonempty and contain no line breaks")
	}
	return token, nil
}
