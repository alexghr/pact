// Package view formats session and inbox records for CLI output.
package view

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/alexghr/pact/internal/state"
)

type sessionView struct {
	state.Session
	Inbox *state.SessionInbox `json:"inbox,omitempty"`
}

// WriteSessionList writes sessions as either machine-readable JSON (with additive
// inbox metadata when present) or a human-readable table summarizing manual
// titles and linked inbox work.
func WriteSessionList(out io.Writer, sessions []state.Session, inboxes map[int64]state.SessionInbox, asJSON bool) error {
	if asJSON {
		views := make([]sessionView, len(sessions))
		for i, rec := range sessions {
			views[i] = sessionView{Session: rec}
			if info, ok := inboxes[rec.ID]; ok {
				copyInfo := info
				views[i].Inbox = &copyInfo
			}
		}
		return json.NewEncoder(out).Encode(views)
	}

	writer := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(writer, "SESSION\tHARNESS\tSTATUS\tUPDATED\tSUMMARY"); err != nil {
		return err
	}
	for _, rec := range sessions {
		var linked *state.SessionInbox
		if info, ok := inboxes[rec.ID]; ok {
			linked = &info
		}
		if _, err := fmt.Fprintf(writer, "%d\t%s\t%s\t%s\t%s\n",
			rec.ID, rec.Backend, rec.Status,
			time.UnixMilli(rec.UpdatedAt).UTC().Format(time.RFC3339),
			sessionSummary(rec, linked)); err != nil {
			return err
		}
	}
	return writer.Flush()
}

// WriteSessionShow writes one session as either machine-readable JSON (with additive
// inbox metadata when present) or a human-readable detail view.
func WriteSessionShow(out io.Writer, rec state.Session, linked *state.SessionInbox, blocking *state.UnfinishedExecution, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(out).Encode(sessionView{
			Session: rec,
			Inbox:   linked,
		})
	}

	writer := bufio.NewWriter(out)
	fmt.Fprintf(writer, "Session: %d\nTitle: %s\nUpdated: %s\nWorkspace: %s\nHarness: %s\nBackend ref: %s\nStatus: %s\n",
		rec.ID, rec.Title, time.UnixMilli(rec.UpdatedAt).UTC().Format(time.RFC3339),
		rec.Workspace, rec.Backend, rec.BackendRef, rec.Status)
	fmt.Fprintf(writer, "Workspace managed: %t\nWorkspace status: %s\n", rec.WorkspaceManaged, rec.WorkspaceStatus)

	if linked != nil {
		fmt.Fprintf(writer, "Inbox item: %d (target: %s, source: %s, status: %s)\n",
			linked.ID, linked.Target, linked.Source, linked.Status)
		fmt.Fprintf(writer, "Inbox brief: %s\n", sessionPreview(linked.Text))
		if linked.Root != nil {
			fmt.Fprintf(writer, "Originating item: %d (target: %s, source: %s, status: %s)\n",
				linked.Root.ID, linked.Root.Target, linked.Root.Source, linked.Root.Status)
			fmt.Fprintf(writer, "Originating brief: %s\n", sessionPreview(linked.Root.Text))
		}
	}

	if rec.StopReason != "" {
		fmt.Fprintf(writer, "Stop reason: %s\nStopped: %s\n", rec.StopReason, time.UnixMilli(rec.StoppedAt).UTC().Format(time.RFC3339))
	}

	if rec.Error != "" {
		fmt.Fprintln(writer, "Last error:", rec.Error)
	}
	if blocking != nil {
		fmt.Fprintf(writer, "Blocking execution: %d (%s)\n", blocking.ID, blocking.Status)
		if blocking.Error != "" {
			fmt.Fprintln(writer, "Blocking error:", blocking.Error)
		}
	}

	return writer.Flush()
}

func sessionSummary(rec state.Session, linked *state.SessionInbox) string {
	if linked == nil {
		return sessionPreview(rec.Title)
	}

	var prefix, previewSource string
	if linked.Root != nil {
		prefix = fmt.Sprintf("%s (#%d ← #%d)", linked.Target, linked.ID, linked.Root.ID)
		previewSource = linked.Root.Text
		if strings.TrimSpace(previewSource) == "" {
			previewSource = linked.Text
		}
	} else {
		prefix = fmt.Sprintf("%s (#%d)", linked.Target, linked.ID)
		previewSource = linked.Text
	}

	preview := sessionPreview(previewSource)
	if preview == "" {
		return prefix
	}
	return prefix + ": " + preview
}

func sessionPreview(raw string) string {
	return PreviewText(sanitizeText(raw, false), previewMaxRunes)
}
