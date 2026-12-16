package view

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"text/tabwriter"
	"time"

	"github.com/alexghr/pact/internal/config"
)

type triggerStatus struct {
	Name             string `json:"name"`
	Source           string `json:"source,omitempty"`
	Kind             string `json:"kind,omitempty"`
	Cron             string `json:"cron,omitempty"`
	Timezone         string `json:"timezone,omitempty"`
	Prompt           string `json:"prompt,omitempty"`
	Disabled         bool   `json:"disabled"`
	NextOccurrenceAt int64  `json:"nextOccurrenceAt,omitempty"`
}

// WriteTriggerList shows configured triggers and the next scheduled times,
// independently of whether the daemon is running.
func WriteTriggerList(out io.Writer, configured map[string]config.Trigger, now time.Time, asJSON bool) error {
	triggers := make([]triggerStatus, 0, len(configured))
	for _, name := range slices.Sorted(maps.Keys(configured)) {
		t := configured[name]
		status := triggerStatus{
			Name: name, Source: t.Source, Kind: t.Kind, Cron: t.Cron,
			Timezone: t.Timezone, Prompt: t.Prompt, Disabled: t.Disabled,
		}
		if next := t.NextOccurrence(now); !next.IsZero() {
			status.NextOccurrenceAt = next.UnixMilli()
		}
		triggers = append(triggers, status)
	}
	if asJSON {
		return json.NewEncoder(out).Encode(triggers)
	}

	writer := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(writer, "NAME\tWHEN\tSTATUS\tNEXT\tPROMPT"); err != nil {
		return err
	}
	for _, trigger := range triggers {
		when := "event " + trigger.Source + " " + trigger.Kind
		if trigger.Cron != "" {
			when = "cron " + trigger.Cron + " " + trigger.Timezone
		}
		status := "enabled"
		if trigger.Disabled {
			status = "disabled"
		}
		if _, err := fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%q\n",
			trigger.Name, when, status, formatOptionalTime(trigger.NextOccurrenceAt),
			PreviewText(trigger.Prompt, previewMaxRunes)); err != nil {
			return err
		}
	}
	return writer.Flush()
}

func formatOptionalTime(ms int64) string {
	if ms == 0 {
		return "-"
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}
