package state

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/harness"
)

const (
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
	if !config.ValidEventName(event.Kind) {
		return InboxEvent{}, fmt.Errorf("invalid event kind %q (expected 1-%d lowercase letters, digits, '.', '_' or '-', starting with a letter or digit)", event.Kind, config.MaxEventNameLen)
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

func validSingleLine(s string, maxRunes int) bool {
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= maxRunes && !strings.ContainsFunc(s, unicode.IsControl)
}

// PublishEvent commits an event from an external connector as a signal for
// Chief and returns its inbox ID. The event's source and key identify it:
// publishing the same source and key again returns the original ID, whatever
// the triggers are now, and reusing them for a different kind or payload is an
// error. Nothing in the event selects a target, execution settings or hop
// count.
//
// When any trigger names the event's source, the event is delivered only if
// at least one trigger or pending event watch matches it, and PublishEvent
// returns 0 otherwise. The signal's text lists every matching watch (with its
// note) and trigger (with its prompt). Events from other sources are explicit
// submissions and always delivered.
//
// Matching watches fire with the delivered item, which then continues their
// wakeup chain: it takes the oldest watch's parent and the highest hop.
func (s *Store) PublishEvent(ctx context.Context, event InboxEvent, triggers map[string]config.Trigger) (int64, error) {
	if !config.ValidEventName(event.Source) {
		return 0, fmt.Errorf("invalid event source %q (expected 1-%d lowercase letters, digits, '.', '_' or '-', starting with a letter or digit)", event.Source, config.MaxEventNameLen)
	}
	if event.Key == "" || strings.TrimSpace(event.Key) != event.Key || !validSingleLine(event.Key, MaxEventKeyRunes) {
		return 0, fmt.Errorf("event key must be nonempty single-line UTF-8 of at most %d characters without surrounding spaces", MaxEventKeyRunes)
	}
	if config.ReservedEventKind(event.Kind) {
		return 0, fmt.Errorf("event kind %q is reserved for Pact", event.Kind)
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

	now := time.Now().UnixMilli()
	if err := expireWatches(ctx, tx, now); err != nil {
		return 0, err
	}
	id, err := publishedEventID(ctx, tx, event)
	if err != nil {
		return 0, err
	}
	if id != 0 {
		return id, tx.Commit()
	}

	payload, err := decodePayloadFields(event.Payload)
	if err != nil {
		return 0, err
	}
	matched, subscribed := matchTriggers(event, triggers, payload)
	watches, err := matchWatches(ctx, tx, event, payload)
	if err != nil {
		return 0, err
	}
	if subscribed && len(matched) == 0 && len(watches) == 0 {
		return 0, tx.Commit()
	}

	row := chiefSignalRow{CreatedAt: now}
	var lines, refs []string
	for _, w := range watches {
		lines = append(lines, fmt.Sprintf("Watch #%d: %s", w.ID, w.Note))
		refs = append(refs, fmt.Sprintf("wakeup #%d", w.ID))
		row.Hop = max(row.Hop, w.Hop)
	}
	if len(watches) > 0 {
		row.ParentID = watches[0].SourceInboxID
	}
	for _, name := range matched {
		line := "Trigger " + name
		if prompt := triggers[name].Prompt; prompt != "" {
			line += ": " + prompt
		}
		lines = append(lines, line)
		refs = append(refs, "trigger "+name)
	}
	if len(refs) > 0 {
		row.Text = strings.Join(lines, "\n")
		event.TriggerRef = refs[0]
		if len(refs) > 1 {
			event.TriggerRef += fmt.Sprintf(" (+%d more)", len(refs)-1)
		}
	}
	row.Event = event

	id, err = insertChiefSignal(ctx, tx, row)
	if err != nil {
		return 0, err
	}
	for _, w := range watches {
		if _, err := markWakeupFired(ctx, tx, w.ID, id, now); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit event: %w", err)
	}
	return id, nil
}

// matchTriggers returns the sorted names of triggers that match the event, and
// whether any trigger names its source.
func matchTriggers(event InboxEvent, triggers map[string]config.Trigger, payload map[string]any) ([]string, bool) {
	var matched []string
	subscribed := false
	for _, name := range slices.Sorted(maps.Keys(triggers)) {
		trigger := triggers[name]
		if trigger.Source != event.Source {
			continue
		}
		subscribed = true
		if !trigger.Disabled && trigger.Kind == event.Kind && config.MatchFields(trigger.Match, payload) {
			matched = append(matched, name)
		}
	}
	return matched, subscribed
}

// matchWatches returns the pending event watches, oldest first, that match
// the event. Both observation and delivery must fall within the watch lifetime.
func matchWatches(ctx context.Context, tx *sql.Tx, event InboxEvent, payload map[string]any) ([]ChiefWakeup, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+wakeupSelectColumns+` FROM chief_wakeups
		WHERE status = 'pending' AND kind = 'event' AND watch_source = ? AND watch_kind = ?
		  AND created_at <= ? AND ? < expires_at
		ORDER BY id
	`, event.Source, event.Kind, event.OccurredAt, event.OccurredAt)
	if err != nil {
		return nil, fmt.Errorf("query event watches: %w", err)
	}
	defer rows.Close()

	var matched []ChiefWakeup
	for rows.Next() {
		w, err := scanChiefWakeup(rows)
		if err != nil {
			return nil, err
		}
		if config.MatchFields(w.WatchMatch, payload) {
			matched = append(matched, w)
		}
	}
	return matched, rows.Err()
}

// decodePayloadFields decodes a payload's top-level fields, keeping numbers
// as json.Number so they compare exactly and never overflow.
func decodePayloadFields(payload json.RawMessage) (map[string]any, error) {
	var fields map[string]any
	if len(payload) == 0 {
		return fields, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&fields); err != nil {
		return nil, fmt.Errorf("decode event payload: %w", err)
	}
	return fields, nil
}

// chiefSignalRow is the internal form of an automated chief item. Hop is set
// only by Pact's own trigger bookkeeping, never from event data.
type chiefSignalRow struct {
	ParentID  int64
	Text      string
	Hop       int
	Event     InboxEvent
	CreatedAt int64
	// Execution settings come only from operator config (a schedule), never
	// from event data.
	Harness harness.Name
	Model   string
	Effort  string
}

// A schedule needs just the insert (*sql.DB); firing a wakeup or publishing
// an event also updates other records in the same transaction (*sql.Tx).
type signalWriter interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func insertChiefSignal(ctx context.Context, db signalWriter, row chiefSignalRow) (int64, error) {
	event := row.Event
	var id int64
	err := db.QueryRowContext(ctx, `
		INSERT INTO inbox_items(
			parent_id, target, source, text, status, wakeup_hop, created_at, harness, model, effort,
			event_kind, event_at, event_payload, trigger_ref, event_source, event_key
		) VALUES (NULLIF(?, 0), ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id
	`, row.ParentID, InboxTargetChief, InboxSourceEvent, row.Text, row.Hop, row.CreatedAt, row.Harness, row.Model, row.Effort,
		event.Kind, event.OccurredAt, string(event.Payload), event.TriggerRef, event.Source, event.Key).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("enqueue chief signal: %w", err)
	}
	return id, nil
}

// publishedEventID returns the inbox item already holding the event's source
// and key, or 0. A redelivery must describe the same event; the first
// delivery's occurrence time is kept.
func publishedEventID(ctx context.Context, tx *sql.Tx, event InboxEvent) (int64, error) {
	var id int64
	var same bool
	err := tx.QueryRowContext(ctx, `
		SELECT id, event_kind = ? AND event_payload = ?
		FROM inbox_items WHERE event_source != '' AND event_source = ? AND event_key = ?
	`, event.Kind, string(event.Payload), event.Source, event.Key).Scan(&id, &same)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read event %s/%s: %w", event.Source, event.Key, err)
	}
	if !same {
		return 0, fmt.Errorf("event %s/%s was already published with a different kind or payload as inbox item %d", event.Source, event.Key, id)
	}
	return id, nil
}
