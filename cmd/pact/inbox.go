package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/alexghr/pact/internal/session"
	"github.com/alexghr/pact/internal/state"
)

const (
	addInboxUsage    = "inbox add [--config PATH] [--target TARGET] [--harness agy|pi] [--model MODEL] [--effort LEVEL] [--request-key KEY] TEXT"
	listInboxUsage   = "inbox list [--config PATH] [--target TARGET] [--json]"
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
	var configPath, requestKey, target, harness, model, effort, usage string
	var asJSON bool
	addConfigPathFlag(flags, &configPath)
	switch command {
	case "add":
		usage = addInboxUsage
		flags.StringVar(&target, "target", state.InboxTargetChief, "Target queue (chief, worker, human, or staff name)")
		flags.StringVar(&harness, "harness", "", "Override target harness (agy or pi)")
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
	switch command {
	case "add":
		if flags.NArg() != 1 {
			return errors.New("one inbox item text argument is required")
		}
		if !state.IsValidInboxTarget(target) {
			return fmt.Errorf("invalid target %q (expected chief, worker, human, or staff name)", target)
		}
		if harness != "" {
			if err := session.ValidateBackend(harness); err != nil {
				return err
			}
		}
	case "list":
		if flags.NArg() != 0 {
			return fmt.Errorf("unexpected argument: %q", flags.Arg(0))
		}
		if target != "" && !state.IsValidInboxTarget(target) {
			return fmt.Errorf("invalid target %q (expected chief, worker, human, or staff name)", target)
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
			Harness:    harness,
			Model:      model,
			Effort:     effort,
		})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(os.Stdout, id)
		return err
	case "list":
		items, err := store.InboxItems(ctx)
		if err != nil {
			return err
		}
		if target != "" {
			filtered := make([]state.InboxItem, 0, len(items))
			for _, item := range items {
				if item.Target == target {
					filtered = append(filtered, item)
				}
			}
			items = filtered
		}
		if asJSON {
			return json.NewEncoder(os.Stdout).Encode(items)
		}
		writer := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(writer, "ID\tPARENT\tTARGET\tSOURCE\tSTATUS\tSESSION\tTEXT")
		for _, item := range items {
			parent, sess := "-", "-"
			if item.ParentID != 0 {
				parent = strconv.FormatInt(item.ParentID, 10)
			}
			if item.SessionID != 0 {
				sess = strconv.FormatInt(item.SessionID, 10)
			}
			fmt.Fprintf(writer, "%d\t%s\t%s\t%s\t%s\t%s\t%q\n",
				item.ID, parent, item.Target, item.Source, item.Status, sess, item.Text)
		}
		return writer.Flush()
	case "show":
		item, err := store.InboxItem(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("unknown inbox item %d", id)
		}
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(os.Stdout).Encode(item)
		}
		writer := bufio.NewWriter(os.Stdout)
		fmt.Fprintf(writer, "Item: %d\n", item.ID)
		if item.ParentID != 0 {
			fmt.Fprintf(writer, "Parent: %d\n", item.ParentID)
		}
		fmt.Fprintf(writer, "Target: %s\nSource: %s\nCreated: %s\nStatus: %s\n",
			item.Target, item.Source, time.UnixMilli(item.CreatedAt).UTC().Format(time.RFC3339), item.Status)
		if item.Harness != "" {
			fmt.Fprintf(writer, "Harness: %s\n", item.Harness)
		}
		if item.Model != "" {
			fmt.Fprintf(writer, "Model: %s\n", item.Model)
		}
		if item.Effort != "" {
			fmt.Fprintf(writer, "Effort: %s\n", item.Effort)
		}
		fmt.Fprintf(writer, "Text: %q\n", item.Text)
		if item.SessionID != 0 {
			fmt.Fprintf(writer, "Session: %d\nLaunch confirmed: %t\nDelivery confirmed: %t\n",
				item.SessionID, item.LaunchedAt != 0, item.DeliveredAt != 0)
		}
		if item.Detail != "" {
			fmt.Fprintf(writer, "Detail: %q\n", item.Detail)
		}
		return writer.Flush()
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
