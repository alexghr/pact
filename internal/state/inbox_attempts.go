package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const holdingSlot = "phase IN ('triaging', 'dispatching', 'uncertain')"

type InboxCapacity struct {
	Enabled bool `json:"enabled"`
	Active  int  `json:"active"`
	Limit   int  `json:"limit"`
}

type InboxClaim struct {
	AttemptID  int64
	ItemID     int64
	Assignment string
}

func (s *Store) InboxCapacity(ctx context.Context) (InboxCapacity, error) {
	var cap InboxCapacity
	err := s.db.QueryRowContext(ctx, `
		SELECT enabled, (SELECT COUNT(*) FROM inbox_attempts WHERE `+holdingSlot+`), active_limit
		FROM inbox_scheduler
	`).Scan(&cap.Enabled, &cap.Active, &cap.Limit)
	return cap, err
}

// ConfigureInbox changes admission without altering existing reservations.
// Passing a zero limit keeps the installation's existing limit.
func (s *Store) ConfigureInbox(ctx context.Context, enabled bool, limit int) error {
	if limit < 0 {
		return errors.New("inbox limit must be positive")
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE inbox_scheduler SET enabled = ?, active_limit = COALESCE(NULLIF(?, 0), active_limit)
	`, enabled, limit)
	return err
}

// ClaimInbox is the daemon's admission gate. The first statement is a write,
// so independent catalogue connections cannot select from the same snapshot
// before competing for the writer lock.
func (s *Store) ClaimInbox(ctx context.Context) (InboxClaim, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return InboxClaim{}, false, err
	}
	defer tx.Rollback()

	var claim InboxClaim
	err = tx.QueryRowContext(ctx, `
		UPDATE inbox_items SET queued = 0
		WHERE id = (SELECT id FROM inbox_items WHERE queued ORDER BY id LIMIT 1)
		  AND (SELECT enabled AND active_limit > (SELECT COUNT(*) FROM inbox_attempts WHERE `+holdingSlot+`)
		       FROM inbox_scheduler)
		RETURNING id, assignment
	`).Scan(&claim.ItemID, &claim.Assignment)
	if errors.Is(err, sql.ErrNoRows) {
		return InboxClaim{}, false, nil
	}
	if err != nil {
		return InboxClaim{}, false, fmt.Errorf("reserve inbox item: %w", err)
	}
	err = tx.QueryRowContext(ctx, `
		INSERT INTO inbox_attempts(item_id, phase, created_at) VALUES (?, 'triaging', ?) RETURNING id
	`, claim.ItemID, time.Now().UnixMilli()).Scan(&claim.AttemptID)
	if err != nil {
		return InboxClaim{}, false, fmt.Errorf("record inbox attempt: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return InboxClaim{}, false, fmt.Errorf("commit inbox claim: %w", err)
	}
	return claim, true, nil
}

// BeginInboxDispatch records the boundary after which a worker might start.
// The same attempt retains its slot; a second dispatch for it is rejected.
func (s *Store) BeginInboxDispatch(ctx context.Context, attemptID int64) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE inbox_attempts SET phase = 'dispatching' WHERE id = ? AND phase = 'triaging'
	`, attemptID)
	return recordUpdate(result, err)
}

// FailInboxTriage releases the reservation only before the dispatch boundary.
// The caller must have stopped the reasoning turn before recording failure.
func (s *Store) FailInboxTriage(ctx context.Context, attemptID int64, detail string) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE inbox_attempts SET phase = 'failed', detail = ? WHERE id = ? AND phase = 'triaging'
	`, detail, attemptID)
	return recordUpdate(result, err)
}

// FinishInboxDispatch releases a reservation when the worker's terminal
// outcome is known, including after reconciliation of an uncertain dispatch.
// A failed worker, unlike a failed triage, may already have changed something.
func (s *Store) FinishInboxDispatch(ctx context.Context, attemptID int64, succeeded bool, detail string) error {
	phase := "workerFailed"
	if succeeded {
		phase = "succeeded"
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE inbox_attempts SET phase = ?, detail = ?
		WHERE id = ? AND phase IN ('dispatching', 'uncertain')
	`, phase, detail, attemptID)
	return recordUpdate(result, err)
}

// RecoverInbox runs only while the daemon has exclusive ownership. A catalogue
// row is not proof that a worker stopped; ambiguous attempts keep their slots.
func (s *Store) RecoverInbox(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE inbox_attempts
		SET detail = CASE phase
		      WHEN 'triaging' THEN 'daemon stopped before worker dispatch; safe to retry'
		      ELSE 'daemon stopped during dispatch; worker may still be running'
		    END,
		    phase = CASE phase WHEN 'triaging' THEN 'interrupted' ELSE 'uncertain' END
		WHERE phase IN ('triaging', 'dispatching')
	`)
	return err
}

// RetryInbox queues a new attempt only when the previous attempt is known not
// to have launched a worker. ClaimInbox allocates the new attempt ID.
func (s *Store) RetryInbox(ctx context.Context, itemID int64) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE inbox_items SET queued = 1
		WHERE id = ? AND NOT queued
		  AND (SELECT phase FROM inbox_attempts WHERE item_id = inbox_items.id ORDER BY id DESC LIMIT 1)
		        IN ('failed', 'interrupted')
	`, itemID)
	err = recordUpdate(result, err)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("inbox item %d is not safely retryable", itemID)
	}
	return err
}
