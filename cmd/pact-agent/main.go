// pact-agent dispatches Pact launch requests inside the agent container.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/alexghr/pact/internal/agy"
	"github.com/alexghr/pact/internal/claude"
	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/pi"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "pact-agent:", err)
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() > 0 {
			os.Exit(exit.ExitCode())
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("expected command")
	}

	switch args[0] {
	case "agy-hook":
		return agy.RunHook(ctx, args[1:], os.Stdin, os.Stdout)
	case "claude-hook":
		return claude.RunHook(ctx, args[1:], os.Stdin, os.Stdout)
	}

	backend, err := harness.ParseName(args[0])
	if err != nil {
		return err
	}
	if len(args) != 2 {
		return fmt.Errorf("expected backend and JSON launch options")
	}
	cfg, err := config.LoadAgent()
	if err != nil {
		return fmt.Errorf("load agent config: %w", err)
	}
	var options harness.Options
	if err := json.Unmarshal([]byte(args[1]), &options); err != nil {
		return fmt.Errorf("decode launch options: %w", err)
	}
	switch backend {
	case harness.Pi:
		instructions, err := os.ReadFile("/opt/pact/agent-instructions.md")
		if err != nil {
			return fmt.Errorf("read agent instructions: %w", err)
		}
		return pi.Run(ctx, options, string(instructions), cfg.BindingURL, cfg.AuthURL)
	case harness.Agy:
		return agy.Run(ctx, options, cfg.BindingURL, cfg.AuthURL)
	case harness.Claude:
		return claude.Run(ctx, options, cfg.BindingURL, cfg.AuthURL, cfg.ClaudeConfigDir)
	default:
		return fmt.Errorf("unsupported harness %q", args[0])
	}
}
