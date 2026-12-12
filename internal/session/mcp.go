package session

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/hostbridge"
	"github.com/alexghr/pact/internal/mcpproxy"
)

func mcpServers(cfg config.HostConfig, matcher *harness.PermissionMatcher) ([]hostbridge.Server, func(), error) {
	names := slices.Sorted(maps.Keys(cfg.MCP))
	servers := make([]hostbridge.Server, 0, len(names))
	closers := make([]func(), 0, len(names))
	closeAll := func() {
		for _, closeFn := range closers {
			closeFn()
		}
	}
	for _, name := range names {
		if !matcher.AllowsMCPServer(name) {
			continue
		}
		server := cfg.MCP[name]
		authenticate, closeAuth, err := mcpproxy.NewAuthenticator(cfg, name)
		if err != nil {
			closeAll()
			return nil, nil, fmt.Errorf("mcp.%s: %w", name, err)
		}
		closers = append(closers, closeAuth)

		serverName := name
		proxy, err := mcpproxy.New(server.URL, authenticate, func(tool string) bool {
			return matcher.AllowsMCP(serverName, tool)
		})
		if err != nil {
			closeAll()
			return nil, nil, fmt.Errorf("mcp.%s: %w", name, err)
		}
		servers = append(servers, hostbridge.Server{Path: "/mcp/" + name, Handler: proxy})
	}
	return servers, closeAll, nil
}

// prepareOAuthStorage enforces the explicit -w workspace boundary at session
// start and pins cfg.OAuthDir to its canonical host path before authenticators
// open grant or lock files.
func prepareOAuthStorage(cfg *config.HostConfig, workspace string) error {
	hasOAuth := false
	for _, server := range cfg.MCP {
		if server.OAuth != nil {
			hasOAuth = true
			break
		}
	}
	if !hasOAuth {
		return nil
	}
	if cfg.OAuthDir == "" {
		return errors.New("oauthDir is required for OAuth MCP servers")
	}
	root, err := config.CanonicalPath(workspace)
	if err != nil {
		return fmt.Errorf("resolve workspace: %w", err)
	}
	dir, err := config.CanonicalPath(cfg.OAuthDir)
	if err != nil {
		return fmt.Errorf("resolve oauthDir: %w", err)
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || filepath.IsLocal(rel) {
		return errors.New("OAuth credentials must be outside the mounted workspace")
	}
	cfg.OAuthDir = dir
	return nil
}
