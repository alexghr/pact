package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const holdingSlot = "phase IN ('reserved', 'triaging', 'dispatching', 'uncertain')"

const nextSignal = `
	SELECT i.id FROM inbox_scheduler s CROSS JOIN inbox_items i
	WHERE s.singleton = 1 AND s.enabled
	  AND s.active_limit > (SELECT COUNT(*) FROM inbox_attempts WHERE ` + holdingSlot + `)
	  AND i.queued
	ORDER BY i.id LIMIT 1`

type InboxCapacity struct {
	Enabled bool `json:"enabled"`
	Active  int  `json:"active"`
	Limit   int  `json:"limit"`
}

type InboxClaim struct {
	AttemptID int64
	SignalID  int64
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

// ClaimInbox reserves a slot before any secretary or worker starts.
func (s *Store) ClaimInbox(ctx context.Context) (InboxClaim, bool, error) {
	// Don't take SQLite's writer lock on every idle scheduler tick. Recheck
	// eligibility in the UPDATE: this read does not reserve the signal.
	var ready bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS("+nextSignal+")").Scan(&ready)
	if err != nil || !ready {
		return InboxClaim{}, false, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return InboxClaim{}, false, err
	}
	defer tx.Rollback()

	var claim InboxClaim
	err = tx.QueryRowContext(ctx, `
		UPDATE inbox_items SET queued = 0 WHERE id = (`+nextSignal+`) RETURNING id
	`).Scan(&claim.SignalID)
	if errors.Is(err, sql.ErrNoRows) {
		return InboxClaim{}, false, nil
	}
	if err != nil {
		return InboxClaim{}, false, fmt.Errorf("reserve inbox item: %w", err)
	}
	err = tx.QueryRowContext(ctx, `
		INSERT INTO inbox_attempts(item_id, phase, created_at) VALUES (?, 'reserved', ?) RETURNING id
	`, claim.SignalID, time.Now().UnixMilli()).Scan(&claim.AttemptID)
	if err != nil {
		return InboxClaim{}, false, fmt.Errorf("record inbox attempt: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return InboxClaim{}, false, fmt.Errorf("commit inbox claim: %w", err)
	}
	return claim, true, nil
}

// BeginInboxTriage takes the existing reservation for one reasoning turn.
// A reserved attempt has not started and can survive a daemon restart as-is.
func (s *Store) BeginInboxTriage(ctx context.Context, attemptID int64) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE inbox_attempts SET phase = 'triaging' WHERE id = ? AND phase = 'reserved'
	`, attemptID)
	return recordUpdate(result, err)
}

// WorkerBrief is the accepted assignment, not the original signal text.
type WorkerBrief struct {
	AttemptID int64  `json:"attemptId"`
	Text      string `json:"text"`
}

// WorkerSession recovers a previous acceptance without provisioning or resuming.
func (s *Store) WorkerSession(ctx context.Context, worker WorkerBrief) (int64, error) {
	var id int64
	var brief string
	err := s.db.QueryRowContext(ctx, `
		SELECT x.session_id, a.brief FROM inbox_attempts a
		JOIN executions x ON x.id = a.worker_execution WHERE a.id = ?
	`, worker.AttemptID).Scan(&id, &brief)
	if err == nil && brief != worker.Text {
		return 0, fmt.Errorf("attempt %d already accepted a different brief for session %d", worker.AttemptID, id)
	}
	return id, err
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
		return fmt.Errorf("signal %d is not safely retryable", itemID)
	}
	return err
}
