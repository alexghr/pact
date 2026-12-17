package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/alexghr/pact/internal/cli"
	"github.com/alexghr/pact/internal/state"
	"github.com/alexghr/pact/internal/view"
)

type listSessionsOptions struct {
	configPath string
	filter     state.SessionFilter
	json       bool
}

type showSessionOptions struct {
	configPath string
	sessionID  int64
	json       bool
}

var listSessionsUsage = "sessions|s list|ls [--config PATH] [--workspace PATH] [--status STATUS] [--since TIME] [--all] [--json]"
var showSessionsUsage = "sessions|s show|sh ID [--config PATH] [--json]"

func manageSessions(ctx context.Context, args []string) error {
	if len(args) == 0 {
		printUsage(os.Stderr, listSessionsUsage, showSessionsUsage)
		return flag.ErrHelp
	}

	switch cli.ResolveSubcommand("sessions", args[0]) {
	case "help":
		printUsage(os.Stderr, listSessionsUsage, showSessionsUsage)
		return flag.ErrHelp
	case "list":
		return listSessions(ctx, args[1:])
	case "show":
		return showSession(ctx, args[1:])
	default:
		return fmt.Errorf("unknown sessions command %q", args[0])
	}
}

func listSessions(ctx context.Context, args []string) (runErr error) {
	opts, err := parseListSessionsOptions(args, os.Stderr)
	if err != nil {
		return err
	}

	cfg, err := loadConfig(opts.configPath)
	if err != nil {
		return err
	}

	store, err := state.Open(ctx, cfg.DatabasePath)
	if err != nil {
		return err
	}

	defer func() { runErr = errors.Join(runErr, store.Close()) }()

	records, err := store.Sessions(ctx, opts.filter)
	if err != nil {
		return err
	}

	sessionIDs := make([]int64, len(records))
	for i, rec := range records {
		sessionIDs[i] = rec.ID
	}
	inboxes, err := store.SessionInboxes(ctx, sessionIDs)
	if err != nil {
		return err
	}

	return view.WriteSessionList(os.Stdout, records, inboxes, opts.json)
}

func showSession(ctx context.Context, args []string) (runErr error) {
	opts, err := parseShowSessionOptions(args, os.Stderr)
	if err != nil {
		return err
	}

	cfg, err := loadConfig(opts.configPath)
	if err != nil {
		return err
	}

	store, err := state.Open(ctx, cfg.DatabasePath)
	if err != nil {
		return err
	}

	defer func() { runErr = errors.Join(runErr, store.Close()) }()

	rec, err := store.Session(ctx, opts.sessionID)
	if err != nil {
		return err
	}

	var linked *state.SessionInbox
	if info, ok, err := store.SessionInbox(ctx, rec.ID); err != nil {
		return err
	} else if ok {
		linked = &info
	}

	var blocking *state.UnfinishedExecution
	if !opts.json {
		if exec, ok, err := store.UnfinishedSessionExecution(ctx, rec.ID); err == nil && ok && exec.ID != rec.ExecutionID {
			blocking = &exec
		}
	}

	return view.WriteSessionShow(os.Stdout, rec, linked, blocking, opts.json)
}

func parseListSessionsOptions(args []string, out io.Writer) (listSessionsOptions, error) {
	var cfg listSessionsOptions
	var workspace, since string
	var statuses []string
	var all bool

	flags := flag.NewFlagSet("pact sessions list", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		printUsage(out, listSessionsUsage)
		flags.PrintDefaults()
	}

	addConfigPathFlag(flags, &cfg.configPath)
	flags.BoolVar(&cfg.json, "json", false, "Print machine-readable JSON")
	cli.AliasFlag(flags, "json", "j")
	flags.StringVar(&workspace, "workspace", "", "Filter by host workspace (default: all workspaces)")
	cli.AliasFlag(flags, "workspace", "w")
	flags.BoolVar(&all, "all", false, "Show all sessions, including finished ones")
	cli.AliasFlag(flags, "all", "a")
	flags.Func("status", "Filter by `status` (repeatable or comma-separated: starting, running, stopUnconfirmed, succeeded, failed, startupFailed, interrupted)", func(v string) error {
		statuses = append(statuses, v)
		return nil
	})
	flags.Func("since", "Show sessions updated since `time` (e.g. today, yesterday, 2h, 7d, YYYY-MM-DD, RFC3339)", func(v string) error {
		if strings.TrimSpace(v) == "" {
			return errors.New("since value must not be empty")
		}
		since = v
		return nil
	})
	cli.AliasFlag(flags, "since", "s")

	if err := flags.Parse(args); err != nil {
		return cfg, err
	}

	if flags.NArg() != 0 {
		return cfg, fmt.Errorf("unexpected argument: %s", flags.Arg(0))
	}

	if workspace != "" {
		var err error
		workspace, err = filepath.Abs(workspace)
		if err != nil {
			return cfg, err
		}

		workspace, err = filepath.EvalSymlinks(workspace)
		if err != nil {
			return cfg, fmt.Errorf("resolve workspace: %w", err)
		}
	}

	filter, err := state.BuildSessionFilter(workspace, statuses, since, all, time.Now())
	if err != nil {
		return cfg, err
	}
	cfg.filter = filter

	return cfg, nil
}

func parseShowSessionOptions(args []string, out io.Writer) (showSessionOptions, error) {
	var cfg showSessionOptions

	flags := flag.NewFlagSet("pact sessions show", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		printUsage(out, showSessionsUsage)
		flags.PrintDefaults()
	}

	addConfigPathFlag(flags, &cfg.configPath)
	flags.BoolVar(&cfg.json, "json", false, "Print machine-readable JSON")
	cli.AliasFlag(flags, "json", "j")

	var rawID string
	parseArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		rawID = args[0]
		parseArgs = args[1:]
	}

	if err := flags.Parse(parseArgs); err != nil {
		return cfg, err
	}

	if rawID == "" {
		if flags.NArg() == 0 {
			return cfg, errors.New("a session ID is required")
		}
		if flags.NArg() > 1 {
			return cfg, fmt.Errorf("unexpected argument: %s", flags.Arg(1))
		}
		rawID = flags.Arg(0)
	} else if flags.NArg() != 0 {
		return cfg, fmt.Errorf("unexpected argument: %s", flags.Arg(0))
	}

	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 {
		return cfg, errors.New("a session ID is required")
	}
	cfg.sessionID = id

	return cfg, nil
}
