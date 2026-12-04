package state

import (
	"database/sql"
	"fmt"
	"io/fs"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"testing/fstest"
)

func TestConcurrentFirstSubmissions(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.sqlite")
	start := make(chan struct{})
	var submissions sync.WaitGroup
	for i := range 4 {
		submissions.Go(func() {
			<-start
			store, err := Open(ctx, path)
			if err != nil {
				t.Error(err)
				return
			}
			defer store.Close()
			if _, err := store.AddManualSignal(ctx, fmt.Sprintf("observation %d", i), ""); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	submissions.Wait()

	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	items, err := store.InboxItems(ctx)
	if err != nil || len(items) != 4 {
		t.Fatalf("concurrent submissions: %+v, %v", items, err)
	}
}

func TestManualInboxPersistsAndRetriesByKey(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.sqlite")
	open := func() *Store {
		t.Helper()
		store, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	store := open()
	content := "  The build took 40 minutes.\n\tKeep the original notes.  "
	first, err := store.AddManualSignal(ctx, content, "build-request")
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.AddManualSignal(ctx, content, "")
	if err != nil {
		t.Fatal(err)
	}
	if second <= first {
		t.Fatalf("separate submissions: first=%d second=%d", first, second)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = open()
	retry, err := store.AddManualSignal(ctx, content, "build-request")
	if err != nil || retry != first {
		t.Fatalf("retry after reopen = (%d, %v), want (%d, nil)", retry, err, first)
	}
	if _, err := store.AddManualSignal(ctx, "A different content", "build-request"); err == nil {
		t.Fatal("reused key accepted different input")
	}
	items, err := store.InboxItems(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].ID != first || items[1].ID != second {
		t.Fatalf("inbox order after reopen: %+v", items)
	}
	for _, item := range items {
		if item.Text != content || item.Target != InboxTargetChief || item.Source != InboxSourceManual || item.Status != InboxStatusQueued || item.CreatedAt <= 0 {
			t.Fatalf("invalid saved item: %+v", item)
		}
	}
	shown, err := store.InboxItem(ctx, first)
	if err != nil || !reflect.DeepEqual(shown, items[0]) {
		t.Fatalf("show = (%+v, %v), want (%+v, nil)", shown, err, items[0])
	}
	sessions, err := store.Sessions(ctx, "")
	if err != nil || len(sessions) != 0 {
		t.Fatalf("inbox operations created sessions: %+v, %v", sessions, err)
	}
}

func TestInboxTargetQueuesAndCompetingClaims(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.sqlite")
	stores := make([]*Store, 3)
	ids := make([]int64, 3)
	for i := range stores {
		store, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		stores[i] = store
		ids[i], err = store.AddManualSignal(ctx, fmt.Sprintf("signal %d", i+1), "")
		if err != nil {
			t.Fatal(err)
		}
	}
	store := stores[0]

	// Scheduler starts paused.
	if item, ok, err := store.ClaimInbox(ctx, InboxTargetChief); err != nil || ok {
		t.Fatalf("expected no claim while paused, got (%+v, %v, %v)", item, ok, err)
	}
	if _, _, err := store.ClaimInbox(ctx, InboxTargetHuman); err == nil {
		t.Fatal("human target should not be claimable")
	}
	if err := store.SetInboxEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}

	// Competing claims on the same target admit at most one running item (the oldest).
	type result struct {
		item InboxItem
		ok   bool
		err  error
	}
	start := make(chan struct{})
	results := make(chan result, len(stores))
	for _, s := range stores {
		go func() {
			<-start
			item, ok, err := s.ClaimInbox(ctx, InboxTargetChief)
			results <- result{item, ok, err}
		}()
	}
	close(start)
	var claimed []InboxItem
	for range stores {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.ok {
			claimed = append(claimed, r.item)
		}
	}
	if len(claimed) != 1 || claimed[0].ID != ids[0] || claimed[0].Status != InboxStatusRunning {
		t.Fatalf("want exactly oldest chief item claimed, got %+v", claimed)
	}

	// Chief execution links atomically and cannot be linked twice.
	chiefSess, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: "ready"}, Session{Backend: "agy"}, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: "ready"}, Session{Backend: "agy"}, ids[0]); err == nil {
		t.Fatal("second execution linked to the same inbox item")
	}

	// Completing chief item with a worker child unlocks the chief queue and populates the worker queue.
	workerItemID, err := store.CompleteInboxAndEnqueue(ctx, ids[0], EnqueueInboxItem{
		Target:  InboxTargetWorker,
		Source:  InboxSourceChief,
		Text:    "Draft a PR for signal 1",
		Harness: "agy",
		Model:   "gpt-6.2-sol",
		Effort:  "high",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Both chief and worker targets can run concurrently (1 each).
	workerClaim, ok, err := store.ClaimInbox(ctx, InboxTargetWorker)
	if err != nil || !ok || workerClaim.ID != workerItemID || workerClaim.ParentID != ids[0] ||
		workerClaim.Source != InboxSourceChief || workerClaim.Harness != "agy" ||
		workerClaim.Model != "gpt-6.2-sol" || workerClaim.Effort != "high" {
		t.Fatalf("worker claim = (%+v, %v, %v)", workerClaim, ok, err)
	}
	chiefClaim2, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
	if err != nil || !ok || chiefClaim2.ID != ids[1] {
		t.Fatalf("second chief claim = (%+v, %v, %v)", chiefClaim2, ok, err)
	}

	// Finishing a chief execution must not alter a running chief item, while
	// finishing a worker execution transitions the worker item automatically.
	if err := store.FinishExecution(ctx, chiefSess.ExecutionID, Succeeded, 0, "", "detachedIdle"); err != nil {
		t.Fatal(err)
	}
	workerSess, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: "ready"}, Session{Backend: "agy"}, workerItemID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StartExecution(ctx, workerSess.ExecutionID); err != nil {
		t.Fatal(err)
	}
	if err := store.BindBackendRef(ctx, workerSess.ExecutionID, "worker-conv", true); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, workerSess.ExecutionID, Succeeded, 0, "", "detachedIdle"); err != nil {
		t.Fatal(err)
	}
	workerDone, err := store.InboxItem(ctx, workerItemID)
	if err != nil || workerDone.Status != InboxStatusCompleted || workerDone.SessionID != workerSess.ID ||
		workerDone.AcceptedAt == 0 || workerDone.LaunchedAt == 0 || workerDone.DeliveredAt == 0 {
		t.Fatalf("completed worker item = %+v, %v", workerDone, err)
	}

	// Chief item 2 enqueues a human inbox item; human items are never claimed.
	humanItemID, err := store.CompleteInboxAndEnqueue(ctx, ids[1], EnqueueInboxItem{
		Target: InboxTargetHuman,
		Source: InboxSourceChief,
		Text:   "Which environment should we deploy to?",
	})
	if err != nil {
		t.Fatal(err)
	}
	humanItem, err := store.InboxItem(ctx, humanItemID)
	if err != nil || humanItem.ParentID != ids[1] || humanItem.Target != InboxTargetHuman ||
		humanItem.Source != InboxSourceChief || humanItem.Status != InboxStatusQueued {
		t.Fatalf("human item = %+v, %v", humanItem, err)
	}

	// Chief item 3 dismissed; retry creates a new queued child row with parent_id and source='retry'.
	chiefClaim3, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
	if err != nil || !ok || chiefClaim3.ID != ids[2] {
		t.Fatalf("third chief claim = (%+v, %v, %v)", chiefClaim3, ok, err)
	}
	if err := store.FinishInboxItem(ctx, ids[2], InboxStatusDismissed, "duplicate"); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishInboxItem(ctx, ids[2], InboxStatusFailed, "late"); err == nil {
		t.Fatal("late status update overwrote terminal item")
	}
	if _, err := store.RetryInbox(ctx, ids[0]); err == nil {
		t.Fatal("completed item should not be retryable")
	}
	retried, err := store.RetryInbox(ctx, ids[2])
	if err != nil || retried.ID == ids[2] || retried.ParentID != ids[2] ||
		retried.Target != InboxTargetChief || retried.Source != InboxSourceRetry ||
		retried.Text != "signal 3" || retried.Status != InboxStatusQueued {
		t.Fatalf("retried item = %+v, %v", retried, err)
	}

	// Pausing stops new claims while preserving status counts.
	if err := store.SetInboxEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	if item, ok, err := store.ClaimInbox(ctx, InboxTargetChief); err != nil || ok {
		t.Fatalf("paused scheduler claimed item: %+v, %v, %v", item, ok, err)
	}
	status, err := store.InboxStatus(ctx)
	if err != nil || status.Enabled || status.Running != 0 || status.Queued != 2 {
		t.Fatalf("InboxStatus = (%+v, %v), want enabled=false running=0 queued=2", status, err)
	}
}

func TestUpgradeMigratesInboxToTargetModel(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "upgrade.sqlite")
	db, err := sql.Open("sqlite3", path+"?_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store := &Store{db: db, path: path}
	old := fstest.MapFS{}
	names, err := fs.Glob(migrations, "migrations/[0-9]*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if name >= "migrations/0021_" {
			continue
		}
		data, err := fs.ReadFile(migrations, name)
		if err != nil {
			t.Fatal(err)
		}
		old[name] = &fstest.MapFile{Data: data}
	}
	if err := store.migrate(ctx, old); err != nil {
		t.Fatal(err)
	}

	_, err = db.ExecContext(ctx, `
		INSERT INTO workspaces(id, path, owner, created_at, managed, status) VALUES(1, ?, 'operator', 1, 1, 'ready');
		INSERT INTO sessions(id, workspace_id, storage_key, state_volume, owner, backend, created_at, title)
			VALUES(7, 1, 'k', 'v', 'operator', 'pi', 1, 'Worker');
		INSERT INTO executions(id, session_id, settings, status, created_at, started_at)
			VALUES(11, 7, '{}', 'running', 100, 200);
		INSERT INTO inbox_items(id, text, source, created_at, queued) VALUES(3, 'Fix build', 'manual', 50, 0);
		INSERT INTO inbox_attempts(id, item_id, phase, created_at, worker_execution, brief, delivered_at)
			VALUES(5, 3, 'dispatching', 90, 11, 'Fix CI failure', 250);
		INSERT INTO inbox_items(id, text, source, created_at, queued) VALUES(4, 'Queued signal', 'manual', 60, 1);
		UPDATE inbox_scheduler SET enabled = 1, active_limit = 3;
	`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if err := store.migrate(ctx, migrations); err != nil {
		t.Fatal(err)
	}

	workerItem, err := store.InboxItem(ctx, 3)
	if err != nil || workerItem.Target != InboxTargetWorker || workerItem.Status != InboxStatusRunning ||
		workerItem.Text != "Fix CI failure" || workerItem.SessionID != 7 ||
		workerItem.AcceptedAt != 100 || workerItem.LaunchedAt != 200 || workerItem.DeliveredAt != 250 {
		t.Fatalf("migrated worker item = %+v, %v", workerItem, err)
	}
	queuedItem, err := store.InboxItem(ctx, 4)
	if err != nil || queuedItem.Target != InboxTargetChief || queuedItem.Status != InboxStatusQueued || queuedItem.Text != "Queued signal" {
		t.Fatalf("migrated queued item = %+v, %v", queuedItem, err)
	}
	status, err := store.InboxStatus(ctx)
	if err != nil || !status.Enabled || status.Running != 1 || status.Queued != 1 {
		t.Fatalf("migrated scheduler status = %+v, %v", status, err)
	}
	// Verify self-referencing parent_id FK works cleanly after table rename.
	childID, err := store.EnqueueInbox(ctx, EnqueueInboxItem{
		ParentID: 4,
		Target:   InboxTargetWorker,
		Source:   InboxSourceChief,
		Text:     "Child brief",
	})
	if err != nil {
		t.Fatalf("enqueue child after migration: %v", err)
	}
	child, err := store.InboxItem(ctx, childID)
	if err != nil || child.ParentID != 4 {
		t.Fatalf("child after migration = %+v, %v", child, err)
	}
}
