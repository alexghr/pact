package state

import (
	"context"
	"fmt"
	"maps"
	"slices"
)

const (
	inboxBatchChunkSize  = 500
	maxInboxLineageDepth = 64
)

// InboxRef summarizes an inbox item for session and lineage views.
type InboxRef struct {
	ID       int64       `json:"id"`
	ParentID int64       `json:"parentId,omitempty"`
	Target   string      `json:"target"`
	Source   InboxSource `json:"source"`
	Status   InboxStatus `json:"status"`
	Text     string      `json:"text"`
}

// SessionInbox links a session to its direct inbox item and, when that item
// descends from an earlier item via parent_id, the originating root inbox item.
type SessionInbox struct {
	InboxRef
	Root *InboxRef `json:"root,omitempty"`
}

// SessionInbox resolves the direct inbox item and originating root item linked
// to sessionID, returning ok=false for manual/non-inbox sessions.
func (s *Store) SessionInbox(ctx context.Context, sessionID int64) (SessionInbox, bool, error) {
	if sessionID <= 0 {
		return SessionInbox{}, false, nil
	}
	bySession, err := s.SessionInboxes(ctx, []int64{sessionID})
	if err != nil {
		return SessionInbox{}, false, err
	}
	info, ok := bySession[sessionID]
	return info, ok, nil
}

// SessionInboxes resolves direct inbox metadata and originating root items for
// sessionIDs in batched queries. Sessions without a linked inbox item are
// omitted from the returned map. If multiple inbox items reference the same
// session, the highest inbox item ID wins deterministically.
func (s *Store) SessionInboxes(ctx context.Context, sessionIDs []int64) (map[int64]SessionInbox, error) {
	ids := uniquePositiveIDs(sessionIDs)
	if len(ids) == 0 {
		return map[int64]SessionInbox{}, nil
	}

	direct := make(map[int64]InboxRef)
	for chunk := range slices.Chunk(ids, inboxBatchChunkSize) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, `
			SELECT x.session_id,
			       i.id, COALESCE(i.parent_id, 0), i.target, i.source, i.status, i.text
			FROM inbox_items i
			JOIN executions x ON x.id = i.execution_id
			WHERE x.session_id IN (`+placeholders(len(chunk))+`)
			ORDER BY x.session_id ASC, i.id DESC
		`, args...)
		if err != nil {
			return nil, fmt.Errorf("load session inbox items: %w", err)
		}
		for rows.Next() {
			var sessionID int64
			var ref InboxRef
			if err := rows.Scan(&sessionID, &ref.ID, &ref.ParentID, &ref.Target, &ref.Source, &ref.Status, &ref.Text); err != nil {
				rows.Close()
				return nil, fmt.Errorf("read session inbox item: %w", err)
			}
			if prev, exists := direct[sessionID]; !exists || ref.ID > prev.ID {
				direct[sessionID] = ref
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read session inbox items: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close session inbox rows: %w", err)
		}
	}

	if len(direct) == 0 {
		return map[int64]SessionInbox{}, nil
	}

	// Track every ID already loaded or queried (including missing rows) so
	// cycles or deleted parents never trigger repeated lookups.
	byID := make(map[int64]InboxRef, len(direct))
	queried := make(map[int64]bool, len(direct))
	for _, ref := range direct {
		byID[ref.ID] = ref
		queried[ref.ID] = true
	}

	pending := collectMissingParents(direct, queried)
	for depth := 0; depth < maxInboxLineageDepth && len(pending) > 0; depth++ {
		loaded, err := s.loadInboxRefsByID(ctx, pending)
		if err != nil {
			return nil, err
		}
		for _, id := range pending {
			queried[id] = true
		}
		maps.Copy(byID, loaded)
		pending = collectMissingParents(loaded, queried)
	}

	result := make(map[int64]SessionInbox, len(direct))
	for sessionID, item := range direct {
		entry := SessionInbox{InboxRef: item}
		if root, ok := resolveRootInboxRef(item, byID); ok {
			entry.Root = &root
		}
		result[sessionID] = entry
	}
	return result, nil
}

func (s *Store) loadInboxRefsByID(ctx context.Context, ids []int64) (map[int64]InboxRef, error) {
	loaded := make(map[int64]InboxRef, len(ids))
	for chunk := range slices.Chunk(ids, inboxBatchChunkSize) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, `
			SELECT id, COALESCE(parent_id, 0), target, source, status, text
			FROM inbox_items
			WHERE id IN (`+placeholders(len(chunk))+`)
		`, args...)
		if err != nil {
			return nil, fmt.Errorf("load ancestor inbox items: %w", err)
		}
		for rows.Next() {
			var ref InboxRef
			if err := rows.Scan(&ref.ID, &ref.ParentID, &ref.Target, &ref.Source, &ref.Status, &ref.Text); err != nil {
				rows.Close()
				return nil, fmt.Errorf("read ancestor inbox item: %w", err)
			}
			loaded[ref.ID] = ref
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read ancestor inbox items: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close ancestor inbox rows: %w", err)
		}
	}
	return loaded, nil
}

func resolveRootInboxRef(item InboxRef, byID map[int64]InboxRef) (InboxRef, bool) {
	if item.ParentID == 0 {
		return InboxRef{}, false
	}

	visited := map[int64]bool{item.ID: true}
	nextID := item.ParentID
	var root InboxRef
	var found bool

	for depth := 0; depth < maxInboxLineageDepth && nextID > 0; depth++ {
		if visited[nextID] {
			break
		}
		parent, ok := byID[nextID]
		if !ok {
			break
		}
		visited[parent.ID] = true
		root = parent
		found = true
		nextID = parent.ParentID
	}

	return root, found
}

func collectMissingParents(items map[int64]InboxRef, queried map[int64]bool) []int64 {
	var missing []int64
	seen := make(map[int64]bool)
	for _, ref := range items {
		if ref.ParentID <= 0 || queried[ref.ParentID] || seen[ref.ParentID] {
			continue
		}
		seen[ref.ParentID] = true
		missing = append(missing, ref.ParentID)
	}
	return missing
}

func uniquePositiveIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	out := make([]int64, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}
