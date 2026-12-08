// Package inbox formats inbox views for CLI output.
package inbox

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/alexghr/pact/internal/state"
)

// PreviewMaxRunes is the default rune budget for single-line inbox previews.
const PreviewMaxRunes = 80

// WriteList writes inbox items as either machine-readable JSON or a
// human-readable table with single-line, truncated prompt previews.
func WriteList(out io.Writer, items []state.InboxItem, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(out).Encode(items)
	}

	writer := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(writer, "ID\tPARENT\tTARGET\tSOURCE\tSTATUS\tSESSION\tTEXT"); err != nil {
		return err
	}
	for _, item := range items {
		parent, sess := "-", "-"
		if item.ParentID != 0 {
			parent = strconv.FormatInt(item.ParentID, 10)
		}
		if item.SessionID != 0 {
			sess = strconv.FormatInt(item.SessionID, 10)
		}
		if _, err := fmt.Fprintf(writer, "%d\t%s\t%s\t%s\t%s\t%s\t%q\n",
			item.ID, parent, item.Target, item.Source, item.Status, sess, PreviewText(item.Text, PreviewMaxRunes)); err != nil {
			return err
		}
	}
	return writer.Flush()
}

// PreviewText collapses whitespace to single spaces and truncates text to at
// most limit runes, appending an ellipsis when truncated.
func PreviewText(text string, limit int) string {
	normalized := strings.Join(strings.Fields(text), " ")
	if limit <= 0 {
		return ""
	}

	runes := []rune(normalized)
	if len(runes) <= limit {
		return normalized
	}
	return strings.TrimRight(string(runes[:limit-1]), " ") + "…"
}
