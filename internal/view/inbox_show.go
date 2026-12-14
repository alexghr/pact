package view

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/alexghr/pact/internal/state"
)

// WriteInboxShow writes one inbox item (and any direct children) as either
// machine-readable JSON or a human-readable view. Multi-line text and detail
// values render with actual newlines as indented blocks while escaping
// non-printable control characters.
func WriteInboxShow(out io.Writer, item state.InboxItem, children []state.InboxItem, asJSON bool) error {
	if asJSON {
		type showItem struct {
			state.InboxItem
			Children []state.InboxItem `json:"children,omitempty"`
		}
		return json.NewEncoder(out).Encode(showItem{
			InboxItem: item,
			Children:  children,
		})
	}

	writer := bufio.NewWriter(out)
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
	writeShowField(writer, "Text", item.Text)
	if event := item.Event; event != nil {
		fmt.Fprintf(writer, "Event: %s\nOccurred: %s\n", event.Kind, time.UnixMilli(event.OccurredAt).UTC().Format(time.RFC3339))
		if event.Source != "" {
			writeShowField(writer, "Event source", event.Source)
			writeShowField(writer, "Event key", event.Key)
		}
		if event.TriggerRef != "" {
			writeShowField(writer, "Trigger", event.TriggerRef)
		}
		if len(event.Payload) > 0 {
			var payload bytes.Buffer
			if err := json.Indent(&payload, event.Payload, "", "  "); err != nil {
				return fmt.Errorf("format event payload: %w", err)
			}
			writeShowField(writer, "Payload", payload.String())
		}
	}
	if item.SessionID != 0 {
		fmt.Fprintf(writer, "Session: %d\nLaunch confirmed: %t\nDelivery confirmed: %t\n",
			item.SessionID, item.LaunchedAt != 0, item.DeliveredAt != 0)
	}
	if item.Report != "" {
		writeShowField(writer, "Report", item.Report)
	}
	if item.Detail != "" {
		writeShowField(writer, "Detail", item.Detail)
	}
	if len(children) > 0 {
		fmt.Fprintln(writer, "Children:")
		tw := tabwriter.NewWriter(writer, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "  ID\tTARGET\tSOURCE\tSTATUS\tSESSION\tTEXT")
		for _, child := range children {
			sess := "-"
			if child.SessionID != 0 {
				sess = strconv.FormatInt(child.SessionID, 10)
			}
			fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\t%s\t%q\n",
				child.ID, child.Target, child.Source, child.Status, sess, PreviewText(child.DisplayText(), previewMaxRunes))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return writer.Flush()
}

func writeShowField(w io.Writer, label, raw string) {
	text := strings.TrimRight(sanitizeText(raw, true), "\n")
	if text == "" {
		fmt.Fprintf(w, "%s:\n", label)
		return
	}
	if !strings.Contains(text, "\n") {
		fmt.Fprintf(w, "%s: %s\n", label, text)
		return
	}

	fmt.Fprintf(w, "%s:\n", label)
	for line := range strings.SplitSeq(text, "\n") {
		if line == "" {
			fmt.Fprintln(w)
			continue
		}
		fmt.Fprintf(w, "  %s\n", line)
	}
}
