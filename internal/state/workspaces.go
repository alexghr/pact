package state

import "context"

// WorkspaceStatus records the allocation lifecycle of a workspace directory.
type WorkspaceStatus string

const (
	WorkspaceAllocating WorkspaceStatus = "allocating"
	WorkspaceReady      WorkspaceStatus = "ready"
)

// Valid reports whether s is a valid workspace status.
func (s WorkspaceStatus) Valid() bool {
	switch s {
	case WorkspaceAllocating, WorkspaceReady:
		return true
	default:
		return false
	}
}

type Workspace struct {
	ID      int64
	Path    string
	Owner   string
	Managed bool
	Status  WorkspaceStatus
}

func (s *Store) Workspace(ctx context.Context, id int64) (Workspace, error) {
	var w Workspace
	err := s.db.QueryRowContext(ctx, "SELECT id, path, owner, managed, status FROM workspaces WHERE id = ?", id).
		Scan(&w.ID, &w.Path, &w.Owner, &w.Managed, &w.Status)
	return w, err
}

func (s *Store) UpdateWorkspace(ctx context.Context, w Workspace) error {
	result, err := s.db.ExecContext(ctx, "UPDATE workspaces SET status = ? WHERE id = ?", w.Status, w.ID)
	return recordUpdate(result, err)
}

func (s *Store) WorkspaceByPath(ctx context.Context, path string) (Workspace, error) {
	var w Workspace
	err := s.db.QueryRowContext(ctx, "SELECT id, path, owner, managed, status FROM workspaces WHERE path = ?", path).
		Scan(&w.ID, &w.Path, &w.Owner, &w.Managed, &w.Status)
	return w, err
}
