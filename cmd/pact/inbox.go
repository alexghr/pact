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
	"path/filepath"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/alexghr/pact/internal/daemon"
	"github.com/alexghr/pact/internal/session"
)

const (
	addInboxUsage      = "inbox add [--config PATH] [--request-key KEY] TEXT"
	listInboxUsage     = "inbox list [--config PATH] [--json]"
	showInboxUsage     = "inbox show [--config PATH] [--json] ID"
	inboxCapacityUsage = "inbox status [--config PATH] [--json]"
	enableInboxUsage   = "inbox enable [--config PATH] [--limit N]"
	pauseInboxUsage    = "inbox pause [--config PATH]"
	dispatchInboxUsage = "inbox dispatch [--config PATH] ATTEMPT_ID BRIEF"
	retryInboxUsage    = "inbox retry [--config PATH] ID"
)

func manageInbox(ctx context.Context, args []string) (runErr error) {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		printUsage(os.Stderr, addInboxUsage, listInboxUsage, showInboxUsage,
			inboxCapacityUsage, enableInboxUsage, pauseInboxUsage, retryInboxUsage, dispatchInboxUsage)
		return flag.ErrHelp
	}

	command := args[0]
	flags := flag.NewFlagSet("pact inbox "+command, flag.ContinueOnError)
	var configPath, requestKey, usage string
	var asJSON bool
	var limit int
	addConfigPathFlag(flags, &configPath)
	switch command {
	case "add":
		usage = addInboxUsage
		flags.Func("request-key", "Retry a submission without adding another signal", func(key string) error {
			if key == "" {
				return errors.New("request key must not be empty")
			}
			requestKey = key
			return nil
		})
	case "list":
		usage = listInboxUsage
		flags.BoolVar(&asJSON, "json", false, "Print machine-readable JSON")
	case "show":
		usage = showInboxUsage
		flags.BoolVar(&asJSON, "json", false, "Print machine-readable JSON")
	case "status":
		usage = inboxCapacityUsage
		flags.BoolVar(&asJSON, "json", false, "Print machine-readable JSON")
	case "enable":
		usage = enableInboxUsage
		flags.Func("limit", "Positive limit on concurrent automated attempts (default: keep the current limit)", func(value string) error {
			n, err := strconv.Atoi(value)
			if err != nil || n <= 0 {
				return errors.New("limit must be a positive integer")
			}
			limit = n
			return nil
		})
	case "pause":
		usage = pauseInboxUsage
	case "dispatch":
		usage = dispatchInboxUsage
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
			return errors.New("one signal text argument is required")
		}
	case "list", "status", "enable", "pause":
		if flags.NArg() != 0 {
			return fmt.Errorf("unexpected argument: %q", flags.Arg(0))
		}
	case "dispatch":
		attempt, err := strconv.ParseInt(flags.Arg(0), 10, 64)
		if flags.NArg() != 2 || err != nil || attempt <= 0 {
			return errors.New("a positive attempt ID and worker brief are required")
		}
		path, err := filepath.Abs(configPath)
		if err != nil {
			return err
		}
		return daemon.Dispatch(ctx, attempt, flags.Arg(1), path)
	case "show", "retry":
		parsed, err := strconv.ParseInt(flags.Arg(0), 10, 64)
		if flags.NArg() != 1 || err != nil || parsed <= 0 {
			return errors.New("one positive signal ID is required")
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
		id, err := store.AddManualSignal(ctx, flags.Arg(0), requestKey)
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
		if asJSON {
			return json.NewEncoder(os.Stdout).Encode(items)
		}
		writer := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(writer, "SIGNAL\tSOURCE\tSTATUS\tATTEMPT\tSLOT\tTEXT")
		for _, item := range items {
			status, attempt, slot := item.Status, "-", "-"
			if item.WaitingForCapacity {
				status = "queued (capacity)"
			}
			if item.AttemptID != 0 {
				attempt = strconv.FormatInt(item.AttemptID, 10)
			}
			if item.HoldsSlot {
				slot = "held"
			}
			fmt.Fprintf(writer, "%d\t%s\t%s\t%s\t%s\t%q\n", item.ID, item.Source, status, attempt, slot, item.Text)
		}
		return writer.Flush()
	case "show":
		item, err := store.InboxItem(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("unknown signal %d", id)
		}
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(os.Stdout).Encode(item)
		}
		status := item.Status
		if item.WaitingForCapacity {
			status = "queued (waiting for capacity)"
		}
		writer := bufio.NewWriter(os.Stdout)
		fmt.Fprintf(writer, "Signal: %d\nSource: %s\nReceived: %s\nStatus: %s\nText: %q\n",
			item.ID, item.Source, time.UnixMilli(item.CreatedAt).UTC().Format(time.RFC3339), status, item.Text)
		if item.AttemptID != 0 {
			fmt.Fprintf(writer, "Last attempt: %d\nHolds slot: %t\n", item.AttemptID, item.HoldsSlot)
		}
		if item.SessionID != 0 {
			fmt.Fprintf(writer, "Worker session: %d\nBrief: %q\nLaunch confirmed: %t\nDelivery confirmed: %t\n",
				item.SessionID, item.Brief, item.LaunchedAt != 0, item.DeliveredAt != 0)
		}
		if item.Detail != "" {
			fmt.Fprintf(writer, "Detail: %q\n", item.Detail)
		}
		return writer.Flush()
	case "status":
		capacity, err := store.InboxCapacity(ctx)
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(os.Stdout).Encode(capacity)
		}
		status := "paused"
		if capacity.Enabled {
			status = "enabled"
		}
		_, err = fmt.Fprintf(os.Stdout, "Admission: %s\nSlots held: %d/%d\n", status, capacity.Active, capacity.Limit)
		return err
	case "enable":
		return store.ConfigureInbox(ctx, true, limit)
	case "pause":
		return store.ConfigureInbox(ctx, false, 0)
	case "retry":
		return store.RetryInbox(ctx, id)
	}
	panic("unreachable inbox command")
}
