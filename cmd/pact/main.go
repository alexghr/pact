package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/alexghr/pact/internal/cli"
	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/version"
)

const versionUsage = "version|v"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()

	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(exitCode(err))
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch cli.ResolveCommand(args[0]) {
		case "version":
			_, err := fmt.Fprintf(os.Stdout, "pact %s\n", version.Version)
			return err
		case "sessions":
			return manageSessions(ctx, args[1:])
		case "inbox":
			return manageInbox(ctx, args[1:])
		case "events":
			return manageEvents(ctx, args[1:])
		case "resume":
			return resumeSession(ctx, args[1:])
		case "daemon":
			return serveDaemon(ctx, args[1:])
		case "start":
			return startSession(ctx, args[1:])
		case "attach":
			return attachSession(ctx, args[1:])
		case "setup":
			return setupHarness(ctx, args[1:])
		case "mcp":
			return manageMCP(ctx, args[1:])
		case "help":
			printUsage(os.Stderr,
				daemonUsage,
				setupUsage,
				startUsage,
				attachUsage,
				resumeUsage,
				listSessionsUsage,
				showSessionsUsage,
				addInboxUsage,
				listInboxUsage,
				showInboxUsage,
				dismissInboxUsage,
				publishEventUsage,
				listTriggersUsage,
				mcpLoginUsage,
				mcpLogoutUsage,
				mcpStatusUsage,
				versionUsage,
			)
			return nil
		default:
			if !strings.HasPrefix(args[0], "-") {
				return fmt.Errorf("unknown commands: %s", args[0])
			}
		}
	}

	return startSession(ctx, args)
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}

	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() > 0 {
		return exitErr.ExitCode()
	}

	return 1
}

func addConfigPathFlag(flags *flag.FlagSet, path *string) {
	flags.StringVar(path, "config", config.DefaultHostPath(),
		"Config file (default: $XDG_CONFIG_HOME/pact/config.yaml or ~/.config/pact/config.yaml)")
	cli.AliasFlag(flags, "config", "c")
}

func loadConfig(path string) (config.HostConfig, error) {
	if err := config.InitEmptyConfig(path); err != nil {
		return config.HostConfig{}, err
	}

	cfg, err := config.Load(path)
	if err != nil {
		return cfg, fmt.Errorf("load host config: %w", err)
	}

	return cfg, nil
}

func printUsage(out io.Writer, chunks ...string) {
	usage := "Usage: "
	padding := strings.Repeat(" ", len(usage))

	fmt.Fprintf(out, "%s", usage)
	for i, chunk := range chunks {
		if i > 0 {
			fmt.Fprintf(out, "%s", padding)
		}
		fmt.Fprintf(out, "pact %s\n", chunk)
	}
}
