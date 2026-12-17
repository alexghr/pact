package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/alexghr/pact/internal/cli"
	"github.com/alexghr/pact/internal/state"
	"github.com/alexghr/pact/internal/view"
)

const (
	publishEventUsage = "events|e publish|p [--config PATH] --kind KIND --source SOURCE --key KEY [--occurred-at TIME] [--payload-file PATH|-]"
	listTriggersUsage = "events|e triggers|t [--config PATH] [--json]"
)

func manageEvents(ctx context.Context, args []string) error {
	if len(args) == 0 {
		printUsage(os.Stderr, publishEventUsage, listTriggersUsage)
		return flag.ErrHelp
	}
	switch cli.ResolveSubcommand("events", args[0]) {
	case "help":
		printUsage(os.Stderr, publishEventUsage, listTriggersUsage)
		return flag.ErrHelp
	case "publish":
		return publishEvent(ctx, args[1:])
	case "triggers":
		return listTriggers(args[1:])
	default:
		return fmt.Errorf("unknown events command %q", args[0])
	}
}

func listTriggers(args []string) error {
	flags := flag.NewFlagSet("pact events triggers", flag.ContinueOnError)
	var configPath string
	var asJSON bool
	addConfigPathFlag(flags, &configPath)
	flags.BoolVar(&asJSON, "json", false, "Print machine-readable JSON")
	cli.AliasFlag(flags, "json", "j")
	flags.Usage = func() {
		printUsage(flags.Output(), listTriggersUsage)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument: %q", flags.Arg(0))
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
	}
	return view.WriteTriggerList(os.Stdout, cfg.Triggers, time.Now(), asJSON)
}

func publishEvent(ctx context.Context, args []string) (runErr error) {
	flags := flag.NewFlagSet("pact events publish", flag.ContinueOnError)
	var configPath, kind, source, key, payloadFile string
	occurred := time.Now()
	addConfigPathFlag(flags, &configPath)
	flags.StringVar(&kind, "kind", "", "Event `kind` (e.g. ci.failed)")
	flags.StringVar(&source, "source", "", "Publisher `name` that scopes the key (e.g. home-ci)")
	cli.AliasFlag(flags, "source", "s")
	flags.StringVar(&key, "key", "", "Event `key`, unique within the source; republishing it returns the original ID")
	// An explicitly empty value is an error rather than the default, so a
	// script bug cannot consume the key with the wrong time or no payload.
	flags.Func("occurred-at", "RFC3339 `time` the event occurred (default now)", func(value string) error {
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return fmt.Errorf("invalid time %q (expected RFC3339)", value)
		}
		occurred = parsed
		return nil
	})
	flags.Func("payload-file", "JSON object `file` with event data, or - for standard input", func(value string) error {
		if value == "" {
			return errors.New("must not be empty")
		}
		payloadFile = value
		return nil
	})
	cli.AliasFlag(flags, "payload-file", "p")
	flags.Usage = func() {
		printUsage(flags.Output(), publishEventUsage)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument: %q", flags.Arg(0))
	}

	var payload []byte
	if payloadFile != "" {
		var err error
		payload, err = readPayload(payloadFile)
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

	id, err := store.PublishEvent(ctx, state.InboxEvent{
		Kind:       kind,
		Source:     source,
		Key:        key,
		OccurredAt: occurred.UnixMilli(),
		Payload:    json.RawMessage(payload),
	}, cfg.Triggers)
	if err != nil {
		return err
	}
	if id == 0 {
		_, err = fmt.Fprintf(os.Stderr, "ignored: no trigger for source %q matches this event\n", source)
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, id)
	return err
}

func readPayload(path string) ([]byte, error) {
	in := os.Stdin
	if path != "-" {
		file, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("read event payload: %w", err)
		}
		defer file.Close()
		in = file
	}

	data, err := io.ReadAll(io.LimitReader(in, state.MaxEventPayloadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read event payload: %w", err)
	}
	if len(data) > state.MaxEventPayloadBytes {
		return nil, fmt.Errorf("event payload exceeds %d bytes", state.MaxEventPayloadBytes)
	}
	if len(data) == 0 {
		return nil, errors.New("event payload file is empty")
	}
	return data, nil
}
