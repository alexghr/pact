package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/alexghr/pact/internal/daemon"
	"github.com/alexghr/pact/internal/session"
)

type setupOptions struct {
	configPath string
	harness    string
}

var setupUsage = "setup [--config PATH] agy"

func setupHarness(ctx context.Context, args []string) error {
	opts, err := parseSetupOptions(args, os.Stderr)
	if err != nil {
		return err
	}

	return daemon.Setup(ctx, opts.harness, opts.configPath)
}

func parseSetupOptions(args []string, out io.Writer) (setupOptions, error) {
	var opts setupOptions

	flags := flag.NewFlagSet("pact setup", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		printUsage(out, setupUsage)
		flags.PrintDefaults()
	}

	addConfigPathFlag(flags, &opts.configPath)

	if len(args) == 0 {
		flags.Usage()
		return opts, errors.New("harness name is required (expected agy)")
	}

	parseArgs := args
	if !strings.HasPrefix(args[0], "-") {
		opts.harness = args[0]
		parseArgs = args[1:]
	}

	if err := flags.Parse(parseArgs); err != nil {
		return opts, err
	}

	if opts.harness == "" {
		if flags.NArg() != 1 {
			flags.Usage()
			return opts, errors.New("harness name is required (expected agy)")
		}
		opts.harness = flags.Arg(0)
	} else if flags.NArg() != 0 {
		return opts, fmt.Errorf("unexpected argument: %s", flags.Arg(0))
	}

	if err := session.ValidateSetupBackend(opts.harness); err != nil {
		return opts, err
	}

	return opts, nil
}
