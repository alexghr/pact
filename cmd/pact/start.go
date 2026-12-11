package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/alexghr/pact/internal/daemon"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/session"
)

type startOptions struct {
	configPath            string
	detach, dind, hostNet bool
	model, effort, prompt string
	harness               harness.Name
	workspace             string
	staff                 string
	chief                 bool
}

var startUsage = "start [--config PATH] [--harness agy|claude|pi] [--detach] [--prompt TEXT] [--workspace PATH | --staff NAME | --chief] [--model MODEL] [--effort EFFORT]"

func startSession(ctx context.Context, args []string) error {
	opts, err := parseStartOptions(args, os.Stderr)
	if err != nil {
		return err
	}

	workspace, err := resolveWorkspace(opts.workspace)
	if err != nil {
		return err
	}

	return daemon.Start(ctx, daemon.StartOptions{
		Session: session.Options{
			Workspace:    workspace,
			Title:        "Interactive session",
			Backend:      opts.harness,
			Model:        opts.model,
			Effort:       opts.effort,
			Prompt:       opts.prompt,
			ConfigPath:   opts.configPath,
			Capabilities: session.Capabilities{DIND: opts.dind, HostNetwork: opts.hostNet},
		},
		Staff:  opts.staff,
		Chief:  opts.chief,
		Detach: opts.detach,
	})
}

func parseStartOptions(args []string, out io.Writer) (startOptions, error) {
	var opts startOptions

	flags := flag.NewFlagSet("pact start", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		printUsage(out, startUsage)
		flags.PrintDefaults()
	}

	addConfigPathFlag(flags, &opts.configPath)

	flags.BoolVar(&opts.detach, "detach", false, "Return without attaching")
	flags.BoolVar(&opts.detach, "d", false, "Alias for --detach")

	flags.BoolVar(&opts.dind, "dind", false, "Give the agent a dedicated Docker-in-Docker daemon")
	flags.BoolVar(&opts.hostNet, "hostnet", false, "Run the container on the host's network")

	var rawHarness string
	flags.StringVar(&rawHarness, "harness", "", "Agent harness (agy, claude, or pi; default: config defaultHarness or pi)")
	flags.StringVar(&opts.model, "model", "", "Model ID (omit to use the harness default)")
	flags.StringVar(&opts.model, "m", opts.model, "Alias for --model")

	flags.StringVar(&opts.effort, "effort", "", "Reasoning effort (omit to use the model default)")
	flags.StringVar(&opts.effort, "e", opts.effort, "Alias for --effort")

	flags.StringVar(&opts.prompt, "prompt", "", "Initial task input (not replayed on resume)")
	flags.StringVar(&opts.prompt, "p", "", "Alias for --prompt")

	flags.StringVar(&opts.workspace, "workspace", "", "Use an existing workspace directory (default: a fresh managed workspace)")
	flags.StringVar(&opts.workspace, "w", "", "Alias for --workspace")
	flags.StringVar(&opts.staff, "staff", "", "Start a session in the named staff member's workspace")
	flags.BoolVar(&opts.chief, "chief", false, "Start a session in the Chief's workspace")

	if err := flags.Parse(args); err != nil {
		return opts, err
	}

	if flags.NArg() != 0 {
		return opts, fmt.Errorf("unexpected argument: %s", flags.Arg(0))
	}

	var staffSet, workspaceSet bool
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "staff":
			staffSet = true
		case "w", "workspace":
			workspaceSet = true
		}
	})
	if (staffSet && opts.chief) || (workspaceSet && (staffSet || opts.chief)) {
		return opts, fmt.Errorf("--workspace, --staff, and --chief are mutually exclusive")
	}
	if staffSet && opts.staff == "" {
		return opts, fmt.Errorf("--staff requires a name")
	}

	if rawHarness != "" {
		parsed, err := harness.ParseName(rawHarness)
		if err != nil {
			return opts, err
		}
		opts.harness = parsed
	}
	return opts, nil
}

func resolveWorkspace(workspace string) (string, error) {
	if workspace == "" {
		return "", nil
	}

	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return "", err
	}

	workspace, err = filepath.EvalSymlinks(workspace)
	if err != nil {
		return "", fmt.Errorf("resolve workspace: %w", err)
	}

	info, err := os.Stat(workspace)
	if err != nil {
		return "", err
	}

	if !info.IsDir() {
		return "", fmt.Errorf("workspace must be a directory")
	}

	return workspace, nil
}
