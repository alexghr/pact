package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/alexghr/pact/internal/cli"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/state"
	"github.com/alexghr/pact/internal/view"
)

const (
	addInboxUsage     = "inbox|i add|a [--config PATH] [--target TARGET] [--parent ID] [--reply ID] [--harness agy|claude|pi] [--model MODEL] [--effort LEVEL] [--request-key KEY] (--file PATH|- | TEXT)"
	listInboxUsage    = "inbox|i list|ls [--config PATH] [--target TARGET] [--parent ID] [--status STATUS] [--since TIME] [--all] [--json]"
	showInboxUsage    = "inbox|i show|sh [--config PATH] [--json] ID"
	dismissInboxUsage = "inbox|i dismiss|d [--config PATH] ID [ID...]"
)

func manageInbox(ctx context.Context, args []string) (runErr error) {
	if len(args) == 0 {
		printUsage(os.Stderr, addInboxUsage, listInboxUsage, showInboxUsage, dismissInboxUsage)
		return flag.ErrHelp
	}

	command := cli.ResolveSubcommand("inbox", args[0])
	if command == "help" {
		printUsage(os.Stderr, addInboxUsage, listInboxUsage, showInboxUsage, dismissInboxUsage)
		return flag.ErrHelp
	}

	flags := flag.NewFlagSet("pact inbox "+command, flag.ContinueOnError)
	var configPath, requestKey, target, rawHarness, model, effort, filePath, text, since, usage string
	var harnessName harness.Name
	var parentID int64
	var statuses []string
	var all, asJSON bool
	setParent := func(v string) error {
		parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || parsed <= 0 {
			return errors.New("parent must be a positive inbox item ID")
		}
		parentID = parsed
		return nil
	}
	addConfigPathFlag(flags, &configPath)
	switch command {
	case "add":
		usage = addInboxUsage
		flags.StringVar(&target, "target", state.InboxTargetChief, "Target queue (chief, human, or staff name)")
		cli.AliasFlag(flags, "target", "t")
		flags.Func("parent", "Link to parent inbox item `ID`", setParent)
		cli.AliasFlag(flags, "parent", "p")
		cli.AliasFlag(flags, "parent", "reply")
		cli.AliasFlag(flags, "reply", "r")
		flags.StringVar(&rawHarness, "harness", "", "Override target harness (agy, claude, or pi)")
		flags.StringVar(&model, "model", "", "Override target model")
		cli.AliasFlag(flags, "model", "m")
		flags.StringVar(&effort, "effort", "", "Override target reasoning effort")
		cli.AliasFlag(flags, "effort", "e")
		flags.Func("request-key", "Retry a submission without adding another item", func(key string) error {
			if key == "" {
				return errors.New("request key must not be empty")
			}
			requestKey = key
			return nil
		})
		flags.Func("file", "Read prompt text from `path`, or - for standard input", func(path string) error {
			if path == "" {
				return errors.New("file path must not be empty")
			}
			filePath = path
			return nil
		})
		cli.AliasFlag(flags, "file", "f")
	case "list":
		usage = listInboxUsage
		flags.StringVar(&target, "target", "", "Filter items by target (chief, human, or staff name)")
		cli.AliasFlag(flags, "target", "t")
		flags.Func("parent", "Filter items by parent inbox item `ID`", setParent)
		cli.AliasFlag(flags, "parent", "p")
		flags.BoolVar(&all, "all", false, "Show all items, including completed, dismissed, failed, and interrupted")
		cli.AliasFlag(flags, "all", "a")
		flags.Func("status", "Filter by `status` (repeatable or comma-separated: queued, running, completed, dismissed, failed, interrupted)", func(v string) error {
			statuses = append(statuses, v)
			return nil
		})
		flags.Func("since", "Show items created since `time` (e.g. today, yesterday, 2h, 7d, YYYY-MM-DD, RFC3339)", func(v string) error {
			if strings.TrimSpace(v) == "" {
				return errors.New("since value must not be empty")
			}
			since = v
			return nil
		})
		cli.AliasFlag(flags, "since", "s")
		flags.BoolVar(&asJSON, "json", false, "Print machine-readable JSON")
		cli.AliasFlag(flags, "json", "j")
	case "show":
		usage = showInboxUsage
		flags.BoolVar(&asJSON, "json", false, "Print machine-readable JSON")
		cli.AliasFlag(flags, "json", "j")
	case "dismiss":
		usage = dismissInboxUsage
	default:
		return fmt.Errorf("unknown inbox command %q", args[0])
	}
	flags.Usage = func() {
		printUsage(flags.Output(), usage)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}

	var id int64
	var dismissIDs []int64
	var listFilter state.InboxFilter
	switch command {
	case "add":
		if !state.IsValidInboxTarget(target) {
			return fmt.Errorf("invalid target %q (expected chief, human, or staff name)", target)
		}
		if rawHarness != "" {
			var err error
			harnessName, err = harness.ParseName(rawHarness)
			if err != nil {
				return err
			}
		}
		var err error
		text, err = cli.ResolveInboxText(filePath, flags.Args(), os.Stdin)
		if err != nil {
			return err
		}
		if err := state.ValidateInboxText(text); err != nil {
			return err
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
	case "show":
		parsed, err := strconv.ParseInt(flags.Arg(0), 10, 64)
		if flags.NArg() != 1 || err != nil || parsed <= 0 {
			return errors.New("one positive inbox item ID is required")
		}
		id = parsed
	case "dismiss":
		var err error
		dismissIDs, err = cli.ParsePositiveIDs(flags.Args())
		if err != nil {
			return err
		}
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
	}
	store, err := state.Open(ctx, cfg.DatabasePath)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, store.Close()) }()

	switch command {
	case "add":
		id, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
			ParentID:   parentID,
			Target:     target,
			Source:     state.InboxSourceManual,
			Text:       text,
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
		return view.WriteInboxList(os.Stdout, items, asJSON)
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
		return view.WriteInboxShow(os.Stdout, item, children, asJSON)
	case "dismiss":
		return store.DismissInboxItems(ctx, dismissIDs)
	}
	panic("unreachable inbox command")
}
