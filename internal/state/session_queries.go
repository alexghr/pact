package state

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/alexghr/pact/internal/harness"
)

// SessionFilter restricts which sessions Store.Sessions returns.
// Zero values apply no restriction for that field.
type SessionFilter struct {
	Workspace string
	Statuses  []ExecutionStatus
	Since     time.Time
}

// Session is a persisted session with its most recent execution.
type Session struct {
	ID               int64           `json:"id"`
	Title            string          `json:"title"`
	UpdatedAt        int64           `json:"updatedAt"`
	Workspace        string          `json:"workspace"`
	WorkspaceManaged bool            `json:"workspaceManaged"`
	WorkspaceStatus  WorkspaceStatus `json:"workspaceStatus"`
	BackendRef       string          `json:"backendRef,omitempty"`
	Backend          harness.Name    `json:"backend"`
	CreatedAt        int64           `json:"createdAt"`
	Status           ExecutionStatus `json:"status"`
	Error            string          `json:"error,omitempty"`
	StopReason       StopReason      `json:"stopReason,omitempty"`
	StoppedAt        int64           `json:"stoppedAt,omitempty"`
	Settings         Settings        `json:"settings"`
	ExecutionID      int64           `json:"-"`
	WorkspaceID      int64           `json:"-"`
	Storage          Storage         `json:"-"`
}

const sessionQuery = `
    SELECT s.id, COALESCE(NULLIF(s.title, ''), 'Untitled session'),
           MAX(s.created_at, COALESCE(x.finished_at, x.started_at, x.created_at, 0)) AS updated_at,
	       w.path, w.managed, w.status, s.backend, s.backend_ref, s.created_at,
	       COALESCE(x.status, ''), COALESCE(x.error, ''), COALESCE(x.settings, '{}'),
	       s.storage_key, s.workspace_id, s.state_volume, s.provisioned, COALESCE(x.id, 0), COALESCE(x.stop_reason, ''), COALESCE(x.finished_at, 0)
	FROM sessions s
	JOIN workspaces w ON w.id = s.workspace_id
	LEFT JOIN executions x ON x.id = (SELECT MAX(id) FROM executions WHERE session_id = s.id)`

func scanSession(row interface{ Scan(...any) error }) (Session, error) {
	var session Session
	var settings string
	err := row.Scan(&session.ID, &session.Title, &session.UpdatedAt, &session.Workspace, &session.WorkspaceManaged, &session.WorkspaceStatus, &session.Backend, &session.BackendRef, &session.CreatedAt,
		&session.Status, &session.Error, &settings,
		&session.Storage.Key, &session.WorkspaceID, &session.Storage.StateVolume,
		&session.Storage.Provisioned, &session.ExecutionID, &session.StopReason, &session.StoppedAt)
	if err != nil {
		return session, err
	}
	err = json.Unmarshal([]byte(settings), &session.Settings)
	return session, err
}

func (s *Store) Session(ctx context.Context, id int64) (Session, error) {
	session, err := scanSession(s.db.QueryRowContext(ctx, sessionQuery+" WHERE s.id = ?", id))
	if err != nil {
		return Session{}, fmt.Errorf("read session %d: %w", id, err)
	}
	return session, nil
}

// LastSession returns the session most recently created or resumed.
func (s *Store) LastSession(ctx context.Context) (Session, error) {
	session, err := scanSession(s.db.QueryRowContext(ctx, sessionQuery+" ORDER BY x.id DESC, s.id DESC LIMIT 1"))
	if err != nil {
		return Session{}, fmt.Errorf("read last session: %w", err)
	}
	return session, nil
}

// Sessions returns persisted sessions matching filter, newest first.
func (s *Store) Sessions(ctx context.Context, filter SessionFilter) ([]Session, error) {
	query := sessionQuery
	var clauses []string
	var args []any

	if filter.Workspace != "" {
		clauses = append(clauses, "w.path = ?")
		args = append(args, filter.Workspace)
	}
	if len(filter.Statuses) > 0 {
		clauses = append(clauses, "COALESCE(x.status, '') IN ("+placeholders(len(filter.Statuses))+")")
		for _, status := range filter.Statuses {
			args = append(args, string(status))
		}
	}
	if !filter.Since.IsZero() {
		clauses = append(clauses, "MAX(s.created_at, COALESCE(x.finished_at, x.started_at, x.created_at, 0)) >= ?")
		args = append(args, filter.Since.UnixMilli())
	}
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}

	rows, err := s.db.QueryContext(ctx, query+" ORDER BY updated_at DESC, s.id DESC", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sessions := []Session{}
	for rows.Next() {
		session, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, session)
	}
	return sessions, rows.Err()
}
