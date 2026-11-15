package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/alexghr/pact/internal/daemon"
)

type daemonOptions struct {
	configPath string
}

var daemonUsage = "daemon [--config PATH]"

func serveDaemon(ctx context.Context, args []string) error {
	opts, err := parseDaemonOptions(args, os.Stderr)
	if err != nil {
		return err
	}

	cfg, err := loadConfig(opts.configPath)
	if err != nil {
		return err
	}

	return daemon.Serve(ctx, cfg)
}

func parseDaemonOptions(args []string, out io.Writer) (daemonOptions, error) {
	var opts daemonOptions

	flags := flag.NewFlagSet("pact daemon", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		printUsage(out, daemonUsage)
		flags.PrintDefaults()
	}

	addConfigPathFlag(flags, &opts.configPath)

	if err := flags.Parse(args); err != nil {
		return opts, err
	}

	if flags.NArg() != 0 {
		return opts, fmt.Errorf("unexpected argument: %s", flags.Arg(0))
	}

	return opts, nil
}
