package state

import (
	"context"
	"errors"
	"time"
)

// BindBackendRef retains the initial native conversation. Later native navigation
// must not redirect the Pact session to a different conversation.
func (s *Store) BindBackendRef(ctx context.Context, executionID int64, ref string, delivered bool) error {
	if ref == "" {
		return errors.New("backend reference is empty")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var saved string
	err = tx.QueryRowContext(ctx, `UPDATE sessions
        SET backend_ref = CASE WHEN backend_ref = '' THEN ? ELSE backend_ref END
        WHERE id = (SELECT session_id FROM executions WHERE id = ?) RETURNING backend_ref`, ref, executionID).Scan(&saved)
	if err != nil {
		return err
	}
	if delivered && ref == saved {
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_attempts SET delivered_at = ?
			WHERE worker_execution = ? AND delivered_at IS NULL`, time.Now().UnixMilli(), executionID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
