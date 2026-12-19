// Package pi adapts Pact runs to Pi's native CLI and extensions.
package pi

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/alexghr/pact/internal/harness"
)

//go:embed extension.ts
var extension []byte

// Run keeps Pi attached to the container terminal; the daemon owns the PTY.
func Run(ctx context.Context, options harness.Options, instructions, bindingURL, authURL string) error {
	if options.BackendRef != "" {
		info, err := os.Stat(options.BackendRef)
		if err != nil {
			return fmt.Errorf("open saved Pi session: %w", err)
		}
		// Pi creates a new conversation for a missing or empty --session file.
		// An explicit Pact resume must never silently select a new conversation.
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("saved Pi session %q is not a nonempty file", options.BackendRef)
		}
	}
	auth, err := os.ReadFile(authSeed)
	if err != nil {
		return fmt.Errorf("read Pi login snapshot: %w", err)
	}
	authPath := filepath.Join(stateDir, "auth.json")
	if err := os.Remove(authPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.WriteFile(authPath, auth, 0600); err != nil {
		return err
	}

	dir, err := os.MkdirTemp("", "pact-pi-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path, stopPermissions, err := PrepareExtension(dir, options, bindingURL, authURL)
	if err != nil {
		return err
	}
	defer stopPermissions()
	bundled, err := os.ReadFile("/etc/pi/extensions.json")
	if err != nil {
		return fmt.Errorf("read bundled Pi extensions: %w", err)
	}
	var extensions []string
	if err := json.Unmarshal(bundled, &extensions); err != nil {
		return fmt.Errorf("decode bundled Pi extensions: %w", err)
	}

	args := buildArgs(options, instructions, path, "/etc/pi/skills", extensions)
	return harness.RunTerminal(ctx, "pi", args)
}

func buildArgs(options harness.Options, instructions, extensionPath, skillDir string, extensions []string) []string {
	systemPrompt := harness.AppendSystemPrompt(instructions, options.SystemPrompt)
	args := []string{"--extension", extensionPath, "--append-system-prompt", systemPrompt}
	if skillDir != "" {
		args = append(args, "--skill", skillDir)
	}
	for _, extension := range extensions {
		args = append(args, "--extension", extension)
	}
	if options.Model != "" {
		args = append(args, "--model", options.Model)
	}
	if options.Effort != "" {
		args = append(args, "--thinking", options.Effort)
	}
	if options.BackendRef != "" {
		args = append(args, "--session", options.BackendRef)
	}
	return args
}

// PrepareExtension writes the invocation-private Pi integration. The caller
// stops its permission evaluator after Pi exits.
func PrepareExtension(dir string, options harness.Options, bindingURL, authURL string) (_ string, _ func(), err error) {
	permissionsURL, stop, err := servePermissions(options.Permissions)
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if err != nil {
			stop()
		}
	}()
	data, err := json.Marshal(struct {
		harness.Options
		BindingURL     string `json:"bindingURL"`
		AuthURL        string `json:"authURL"`
		PermissionsURL string `json:"permissionsURL,omitempty"`
	}{options, bindingURL, authURL, permissionsURL})
	if err != nil {
		return "", nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "options.json"), data, 0600); err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, "pact.ts")
	if err := os.WriteFile(path, extension, 0600); err != nil {
		return "", nil, err
	}
	return path, stop, nil
}
