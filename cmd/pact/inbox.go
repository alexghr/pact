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
	"text/tabwriter"
	"time"

	"github.com/alexghr/pact/internal/session"
)

const (
	addInboxUsage  = "inbox add [--config PATH] [--request-key KEY] ASSIGNMENT"
	listInboxUsage = "inbox list [--config PATH] [--json]"
	showInboxUsage = "inbox show [--config PATH] [--json] ID"
)

func manageInbox(ctx context.Context, args []string) (runErr error) {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		printUsage(os.Stderr, addInboxUsage, listInboxUsage, showInboxUsage)
		return flag.ErrHelp
	}

	command := args[0]
	flags := flag.NewFlagSet("pact inbox "+command, flag.ContinueOnError)
	var configPath, requestKey, usage string
	var asJSON bool
	addConfigPathFlag(flags, &configPath)
	switch command {
	case "add":
		usage = addInboxUsage
		flags.Func("request-key", "Retry a submission without adding another item", func(key string) error {
			if key == "" {
				return errors.New("request key must not be empty")
			}
			requestKey = key
			return nil
		})
	case "list", "show":
		usage = listInboxUsage
		if command == "show" {
			usage = showInboxUsage
		}
		flags.BoolVar(&asJSON, "json", false, "Print machine-readable JSON")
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
			return errors.New("one quoted assignment is required")
		}
	case "list":
		if flags.NArg() != 0 {
			return fmt.Errorf("unexpected argument: %q", flags.Arg(0))
		}
	case "show":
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
		id, err := store.AddInboxItem(ctx, flags.Arg(0), requestKey)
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
		fmt.Fprintln(writer, "ITEM\tSTATUS\tASSIGNMENT")
		for _, item := range items {
			fmt.Fprintf(writer, "%d\t%s\t%q\n", item.ID, item.Status, item.Assignment)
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
		_, err = fmt.Fprintf(os.Stdout, "Item: %d\nOrigin: %s\nCreated: %s\nStatus: %s\nAssignment: %q\n",
			item.ID, item.Origin, time.UnixMilli(item.CreatedAt).UTC().Format(time.RFC3339), item.Status, item.Assignment)
		return err
	}
	panic("unreachable inbox command")
}
