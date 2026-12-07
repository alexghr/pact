package state

import (
	"context"
	"database/sql"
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
	InboxTargetChief  = "chief"
	InboxTargetWorker = "worker"
	InboxTargetHuman  = "human"

	InboxSourceManual InboxSource = "manual"
	InboxSourceChief  InboxSource = "chief"
	InboxSourceRetry  InboxSource = "retry"

	InboxStatusQueued      InboxStatus = "queued"
	InboxStatusRunning     InboxStatus = "running"
	InboxStatusCompleted   InboxStatus = "completed"
	InboxStatusDismissed   InboxStatus = "dismissed"
	InboxStatusFailed      InboxStatus = "failed"
	InboxStatusInterrupted InboxStatus = "interrupted"
)

// InboxSources returns all valid inbox item sources in canonical order.
func InboxSources() []InboxSource {
	return []InboxSource{InboxSourceManual, InboxSourceChief, InboxSourceRetry}
}

// Valid reports whether s is a valid inbox item source.
func (s InboxSource) Valid() bool {
	switch s {
	case InboxSourceManual, InboxSourceChief, InboxSourceRetry:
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

// IsRetryable reports whether an inbox item in status s can be retried.
func (s InboxStatus) IsRetryable() bool {
	switch s {
	case InboxStatusFailed, InboxStatusInterrupted, InboxStatusDismissed:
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
	SessionID   int64        `json:"sessionId,omitempty"`
	ExecutionID int64        `json:"-"`
	CreatedAt   int64        `json:"createdAt"`
	AcceptedAt  int64        `json:"acceptedAt,omitempty"`
	LaunchedAt  int64        `json:"launchedAt,omitempty"`
	DeliveredAt int64        `json:"deliveredAt,omitempty"`
}

type InboxFilter struct {
	Target   string
	ParentID int64
	Statuses []InboxStatus
	Since    time.Time
	Limit    int
}

type InboxSchedulerStatus struct {
	Enabled bool `json:"enabled"`
	Running int  `json:"running"`
	Queued  int  `json:"queued"`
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
	       i.harness, i.model, i.effort, i.status, i.detail,
	       COALESCE(x.session_id, 0), COALESCE(i.execution_id, 0),
	       i.created_at, COALESCE(x.created_at, 0), COALESCE(x.started_at, 0), COALESCE(i.delivered_at, 0)
	FROM inbox_items i
	LEFT JOIN executions x ON x.id = i.execution_id`

const nextInboxForTarget = `
	SELECT i.id FROM inbox_scheduler s CROSS JOIN inbox_items i
	WHERE s.singleton = 1 AND s.enabled
	  AND i.target = ?
	  AND i.status = 'queued'
	  AND NOT EXISTS (
	    SELECT 1 FROM inbox_items r
	    WHERE r.target = ? AND r.status = 'running'
	  )
	ORDER BY i.id LIMIT 1`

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
// nonempty, repeating the same key with the same text returns the original ID.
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

	// Request key already exists; confirm idempotency against the original text.
	var original string
	err = s.db.QueryRowContext(ctx, "SELECT id, text FROM inbox_items WHERE request_key = ?", item.RequestKey).Scan(&id, &original)
	if err != nil {
		return 0, fmt.Errorf("read inbox submission: %w", err)
	}
	if original != item.Text {
		return 0, errors.New("request key already used for different text")
	}
	return id, nil
}

// IsValidInboxTarget reports whether target is a valid built-in target
// ("chief", "worker", or "human") or staff target name (ASCII letters, digits,
// '-' or '_', starting with an ASCII letter or digit).
func IsValidInboxTarget(target string) bool {
	switch target {
	case InboxTargetChief, InboxTargetWorker, InboxTargetHuman:
		return true
	}
	return config.ValidateStaffName(target) == nil
}

func isClaimableTarget(target string) bool {
	return IsValidInboxTarget(target) && target != InboxTargetHuman
}

func normalizeEnqueueItem(item EnqueueInboxItem) (EnqueueInboxItem, error) {
	if strings.TrimSpace(item.Text) == "" || !utf8.ValidString(item.Text) {
		return EnqueueInboxItem{}, errors.New("inbox item text must be nonempty and valid UTF-8")
	}
	if item.Target == "" {
		item.Target = InboxTargetChief
	}
	if !IsValidInboxTarget(item.Target) {
		return EnqueueInboxItem{}, fmt.Errorf("invalid inbox target %q (expected chief, worker, human, or staff name)", item.Target)
	}
	if item.Source == "" {
		item.Source = InboxSourceManual
	} else {
		source, err := ParseInboxSource(string(item.Source))
		if err != nil {
			return EnqueueInboxItem{}, err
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

func (s *Store) InboxStatus(ctx context.Context) (InboxSchedulerStatus, error) {
	var status InboxSchedulerStatus
	err := s.db.QueryRowContext(ctx, `
		SELECT enabled,
		       (SELECT COUNT(*) FROM inbox_items WHERE status = 'running'),
		       (SELECT COUNT(*) FROM inbox_items WHERE status = 'queued')
		FROM inbox_scheduler
	`).Scan(&status.Enabled, &status.Running, &status.Queued)
	return status, err
}

// SetInboxEnabled enables or pauses target schedulers without altering running items.
func (s *Store) SetInboxEnabled(ctx context.Context, enabled bool) error {
	_, err := s.db.ExecContext(ctx, "UPDATE inbox_scheduler SET enabled = ?", enabled)
	return err
}

// HasQueuedInbox reports whether target has a claimable queued item (the
// scheduler is enabled and no item for target is currently running).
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
// a claimable queued item (scheduler enabled and no running item for that
// target), ordered by their oldest queued item ID.
func (s *Store) QueuedStaffTargets(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT i.target
		FROM inbox_scheduler s
		CROSS JOIN inbox_items i
		WHERE s.singleton = 1 AND s.enabled
		  AND i.target NOT IN (?, ?, ?)
		  AND i.status = 'queued'
		  AND NOT EXISTS (
		    SELECT 1 FROM inbox_items r
		    WHERE r.target = i.target AND r.status = 'running'
		  )
		GROUP BY i.target
		ORDER BY MIN(i.id)
	`, InboxTargetChief, InboxTargetWorker, InboxTargetHuman)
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
		WHERE i.target NOT IN (?, ?, ?)
		  AND i.status IN (?, ?)
		ORDER BY i.id
	`, InboxTargetChief, InboxTargetWorker, InboxTargetHuman, InboxStatusRunning, InboxStatusQueued)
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

// ClaimInbox transitions the oldest queued item for target to running when the
// scheduler is enabled and no other item for target is currently running.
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
		          harness, model, effort, status, detail,
		          0, COALESCE(execution_id, 0), created_at, 0, 0, COALESCE(delivered_at, 0)
	`, target, target))
	if errors.Is(err, sql.ErrNoRows) {
		return InboxItem{}, false, nil
	}
	if err != nil {
		return InboxItem{}, false, fmt.Errorf("claim inbox item for %s: %w", target, err)
	}
	return item, true, nil
}

// CompleteInboxAndEnqueueMany atomically marks a running parent item completed
// with detail and inserts all queued child items linked via parent_id in order.
func (s *Store) CompleteInboxAndEnqueueMany(ctx context.Context, parentID int64, detail string, children []EnqueueInboxItem) ([]int64, error) {
	if len(children) == 0 {
		return nil, errors.New("at least one child inbox item is required")
	}

	normalized := make([]EnqueueInboxItem, len(children))
	for i, child := range children {
		child.ParentID = parentID
		child.RequestKey = ""
		var err error
		child, err = normalizeEnqueueItem(child)
		if err != nil {
			return nil, fmt.Errorf("child %d: %w", i+1, err)
		}
		if child.Target == InboxTargetChief {
			return nil, fmt.Errorf("child %d: cannot enqueue target %q from completion", i+1, InboxTargetChief)
		}
		normalized[i] = child
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		UPDATE inbox_items SET status = 'completed', detail = ?
		WHERE id = ? AND status = 'running'
	`, strings.TrimSpace(detail), parentID)
	if err := recordUpdate(result, err); err != nil {
		return nil, fmt.Errorf("complete inbox item %d: %w", parentID, err)
	}

	now := time.Now().UnixMilli()
	childIDs := make([]int64, 0, len(normalized))
	for i, child := range normalized {
		var childID int64
		err = tx.QueryRowContext(ctx, `
			INSERT INTO inbox_items(
				parent_id, target, source, text, request_key,
				harness, model, effort, status, created_at
			) VALUES (?, ?, ?, ?, NULL, ?, ?, ?, 'queued', ?)
			RETURNING id
		`, parentID, child.Target, child.Source, child.Text,
			child.Harness, child.Model, child.Effort, now).Scan(&childID)
		if err != nil {
			return nil, fmt.Errorf("enqueue child inbox item %d: %w", i+1, err)
		}
		childIDs = append(childIDs, childID)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit inbox completion: %w", err)
	}
	return childIDs, nil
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

// RetryInbox inserts a new queued child row linked via parent_id for a failed,
// interrupted, or dismissed item.
func (s *Store) RetryInbox(ctx context.Context, itemID int64) (InboxItem, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return InboxItem{}, err
	}
	defer tx.Rollback()

	var target, text, harnessName, model, effort string
	var status InboxStatus
	err = tx.QueryRowContext(ctx, `
		SELECT target, text, harness, model, effort, status
		FROM inbox_items WHERE id = ?
	`, itemID).Scan(&target, &text, &harnessName, &model, &effort, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return InboxItem{}, fmt.Errorf("inbox item %d not found: %w", itemID, sql.ErrNoRows)
	}
	if err != nil {
		return InboxItem{}, fmt.Errorf("read inbox item %d: %w", itemID, err)
	}
	if !status.IsRetryable() {
		return InboxItem{}, fmt.Errorf("inbox item %d with status %q is not retryable", itemID, status)
	}

	item, err := scanInboxItem(tx.QueryRowContext(ctx, `
		INSERT INTO inbox_items(
			parent_id, target, source, text, request_key,
			harness, model, effort, status, created_at
		) VALUES (?, ?, 'retry', ?, NULL, ?, ?, ?, 'queued', ?)
		RETURNING id, COALESCE(parent_id, 0), target, source, text,
		          harness, model, effort, status, detail,
		          0, COALESCE(execution_id, 0), created_at, 0, 0, COALESCE(delivered_at, 0)
	`, itemID, target, text, harnessName, model, effort, time.Now().UnixMilli()))
	if err != nil {
		return InboxItem{}, fmt.Errorf("retry inbox item %d: %w", itemID, err)
	}
	if err := tx.Commit(); err != nil {
		return InboxItem{}, fmt.Errorf("commit inbox retry: %w", err)
	}
	return item, nil
}

func scanInboxItem(row interface{ Scan(...any) error }) (InboxItem, error) {
	var item InboxItem
	err := row.Scan(
		&item.ID, &item.ParentID, &item.Target, &item.Source, &item.Text,
		&item.Harness, &item.Model, &item.Effort, &item.Status, &item.Detail,
		&item.SessionID, &item.ExecutionID,
		&item.CreatedAt, &item.AcceptedAt, &item.LaunchedAt, &item.DeliveredAt,
	)
	if err != nil {
		return InboxItem{}, fmt.Errorf("read inbox item: %w", err)
	}
	return item, nil
}
