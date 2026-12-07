package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type Capabilities struct {
	DIND        bool `json:"dind"`
	HostNetwork bool `json:"hostNetwork"`
}

// Settings records non-secret execution choices, not conversation content.
type Settings struct {
	Model        string       `json:"model"`
	Effort       string       `json:"effort,omitempty"`
	Capabilities Capabilities `json:"capabilities"`
}

type Storage struct {
	Key         string
	StateVolume string
	Provisioned bool
}

type ExecutionStatus string

const (
	Starting        ExecutionStatus = "starting"
	Running         ExecutionStatus = "running"
	Succeeded       ExecutionStatus = "succeeded"
	Failed          ExecutionStatus = "failed"
	StartupFailed   ExecutionStatus = "startupFailed"
	Interrupted     ExecutionStatus = "interrupted"
	StopUnconfirmed ExecutionStatus = "stopUnconfirmed"
)

// ExecutionStatuses returns all valid execution statuses in canonical order.
func ExecutionStatuses() []ExecutionStatus {
	return []ExecutionStatus{
		Starting,
		Running,
		StopUnconfirmed,
		Succeeded,
		Failed,
		StartupFailed,
		Interrupted,
	}
}

// Valid reports whether s is a valid execution status.
func (s ExecutionStatus) Valid() bool {
	switch s {
	case Starting, Running, Succeeded, Failed, StartupFailed, Interrupted, StopUnconfirmed:
		return true
	default:
		return false
	}
}

// ParseExecutionStatus trims whitespace and matches a raw execution status case-insensitively.
func ParseExecutionStatus(raw string) (ExecutionStatus, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "starting":
		return Starting, nil
	case "running":
		return Running, nil
	case "stopunconfirmed":
		return StopUnconfirmed, nil
	case "succeeded":
		return Succeeded, nil
	case "failed":
		return Failed, nil
	case "startupfailed":
		return StartupFailed, nil
	case "interrupted":
		return Interrupted, nil
	default:
		return "", fmt.Errorf("invalid session status %q (expected one of: %s)", raw, joinEnumValues(ExecutionStatuses()))
	}
}

// StopReason identifies why Pact intentionally stopped a session execution.
type StopReason string

const (
	StopReasonDetachedIdle StopReason = "detachedIdle"
)

// Valid reports whether r is a valid non-empty stop reason.
func (r StopReason) Valid() bool {
	switch r {
	case StopReasonDetachedIdle:
		return true
	default:
		return false
	}
}

// CreateSession records a workspace, session, and initial execution atomically.
// When inboxItemID is nonzero, it also links the execution to that running inbox item.
func (s *Store) CreateSession(ctx context.Context, workspace Workspace, session Session, inboxItemID int64) (Session, error) {
	settings, err := json.Marshal(session.Settings)
	if err != nil {
		return Session{}, fmt.Errorf("encode settings: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, fmt.Errorf("begin session transaction: %w", err)
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO workspaces(path, owner, created_at, managed, status) VALUES(?, ?, ?, ?, ?) ON CONFLICT(path) DO NOTHING",
		workspace.Path, workspace.Owner, now, workspace.Managed, workspace.Status,
	); err != nil {
		return Session{}, fmt.Errorf("register workspace: %w", err)
	}
	if err := tx.QueryRowContext(ctx, "SELECT id FROM workspaces WHERE path = ?", workspace.Path).Scan(&session.WorkspaceID); err != nil {
		return Session{}, fmt.Errorf("find workspace: %w", err)
	}
	result, err := tx.ExecContext(ctx,
		"INSERT INTO sessions(workspace_id, storage_key, state_volume, owner, backend, created_at, title) VALUES(?, ?, ?, ?, ?, ?, ?)",
		session.WorkspaceID, session.Storage.Key, session.Storage.StateVolume, workspace.Owner, session.Backend, now, session.Title)
	if err != nil {
		return Session{}, fmt.Errorf("record session: %w", err)
	}
	session.ID, err = result.LastInsertId()
	if err != nil {
		return Session{}, fmt.Errorf("read session ID: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO executions(session_id, settings, status, created_at, docker_engine) VALUES(?, ?, 'starting', ?, '')",
		session.ID, string(settings), now,
	); err != nil {
		return Session{}, fmt.Errorf("record execution: %w", err)
	}
	session, err = scanSession(tx.QueryRowContext(ctx, sessionQuery+" WHERE s.id = ?", session.ID))
	if err != nil {
		return Session{}, err
	}
	if inboxItemID != 0 {
		result, err := tx.ExecContext(ctx, `
			UPDATE inbox_items SET execution_id = ?
			WHERE id = ? AND status = 'running' AND execution_id IS NULL
		`, session.ExecutionID, inboxItemID)
		if err := recordUpdate(result, err); err != nil {
			return Session{}, fmt.Errorf("link execution for inbox item %d: %w", inboxItemID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("commit session: %w", err)
	}
	return session, nil
}

// CreateExecution records another run of an existing session.
func (s *Store) CreateExecution(ctx context.Context, sessionID int64, settings Settings) (int64, error) {
	encoded, err := json.Marshal(settings)
	if err != nil {
		return 0, err
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO executions(session_id, settings, status, created_at, docker_engine)
		VALUES (?, ?, 'starting', ?, '')`, sessionID, string(encoded), time.Now().UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("record execution: %w", err)
	}
	return result.LastInsertId()
}

// StartExecution records runtime process startup, not a model turn.
func (s *Store) StartExecution(ctx context.Context, id int64) error {
	result, err := s.db.ExecContext(ctx,
		"UPDATE executions SET status = 'running', started_at = ? WHERE id = ?",
		time.Now().UnixMilli(), id,
	)
	return recordUpdate(result, err)
}

func (s *Store) FinishExecution(ctx context.Context, id int64, status ExecutionStatus, exitCode int, message string, stopReason StopReason) error {
	if !status.Valid() {
		return fmt.Errorf("invalid execution status %q", status)
	}
	if stopReason != "" && !stopReason.Valid() {
		return fmt.Errorf("invalid stop reason %q", stopReason)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx,
		"UPDATE executions SET status = ?, finished_at = ?, exit_code = ?, error = ?, stop_reason = ? WHERE id = ?",
		status, time.Now().UnixMilli(), exitCode, message, stopReason, id,
	)
	if err := recordUpdate(result, err); err != nil {
		return err
	}
	// Worker and staff items follow execution exit directly; chief items
	// transition through their MCP decision or the chief scheduler's post-turn check.
	// Keep any linked running item blocked when container removal is unconfirmed.
	var inboxStatus InboxStatus
	switch status {
	case Succeeded:
		inboxStatus = InboxStatusCompleted
	case Interrupted:
		inboxStatus = InboxStatusInterrupted
	case Failed, StartupFailed:
		inboxStatus = InboxStatusFailed
	case StopUnconfirmed:
		if _, err := tx.ExecContext(ctx, `
			UPDATE inbox_items SET detail = ?
			WHERE execution_id = ? AND status = 'running'
		`, message, id); err != nil {
			return err
		}
		return tx.Commit()
	default:
		inboxStatus = InboxStatusFailed
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE inbox_items SET status = ?, detail = ?
		WHERE execution_id = ? AND target NOT IN (?, ?) AND status = 'running'
	`, inboxStatus, message, id, InboxTargetChief, InboxTargetHuman); err != nil {
		return err
	}
	return tx.Commit()
}

func recordUpdate(result sql.Result, err error) error {
	if err != nil {
		return fmt.Errorf("update record: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check record update: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("update record: %w", sql.ErrNoRows)
	}
	return nil
}
