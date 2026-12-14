package state

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	MaxEventKindLen      = 64
	MaxEventSourceLen    = 64
	MaxEventKeyRunes     = 128
	MaxEventPayloadBytes = 16 << 10
	// MaxEventPayloadDepth bounds nesting so that indenting a payload for
	// display stays proportional to its size.
	MaxEventPayloadDepth = 16
)

// InboxEvent is observed data attached to an automated Chief signal. It is
// kept apart from the item text, which holds an operator or Chief note.
// Source and Key identify an event published by an external connector; both
// are empty for Pact's own events.
//
//	{"kind": "ci.failed", "source": "home-ci", "key": "run-421",
//	 "occurredAt": 1765700000000, "payload": {"job": "test"}}
type InboxEvent struct {
	Kind       string          `json:"kind"`
	Source     string          `json:"source,omitempty"`
	Key        string          `json:"key,omitempty"`
	OccurredAt int64           `json:"occurredAt"`
	Payload    json.RawMessage `json:"payload,omitempty"`
	TriggerRef string          `json:"triggerRef,omitempty"`
}

// normalizeEvent validates event metadata and compacts its payload, which must
// be a JSON object so connectors deliver named fields rather than free text.
func normalizeEvent(event InboxEvent) (InboxEvent, error) {
	if !validEventName(event.Kind, MaxEventKindLen) {
		return InboxEvent{}, fmt.Errorf("invalid event kind %q (expected 1-%d lowercase letters, digits, '.', '_' or '-', starting with a letter or digit)", event.Kind, MaxEventKindLen)
	}
	if event.OccurredAt <= 0 {
		return InboxEvent{}, errors.New("event occurrence time is required")
	}

	if len(event.Payload) > MaxEventPayloadBytes {
		return InboxEvent{}, fmt.Errorf("event payload exceeds %d bytes", MaxEventPayloadBytes)
	}
	if len(event.Payload) > 0 {
		if !utf8.Valid(event.Payload) {
			return InboxEvent{}, errors.New("event payload must be valid UTF-8")
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, event.Payload); err != nil {
			return InboxEvent{}, fmt.Errorf("event payload must be a JSON object: %w", err)
		}
		if compact.Len() == 0 || compact.Bytes()[0] != '{' {
			return InboxEvent{}, errors.New("event payload must be a JSON object")
		}
		if jsonDepth(compact.Bytes()) > MaxEventPayloadDepth {
			return InboxEvent{}, fmt.Errorf("event payload nests deeper than %d levels", MaxEventPayloadDepth)
		}
		event.Payload = compact.Bytes()
	} else {
		event.Payload = nil
	}

	// Only Pact's matching logic may attach a trigger reference.
	event.TriggerRef = ""
	return event, nil
}

// jsonDepth returns the maximum nesting depth of valid compact JSON. Brackets
// inside strings are skipped.
func jsonDepth(data []byte) int {
	depth, deepest := 0, 0
	inString, escaped := false, false
	for _, c := range data {
		switch {
		case escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case c == '"':
			inString = !inString
		case inString:
		case c == '{' || c == '[':
			depth++
			deepest = max(deepest, depth)
		case c == '}' || c == ']':
			depth--
		}
	}
	return deepest
}

// DisplayText returns the item text, or the event kind for an event without a note.
func (item InboxItem) DisplayText() string {
	if item.Text == "" && item.Event != nil {
		return "[" + item.Event.Kind + "]"
	}
	return item.Text
}

// validEventName accepts kind and source names such as "ci.failed" or "home-ci".
func validEventName(name string, maxLen int) bool {
	if name == "" || len(name) > maxLen {
		return false
	}
	for i, r := range name {
		switch {
		case 'a' <= r && r <= 'z', '0' <= r && r <= '9':
		case i > 0 && (r == '.' || r == '_' || r == '-'):
		default:
			return false
		}
	}
	return true
}

func validSingleLine(s string, maxRunes int) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= maxRunes && !strings.ContainsFunc(s, unicode.IsControl)
}

// PublishEvent commits an event from an external connector as a signal for
// Chief. The event's source and key identify it: publishing the same source
// and key again returns the original ID, and reusing them for a different kind
// or payload is an error. Nothing in the event selects a target, execution
// settings or hop count.
func (s *Store) PublishEvent(ctx context.Context, event InboxEvent) (int64, error) {
	if !validEventName(event.Source, MaxEventSourceLen) {
		return 0, fmt.Errorf("invalid event source %q (expected 1-%d lowercase letters, digits, '.', '_' or '-', starting with a letter or digit)", event.Source, MaxEventSourceLen)
	}
	if event.Key == "" || strings.TrimSpace(event.Key) != event.Key || !validSingleLine(event.Key, MaxEventKeyRunes) {
		return 0, fmt.Errorf("event key must be nonempty single-line UTF-8 of at most %d characters without surrounding spaces", MaxEventKeyRunes)
	}
	event, err := normalizeEvent(event)
	if err != nil {
		return 0, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	id, err := insertChiefSignal(ctx, tx, chiefSignalRow{
		Event:     event,
		CreatedAt: time.Now().UnixMilli(),
	})
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit event: %w", err)
	}
	return id, nil
}

// chiefSignalRow is the internal form of an automated chief item. Hop is set
// only by Pact's own trigger bookkeeping, never from event data.
type chiefSignalRow struct {
	ParentID  int64
	Text      string
	Hop       int
	Event     InboxEvent
	CreatedAt int64
}

// insertChiefSignal is the single insertion path for automated chief items.
// The target is always chief with default execution settings.
func insertChiefSignal(ctx context.Context, tx *sql.Tx, row chiefSignalRow) (int64, error) {
	event := row.Event
	var id int64
	err := tx.QueryRowContext(ctx, `
		INSERT INTO inbox_items(
			parent_id, target, source, text, status, wakeup_hop, created_at,
			event_kind, event_at, event_payload, trigger_ref, event_source, event_key
		) VALUES (NULLIF(?, 0), ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(event_source, event_key) WHERE event_source != '' DO NOTHING
		RETURNING id
	`, row.ParentID, InboxTargetChief, InboxSourceEvent, row.Text, row.Hop, row.CreatedAt,
		event.Kind, event.OccurredAt, string(event.Payload), event.TriggerRef, event.Source, event.Key).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("enqueue chief signal: %w", err)
	}

	// Redelivery: the identity already exists, so it must describe the same
	// event. The first delivery's occurrence time is kept.
	var same bool
	err = tx.QueryRowContext(ctx, `
		SELECT id, event_kind = ? AND event_payload = ?
		FROM inbox_items WHERE event_source != '' AND event_source = ? AND event_key = ?
	`, event.Kind, string(event.Payload), event.Source, event.Key).Scan(&id, &same)
	if err != nil {
		return 0, fmt.Errorf("read event %s/%s: %w", event.Source, event.Key, err)
	}
	if !same {
		return 0, fmt.Errorf("event %s/%s was already published with a different kind or payload as inbox item %d", event.Source, event.Key, id)
	}
	return id, nil
}
