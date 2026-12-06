package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/alexghr/pact/internal/session"
	"github.com/alexghr/pact/internal/state"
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

var listSessionsUsage = "sessions list [--config PATH] [--workspace PATH] [--status STATUS] [--since TIME] [--all] [--json]"
var showSessionsUsage = "sessions show ID [--config PATH] [--json]"

func manageSessions(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "list":
			return listSessions(ctx, args[1:])
		case "show":
			return showSession(ctx, args[1:])
		default:
			return fmt.Errorf("unknown sessions command %q", args[0])
		}
	}

	return errors.New("usage: pact sessions list|show")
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

	store, err := session.OpenStore(ctx, cfg.DatabasePath)
	if err != nil {
		return err
	}

	defer func() { runErr = errors.Join(runErr, store.Close()) }()

	sessions, err := store.Sessions(ctx, opts.filter)
	if err != nil {
		return err
	}

	if opts.json {
		return json.NewEncoder(os.Stdout).Encode(sessions)
	}

	writer := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(writer, "SESSION\tHARNESS\tSTATUS\tUPDATED\tTITLE")
	for _, session := range sessions {
		fmt.Fprintf(writer, "%d\t%s\t%s\t%s\t%s\n", session.ID, session.Backend, session.Status,
			time.UnixMilli(session.UpdatedAt).UTC().Format(time.RFC3339), strings.Join(strings.Fields(session.Title), " "))
	}

	return writer.Flush()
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

	store, err := session.OpenStore(ctx, cfg.DatabasePath)
	if err != nil {
		return err
	}

	defer func() { runErr = errors.Join(runErr, store.Close()) }()

	session, err := store.Session(ctx, opts.sessionID)
	if err != nil {
		return err
	}

	if opts.json {
		return json.NewEncoder(os.Stdout).Encode(session)
	}

	fmt.Fprintf(os.Stdout, "Session: %d\nTitle: %s\nUpdated: %s\nWorkspace: %s\nHarness: %s\nBackend ref: %s\nStatus: %s\n",
		session.ID, session.Title, time.UnixMilli(session.UpdatedAt).UTC().Format(time.RFC3339), session.Workspace, session.Backend, session.BackendRef, session.Status)
	fmt.Fprintf(os.Stdout, "Workspace managed: %t\nWorkspace status: %s\n", session.WorkspaceManaged, session.WorkspaceStatus)

	if session.StopReason != "" {
		fmt.Fprintf(os.Stdout, "Stop reason: %s\nStopped: %s\n", session.StopReason, time.UnixMilli(session.StoppedAt).UTC().Format(time.RFC3339))
	}

	if session.Error != "" {
		fmt.Fprintln(os.Stdout, "Last error:", session.Error)
	}
	if blocking, ok, err := store.UnfinishedSessionExecution(ctx, session.ID); err == nil && ok && blocking.ID != session.ExecutionID {
		fmt.Fprintf(os.Stdout, "Blocking execution: %d (%s)\n", blocking.ID, blocking.Status)
		if blocking.Error != "" {
			fmt.Fprintln(os.Stdout, "Blocking error:", blocking.Error)
		}
	}

	return nil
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
	flags.StringVar(&workspace, "workspace", "", "Filter by host workspace (default: all workspaces)")
	flags.BoolVar(&all, "all", false, "Show all sessions, including finished ones")
	flags.BoolVar(&all, "a", false, "Alias for --all")
	flags.Func("status", "Filter by `status` (repeatable or comma-separated: starting, running, stopUnconfirmed, succeeded, failed, startupFailed, interrupted)", func(v string) error {
		statuses = append(statuses, v)
		return nil
	})
	setSince := func(v string) error {
		if strings.TrimSpace(v) == "" {
			return errors.New("since value must not be empty")
		}
		since = v
		return nil
	}
	flags.Func("since", "Show sessions updated since `time` (e.g. today, yesterday, 2h, 7d, YYYY-MM-DD, RFC3339)", setSince)
	flags.Func("s", "Alias for --since", setSince)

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

	if len(args) == 0 {
		return cfg, errors.New("a session ID is required")
	}

	id, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil || id <= 0 {
		return cfg, errors.New("a session ID is required")
	}
	cfg.sessionID = id

	flags := flag.NewFlagSet("pact sessions show", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.Usage = func() {
		printUsage(out, showSessionsUsage)
		flags.PrintDefaults()
	}

	addConfigPathFlag(flags, &cfg.configPath)
	flags.BoolVar(&cfg.json, "json", false, "Print machine-readable JSON")

	if err := flags.Parse(args[1:]); err != nil {
		return cfg, err
	}

	if flags.NArg() != 0 {
		return cfg, fmt.Errorf("unexpected argument: %s", flags.Arg(0))
	}

	return cfg, nil
}
