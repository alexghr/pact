// Package agy adapts Pact launch options to the Antigravity CLI.
package agy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/alexghr/pact/internal/harness"
)

func Run(ctx context.Context, options harness.Options) error {
	if err := stageOnboarding(stateDir, onboardingMountPath); err != nil {
		return err
	}

	// Container isolation enforces host filesystem and credential boundaries,
	// so agy runs unattended without pausing on interactive tool approvals.
	args := []string{"--dangerously-skip-permissions"}
	if options.Model != "" {
		args = append(args, "--model", options.Model)
	}
	if options.Effort != "" {
		args = append(args, "--effort", options.Effort)
	}
	if _, err := os.Stat(settingsMountPath); err == nil {
		args = append(args, "--settings", settingsMountPath)
	}
	if options.BackendRef != "" {
		args = append(args, "--conversation", options.BackendRef)
	} else if options.Prompt != "" {
		args = append(args, "--prompt-interactive", options.Prompt)
	}
	return harness.RunTerminal(ctx, "agy", args)
}

// stageOnboarding copies the host-mirrored onboarding marker into the session
// volume so agy skips first-run onboarding while keeping cache/ writable.
func stageOnboarding(baseStateDir, source string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return fmt.Errorf("read Antigravity onboarding snapshot: %w", err)
	}
	target := filepath.Join(baseStateDir, "antigravity-cli", onboardingFile)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return fmt.Errorf("create Antigravity cache directory: %w", err)
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove stale Antigravity onboarding state: %w", err)
	}
	if err := os.WriteFile(target, data, 0o600); err != nil {
		return fmt.Errorf("write Antigravity onboarding state: %w", err)
	}
	return nil
}
