package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/harness"
)

// InboxSource identifies what created an inbox item.
type InboxSource string

// InboxStatus records an inbox item's lifecycle state.
type InboxStatus string

const (
	InboxTargetChief = "chief"
	InboxTargetHuman = "human"

	InboxSourceManual InboxSource = "manual"
	InboxSourceChief  InboxSource = "chief"
	InboxSourceRetry  InboxSource = "retry"
	InboxSourceEvent  InboxSource = "event"

	InboxStatusQueued      InboxStatus = "queued"
	InboxStatusRunning     InboxStatus = "running"
	InboxStatusCompleted   InboxStatus = "completed"
	InboxStatusDismissed   InboxStatus = "dismissed"
	InboxStatusFailed      InboxStatus = "failed"
	InboxStatusInterrupted InboxStatus = "interrupted"
)

// InboxSources returns all valid inbox item sources in canonical order.
func InboxSources() []InboxSource {
	return []InboxSource{InboxSourceManual, InboxSourceChief, InboxSourceRetry, InboxSourceEvent}
}

// Valid reports whether s is a valid inbox item source.
func (s InboxSource) Valid() bool {
	switch s {
	case InboxSourceManual, InboxSourceChief, InboxSourceRetry, InboxSourceEvent:
		return true
	default:
		return false
	}
}

// ParseInboxSource trims whitespace and matches a raw inbox source case-insensitively.
func ParseInboxSource(raw string) (InboxSource, error) {
	switch InboxSource(strings.ToLower(strings.TrimSpace(raw))) {
	case InboxSourceManual:
		return InboxSourceManual, nil
	case InboxSourceChief:
		return InboxSourceChief, nil
	case InboxSourceRetry:
		return InboxSourceRetry, nil
	case InboxSourceEvent:
		return InboxSourceEvent, nil
	default:
		return "", fmt.Errorf("invalid inbox source %q (expected one of: %s)", raw, joinEnumValues(InboxSources()))
	}
}

// InboxStatuses returns all valid inbox item statuses in canonical order.
func InboxStatuses() []InboxStatus {
	return []InboxStatus{
		InboxStatusQueued,
		InboxStatusRunning,
		InboxStatusCompleted,
		InboxStatusDismissed,
		InboxStatusFailed,
		InboxStatusInterrupted,
	}
}

// Valid reports whether s is a valid inbox item status.
func (s InboxStatus) Valid() bool {
	switch s {
	case InboxStatusQueued, InboxStatusRunning, InboxStatusCompleted, InboxStatusDismissed, InboxStatusFailed, InboxStatusInterrupted:
		return true
	default:
		return false
	}
}

// IsTerminal reports whether s is a terminal inbox item status.
func (s InboxStatus) IsTerminal() bool {
	switch s {
	case InboxStatusCompleted, InboxStatusDismissed, InboxStatusFailed, InboxStatusInterrupted:
		return true
	default:
		return false
	}
}

// ParseInboxStatus trims whitespace and matches a raw inbox status case-insensitively.
func ParseInboxStatus(raw string) (InboxStatus, error) {
	switch InboxStatus(strings.ToLower(strings.TrimSpace(raw))) {
	case InboxStatusQueued:
		return InboxStatusQueued, nil
	case InboxStatusRunning:
		return InboxStatusRunning, nil
	case InboxStatusCompleted:
		return InboxStatusCompleted, nil
	case InboxStatusDismissed:
		return InboxStatusDismissed, nil
	case InboxStatusFailed:
		return InboxStatusFailed, nil
	case InboxStatusInterrupted:
		return InboxStatusInterrupted, nil
	default:
		return "", fmt.Errorf("invalid inbox status %q (expected one of: %s)", raw, joinEnumValues(InboxStatuses()))
	}
}

type InboxItem struct {
	ID          int64        `json:"id"`
	ParentID    int64        `json:"parentId,omitempty"`
	Target      string       `json:"target"`
	Source      InboxSource  `json:"source"`
	Text        string       `json:"text"`
	Harness     harness.Name `json:"harness,omitempty"`
	Model       string       `json:"model,omitempty"`
	Effort      string       `json:"effort,omitempty"`
	Status      InboxStatus  `json:"status"`
	Detail      string       `json:"detail,omitempty"`
	Report      string       `json:"report,omitempty"`
	SessionID   int64        `json:"sessionId,omitempty"`
	ExecutionID int64        `json:"-"`
	WakeupHop   int          `json:"wakeupHop,omitempty"`
	Event       *InboxEvent  `json:"event,omitempty"`
	CreatedAt   int64        `json:"createdAt"`
	AcceptedAt  int64        `json:"acceptedAt,omitempty"`
	LaunchedAt  int64        `json:"launchedAt,omitempty"`
	DeliveredAt int64        `json:"deliveredAt,omitempty"`
	FinishedAt  int64        `json:"-"`
}

type InboxFilter struct {
	Target   string
	ParentID int64
	Statuses []InboxStatus
	Since    time.Time
	Limit    int
}

type EnqueueInboxItem struct {
	ParentID   int64
	Target     string
	Source     InboxSource
	Text       string
	RequestKey string
	Harness    harness.Name
	Model      string
	Effort     string
}

const inboxQuery = `
	SELECT i.id, COALESCE(i.parent_id, 0), i.target, i.source, i.text,
	       i.harness, i.model, i.effort, i.status, i.detail, i.report,
	       COALESCE(x.session_id, 0), COALESCE(i.execution_id, 0), i.wakeup_hop,
	       i.event_kind, COALESCE(i.event_at, 0), i.event_payload, i.trigger_ref, i.event_source, i.event_key,
	       i.created_at, COALESCE(x.created_at, 0), COALESCE(x.started_at, 0), COALESCE(i.delivered_at, 0),
	       COALESCE(x.finished_at, 0)
	FROM inbox_items i
	LEFT JOIN executions x ON x.id = i.execution_id`

const nextInboxForTarget = `
	SELECT i.id FROM inbox_items i
	WHERE i.target = ?
	  AND i.status = 'queued'
	  AND NOT EXISTS (
	    SELECT 1 FROM inbox_items r
	    WHERE r.target = ? AND r.status = 'running'
	  )
	ORDER BY CASE WHEN i.source = 'event' THEN 1 ELSE 0 END, i.id LIMIT 1`

// AddManualSignal commits a manual signal for the chief queue. An empty request
// key creates a new submission even if identical text already exists.
func (s *Store) AddManualSignal(ctx context.Context, text, requestKey string) (int64, error) {
	return s.EnqueueInbox(ctx, EnqueueInboxItem{
		Target:     InboxTargetChief,
		Source:     InboxSourceManual,
		Text:       text,
		RequestKey: requestKey,
	})
}

// EnqueueInbox inserts a queued inbox item for target. When RequestKey is
// nonempty, retries with the same target, source and text return the original ID.
func (s *Store) EnqueueInbox(ctx context.Context, item EnqueueInboxItem) (int64, error) {
	item, err := normalizeEnqueueItem(item)
	if err != nil {
		return 0, err
	}

	var id int64
	err = s.db.QueryRowContext(ctx, `
		INSERT INTO inbox_items(
			parent_id, target, source, text, request_key,
			harness, model, effort, status, created_at
		) VALUES (
			NULLIF(?, 0), ?, ?, ?, NULLIF(?, ''),
			?, ?, ?, 'queued', ?
		)
		ON CONFLICT(request_key) DO NOTHING RETURNING id
	`, item.ParentID, item.Target, item.Source, item.Text, item.RequestKey,
		item.Harness, item.Model, item.Effort, time.Now().UnixMilli()).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("enqueue inbox item: %w", err)
	}

	// A retry must not silently redirect a submission to another recipient.
	var same bool
	err = s.db.QueryRowContext(ctx, `
		SELECT id, target = ? AND source = ? AND text = ?
		FROM inbox_items WHERE request_key = ?
	`, item.Target, item.Source, item.Text, item.RequestKey).Scan(&id, &same)
	if err != nil {
		return 0, fmt.Errorf("read inbox submission: %w", err)
	}
	if !same {
		return 0, errors.New("request key already used for a different submission")
	}
	return id, nil
}

// IsValidInboxTarget reports whether target is a valid built-in target
// ("chief" or "human") or staff target name (ASCII letters, digits, '-' or '_',
// starting with an ASCII letter or digit).
func IsValidInboxTarget(target string) bool {
	switch target {
	case InboxTargetChief, InboxTargetHuman:
		return true
	}
	return config.ValidateStaffName(target) == nil
}

// ValidateInboxText checks that text is nonempty and valid UTF-8.
func ValidateInboxText(text string) error {
	if strings.TrimSpace(text) == "" || !utf8.ValidString(text) {
		return errors.New("inbox item text must be nonempty and valid UTF-8")
	}
	return nil
}

func isClaimableTarget(target string) bool {
	return IsValidInboxTarget(target) && target != InboxTargetHuman
}

func normalizeEnqueueItem(item EnqueueInboxItem) (EnqueueInboxItem, error) {
	if item.ParentID < 0 {
		return EnqueueInboxItem{}, errors.New("parent ID must not be negative")
	}
	if err := ValidateInboxText(item.Text); err != nil {
		return EnqueueInboxItem{}, err
	}
	if item.Target == "" {
		item.Target = InboxTargetChief
	}
	if !IsValidInboxTarget(item.Target) {
		return EnqueueInboxItem{}, fmt.Errorf("invalid inbox target %q (expected chief, human, or staff name)", item.Target)
	}
	if item.Source == "" {
		item.Source = InboxSourceManual
	} else {
		source, err := ParseInboxSource(string(item.Source))
		if err != nil {
			return EnqueueInboxItem{}, err
		}
		if source == InboxSourceEvent {
			return EnqueueInboxItem{}, fmt.Errorf("inbox source %q is reserved for automated signals", source)
		}
		item.Source = source
	}
	if rawHarness := strings.TrimSpace(string(item.Harness)); rawHarness != "" {
		parsed, err := harness.ParseName(rawHarness)
		if err != nil {
			return EnqueueInboxItem{}, err
		}
		item.Harness = parsed
	} else {
		item.Harness = ""
	}
	item.Model = strings.TrimSpace(item.Model)
	item.Effort = strings.TrimSpace(item.Effort)
	return item, nil
}

// InboxItems returns persisted inbox items matching filter, newest first.
func (s *Store) InboxItems(ctx context.Context, filter InboxFilter) ([]InboxItem, error) {
	query := inboxQuery
	var clauses []string
	var args []any

	if filter.Target != "" {
		clauses = append(clauses, "i.target = ?")
		args = append(args, filter.Target)
	}
	if filter.ParentID > 0 {
		clauses = append(clauses, "i.parent_id = ?")
		args = append(args, filter.ParentID)
	}
	if len(filter.Statuses) > 0 {
		clauses = append(clauses, "i.status IN ("+placeholders(len(filter.Statuses))+")")
		for _, status := range filter.Statuses {
			args = append(args, status)
		}
	}
	if !filter.Since.IsZero() {
		clauses = append(clauses, "i.created_at >= ?")
		args = append(args, filter.Since.UnixMilli())
	}
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY i.created_at DESC, i.id DESC"
	if filter.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, filter.Limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list inbox: %w", err)
	}
	defer rows.Close()

	items := []InboxItem{}
	for rows.Next() {
		item, err := scanInboxItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) InboxItem(ctx context.Context, id int64) (InboxItem, error) {
	return scanInboxItem(s.db.QueryRowContext(ctx, inboxQuery+" WHERE i.id = ?", id))
}

// InboxItemBySession returns the most recent inbox item linked to an execution
// of sessionID, or sql.ErrNoRows if sessionID was not created for an inbox item.
func (s *Store) InboxItemBySession(ctx context.Context, sessionID int64) (InboxItem, error) {
	return scanInboxItem(s.db.QueryRowContext(ctx, inboxQuery+`
		WHERE x.session_id = ?
		ORDER BY i.id DESC
		LIMIT 1
	`, sessionID))
}

// InboxChildren returns direct child inbox items of parentID in creation order.
func (s *Store) InboxChildren(ctx context.Context, parentID int64) ([]InboxItem, error) {
	rows, err := s.db.QueryContext(ctx, inboxQuery+" WHERE i.parent_id = ? ORDER BY i.id ASC", parentID)
	if err != nil {
		return nil, fmt.Errorf("list inbox children for %d: %w", parentID, err)
	}
	defer rows.Close()

	items := []InboxItem{}
	for rows.Next() {
		item, err := scanInboxItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// HasQueuedInbox reports whether target has a claimable queued item (no item
// for target is currently running).
func (s *Store) HasQueuedInbox(ctx context.Context, target string) (bool, error) {
	if !isClaimableTarget(target) {
		return false, fmt.Errorf("target %q cannot be claimed by a scheduler", target)
	}
	var ready bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS("+nextInboxForTarget+")", target, target).Scan(&ready)
	return ready, err
}

// HasRunningInbox reports whether target currently has a running inbox item.
func (s *Store) HasRunningInbox(ctx context.Context, target string) (bool, error) {
	if !IsValidInboxTarget(target) {
		return false, fmt.Errorf("invalid inbox target %q", target)
	}
	var running bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM inbox_items
			WHERE target = ? AND status = 'running'
		)
	`, target).Scan(&running)
	return running, err
}

// QueuedStaffTargets returns distinct named staff targets that currently have
// a claimable queued item (no running item for that target), ordered by their
// oldest queued item ID.
func (s *Store) QueuedStaffTargets(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT i.target
		FROM inbox_items i
		WHERE i.target NOT IN (?, ?)
		  AND i.status = 'queued'
		  AND NOT EXISTS (
		    SELECT 1 FROM inbox_items r
		    WHERE r.target = i.target AND r.status = 'running'
		  )
		GROUP BY i.target
		ORDER BY MIN(i.id)
	`, InboxTargetChief, InboxTargetHuman)
	if err != nil {
		return nil, fmt.Errorf("list queued staff targets: %w", err)
	}
	defer rows.Close()

	var targets []string
	for rows.Next() {
		var target string
		if err := rows.Scan(&target); err != nil {
			return nil, fmt.Errorf("read queued staff target: %w", err)
		}
		targets = append(targets, target)
	}
	return targets, rows.Err()
}

// ActiveStaffInboxItems returns running and queued inbox items targeting named
// staff members, ordered by ID.
func (s *Store) ActiveStaffInboxItems(ctx context.Context) ([]InboxItem, error) {
	rows, err := s.db.QueryContext(ctx, inboxQuery+`
		WHERE i.target NOT IN (?, ?)
		  AND i.status IN (?, ?)
		ORDER BY i.id
	`, InboxTargetChief, InboxTargetHuman, InboxStatusRunning, InboxStatusQueued)
	if err != nil {
		return nil, fmt.Errorf("list active staff inbox items: %w", err)
	}
	defer rows.Close()

	items := []InboxItem{}
	for rows.Next() {
		item, err := scanInboxItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// LatestTerminalStaffInboxItems returns the most recent terminal (completed,
// failed, interrupted, or dismissed) inbox item per named staff target, ordered
// by target. Staff items run strictly FIFO by ID per target, so the highest
// terminal ID is the latest.
func (s *Store) LatestTerminalStaffInboxItems(ctx context.Context) ([]InboxItem, error) {
	rows, err := s.db.QueryContext(ctx, `
		WITH ranked AS (
			SELECT i.id,
			       ROW_NUMBER() OVER (PARTITION BY i.target ORDER BY i.id DESC) AS rn
			FROM inbox_items i
			WHERE i.target NOT IN (?, ?)
			  AND i.status IN (?, ?, ?, ?)
		)
		`+inboxQuery+`
		JOIN ranked r ON r.id = i.id AND r.rn = 1
		ORDER BY i.target
	`, InboxTargetChief, InboxTargetHuman,
		InboxStatusCompleted, InboxStatusFailed, InboxStatusInterrupted, InboxStatusDismissed)
	if err != nil {
		return nil, fmt.Errorf("list latest terminal staff inbox items: %w", err)
	}
	defer rows.Close()

	items := []InboxItem{}
	for rows.Next() {
		item, err := scanInboxItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// ClaimInbox transitions the oldest queued item for target to running when no
// other item for target is currently running.
func (s *Store) ClaimInbox(ctx context.Context, target string) (InboxItem, bool, error) {
	// Avoid taking SQLite's writer lock on idle scheduler ticks. Eligibility is
	// rechecked inside the atomic UPDATE below.
	ready, err := s.HasQueuedInbox(ctx, target)
	if err != nil || !ready {
		return InboxItem{}, false, err
	}

	item, err := scanInboxItem(s.db.QueryRowContext(ctx, `
		UPDATE inbox_items SET status = 'running'
		WHERE id = (`+nextInboxForTarget+`)
		RETURNING id, COALESCE(parent_id, 0), target, source, text,
		          harness, model, effort, status, detail, report,
		          0, COALESCE(execution_id, 0), wakeup_hop,
		          event_kind, COALESCE(event_at, 0), event_payload, trigger_ref, event_source, event_key,
		          created_at, 0, 0, COALESCE(delivered_at, 0), 0
	`, target, target))
	if errors.Is(err, sql.ErrNoRows) {
		return InboxItem{}, false, nil
	}
	if err != nil {
		return InboxItem{}, false, fmt.Errorf("claim inbox item for %s: %w", target, err)
	}
	return item, true, nil
}

// SetStaffReport saves a supplementary note without completing the run.
func (s *Store) SetStaffReport(ctx context.Context, id int64, report string) error {
	report = strings.TrimSpace(report)
	if report == "" || !utf8.ValidString(report) || utf8.RuneCountInString(report) > 280 {
		return errors.New("report must contain 1 to 280 characters")
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE inbox_items SET report = ?
		WHERE id = ? AND target NOT IN ('chief', 'human') AND status = 'running'
		  AND EXISTS (
		    SELECT 1 FROM executions x
		    WHERE x.id = inbox_items.execution_id AND x.status = 'running'
		  )
	`, report, id)
	return recordUpdate(result, err)
}

// FinishInboxItem transitions a running inbox item to a terminal status.
func (s *Store) FinishInboxItem(ctx context.Context, id int64, status InboxStatus, detail string) error {
	if !status.IsTerminal() {
		return fmt.Errorf("invalid terminal inbox status %q", status)
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE inbox_items SET status = ?, detail = ?
		WHERE id = ? AND status = 'running'
		  AND NOT EXISTS (
		    SELECT 1 FROM executions x
		    WHERE x.id = inbox_items.execution_id AND x.status = 'stopUnconfirmed'
		  )
	`, status, detail, id)
	return recordUpdate(result, err)
}

// RecoverInbox runs while the daemon holds exclusive catalogue ownership.
// Running items without an active or stopUnconfirmed execution become
// interrupted so schedulers can advance and the operator can retry them
// explicitly. Items whose execution stop is unconfirmed remain running to
// keep their target queue blocked until reconciled.
func (s *Store) RecoverInbox(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE inbox_items
		SET status = 'interrupted',
		    detail = 'daemon stopped while running; safe to retry'
		WHERE status = 'running'
		  AND (
		    execution_id IS NULL
		    OR NOT EXISTS (
		      SELECT 1 FROM executions x
		      WHERE x.id = inbox_items.execution_id
		        AND x.status IN ('starting', 'running', 'stopUnconfirmed')
		    )
		  )
	`)
	return err
}

// DismissInboxItems transitions each queued inbox item in ids to dismissed.
// Duplicate IDs are ignored after the first attempt. It continues past per-item
// failures and returns all errors joined.
func (s *Store) DismissInboxItems(ctx context.Context, ids []int64) error {
	var errs []error
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := s.DismissInboxItem(ctx, id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// DismissInboxItem transitions a queued inbox item to dismissed.
func (s *Store) DismissInboxItem(ctx context.Context, id int64) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE inbox_items SET status = 'dismissed'
		WHERE id = ? AND status = 'queued'
	`, id)
	if err != nil {
		return fmt.Errorf("dismiss inbox item %d: %w", id, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("dismiss inbox item %d: %w", id, err)
	}
	if rows > 0 {
		return nil
	}
	var status InboxStatus
	err = s.db.QueryRowContext(ctx, "SELECT status FROM inbox_items WHERE id = ?", id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("unknown inbox item %d", id)
	}
	if err != nil {
		return fmt.Errorf("read inbox item %d: %w", id, err)
	}
	return fmt.Errorf("inbox item %d has status %q (only queued items can be dismissed)", id, status)
}

func scanInboxItem(row interface{ Scan(...any) error }) (InboxItem, error) {
	var item InboxItem
	var event InboxEvent
	var payload string
	err := row.Scan(
		&item.ID, &item.ParentID, &item.Target, &item.Source, &item.Text,
		&item.Harness, &item.Model, &item.Effort, &item.Status, &item.Detail, &item.Report,
		&item.SessionID, &item.ExecutionID, &item.WakeupHop,
		&event.Kind, &event.OccurredAt, &payload, &event.TriggerRef, &event.Source, &event.Key,
		&item.CreatedAt, &item.AcceptedAt, &item.LaunchedAt, &item.DeliveredAt,
		&item.FinishedAt,
	)
	if err != nil {
		return InboxItem{}, fmt.Errorf("read inbox item: %w", err)
	}
	if event.Kind != "" {
		if payload != "" {
			event.Payload = json.RawMessage(payload)
		}
		item.Event = &event
	}
	return item, nil
}
