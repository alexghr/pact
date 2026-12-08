package state

import (
	"crypto/rand"
	"testing"
	"time"
)

func createLinkedInboxSession(t *testing.T, store *Store, workspace, title string, inboxItemID int64) Session {
	t.Helper()
	rec, err := store.CreateSession(t.Context(),
		Workspace{Path: workspace, Owner: "operator", Status: WorkspaceReady},
		Session{Backend: "pi", Title: title, Storage: Storage{Key: rand.Text(), StateVolume: "private"}},
		inboxItemID,
	)
	if err != nil {
		t.Fatalf("create linked session for item %d: %v", inboxItemID, err)
	}
	return rec
}

func TestSessionInboxesBatchAndLineage(t *testing.T) {
	ctx := t.Context()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := openStore(t)

	// Empty / non-positive lookup.
	empty, err := store.SessionInboxes(ctx, []int64{0, -5})
	if err != nil || len(empty) != 0 {
		t.Fatalf("SessionInboxes(non-positive) = (%+v, %v), want empty", empty, err)
	}

	// 1. Manual session (no inbox link).
	manualSess := createSession(t, store, t.TempDir())

	// 2. Direct root Chief item -> Chief session.
	rootID, err := store.AddManualSignal(ctx, "Customers report duplicate billing webhooks", "")
	if err != nil {
		t.Fatal(err)
	}
	claimedRoot, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
	if err != nil || !ok || claimedRoot.ID != rootID {
		t.Fatalf("claim chief root = (%+v, %v, %v)", claimedRoot, ok, err)
	}
	chiefSess := createLinkedInboxSession(t, store, t.TempDir(), "Chief triage item", rootID)

	// 3. Chief dispatches staff child -> Cleo session; operator follows up on child -> multi-hop session.
	res, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID: rootID,
		Status:  InboxStatusCompleted,
		Detail:  "dispatched to cleo",
		Children: []EnqueueInboxItem{
			{Target: "cleo", Source: InboxSourceChief, Text: "Investigate webhook retry loop in billing service"},
		},
		Now: time.Now(),
	})
	if err != nil || len(res.ChildIDs) != 1 {
		t.Fatalf("dispatch child: (%+v, %v)", res, err)
	}
	childID := res.ChildIDs[0]

	claimedChild, ok, err := store.ClaimInbox(ctx, "cleo")
	if err != nil || !ok || claimedChild.ID != childID {
		t.Fatalf("claim cleo child = (%+v, %v, %v)", claimedChild, ok, err)
	}
	childSess := createLinkedInboxSession(t, store, t.TempDir(), "Staff cleo item", childID)
	if err := store.FinishExecution(ctx, childSess.ExecutionID, Failed, 1, "timed out", ""); err != nil {
		t.Fatal(err)
	}
	// Resuming a session adds a newer execution; the session must still link to its inbox item.
	if _, err := store.CreateExecution(ctx, childSess.ID, childSess.Settings); err != nil {
		t.Fatal(err)
	}

	followUpID, err := store.EnqueueInbox(ctx, EnqueueInboxItem{
		ParentID: childID,
		Target:   "cleo",
		Source:   InboxSourceManual,
		Text:     "Follow up on webhook retry loop",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimedFollowUp, ok, err := store.ClaimInbox(ctx, "cleo")
	if err != nil || !ok || claimedFollowUp.ID != followUpID {
		t.Fatalf("claim follow-up = (%+v, %v, %v)", claimedFollowUp, ok, err)
	}
	retrySess := createLinkedInboxSession(t, store, t.TempDir(), "Staff cleo follow-up", followUpID)

	// 4. Multiple inbox items referencing different executions of one session -> highest item ID wins.
	tieItem1, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: "worker", Source: InboxSourceManual, Text: "First task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimInbox(ctx, "worker"); err != nil || !ok {
		t.Fatalf("claim worker 1: (%v, %v)", ok, err)
	}
	tieSess := createLinkedInboxSession(t, store, t.TempDir(), "Worker item", tieItem1)
	if err := store.FinishExecution(ctx, tieSess.ExecutionID, Succeeded, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	secondExec, err := store.CreateExecution(ctx, tieSess.ID, tieSess.Settings)
	if err != nil {
		t.Fatal(err)
	}
	tieItem2, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: "worker", Source: InboxSourceManual, Text: "Second task on same session"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE inbox_items SET execution_id = ?, status = 'running' WHERE id = ?", secondExec, tieItem2); err != nil {
		t.Fatal(err)
	}

	// Batch query with duplicates and a manual session.
	got, err := store.SessionInboxes(ctx, []int64{manualSess.ID, chiefSess.ID, childSess.ID, retrySess.ID, tieSess.ID, retrySess.ID})
	if err != nil {
		t.Fatalf("SessionInboxes: %v", err)
	}

	if _, exists := got[manualSess.ID]; exists {
		t.Fatalf("manual session unexpectedly mapped: %+v", got[manualSess.ID])
	}
	if _, ok, err := store.SessionInbox(ctx, manualSess.ID); err != nil || ok {
		t.Fatalf("SessionInbox(manual) = (%v, %v), want (false, nil)", ok, err)
	}

	// Chief root session has direct item and no separate root.
	chiefInfo, ok := got[chiefSess.ID]
	if !ok || chiefInfo.ID != rootID || chiefInfo.Target != InboxTargetChief || chiefInfo.Source != InboxSourceManual || chiefInfo.Root != nil {
		t.Fatalf("chief session inbox = (%+v, %v)", chiefInfo, ok)
	}

	// Direct child session resolves root back to operator item.
	childInfo, ok := got[childSess.ID]
	if !ok || childInfo.ID != childID || childInfo.ParentID != rootID || childInfo.Target != "cleo" {
		t.Fatalf("child session inbox = (%+v, %v)", childInfo, ok)
	}
	if childInfo.Root == nil || childInfo.Root.ID != rootID || childInfo.Root.Text != "Customers report duplicate billing webhooks" {
		t.Fatalf("child session root = %+v, want root #%d", childInfo.Root, rootID)
	}

	// Multi-hop follow-up session walks follow-up -> child -> original root.
	retryInfo, ok := got[retrySess.ID]
	if !ok || retryInfo.ID != followUpID || retryInfo.ParentID != childID || retryInfo.Source != InboxSourceManual {
		t.Fatalf("follow-up session inbox = (%+v, %v)", retryInfo, ok)
	}
	if retryInfo.Root == nil || retryInfo.Root.ID != rootID || retryInfo.Root.Text != "Customers report duplicate billing webhooks" {
		t.Fatalf("retry session root = %+v, want root #%d", retryInfo.Root, rootID)
	}

	// Single-session lookup matches batch result.
	single, ok, err := store.SessionInbox(ctx, retrySess.ID)
	if err != nil || !ok || single.ID != retryInfo.ID || single.Root == nil || single.Root.ID != rootID {
		t.Fatalf("SessionInbox(retry) = (%+v, %v, %v)", single, ok, err)
	}

	// Tie-breaking picks the highest inbox item ID.
	tieInfo, ok := got[tieSess.ID]
	if !ok || tieInfo.ID != tieItem2 || tieInfo.Text != "Second task on same session" {
		t.Fatalf("tie session inbox = (%+v, %v), want item #%d", tieInfo, ok, tieItem2)
	}
}

func TestSessionInboxesMissingParentsAndCycles(t *testing.T) {
	ctx := t.Context()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := openStore(t)

	// Disable foreign keys temporarily to construct orphaned parent_id rows and cycles.
	if _, err := store.db.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		t.Fatal(err)
	}

	// 1. Direct item whose parent_id points to a deleted row.
	orphanSess := createSession(t, store, t.TempDir())
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO inbox_items(id, parent_id, target, source, text, status, execution_id, created_at)
		VALUES (100, 999, 'cleo', 'chief', 'Orphaned child brief', 'running', ?, 1)
	`, orphanSess.ExecutionID); err != nil {
		t.Fatal(err)
	}

	// 2. Two-hop chain where grandparent is deleted -> highest reachable ancestor is parent.
	midSess := createSession(t, store, t.TempDir())
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO inbox_items(id, parent_id, target, source, text, status, execution_id, created_at)
		VALUES
		  (200, 998, 'chief', 'manual', 'Surviving parent', 'completed', NULL, 1),
		  (201, 200, 'bob', 'chief', 'Child of surviving parent', 'running', ?, 2)
	`, midSess.ExecutionID); err != nil {
		t.Fatal(err)
	}

	// 3. Self-cycle: item points to itself.
	selfCycleSess := createSession(t, store, t.TempDir())
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO inbox_items(id, parent_id, target, source, text, status, execution_id, created_at)
		VALUES (300, 300, 'worker', 'retry', 'Self cycle item', 'running', ?, 1)
	`, selfCycleSess.ExecutionID); err != nil {
		t.Fatal(err)
	}

	// 4. Two-node cycle: 401 -> 400 -> 401.
	twoCycleSess := createSession(t, store, t.TempDir())
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO inbox_items(id, parent_id, target, source, text, status, execution_id, created_at)
		VALUES
		  (400, 401, 'chief', 'manual', 'Cycle A', 'completed', NULL, 1),
		  (401, 400, 'cleo', 'chief', 'Cycle B', 'running', ?, 2)
	`, twoCycleSess.ExecutionID); err != nil {
		t.Fatal(err)
	}

	// 5. Deep chain exceeding maxInboxLineageDepth terminates cleanly.
	deepSess := createSession(t, store, t.TempDir())
	const deepStart int64 = 1000
	const deepLen = maxInboxLineageDepth + 6
	for i := range deepLen {
		id := deepStart + int64(i)
		var parent any
		if i > 0 {
			parent = id - 1
		}
		var execID any
		if i == deepLen-1 {
			execID = deepSess.ExecutionID
		}
		if _, err := store.db.ExecContext(ctx, `
			INSERT INTO inbox_items(id, parent_id, target, source, text, status, execution_id, created_at)
			VALUES (?, ?, 'worker', 'retry', 'Deep chain item', 'running', ?, 1)
		`, id, parent, execID); err != nil {
			t.Fatal(err)
		}
	}

	got, err := store.SessionInboxes(ctx, []int64{orphanSess.ID, midSess.ID, selfCycleSess.ID, twoCycleSess.ID, deepSess.ID})
	if err != nil {
		t.Fatalf("SessionInboxes: %v", err)
	}

	if info := got[orphanSess.ID]; info.ID != 100 || info.ParentID != 999 || info.Root != nil {
		t.Fatalf("orphan session = %+v, want Root=nil", info)
	}
	if info := got[midSess.ID]; info.ID != 201 || info.Root == nil || info.Root.ID != 200 || info.Root.ParentID != 998 {
		t.Fatalf("mid session = %+v, want Root=#200", info)
	}
	if info := got[selfCycleSess.ID]; info.ID != 300 || info.Root != nil {
		t.Fatalf("self-cycle session = %+v, want Root=nil", info)
	}
	if info := got[twoCycleSess.ID]; info.ID != 401 || info.Root == nil || info.Root.ID != 400 {
		t.Fatalf("two-cycle session = %+v, want Root=#400", info)
	}
	wantDeepRoot := deepStart + int64(deepLen-1-maxInboxLineageDepth)
	if info := got[deepSess.ID]; info.ID != deepStart+int64(deepLen-1) || info.Root == nil || info.Root.ID != wantDeepRoot {
		t.Fatalf("deep chain session = %+v, want bounded Root=#%d", info, wantDeepRoot)
	}
}
