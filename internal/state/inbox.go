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
	Assignment         string `json:"assignment"`
	Origin             string `json:"origin"`
	CreatedAt          int64  `json:"createdAt"`
	Status             string `json:"status"`
	AttemptID          int64  `json:"attemptId,omitempty"`
	Detail             string `json:"detail,omitempty"`
	HoldsSlot          bool   `json:"holdsSlot,omitempty"`
	WaitingForCapacity bool   `json:"waitingForCapacity,omitempty"`
}

const inboxQuery = `
	SELECT i.id, i.assignment, i.origin, i.created_at,
	       CASE WHEN i.queued THEN 'queued' ELSE a.phase END,
	       COALESCE(a.id, 0), COALESCE(a.detail, ''),
	       NOT i.queued AND COALESCE(a.` + holdingSlot + `, 0),
	       i.queued AND p.enabled AND p.active_limit <= (SELECT COUNT(*) FROM inbox_attempts WHERE ` + holdingSlot + `)
	FROM inbox_items i
	CROSS JOIN inbox_scheduler p
	LEFT JOIN inbox_attempts a ON a.id = (SELECT MAX(id) FROM inbox_attempts WHERE item_id = i.id)`

// AddInboxItem commits the assignment before returning its identity. An empty
// request key means a new submission even if the assignment already exists.
func (s *Store) AddInboxItem(ctx context.Context, assignment, requestKey string) (int64, error) {
	if strings.TrimSpace(assignment) == "" || !utf8.ValidString(assignment) {
		return 0, errors.New("assignment must be nonempty UTF-8 text")
	}

	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO inbox_items(assignment, request_key, created_at) VALUES (?, NULLIF(?, ''), ?)
		ON CONFLICT(request_key) DO NOTHING RETURNING id
	`, assignment, requestKey, time.Now().UnixMilli()).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("submit inbox item: %w", err)
	}

	// These fields never change after insertion.
	var original string
	err = s.db.QueryRowContext(ctx, "SELECT id, assignment FROM inbox_items WHERE request_key = ?", requestKey).Scan(&id, &original)
	if err != nil {
		return 0, fmt.Errorf("read inbox submission: %w", err)
	}
	if original != assignment {
		return 0, errors.New("request key already used for a different assignment")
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
	err := row.Scan(&item.ID, &item.Assignment, &item.Origin, &item.CreatedAt, &item.Status,
		&item.AttemptID, &item.Detail, &item.HoldsSlot, &item.WaitingForCapacity)
	if err != nil {
		return InboxItem{}, fmt.Errorf("read inbox item: %w", err)
	}
	return item, nil
}
