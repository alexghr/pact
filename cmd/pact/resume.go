package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/alexghr/pact/internal/daemon"
)

type resumeOptions struct {
	configPath string
	detach     bool
	sessionID  int64
}

type attachOptions struct {
	configPath string
	sessionID  int64
}

var resumeUsage = "resume [--config PATH] --detach [SESSION_ID]"
var attachUsage = "attach [--config PATH] [SESSION_ID]"

func resumeSession(ctx context.Context, args []string) error {
	opts, err := parseResumeOptions(args, os.Stderr)
	if err != nil {
		return err
	}

	return daemon.Resume(ctx, opts.sessionID, opts.configPath, opts.detach)
}

func attachSession(ctx context.Context, args []string) error {
	opts, err := parseAttachOptions(args, os.Stderr)
	if err != nil {
		return err
	}

	return daemon.Attach(ctx, opts.sessionID)
}

func parseResumeOptions(args []string, out io.Writer) (resumeOptions, error) {
	var opts resumeOptions

	flags := flag.NewFlagSet("pact resume", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		printUsage(out, resumeUsage)
		flags.PrintDefaults()
	}

	addConfigPathFlag(flags, &opts.configPath)

	flags.BoolVar(&opts.detach, "detach", false, "Return without attaching")
	flags.BoolVar(&opts.detach, "d", false, "Alias for --detach")

	if err := flags.Parse(args); err != nil {
		return opts, err
	}

	if arg := flags.Arg(0); arg != "" {
		id, err := strconv.ParseInt(arg, 10, 64)
		if err != nil || id <= 0 {
			return opts, fmt.Errorf("session ID must be a positive integer")
		}

		opts.sessionID = id
	}

	return opts, nil
}

func parseAttachOptions(args []string, out io.Writer) (attachOptions, error) {
	var opts attachOptions

	flags := flag.NewFlagSet("pact attach", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		printUsage(out, "pact", attachUsage)
		flags.PrintDefaults()
	}

	addConfigPathFlag(flags, &opts.configPath)

	if err := flags.Parse(args); err != nil {
		return opts, err
	}

	if arg := flags.Arg(0); arg != "" {
		id, err := strconv.ParseInt(arg, 10, 64)
		if err != nil || id <= 0 {
			return opts, fmt.Errorf("session ID must be a positive integer")
		}

		opts.sessionID = id
	} else {
		return opts, fmt.Errorf("missing sessionID")
	}

	return opts, nil
}
