package state

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type UnfinishedExecution struct {
	ID, SessionID int64
	Status        ExecutionStatus
	Engine        sql.NullString
	ContainerID   string
	Error         string
}

// UnfinishedExecutions includes older runs, not only the latest run of each
// session: an old execution can still own a target queue or workspace.
func (s *Store) UnfinishedExecutions(ctx context.Context) ([]UnfinishedExecution, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, session_id, status, docker_engine, agent_container, error
		FROM executions
		WHERE status IN ('starting', 'running', 'stopUnconfirmed')
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var executions []UnfinishedExecution
	for rows.Next() {
		var execution UnfinishedExecution
		if err := rows.Scan(&execution.ID, &execution.SessionID, &execution.Status, &execution.Engine, &execution.ContainerID, &execution.Error); err != nil {
			return nil, err
		}
		executions = append(executions, execution)
	}
	return executions, rows.Err()
}

// UnfinishedSessionExecution returns the most recent unfinished execution for
// sessionID, or ok=false if every execution of that session has finished.
func (s *Store) UnfinishedSessionExecution(ctx context.Context, sessionID int64) (UnfinishedExecution, bool, error) {
	var execution UnfinishedExecution
	err := s.db.QueryRowContext(ctx, `
		SELECT id, session_id, status, docker_engine, agent_container, error
		FROM executions
		WHERE session_id = ? AND status IN ('starting', 'running', 'stopUnconfirmed')
		ORDER BY id DESC
		LIMIT 1
	`, sessionID).Scan(&execution.ID, &execution.SessionID, &execution.Status, &execution.Engine, &execution.ContainerID, &execution.Error)
	if errors.Is(err, sql.ErrNoRows) {
		return UnfinishedExecution{}, false, nil
	}
	if err != nil {
		return UnfinishedExecution{}, false, err
	}
	return execution, true, nil
}

// HasUnfinishedExecution guards against an older unowned run as well as the latest.
func (s *Store) HasUnfinishedExecution(ctx context.Context, sessionID int64) (bool, error) {
	_, ok, err := s.UnfinishedSessionExecution(ctx, sessionID)
	return ok, err
}

// UnconfirmedWorkspaceSession returns the most recent session ID on workspace
// with a stopUnconfirmed execution, or 0 if none exists.
func (s *Store) UnconfirmedWorkspaceSession(ctx context.Context, workspace string) (int64, error) {
	if workspace == "" {
		return 0, nil
	}
	var sessionID int64
	err := s.db.QueryRowContext(ctx, `
		SELECT s.id
		FROM sessions s
		JOIN workspaces w ON w.id = s.workspace_id
		JOIN executions x ON x.session_id = s.id
		WHERE w.path = ? AND x.status = 'stopUnconfirmed'
		ORDER BY x.id DESC
		LIMIT 1
	`, workspace).Scan(&sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return sessionID, err
}

// RecordExecutionRuntime must commit before any request to start the agent.
func (s *Store) RecordExecutionRuntime(ctx context.Context, id int64, engine, container string) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE executions SET docker_engine = ?, agent_container = ?
		WHERE id = ? AND status = 'starting' AND docker_engine = ''
	`, engine, container, id)
	return recordUpdate(result, err)
}

// RecoverExecution records loss of supervision, not a process exit code or
// task outcome. The daemon has exclusive ownership and cannot adopt the run.
func (s *Store) RecoverExecution(ctx context.Context, id int64, stopped bool, detail string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	status := StopUnconfirmed
	var finishedAt *int64
	if stopped {
		status = Interrupted
		now := time.Now().UnixMilli()
		finishedAt = &now
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE executions SET status = ?, finished_at = COALESCE(?, finished_at), exit_code = NULL, error = ?
		WHERE id = ? AND status IN ('starting', 'running', 'stopUnconfirmed')
	`, status, finishedAt, detail, id)
	if err := recordUpdate(result, err); err != nil {
		return err
	}
	if stopped {
		if _, err := tx.ExecContext(ctx, `
			UPDATE inbox_items SET status = ?, detail = ?
			WHERE execution_id = ? AND status = 'running'
		`, InboxStatusInterrupted, detail, id); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			UPDATE inbox_items SET detail = ?
			WHERE execution_id = ? AND status = 'running'
		`, detail, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
