package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

type InboxItem struct {
	ID                 int64  `json:"id"`
	Text               string `json:"text"`
	Source             string `json:"source"`
	CreatedAt          int64  `json:"createdAt"`
	Status             string `json:"status"`
	AttemptID          int64  `json:"attemptId,omitempty"`
	SessionID          int64  `json:"sessionId,omitempty"`
	Brief              string `json:"brief,omitempty"`
	AcceptedAt         int64  `json:"acceptedAt,omitempty"`
	LaunchedAt         int64  `json:"launchedAt,omitempty"`
	DeliveredAt        int64  `json:"deliveredAt,omitempty"`
	Detail             string `json:"detail,omitempty"`
	HoldsSlot          bool   `json:"holdsSlot,omitempty"`
	WaitingForCapacity bool   `json:"waitingForCapacity,omitempty"`
}

const inboxQuery = `
	SELECT i.id, i.text, i.source, i.created_at,
	       CASE WHEN i.queued THEN 'queued' ELSE a.phase END,
	       COALESCE(a.id, 0), COALESCE(a.detail, ''), COALESCE(x.session_id, 0),
	       COALESCE(a.brief, ''), COALESCE(x.created_at, 0), COALESCE(x.started_at, 0), COALESCE(a.delivered_at, 0),
	       NOT i.queued AND COALESCE(a.` + holdingSlot + `, 0),
	       i.queued AND p.enabled AND p.active_limit <= (SELECT COUNT(*) FROM inbox_attempts WHERE ` + holdingSlot + `)
	FROM inbox_items i
	CROSS JOIN inbox_scheduler p
	LEFT JOIN inbox_attempts a ON a.id = (SELECT MAX(id) FROM inbox_attempts WHERE item_id = i.id)
	LEFT JOIN executions x ON x.id = a.worker_execution`

// AddManualSignal commits the text before returning its identity. An empty
// request key means a new submission even if the text already exists.
func (s *Store) AddManualSignal(ctx context.Context, text, requestKey string) (int64, error) {
	if strings.TrimSpace(text) == "" || !utf8.ValidString(text) {
		return 0, errors.New("signal text must be nonempty and valid UTF-8")
	}

	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO inbox_items(text, source, request_key, created_at) VALUES (?, 'manual', NULLIF(?, ''), ?)
		ON CONFLICT(request_key) DO NOTHING RETURNING id
	`, text, requestKey, time.Now().UnixMilli()).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("submit inbox signal: %w", err)
	}

	// These fields never change after insertion.
	var original string
	err = s.db.QueryRowContext(ctx, "SELECT id, text FROM inbox_items WHERE request_key = ?", requestKey).Scan(&id, &original)
	if err != nil {
		return 0, fmt.Errorf("read inbox submission: %w", err)
	}
	if original != text {
		return 0, errors.New("request key already used for different text")
	}
	return id, nil
}

func (s *Store) InboxItems(ctx context.Context) ([]InboxItem, error) {
	rows, err := s.db.QueryContext(ctx, inboxQuery+" ORDER BY i.id")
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

func scanInboxItem(row interface{ Scan(...any) error }) (InboxItem, error) {
	var item InboxItem
	err := row.Scan(&item.ID, &item.Text, &item.Source, &item.CreatedAt, &item.Status,
		&item.AttemptID, &item.Detail, &item.SessionID, &item.Brief, &item.AcceptedAt, &item.LaunchedAt, &item.DeliveredAt, &item.HoldsSlot, &item.WaitingForCapacity)
	if err != nil {
		return InboxItem{}, fmt.Errorf("read inbox item: %w", err)
	}
	return item, nil
}
