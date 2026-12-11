package session

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/state"
)

func newWorkspacePath(root string) (string, error) {
	root, err := config.CanonicalPath(root)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, strings.ToLower(rand.Text())), nil
}

// The catalogue records allocation intent before touching this directory.
func allocateWorkspace(ctx context.Context, store *state.Store, w state.Workspace) error {
	if err := os.MkdirAll(filepath.Dir(w.Path), 0700); err != nil {
		return fmt.Errorf("create workspace storage: %w", err)
	}
	if err := os.Mkdir(w.Path, 0700); err != nil {
		return err
	}
	w.Status = state.WorkspaceReady
	return store.UpdateWorkspace(ctx, w)
}

func checkWorkspace(w state.Workspace) error {
	if w.Status != state.WorkspaceReady {
		return fmt.Errorf("workspace %s is %s; inspect the session and recover it explicitly", w.Path, w.Status)
	}
	path, err := resolveWorkspace(w.Path)
	if err != nil {
		return fmt.Errorf("saved workspace needs recovery: %w", err)
	}
	if path != w.Path {
		return errors.New("saved workspace now resolves to a different directory; restore its original location before resuming")
	}
	return nil
}

// protectClaudeProfile refuses overlaps even before setup creates the grant,
// so an already-running worker cannot see credentials saved by later setup.
func protectClaudeProfile(harnessRoot, workspace string) (string, error) {
	root, err := config.CanonicalPath(workspace)
	if err != nil {
		return "", fmt.Errorf("resolve workspace: %w", err)
	}
	dir, err := config.CanonicalPath(filepath.Join(harnessRoot, "claude"))
	if err != nil {
		return "", fmt.Errorf("resolve Claude Code profile root: %w", err)
	}
	fromWorkspace, err := filepath.Rel(root, dir)
	if err != nil {
		return "", err
	}
	fromProfile, err := filepath.Rel(dir, root)
	if err != nil {
		return "", err
	}
	if filepath.IsLocal(fromWorkspace) || filepath.IsLocal(fromProfile) {
		return "", errors.New("mounted workspace must not overlap the host Claude credential directory")
	}
	return dir, nil
}

func resolveWorkspace(workspace string) (string, error) {
	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return "", err
	}
	workspace, err = filepath.EvalSymlinks(workspace)
	if err != nil {
		return "", fmt.Errorf("resolve workspace: %w", err)
	}
	info, err := os.Stat(workspace)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("workspace must be a directory")
	}
	return workspace, nil
}
