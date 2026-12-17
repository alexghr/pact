package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/alexghr/pact/internal/cli"
	"github.com/alexghr/pact/internal/daemon"
)

type daemonOptions struct {
	configPath string
	logLevel   slog.Level
	logFormat  daemon.LogFormat
}

var daemonUsage = "daemon|d [--config PATH] [--log-level LEVEL] [--log-format text|json]"

func serveDaemon(ctx context.Context, args []string) error {
	opts, err := parseDaemonOptions(args, os.Stderr)
	if err != nil {
		return err
	}

	cfg, err := loadConfig(opts.configPath)
	if err != nil {
		return err
	}

	logger, err := daemon.NewLogger(os.Stderr, opts.logLevel, opts.logFormat)
	if err != nil {
		return err
	}
	slog.SetDefault(logger)

	return daemon.Serve(ctx, cfg, logger)
}

func parseDaemonOptions(args []string, out io.Writer) (daemonOptions, error) {
	opts := daemonOptions{
		logLevel:  slog.LevelInfo,
		logFormat: daemon.LogFormatText,
	}

	flags := flag.NewFlagSet("pact daemon", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		printUsage(out, daemonUsage)
		flags.PrintDefaults()
	}

	addConfigPathFlag(flags, &opts.configPath)

	var rawLevel, rawFormat string
	flags.StringVar(&rawLevel, "log-level", "info", "Minimum log level (debug, info, warn, error)")
	cli.AliasFlag(flags, "log-level", "l")
	flags.StringVar(&rawFormat, "log-format", string(daemon.LogFormatText), "Log output format (text or json)")
	cli.AliasFlag(flags, "log-format", "f")

	if err := flags.Parse(args); err != nil {
		return opts, err
	}

	if flags.NArg() != 0 {
		return opts, fmt.Errorf("unexpected argument: %s", flags.Arg(0))
	}

	level, err := daemon.ParseLogLevel(rawLevel)
	if err != nil {
		return opts, err
	}
	format, err := daemon.ParseLogFormat(rawFormat)
	if err != nil {
		return opts, err
	}
	opts.logLevel = level
	opts.logFormat = format

	return opts, nil
}
