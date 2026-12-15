package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/alexghr/pact/internal/cli"
	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/mcpoauth"
)

var (
	mcpLoginUsage  = "mcp|m login [--config PATH] NAME"
	mcpLogoutUsage = "mcp|m logout [--config PATH] NAME"
	mcpStatusUsage = "mcp|m status|st [--config PATH] [NAME]"
)

type mcpCommandOptions struct {
	configPath string
	name       string
}

func manageMCP(ctx context.Context, args []string) error {
	if len(args) == 0 {
		printUsage(os.Stderr, mcpLoginUsage, mcpLogoutUsage, mcpStatusUsage)
		return flag.ErrHelp
	}

	switch cli.ResolveSubcommand("mcp", args[0]) {
	case "help":
		printUsage(os.Stderr, mcpLoginUsage, mcpLogoutUsage, mcpStatusUsage)
		return flag.ErrHelp
	case "login":
		return loginMCP(ctx, args[1:])
	case "logout":
		return logoutMCP(ctx, args[1:])
	case "status":
		return statusMCP(args[1:])
	default:
		return fmt.Errorf("unknown mcp command %q", args[0])
	}
}

func loginMCP(ctx context.Context, args []string) error {
	opts, err := parseMCPOptions("login", mcpLoginUsage, true, args, os.Stderr)
	if err != nil {
		return err
	}
	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return fmt.Errorf("load host config: %w", err)
	}
	server, ok := cfg.MCP[opts.name]
	if !ok || server.OAuth == nil {
		return fmt.Errorf("mcp.%s must configure oauth", opts.name)
	}
	client, err := mcpoauth.New(cfg, opts.name)
	if err != nil {
		return fmt.Errorf("mcp.%s: %w", opts.name, err)
	}
	defer client.Close()

	// Reopen stdin so canceling a login can interrupt its pending read.
	input, err := os.Open("/dev/stdin")
	if err != nil {
		return err
	}
	if err := client.Login(ctx, input, os.Stdout); err != nil {
		return fmt.Errorf("mcp.%s: %w", opts.name, err)
	}
	_, err = fmt.Fprintf(os.Stdout, "Signed in to %s.\n", opts.name)
	return err
}

func logoutMCP(ctx context.Context, args []string) error {
	opts, err := parseMCPOptions("logout", mcpLogoutUsage, true, args, os.Stderr)
	if err != nil {
		return err
	}
	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return fmt.Errorf("load host config: %w", err)
	}
	server, ok := cfg.MCP[opts.name]
	if !ok || server.OAuth == nil {
		return fmt.Errorf("mcp.%s must configure oauth", opts.name)
	}
	client, err := mcpoauth.New(cfg, opts.name)
	if err != nil {
		return fmt.Errorf("mcp.%s: %w", opts.name, err)
	}
	defer client.Close()

	if err := client.Logout(ctx); err != nil {
		return fmt.Errorf("mcp.%s: %w", opts.name, err)
	}
	_, err = fmt.Fprintf(os.Stdout, "Signed out of %s.\n", opts.name)
	return err
}

func statusMCP(args []string) error {
	opts, err := parseMCPOptions("status", mcpStatusUsage, false, args, os.Stderr)
	if err != nil {
		return err
	}
	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return fmt.Errorf("load host config: %w", err)
	}

	var names []string
	if opts.name != "" {
		server, ok := cfg.MCP[opts.name]
		if !ok || server.OAuth == nil {
			return fmt.Errorf("mcp.%s must configure oauth", opts.name)
		}
		names = []string{opts.name}
	} else {
		for _, name := range slices.Sorted(maps.Keys(cfg.MCP)) {
			if cfg.MCP[name].OAuth != nil {
				names = append(names, name)
			}
		}
		if len(names) == 0 {
			_, err := fmt.Fprintln(os.Stdout, "No OAuth MCP servers configured.")
			return err
		}
	}

	for _, name := range names {
		client, err := mcpoauth.New(cfg, name)
		if err != nil {
			return fmt.Errorf("mcp.%s: %w", name, err)
		}
		status := client.Status()
		client.Close()
		if _, err := fmt.Fprintf(os.Stdout, "%s: %s\n", name, status.Message); err != nil {
			return err
		}
	}
	return nil
}

func parseMCPOptions(action, usage string, requireName bool, args []string, out io.Writer) (mcpCommandOptions, error) {
	var opts mcpCommandOptions

	flags := flag.NewFlagSet("pact mcp "+action, flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		printUsage(out, usage)
		flags.PrintDefaults()
	}

	addConfigPathFlag(flags, &opts.configPath)

	parseArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		opts.name = args[0]
		parseArgs = args[1:]
	}

	if err := flags.Parse(parseArgs); err != nil {
		return opts, err
	}

	if opts.name == "" {
		if flags.NArg() > 1 {
			return opts, fmt.Errorf("unexpected argument: %s", flags.Arg(1))
		}
		if flags.NArg() == 1 {
			opts.name = flags.Arg(0)
		} else if requireName {
			flags.Usage()
			return opts, errors.New("expected one configured MCP server name")
		}
	} else if flags.NArg() != 0 {
		return opts, fmt.Errorf("unexpected argument: %s", flags.Arg(0))
	}

	return opts, nil
}
