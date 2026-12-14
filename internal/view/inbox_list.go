package view

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"text/tabwriter"

	"github.com/alexghr/pact/internal/state"
)

// WriteInboxList writes inbox items as either machine-readable JSON or a
// human-readable table with single-line, truncated prompt previews.
func WriteInboxList(out io.Writer, items []state.InboxItem, asJSON bool) error {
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
			item.ID, parent, item.Target, item.Source, item.Status, sess, PreviewText(item.DisplayText(), previewMaxRunes)); err != nil {
			return err
		}
	}
	return writer.Flush()
}
