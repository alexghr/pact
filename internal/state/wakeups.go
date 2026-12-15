package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alexghr/pact/internal/config"
)

// WakeupKind identifies what triggers a scheduled chief wakeup.
type WakeupKind string

// WakeupStatus records a scheduled chief wakeup's lifecycle state.
type WakeupStatus string

const (
	WakeupKindTime     WakeupKind = "time"
	WakeupKindInboxEnd WakeupKind = "inbox_end"
	WakeupKindEvent    WakeupKind = "event"

	WakeupStatusPending   WakeupStatus = "pending"
	WakeupStatusFired     WakeupStatus = "fired"
	WakeupStatusCancelled WakeupStatus = "cancelled"
	WakeupStatusExpired   WakeupStatus = "expired"

	// Event kinds recorded on the Chief item when a wakeup fires.
	EventKindTimerDue   = "timer.due"
	EventKindStaffEnded = "staff.ended"

	MaxWakeupHops            = 3
	MinWakeupDelay           = 5 * time.Minute
	MaxWakeupDelay           = 7 * 24 * time.Hour
	MaxWakeupNoteRunes       = 140
	DefaultMaxPendingWakeups = 10
	MaxWatchExpiry           = 30 * 24 * time.Hour
	MaxWatchMatchFields      = 8
)

// WakeupStatuses returns all valid chief wakeup statuses in canonical order.
func WakeupStatuses() []WakeupStatus {
	return []WakeupStatus{WakeupStatusPending, WakeupStatusFired, WakeupStatusCancelled, WakeupStatusExpired}
}

// ParseWakeupStatus trims whitespace and matches a raw wakeup status case-insensitively.
func ParseWakeupStatus(raw string) (WakeupStatus, error) {
	switch WakeupStatus(strings.ToLower(strings.TrimSpace(raw))) {
	case WakeupStatusPending:
		return WakeupStatusPending, nil
	case WakeupStatusFired:
		return WakeupStatusFired, nil
	case WakeupStatusCancelled:
		return WakeupStatusCancelled, nil
	case WakeupStatusExpired:
		return WakeupStatusExpired, nil
	default:
		return "", fmt.Errorf("invalid wakeup status %q (expected one of: %s)", raw, joinEnumValues(WakeupStatuses()))
	}
}

// ChiefWakeup is a persisted one-shot wakeup scheduled by the Chief of Staff.
type ChiefWakeup struct {
	ID            int64          `json:"id"`
	SourceInboxID int64          `json:"sourceInboxId,omitempty"`
	Kind          WakeupKind     `json:"kind"`
	Note          string         `json:"note"`
	WakeAt        int64          `json:"wakeAt,omitempty"`
	WatchInboxID  int64          `json:"watchInboxId,omitempty"`
	WatchSource   string         `json:"watchSource,omitempty"`
	WatchKind     string         `json:"watchKind,omitempty"`
	WatchMatch    map[string]any `json:"watchMatch,omitempty"`
	ExpiresAt     int64          `json:"expiresAt,omitempty"`
	Hop           int            `json:"hop"`
	Status        WakeupStatus   `json:"status"`
	FiredInboxID  int64          `json:"firedInboxId,omitempty"`
	CreatedAt     int64          `json:"createdAt"`
	FiredAt       int64          `json:"firedAt,omitempty"`
	CancelledAt   int64          `json:"cancelledAt,omitempty"`
}

// WakeupFilter filters ChiefWakeups queries.
type WakeupFilter struct {
	Status WakeupStatus
	Limit  int
}

// WakeupSchedule selects one trigger: a delay from commit, an absolute time,
// the end of a staff task in this dispatch, or a future published event.
type WakeupSchedule struct {
	WatchChild int // one-based index in ChiefDecision.Children
	Delay      time.Duration
	WakeAt     time.Time
	Event      *EventWatch
	Note       string
}

// EventWatch selects one future event published by Source: its kind equals
// Kind and each Match field equals the payload's top-level field of that
// name. The watch expires unfired ExpiresIn after it is committed.
//
//	{source: private-forge, kind: pull.merged,
//	 match: {repository: ag/pact, number: 42}, expiresIn: 3d}
type EventWatch struct {
	Source    string
	Kind      string
	Match     map[string]any
	ExpiresIn time.Duration
}

// Normalize the same fields for staging and persistence. Watches add bounds
// on top of the scalar match rules shared with operator subscriptions.
func normalizeEventWatch(w EventWatch) (EventWatch, error) {
	if !config.ValidEventName(w.Source) {
		return EventWatch{}, fmt.Errorf("invalid watch source %q", w.Source)
	}
	if !config.ValidEventName(w.Kind) {
		return EventWatch{}, fmt.Errorf("invalid watch kind %q (expected 1-%d lowercase letters, digits, '.', '_' or '-', starting with a letter or digit)", w.Kind, config.MaxEventNameLen)
	}
	// Pact delivers its own kinds without publishing them, so a watch for one
	// would never fire.
	if config.ReservedEventKind(w.Kind) {
		return EventWatch{}, fmt.Errorf("watch kind %q is reserved for Pact; only published kinds can be watched", w.Kind)
	}
	if len(w.Match) == 0 || len(w.Match) > MaxWatchMatchFields {
		return EventWatch{}, fmt.Errorf("watch match must identify the event with 1 to %d payload fields", MaxWatchMatchFields)
	}
	match, err := config.NormalizeMatch(w.Match)
	if err != nil {
		return EventWatch{}, fmt.Errorf("watch match: %w", err)
	}
	for field, value := range match {
		if !validSingleLine(field, MaxEventKeyRunes) {
			return EventWatch{}, fmt.Errorf("invalid watch match field %q", field)
		}
		if v, ok := value.(string); ok && !validSingleLine(v, MaxEventKeyRunes) {
			return EventWatch{}, fmt.Errorf("watch match.%s must be single-line text of at most %d characters", field, MaxEventKeyRunes)
		}
	}
	if w.ExpiresIn < MinWakeupDelay || w.ExpiresIn > MaxWatchExpiry {
		return EventWatch{}, fmt.Errorf("watch expiry %s must be between 5m and 30d", w.ExpiresIn)
	}
	w.Match = match
	return w, nil
}

// ChiefDecision describes the atomic state transition for a Chief triage turn:
// finishing the running chief inbox item, optionally enqueuing child items, and
// applying any staged wakeup cancellations and scheduled wakeup.
type ChiefDecision struct {
	InboxID         int64
	Status          InboxStatus
	Detail          string
	Children        []EnqueueInboxItem
	ScheduleWakeup  *WakeupSchedule
	CancelWakeupIDs []int64
	Now             time.Time
}

// ChiefDecisionResult describes the effects of a committed Chief decision.
type ChiefDecisionResult struct {
	ChildIDs           []int64
	ScheduledWakeup    *ChiefWakeup
	CancelledWakeupIDs []int64
}

// ParseWakeupDelay parses a relative delay (e.g. 5m, 2h, 1d12h, 7d) and
// enforces the 5m..7d inclusive bounds.
func ParseWakeupDelay(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New("wakeup delay must not be empty")
	}
	d, ok := parseSinceDuration(trimmed)
	if !ok {
		return 0, fmt.Errorf("invalid wakeup delay %q (expected duration between 5m and 7d, e.g. 15m, 2h, 3d)", raw)
	}
	if err := ValidateWakeupDelay(d); err != nil {
		return 0, err
	}
	return d, nil
}

// ParseWakeupTime parses a future RFC3339 timestamp and enforces the 5m..7d
// inclusive bounds relative to now.
func ParseWakeupTime(raw string, now time.Time) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, errors.New("wakeup timestamp must not be empty")
	}
	at, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid wakeup timestamp %q (expected RFC3339 timestamp, e.g. 2026-12-09T15:00:00Z)", raw)
	}
	if !at.After(now) {
		return time.Time{}, fmt.Errorf("wakeup timestamp %q must be in the future", raw)
	}
	if err := ValidateWakeupDelay(at.Sub(now)); err != nil {
		return time.Time{}, err
	}
	return at.UTC(), nil
}

// ParseWakeupSchedule parses either a relative delay or a future RFC3339
// timestamp (within 5m..7d of now) and validates the short wakeup note.
func ParseWakeupSchedule(delayRaw, atRaw, noteRaw string, now time.Time) (WakeupSchedule, error) {
	delay := strings.TrimSpace(delayRaw)
	at := strings.TrimSpace(atRaw)
	var sched WakeupSchedule
	switch {
	case delay != "" && at != "":
		return WakeupSchedule{}, errors.New("specify either delay or at, not both")
	case delay == "" && at == "":
		return WakeupSchedule{}, errors.New("schedule_wakeup requires either delay or at")
	case delay != "":
		d, err := ParseWakeupDelay(delay)
		if err != nil {
			return WakeupSchedule{}, err
		}
		sched.Delay = d
	default:
		parsedAt, err := ParseWakeupTime(at, now)
		if err != nil {
			return WakeupSchedule{}, err
		}
		sched.WakeAt = parsedAt
	}
	note, err := ValidateWakeupNote(noteRaw)
	if err != nil {
		return WakeupSchedule{}, err
	}
	sched.Note = note
	return sched, nil
}

// maxExactFloatInteger is 2^53-1: float64 represents every integer up to it
// exactly, so a larger value may be a rounded neighbour.
const maxExactFloatInteger = 1<<53 - 1

// ParseEventWatch checks a tool request before staging the watch.
func ParseEventWatch(source, kind string, match map[string]any, expiresInRaw, noteRaw string) (WakeupSchedule, error) {
	expiresIn, ok := parseSinceDuration(strings.TrimSpace(expiresInRaw))
	if !ok {
		return WakeupSchedule{}, fmt.Errorf("invalid watch expiry %q (expected duration between 5m and 30d, e.g. 2h, 3d)", expiresInRaw)
	}
	exact := make(map[string]any, len(match))
	for field, value := range match {
		// Tool input decodes numbers as float64, which cannot tell apart IDs
		// beyond 2^53, so only integers it represents exactly are accepted.
		if number, ok := value.(float64); ok {
			if number != math.Trunc(number) || math.Abs(number) > maxExactFloatInteger {
				return WakeupSchedule{}, fmt.Errorf("watch match.%s must be an integer of at most %d; use a string for larger or fractional values", field, maxExactFloatInteger)
			}
			value = int64(number)
		}
		exact[field] = value
	}
	watch, err := normalizeEventWatch(EventWatch{Source: source, Kind: kind, Match: exact, ExpiresIn: expiresIn})
	if err != nil {
		return WakeupSchedule{}, err
	}
	note, err := ValidateWakeupNote(noteRaw)
	if err != nil {
		return WakeupSchedule{}, err
	}
	return WakeupSchedule{Event: &watch, Note: note}, nil
}

// ValidateWakeupDelay enforces the 5m..7d inclusive bounds on a wakeup delay.
func ValidateWakeupDelay(d time.Duration) error {
	if d < MinWakeupDelay {
		return fmt.Errorf("wakeup delay %s is shorter than minimum 5m", d)
	}
	if d > MaxWakeupDelay {
		return fmt.Errorf("wakeup delay %s exceeds maximum 7d", d)
	}
	return nil
}

// ValidateWakeupNote trims and validates a short wakeup note (nonempty UTF-8, <= 140 runes).
func ValidateWakeupNote(raw string) (string, error) {
	note := strings.TrimSpace(raw)
	if note == "" || !utf8.ValidString(note) {
		return "", errors.New("wakeup note must be nonempty valid UTF-8")
	}
	if runes := utf8.RuneCountInString(note); runes > MaxWakeupNoteRunes {
		return "", fmt.Errorf("wakeup note is %d characters; maximum is %d", runes, MaxWakeupNoteRunes)
	}
	return note, nil
}

const wakeupSelectColumns = `
	id, COALESCE(source_inbox_id, 0), kind, note, COALESCE(wake_at, 0), COALESCE(watch_inbox_id, 0),
	COALESCE(watch_source, ''), COALESCE(watch_kind, ''), COALESCE(watch_match, ''), COALESCE(expires_at, 0),
	hop, status, COALESCE(fired_inbox_id, 0),
	created_at, COALESCE(fired_at, 0), COALESCE(cancelled_at, 0)`

// CommitChiefDecision atomically finishes a running Chief inbox item, enqueues
// any child items, cancels any staged pending wakeups, and persists an optional
// one-shot wakeup in a single transaction.
func (s *Store) CommitChiefDecision(ctx context.Context, decision ChiefDecision) (ChiefDecisionResult, error) {
	if decision.InboxID < 1 {
		return ChiefDecisionResult{}, errors.New("inbox item ID must be positive")
	}
	switch decision.Status {
	case InboxStatusCompleted, InboxStatusDismissed:
	default:
		return ChiefDecisionResult{}, fmt.Errorf("invalid chief decision status %q", decision.Status)
	}
	return s.applyChiefActions(ctx, decision)
}

// EnqueueChiefItems atomically queues a batch from an interactive Chief, with no parent.
func (s *Store) EnqueueChiefItems(ctx context.Context, items []EnqueueInboxItem, schedule *WakeupSchedule) (ChiefDecisionResult, error) {
	return s.applyChiefActions(ctx, ChiefDecision{Children: items, ScheduleWakeup: schedule, Now: time.Now()})
}

func (s *Store) ScheduleChiefWakeup(ctx context.Context, schedule WakeupSchedule, now time.Time) (ChiefWakeup, error) {
	res, err := s.applyChiefActions(ctx, ChiefDecision{ScheduleWakeup: &schedule, Now: now})
	if err != nil {
		return ChiefWakeup{}, err
	}
	return *res.ScheduledWakeup, nil
}

func (s *Store) CancelChiefWakeup(ctx context.Context, id int64) error {
	_, err := s.applyChiefActions(ctx, ChiefDecision{CancelWakeupIDs: []int64{id}, Now: time.Now()})
	return err
}

// Without an inbox ID, persist the actions directly, without a parent or a
// triage decision. Both modes use the same validation and transaction.
func (s *Store) applyChiefActions(ctx context.Context, decision ChiefDecision) (ChiefDecisionResult, error) {
	normalized := make([]EnqueueInboxItem, len(decision.Children))
	for i, child := range decision.Children {
		child.ParentID = decision.InboxID
		child.RequestKey = ""
		var err error
		child, err = normalizeEnqueueItem(child)
		if err != nil {
			return ChiefDecisionResult{}, fmt.Errorf("child %d: %w", i+1, err)
		}
		if child.Target == InboxTargetChief {
			return ChiefDecisionResult{}, fmt.Errorf("child %d: cannot enqueue target %q from completion", i+1, InboxTargetChief)
		}
		normalized[i] = child
	}
	for _, cancelID := range decision.CancelWakeupIDs {
		if cancelID < 1 {
			return ChiefDecisionResult{}, errors.New("wakeup ID must be positive")
		}
	}
	var wakeAt, expiresAt *int64
	var watchMatch *string
	kind := WakeupKindTime
	if sched := decision.ScheduleWakeup; sched != nil {
		if _, err := ValidateWakeupNote(sched.Note); err != nil {
			return ChiefDecisionResult{}, err
		}
		switch {
		case sched.Event != nil:
			if sched.WatchChild != 0 || sched.Delay != 0 || !sched.WakeAt.IsZero() {
				return ChiefDecisionResult{}, errors.New("cannot combine an event watch with another wakeup")
			}
			watch, err := normalizeEventWatch(*sched.Event)
			if err != nil {
				return ChiefDecisionResult{}, err
			}
			encoded, err := json.Marshal(watch.Match)
			if err != nil {
				return ChiefDecisionResult{}, err
			}
			watchMatch = new(string(encoded))
			expiresAt = new(decision.Now.Add(sched.Event.ExpiresIn).UnixMilli())
			kind = WakeupKindEvent
		case sched.WatchChild != 0:
			if sched.WatchChild < 1 || sched.WatchChild > len(normalized) || normalized[sched.WatchChild-1].Target == InboxTargetHuman {
				return ChiefDecisionResult{}, errors.New("watch must select a dispatched staff task")
			}
			if sched.Delay != 0 || !sched.WakeAt.IsZero() {
				return ChiefDecisionResult{}, errors.New("cannot combine a staff watch with a time wakeup")
			}
			kind = WakeupKindInboxEnd
		case sched.Delay != 0 && sched.WakeAt.IsZero():
			if err := ValidateWakeupDelay(sched.Delay); err != nil {
				return ChiefDecisionResult{}, err
			}
			wakeAt = new(decision.Now.Add(sched.Delay).UnixMilli())
		case sched.Delay == 0 && !sched.WakeAt.IsZero():
			if err := ValidateWakeupDelay(sched.WakeAt.Sub(decision.Now)); err != nil {
				return ChiefDecisionResult{}, err
			}
			wakeAt = new(sched.WakeAt.UnixMilli())
		default:
			return ChiefDecisionResult{}, errors.New("specify a wakeup delay or time")
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ChiefDecisionResult{}, err
	}
	defer tx.Rollback()

	if decision.InboxID != 0 {
		result, err := tx.ExecContext(ctx, `
			UPDATE inbox_items SET status = ?, detail = ?
			WHERE id = ? AND status = 'running'
		`, decision.Status, strings.TrimSpace(decision.Detail), decision.InboxID)
		if err := recordUpdate(result, err); err != nil {
			return ChiefDecisionResult{}, fmt.Errorf("finish chief inbox item %d: %w", decision.InboxID, err)
		}
	}

	nowMs := decision.Now.UnixMilli()
	var out ChiefDecisionResult
	if len(normalized) > 0 {
		out.ChildIDs = make([]int64, 0, len(normalized))
		for i, child := range normalized {
			var childID int64
			err := tx.QueryRowContext(ctx, `
				INSERT INTO inbox_items(
					parent_id, target, source, text, request_key,
					harness, model, effort, status, created_at
				) VALUES (NULLIF(?, 0), ?, ?, ?, NULL, ?, ?, ?, 'queued', ?)
				RETURNING id
			`, decision.InboxID, child.Target, child.Source, child.Text,
				child.Harness, child.Model, child.Effort, nowMs).Scan(&childID)
			if err != nil {
				return ChiefDecisionResult{}, fmt.Errorf("enqueue child inbox item %d: %w", i+1, err)
			}
			out.ChildIDs = append(out.ChildIDs, childID)
		}
	}

	if len(decision.CancelWakeupIDs) > 0 {
		out.CancelledWakeupIDs = make([]int64, 0, len(decision.CancelWakeupIDs))
		for _, cancelID := range decision.CancelWakeupIDs {
			var status WakeupStatus
			err := tx.QueryRowContext(ctx, "SELECT status FROM chief_wakeups WHERE id = ?", cancelID).Scan(&status)
			if errors.Is(err, sql.ErrNoRows) {
				return ChiefDecisionResult{}, fmt.Errorf("wakeup #%d not found: %w", cancelID, sql.ErrNoRows)
			}
			if err != nil {
				return ChiefDecisionResult{}, fmt.Errorf("read wakeup #%d: %w", cancelID, err)
			}
			if status != WakeupStatusPending {
				return ChiefDecisionResult{}, fmt.Errorf("wakeup #%d cannot be cancelled (status is %q)", cancelID, status)
			}
			res, err := tx.ExecContext(ctx, `
				UPDATE chief_wakeups
				SET status = 'cancelled', cancelled_at = ?
				WHERE id = ? AND status = 'pending'
			`, nowMs, cancelID)
			if err := recordUpdate(res, err); err != nil {
				return ChiefDecisionResult{}, fmt.Errorf("cancel wakeup #%d: %w", cancelID, err)
			}
			out.CancelledWakeupIDs = append(out.CancelledWakeupIDs, cancelID)
		}
	}

	if decision.ScheduleWakeup != nil {
		if err := expireWatches(ctx, tx, nowMs); err != nil {
			return ChiefDecisionResult{}, err
		}
		var sourceHop int
		if decision.InboxID != 0 {
			if err := tx.QueryRowContext(ctx, "SELECT wakeup_hop FROM inbox_items WHERE id = ?", decision.InboxID).Scan(&sourceHop); err != nil {
				return ChiefDecisionResult{}, fmt.Errorf("read source inbox item %d: %w", decision.InboxID, err)
			}
		}
		if sourceHop >= MaxWakeupHops {
			return ChiefDecisionResult{}, fmt.Errorf("cannot schedule wakeup: chained auto-wakeup limit reached (hop %d/%d)", sourceHop, MaxWakeupHops)
		}

		var pendingCount int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM chief_wakeups WHERE status = 'pending'").Scan(&pendingCount); err != nil {
			return ChiefDecisionResult{}, fmt.Errorf("count pending wakeups: %w", err)
		}
		if pendingCount >= DefaultMaxPendingWakeups {
			return ChiefDecisionResult{}, fmt.Errorf("pending wakeup limit reached (%d); cancel an existing wakeup before scheduling another", DefaultMaxPendingWakeups)
		}

		var watchID *int64
		var watchSource, watchKind *string
		switch kind {
		case WakeupKindInboxEnd:
			watchID = &out.ChildIDs[decision.ScheduleWakeup.WatchChild-1]
		case WakeupKindEvent:
			watchSource = &decision.ScheduleWakeup.Event.Source
			watchKind = &decision.ScheduleWakeup.Event.Kind
		}
		w, err := scanChiefWakeup(tx.QueryRowContext(ctx, `
			INSERT INTO chief_wakeups(
				source_inbox_id, kind, note, wake_at, watch_inbox_id,
				watch_source, watch_kind, watch_match, expires_at, hop, status, created_at
			) VALUES (NULLIF(?, 0), ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?)
			RETURNING `+wakeupSelectColumns,
			decision.InboxID, kind, strings.TrimSpace(decision.ScheduleWakeup.Note), wakeAt, watchID,
			watchSource, watchKind, watchMatch, expiresAt, sourceHop+1, nowMs,
		))
		if err != nil {
			return ChiefDecisionResult{}, fmt.Errorf("insert chief wakeup: %w", err)
		}
		out.ScheduledWakeup = &w
	}

	if err := tx.Commit(); err != nil {
		return ChiefDecisionResult{}, fmt.Errorf("commit chief actions: %w", err)
	}
	return out, nil
}

// ChiefWakeups returns scheduled chief wakeups matching filter. Pending wakeups
// come first in trigger order, followed by non-pending wakeups newest first.
func (s *Store) ChiefWakeups(ctx context.Context, filter WakeupFilter) ([]ChiefWakeup, error) {
	query := "SELECT " + wakeupSelectColumns + " FROM chief_wakeups"
	var args []any
	if filter.Status != "" {
		status, err := ParseWakeupStatus(string(filter.Status))
		if err != nil {
			return nil, err
		}
		query += " WHERE status = ?"
		args = append(args, status)
	}
	query += ` ORDER BY
		CASE WHEN status = 'pending' THEN 0 ELSE 1 END,
		CASE WHEN status = 'pending' THEN wake_at END ASC,
		CASE WHEN status != 'pending' THEN COALESCE(fired_at, cancelled_at, expires_at, created_at) END DESC,
		CASE WHEN status = 'pending' THEN id END ASC,
		id DESC`
	if filter.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, filter.Limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list chief wakeups: %w", err)
	}
	defer rows.Close()

	wakeups := []ChiefWakeup{}
	for rows.Next() {
		w, err := scanChiefWakeup(rows)
		if err != nil {
			return nil, err
		}
		wakeups = append(wakeups, w)
	}
	return wakeups, rows.Err()
}

// WakeupByFiredInboxID returns the wakeup that produced inboxID, if any. When
// one event satisfied several watches, it returns the one with the item's hop.
func (s *Store) WakeupByFiredInboxID(ctx context.Context, inboxID int64) (ChiefWakeup, bool, error) {
	w, err := scanChiefWakeup(s.db.QueryRowContext(ctx,
		"SELECT "+wakeupSelectColumns+" FROM chief_wakeups WHERE fired_inbox_id = ? ORDER BY hop DESC, id LIMIT 1",
		inboxID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return ChiefWakeup{}, false, nil
	}
	if err != nil {
		return ChiefWakeup{}, false, err
	}
	return w, true, nil
}

// Unconfirmed stops leave the inbox item running until recovery confirms
// the exit. A launch failure or dismissal can be terminal without a session.
const readyWakeup = `status = 'pending' AND (
	wake_at <= ? OR EXISTS (
		SELECT 1 FROM inbox_items i
		WHERE i.id = chief_wakeups.watch_inbox_id
		  AND i.status IN ('completed', 'failed', 'interrupted', 'dismissed')
	)
)`

// An event watch past its expiry no longer matches and stops counting toward
// the pending limit. It expires without notifying Chief.
const expiredWatch = `status = 'pending' AND expires_at <= ?`

func expireWatches(ctx context.Context, tx *sql.Tx, nowMs int64) error {
	if _, err := tx.ExecContext(ctx, "UPDATE chief_wakeups SET status = 'expired' WHERE "+expiredWatch, nowMs); err != nil {
		return fmt.Errorf("expire event watches: %w", err)
	}
	return nil
}

// HasReadyWakeup reports whether a wakeup is due to fire or an event watch is
// due to expire.
func (s *Store) HasReadyWakeup(ctx context.Context, now time.Time) (bool, error) {
	var ready bool
	err := s.db.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM chief_wakeups WHERE ("+readyWakeup+") OR ("+expiredWatch+"))",
		now.UnixMilli(), now.UnixMilli()).Scan(&ready)
	return ready, err
}

// FireReadyWakeups atomically enqueues one Chief inbox item per ready wakeup
// and expires event watches past their expiry. Event watches fire only when
// a matching event is published.
func (s *Store) FireReadyWakeups(ctx context.Context, now time.Time) ([]ChiefWakeup, error) {
	// Avoid taking SQLite's writer lock on idle scheduler ticks. Eligibility is
	// rechecked inside the transaction below.
	hasDue, err := s.HasReadyWakeup(ctx, now)
	if err != nil || !hasDue {
		return nil, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	nowMs := now.UnixMilli()
	if err := expireWatches(ctx, tx, nowMs); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT `+wakeupSelectColumns+`
		FROM chief_wakeups
		WHERE `+readyWakeup+`
		ORDER BY wake_at ASC, id ASC
	`, nowMs)
	if err != nil {
		return nil, fmt.Errorf("query due chief wakeups: %w", err)
	}
	var due []ChiefWakeup
	for rows.Next() {
		w, err := scanChiefWakeup(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		due = append(due, w)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(due) == 0 {
		return nil, tx.Commit()
	}

	fired := make([]ChiefWakeup, 0, len(due))
	for _, w := range due {
		event, err := wakeupEvent(ctx, tx, w, nowMs)
		if err != nil {
			return nil, err
		}
		inboxID, err := insertChiefSignal(ctx, tx, chiefSignalRow{
			ParentID:  w.SourceInboxID,
			Text:      w.Note,
			Hop:       w.Hop,
			Event:     event,
			CreatedAt: nowMs,
		})
		if err != nil {
			return nil, fmt.Errorf("enqueue wakeup #%d inbox item: %w", w.ID, err)
		}

		updated, err := markWakeupFired(ctx, tx, w.ID, inboxID, nowMs)
		if err != nil {
			return nil, err
		}
		fired = append(fired, updated)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit fired chief wakeups: %w", err)
	}
	return fired, nil
}

func markWakeupFired(ctx context.Context, tx *sql.Tx, wakeupID, inboxID, nowMs int64) (ChiefWakeup, error) {
	w, err := scanChiefWakeup(tx.QueryRowContext(ctx, `
		UPDATE chief_wakeups
		SET status = 'fired', fired_inbox_id = ?, fired_at = ?
		WHERE id = ? AND status = 'pending'
		RETURNING `+wakeupSelectColumns,
		inboxID, nowMs, wakeupID,
	))
	if err != nil {
		return ChiefWakeup{}, fmt.Errorf("mark wakeup #%d fired: %w", wakeupID, err)
	}
	return w, nil
}

// maxStaffEndedDetailRunes bounds the outcome detail copied into a
// staff.ended payload. Migration 0028 applies the same bound.
const maxStaffEndedDetailRunes = 1000

// staffEndedPayload snapshots a watched task's outcome when its wakeup fires,
// so a later resume or retry of the task cannot change what Chief receives.
type staffEndedPayload struct {
	InboxID   int64       `json:"inboxId"`
	Target    string      `json:"target"`
	Status    InboxStatus `json:"status"`
	SessionID int64       `json:"sessionId,omitempty"`
	Detail    string      `json:"detail,omitempty"`
	Report    string      `json:"report,omitempty"`
}

// wakeupEvent describes why w fired. A timer occurs at its scheduled time; a
// watch occurs when the watched run finished, or at firing for a task that
// ended without a run.
func wakeupEvent(ctx context.Context, tx *sql.Tx, w ChiefWakeup, nowMs int64) (InboxEvent, error) {
	ref := fmt.Sprintf("wakeup #%d", w.ID)
	switch w.Kind {
	case WakeupKindTime:
		return InboxEvent{Kind: EventKindTimerDue, OccurredAt: w.WakeAt, TriggerRef: ref}, nil
	case WakeupKindInboxEnd:
		var p staffEndedPayload
		var finishedAt int64
		err := tx.QueryRowContext(ctx, `
			SELECT i.id, i.target, i.status, i.detail, i.report,
			       COALESCE(x.session_id, 0), COALESCE(x.finished_at, 0)
			FROM inbox_items i LEFT JOIN executions x ON x.id = i.execution_id
			WHERE i.id = ?
		`, w.WatchInboxID).Scan(&p.InboxID, &p.Target, &p.Status, &p.Detail, &p.Report, &p.SessionID, &finishedAt)
		if err != nil {
			return InboxEvent{}, fmt.Errorf("read watched inbox item %d: %w", w.WatchInboxID, err)
		}
		if runes := []rune(p.Detail); len(runes) > maxStaffEndedDetailRunes {
			p.Detail = string(runes[:maxStaffEndedDetailRunes])
		}
		payload, err := json.Marshal(p)
		if err != nil {
			return InboxEvent{}, err
		}
		if finishedAt == 0 {
			finishedAt = nowMs
		}
		return InboxEvent{Kind: EventKindStaffEnded, OccurredAt: finishedAt, Payload: payload, TriggerRef: ref}, nil
	default:
		return InboxEvent{}, fmt.Errorf("wakeup #%d has unknown kind %q", w.ID, w.Kind)
	}
}

func scanChiefWakeup(row interface{ Scan(...any) error }) (ChiefWakeup, error) {
	var w ChiefWakeup
	var match string
	err := row.Scan(
		&w.ID, &w.SourceInboxID, &w.Kind, &w.Note, &w.WakeAt, &w.WatchInboxID,
		&w.WatchSource, &w.WatchKind, &match, &w.ExpiresAt,
		&w.Hop, &w.Status, &w.FiredInboxID,
		&w.CreatedAt, &w.FiredAt, &w.CancelledAt,
	)
	if err != nil {
		return ChiefWakeup{}, fmt.Errorf("read chief wakeup: %w", err)
	}
	if match != "" {
		fields, err := decodePayloadFields(json.RawMessage(match))
		if err == nil {
			w.WatchMatch, err = config.NormalizeMatch(fields)
		}
		if err != nil {
			return ChiefWakeup{}, fmt.Errorf("read chief wakeup #%d match: %w", w.ID, err)
		}
	}
	return w, nil
}
