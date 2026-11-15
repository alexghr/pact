package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/alexghr/pact/internal/approval"
)

type approvalOptions struct {
	configPath string
	socket     string
	macOS      bool
}

var approvalUsage = "approvals [--config PATH] [--socket SOCKET] [--macos]"

func serveApprovals(ctx context.Context, args []string) error {
	opts, err := parseApprovalOptions(args, os.Stderr)
	if err != nil {
		return err
	}

	cfg, err := loadConfig(opts.configPath)
	if err != nil {
		return err
	}

	if opts.socket == "" {
		opts.socket = cfg.Approvals.Socket
	}

	if opts.socket == "" {
		return errors.New("set approvals.socket in the Pact config or pass --socket PATH")
	}

	socket, err := filepath.Abs(opts.socket)
	if err != nil {
		return err
	}

	if opts.macOS {
		return approval.ServeMacOS(ctx, socket, os.Stdout)
	} else {
		// Reopen stdin so closing it can interrupt a terminal read on shutdown.
		input, err := os.Open("/dev/stdin")
		if err != nil {
			return err
		}

		return approval.Serve(ctx, socket, input, os.Stdout)
	}
}

func parseApprovalOptions(args []string, out io.Writer) (approvalOptions, error) {
	var opts approvalOptions

	flags := flag.NewFlagSet("pact approvals", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		printUsage(out, approvalUsage)
		flags.PrintDefaults()
	}

	addConfigPathFlag(flags, &opts.configPath)
	flags.StringVar(&opts.socket, "socket", "", "Unix socket to listen on (default: approvals.socket in the Pact config)")
	flags.BoolVar(&opts.macOS, "macos", false, "Use MacOS dialogs")

	if err := flags.Parse(args); err != nil {
		return opts, err
	}

	if flags.NArg() != 0 {
		return opts, fmt.Errorf("unexpected argument: %s", flags.Arg(0))
	}

	return opts, nil
}
