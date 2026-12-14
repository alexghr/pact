package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// InboxEvent is observed data attached to an automated Chief signal. It is
// kept apart from the item text, which holds an operator or Chief note.
//
//	{"kind": "pr.opened", "occurredAt": 1765700000000,
//	 "payload": {"repo": "ag/pact", "number": 12}, "triggerRef": "pr-watch"}
type InboxEvent struct {
	Kind       string          `json:"kind"`
	OccurredAt int64           `json:"occurredAt"`
	Payload    json.RawMessage `json:"payload,omitempty"`
	TriggerRef string          `json:"triggerRef,omitempty"`
}

// DisplayText returns the item text, or the event kind for an event without a note.
func (item InboxItem) DisplayText() string {
	if item.Text == "" && item.Event != nil {
		return "[" + item.Event.Kind + "]"
	}
	return item.Text
}

// chiefSignalRow is an automated Chief delivery. Only Pact sets the hop.
type chiefSignalRow struct {
	ParentID  int64
	Text      string
	Hop       int
	Event     InboxEvent
	CreatedAt int64
}

func insertChiefSignal(ctx context.Context, tx *sql.Tx, row chiefSignalRow) (int64, error) {
	event := row.Event
	var id int64
	err := tx.QueryRowContext(ctx, `
		INSERT INTO inbox_items(
			parent_id, target, source, text, status, wakeup_hop, created_at,
			event_kind, event_at, event_payload, trigger_ref
		) VALUES (NULLIF(?, 0), ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?)
		RETURNING id
	`, row.ParentID, InboxTargetChief, InboxSourceEvent, row.Text, row.Hop, row.CreatedAt,
		event.Kind, event.OccurredAt, string(event.Payload), event.TriggerRef).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("enqueue chief signal: %w", err)
	}
	return id, nil
}
