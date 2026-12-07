package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/inbox"
	"github.com/alexghr/pact/internal/session"
	"github.com/alexghr/pact/internal/state"
)

const (
	addInboxUsage    = "inbox add [--config PATH] [--target TARGET] [--harness agy|pi] [--model MODEL] [--effort LEVEL] [--request-key KEY] TEXT"
	listInboxUsage   = "inbox list [--config PATH] [--target TARGET] [--parent ID] [--status STATUS] [--since TIME] [--all] [--json]"
	showInboxUsage   = "inbox show [--config PATH] [--json] ID"
	statusInboxUsage = "inbox status [--config PATH] [--json]"
	enableInboxUsage = "inbox enable [--config PATH]"
	pauseInboxUsage  = "inbox pause [--config PATH]"
	retryInboxUsage  = "inbox retry [--config PATH] ID"
)

func manageInbox(ctx context.Context, args []string) (runErr error) {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		printUsage(os.Stderr, addInboxUsage, listInboxUsage, showInboxUsage,
			statusInboxUsage, enableInboxUsage, pauseInboxUsage, retryInboxUsage)
		return flag.ErrHelp
	}

	command := args[0]
	flags := flag.NewFlagSet("pact inbox "+command, flag.ContinueOnError)
	var configPath, requestKey, target, rawHarness, model, effort, since, usage string
	var harnessName harness.Name
	var parentID int64
	var statuses []string
	var all, asJSON bool
	addConfigPathFlag(flags, &configPath)
	switch command {
	case "add":
		usage = addInboxUsage
		flags.StringVar(&target, "target", state.InboxTargetChief, "Target queue (chief, worker, human, or staff name)")
		flags.StringVar(&rawHarness, "harness", "", "Override target harness (agy or pi)")
		flags.StringVar(&model, "model", "", "Override target model")
		flags.StringVar(&effort, "effort", "", "Override target reasoning effort")
		flags.Func("request-key", "Retry a submission without adding another item", func(key string) error {
			if key == "" {
				return errors.New("request key must not be empty")
			}
			requestKey = key
			return nil
		})
	case "list":
		usage = listInboxUsage
		flags.StringVar(&target, "target", "", "Filter items by target (chief, worker, human, or staff name)")
		flags.Func("parent", "Filter items by parent inbox item `ID`", func(v string) error {
			parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil || parsed <= 0 {
				return errors.New("parent must be a positive inbox item ID")
			}
			parentID = parsed
			return nil
		})
		flags.BoolVar(&all, "all", false, "Show all items, including completed, dismissed, failed, and interrupted")
		flags.BoolVar(&all, "a", false, "Alias for --all")
		flags.Func("status", "Filter by `status` (repeatable or comma-separated: queued, running, completed, dismissed, failed, interrupted)", func(v string) error {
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
		flags.Func("since", "Show items created since `time` (e.g. today, yesterday, 2h, 7d, YYYY-MM-DD, RFC3339)", setSince)
		flags.Func("s", "Alias for --since", setSince)
		flags.BoolVar(&asJSON, "json", false, "Print machine-readable JSON")
	case "show":
		usage = showInboxUsage
		flags.BoolVar(&asJSON, "json", false, "Print machine-readable JSON")
	case "status":
		usage = statusInboxUsage
		flags.BoolVar(&asJSON, "json", false, "Print machine-readable JSON")
	case "enable":
		usage = enableInboxUsage
	case "pause":
		usage = pauseInboxUsage
	case "retry":
		usage = retryInboxUsage
	default:
		return fmt.Errorf("unknown inbox command %q", command)
	}
	flags.Usage = func() {
		printUsage(flags.Output(), usage)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}

	var id int64
	var listFilter state.InboxFilter
	switch command {
	case "add":
		if flags.NArg() != 1 {
			return errors.New("one inbox item text argument is required")
		}
		if !state.IsValidInboxTarget(target) {
			return fmt.Errorf("invalid target %q (expected chief, worker, human, or staff name)", target)
		}
		if rawHarness != "" {
			var err error
			harnessName, err = harness.ParseName(rawHarness)
			if err != nil {
				return err
			}
		}
	case "list":
		if flags.NArg() != 0 {
			return fmt.Errorf("unexpected argument: %q", flags.Arg(0))
		}
		var err error
		listFilter, err = state.BuildInboxFilter(target, parentID, statuses, since, all, time.Now())
		if err != nil {
			return err
		}
	case "status", "enable", "pause":
		if flags.NArg() != 0 {
			return fmt.Errorf("unexpected argument: %q", flags.Arg(0))
		}
	case "show", "retry":
		parsed, err := strconv.ParseInt(flags.Arg(0), 10, 64)
		if flags.NArg() != 1 || err != nil || parsed <= 0 {
			return errors.New("one positive inbox item ID is required")
		}
		id = parsed
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
	}
	store, err := session.OpenStore(ctx, cfg.DatabasePath)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, store.Close()) }()

	switch command {
	case "add":
		id, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
			Target:     target,
			Source:     state.InboxSourceManual,
			Text:       flags.Arg(0),
			RequestKey: requestKey,
			Harness:    harnessName,
			Model:      model,
			Effort:     effort,
		})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(os.Stdout, id)
		return err
	case "list":
		items, err := store.InboxItems(ctx, listFilter)
		if err != nil {
			return err
		}
		return inbox.WriteList(os.Stdout, items, asJSON)
	case "show":
		item, err := store.InboxItem(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("unknown inbox item %d", id)
		}
		if err != nil {
			return err
		}
		children, err := store.InboxChildren(ctx, id)
		if err != nil {
			return err
		}
		return inbox.WriteShow(os.Stdout, item, children, asJSON)
	case "status":
		status, err := store.InboxStatus(ctx)
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(os.Stdout).Encode(status)
		}
		stateLabel := "paused"
		if status.Enabled {
			stateLabel = "enabled"
		}
		_, err = fmt.Fprintf(os.Stdout, "Scheduler: %s\nRunning: %d\nQueued: %d\n", stateLabel, status.Running, status.Queued)
		return err
	case "enable":
		return store.SetInboxEnabled(ctx, true)
	case "pause":
		return store.SetInboxEnabled(ctx, false)
	case "retry":
		retried, err := store.RetryInbox(ctx, id)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(os.Stdout, retried.ID)
		return err
	}
	panic("unreachable inbox command")
}
