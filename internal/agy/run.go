// Package agy adapts Pact launch options to the Antigravity CLI.
package agy

import (
	"context"

	"github.com/alexghr/pact/internal/harness"
)

func Run(ctx context.Context, options harness.Options) error {
	// Container isolation enforces host filesystem and credential boundaries,
	// so agy runs unattended without pausing on interactive tool approvals.
	args := []string{"--dangerously-skip-permissions"}
	if options.Model != "" {
		args = append(args, "--model", options.Model)
	}
	if options.Effort != "" {
		args = append(args, "--effort", options.Effort)
	}
	if options.BackendRef != "" {
		args = append(args, "--conversation", options.BackendRef)
	}
	if options.Prompt != "" {
		args = append(args, "--prompt-interactive", options.Prompt)
	}
	return harness.RunTerminal(ctx, "agy", args)
}
