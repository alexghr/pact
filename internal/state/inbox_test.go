package state

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

func TestConcurrentFirstSubmissions(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "state", "pact")
	path := filepath.Join(dir, "store.sqlite")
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
	items, err := store.InboxItems(ctx, InboxFilter{})
	if err != nil || len(items) != 4 {
		t.Fatalf("concurrent submissions: %+v, %v", items, err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("store directory is not private: %v", info.Mode())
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
	items, err := store.InboxItems(ctx, InboxFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].ID != second || items[1].ID != first {
		t.Fatalf("inbox order after reopen: %+v", items)
	}
	for _, item := range items {
		if item.Text != content || item.Target != InboxTargetChief || item.Source != InboxSourceManual || item.Status != InboxStatusQueued || item.CreatedAt <= 0 {
			t.Fatalf("invalid saved item: %+v", item)
		}
	}
	shown, err := store.InboxItem(ctx, first)
	if err != nil || !reflect.DeepEqual(shown, items[1]) {
		t.Fatalf("show = (%+v, %v), want (%+v, nil)", shown, err, items[1])
	}
	sessions, err := store.Sessions(ctx, SessionFilter{})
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

	if _, _, err := store.ClaimInbox(ctx, InboxTargetHuman); err == nil {
		t.Fatal("human target should not be claimable")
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
	workerRes, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID: ids[0],
		Status:  InboxStatusCompleted,
		Detail:  "routed to worker",
		Children: []EnqueueInboxItem{{
			Target:  InboxTargetWorker,
			Source:  InboxSourceChief,
			Text:    "Draft a PR for signal 1",
			Harness: "agy",
			Model:   "gpt-6.2-sol",
			Effort:  "high",
		}},
		Now: time.Now(),
	})
	if err != nil || len(workerRes.ChildIDs) != 1 {
		t.Fatalf("CommitChiefDecision = (%+v, %v)", workerRes, err)
	}
	workerItemID := workerRes.ChildIDs[0]
	if parent, err := store.InboxItem(ctx, ids[0]); err != nil || parent.Status != InboxStatusCompleted || parent.Detail != "routed to worker" {
		t.Fatalf("completed chief parent = (%+v, %v)", parent, err)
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
	humanRes, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID: ids[1],
		Status:  InboxStatusCompleted,
		Detail:  "asked operator",
		Children: []EnqueueInboxItem{{
			Target: InboxTargetHuman,
			Source: InboxSourceChief,
			Text:   "Which environment should we deploy to?",
		}},
		Now: time.Now(),
	})
	if err != nil || len(humanRes.ChildIDs) != 1 {
		t.Fatalf("CommitChiefDecision(human) = (%+v, %v)", humanRes, err)
	}
	humanItemID := humanRes.ChildIDs[0]
	humanItem, err := store.InboxItem(ctx, humanItemID)
	if err != nil || humanItem.ParentID != ids[1] || humanItem.Target != InboxTargetHuman ||
		humanItem.Source != InboxSourceChief || humanItem.Status != InboxStatusQueued {
		t.Fatalf("human item = %+v, %v", humanItem, err)
	}

	// Chief item 3 dismissed; late status updates cannot overwrite terminal items.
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
	// Pre-tracking execution 11 must have NULL docker_engine so startup
	// recovery does not mistake it for an unstarted run.
	unfinished, err := store.UnfinishedExecutions(ctx)
	if err != nil || len(unfinished) != 1 || unfinished[0].ID != 11 || unfinished[0].Engine.Valid || unfinished[0].ContainerID != "" {
		t.Fatalf("migrated unfinished executions = (%+v, %v)", unfinished, err)
	}
}

func TestInboxNamedStaffTargets(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, bad := range []string{"../escape", "-bad", "bob smith", "Chief", "WORKER", "Human"} {
		if _, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: bad, Text: "nope"}); err == nil {
			t.Fatalf("EnqueueInbox(%q) succeeded, want error", bad)
		}
		if _, err := store.HasQueuedInbox(ctx, bad); err == nil {
			t.Fatalf("HasQueuedInbox(%q) succeeded, want error", bad)
		}
	}

	bob1, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: "bob", Source: InboxSourceChief, Text: "Fix backend", Harness: "pi", Model: "gpt-5", Effort: "high"})
	if err != nil {
		t.Fatal(err)
	}
	lexy1, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: "lexy_qa-1", Source: InboxSourceManual, Text: "Run QA suite"})
	if err != nil {
		t.Fatal(err)
	}
	bob2, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: "bob", Source: InboxSourceChief, Text: "Follow-up backend"})
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{InboxTargetChief, InboxTargetWorker, InboxTargetHuman} {
		if _, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: target, Text: "Built-in " + target}); err != nil {
			t.Fatal(err)
		}
	}

	// Scheduler paused: QueuedStaffTargets returns empty.
	// Returns distinct staff targets ordered by oldest queued item ID.
	if targets, err := store.QueuedStaffTargets(ctx); err != nil || !reflect.DeepEqual(targets, []string{"bob", "lexy_qa-1"}) {
		t.Fatalf("QueuedStaffTargets = (%v, %v), want [bob lexy_qa-1]", targets, err)
	}

	// Claiming bob blocks bob2 (per-target serialization) while lexy remains claimable.
	claimedBob1, ok, err := store.ClaimInbox(ctx, "bob")
	if err != nil || !ok || claimedBob1.ID != bob1 || claimedBob1.Target != "bob" {
		t.Fatalf("ClaimInbox(bob) = (%+v, %v, %v)", claimedBob1, ok, err)
	}
	if _, ok, err := store.ClaimInbox(ctx, "bob"); err != nil || ok {
		t.Fatalf("second ClaimInbox(bob) while running = (%v, %v), want false", ok, err)
	}
	if running, err := store.HasRunningInbox(ctx, "bob"); err != nil || !running {
		t.Fatalf("HasRunningInbox(bob) = (%v, %v), want true", running, err)
	}
	if running, err := store.HasRunningInbox(ctx, "lexy_qa-1"); err != nil || running {
		t.Fatalf("HasRunningInbox(lexy_qa-1) = (%v, %v), want false", running, err)
	}
	if targets, err := store.QueuedStaffTargets(ctx); err != nil || !reflect.DeepEqual(targets, []string{"lexy_qa-1"}) {
		t.Fatalf("QueuedStaffTargets while bob running = (%v, %v), want [lexy_qa-1]", targets, err)
	}

	// Link execution and verify ActiveStaffInboxItems reflects running session + queued items only.
	bobSess, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: "ready"}, Session{Backend: "pi"}, bob1)
	if err != nil {
		t.Fatal(err)
	}
	active, err := store.ActiveStaffInboxItems(ctx)
	if err != nil || len(active) != 3 ||
		active[0].ID != bob1 || active[0].Status != InboxStatusRunning || active[0].SessionID != bobSess.ID ||
		active[1].ID != lexy1 || active[1].Status != InboxStatusQueued ||
		active[2].ID != bob2 || active[2].Status != InboxStatusQueued {
		t.Fatalf("ActiveStaffInboxItems = (%+v, %v)", active, err)
	}

	// Finishing bob1's execution transitions the staff inbox item directly and unblocks bob2.
	if err := store.FinishExecution(ctx, bobSess.ExecutionID, Succeeded, 0, "", "detachedIdle"); err != nil {
		t.Fatal(err)
	}
	if got, err := store.InboxItem(ctx, bob1); err != nil || got.Status != InboxStatusCompleted {
		t.Fatalf("completed bob1 = (%+v, %v)", got, err)
	}
	if running, err := store.HasRunningInbox(ctx, "bob"); err != nil || running {
		t.Fatalf("HasRunningInbox(bob) after finish = (%v, %v), want false", running, err)
	}
	if targets, err := store.QueuedStaffTargets(ctx); err != nil || !reflect.DeepEqual(targets, []string{"lexy_qa-1", "bob"}) {
		t.Fatalf("QueuedStaffTargets after bob1 done = (%v, %v), want [lexy_qa-1 bob]", targets, err)
	}
	active, err = store.ActiveStaffInboxItems(ctx)
	if err != nil || len(active) != 2 ||
		active[0].ID != lexy1 || active[0].Status != InboxStatusQueued ||
		active[1].ID != bob2 || active[1].Status != InboxStatusQueued {
		t.Fatalf("ActiveStaffInboxItems after bob1 done = (%+v, %v)", active, err)
	}
}

func TestExecutionRecoveryAndInboxReconciliation(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 1. Unlinked running chief item, launched unverifiable worker item,
	//    unstarted staff item, and already-finished chief execution item.
	unlinkedChief, err := store.AddManualSignal(ctx, "Unlinked chief", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimInbox(ctx, InboxTargetChief); err != nil || !ok {
		t.Fatalf("claim chief: %v, %v", ok, err)
	}

	worker1, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: InboxTargetWorker, Text: "Worker 1"})
	if err != nil {
		t.Fatal(err)
	}
	worker2, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: InboxTargetWorker, Text: "Worker 2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimInbox(ctx, InboxTargetWorker); err != nil || !ok {
		t.Fatalf("claim worker1: %v, %v", ok, err)
	}
	workerWorkspace := t.TempDir()
	workerSess, err := store.CreateSession(ctx, Workspace{Path: workerWorkspace, Status: "ready"}, Session{Backend: "pi"}, worker1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordExecutionRuntime(ctx, workerSess.ExecutionID, "engine-a", "container-1"); err != nil {
		t.Fatal(err)
	}
	if err := store.StartExecution(ctx, workerSess.ExecutionID); err != nil {
		t.Fatal(err)
	}

	bob1, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: "bob", Text: "Bob 1"})
	if err != nil {
		t.Fatal(err)
	}
	bob2, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: "bob", Text: "Bob 2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimInbox(ctx, "bob"); err != nil || !ok {
		t.Fatalf("claim bob1: %v, %v", ok, err)
	}
	bobSess, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: "ready"}, Session{Backend: "pi"}, bob1)
	if err != nil {
		t.Fatal(err)
	}

	// Unconfirmed recovery keeps worker1 running/blocked; confirmed stop interrupts bob1 and unblocks bob2.
	if err := store.RecoverExecution(ctx, workerSess.ExecutionID, false, "container may still run"); err != nil {
		t.Fatal(err)
	}
	if err := store.RecoverExecution(ctx, bobSess.ExecutionID, true, "daemon stopped before starting"); err != nil {
		t.Fatal(err)
	}
	if err := store.RecoverInbox(ctx); err != nil {
		t.Fatal(err)
	}

	gotChief, err := store.InboxItem(ctx, unlinkedChief)
	if err != nil || gotChief.Status != InboxStatusInterrupted {
		t.Fatalf("unlinked chief after RecoverInbox = (%+v, %v)", gotChief, err)
	}
	gotWorker1, err := store.InboxItem(ctx, worker1)
	if err != nil || gotWorker1.Status != InboxStatusRunning || gotWorker1.Detail != "container may still run" {
		t.Fatalf("unconfirmed worker1 after RecoverInbox = (%+v, %v)", gotWorker1, err)
	}
	if _, ok, err := store.ClaimInbox(ctx, InboxTargetWorker); err != nil || ok {
		t.Fatalf("unconfirmed worker1 did not block worker2: ok=%v err=%v", ok, err)
	}
	if unconfirmedID, err := store.UnconfirmedWorkspaceSession(ctx, workerWorkspace); err != nil || unconfirmedID != workerSess.ID {
		t.Fatalf("UnconfirmedWorkspaceSession = (%d, %v), want %d", unconfirmedID, err, workerSess.ID)
	}

	gotBob1, err := store.InboxItem(ctx, bob1)
	if err != nil || gotBob1.Status != InboxStatusInterrupted || gotBob1.Detail != "daemon stopped before starting" {
		t.Fatalf("confirmed stopped bob1 = (%+v, %v)", gotBob1, err)
	}
	if claimedBob2, ok, err := store.ClaimInbox(ctx, "bob"); err != nil || !ok || claimedBob2.ID != bob2 {
		t.Fatalf("bob2 not unblocked after confirmed stop: (%+v, %v, %v)", claimedBob2, ok, err)
	}

	// Confirming worker1 later transitions both execution and inbox item to interrupted and unblocks worker2.
	if err := store.RecoverExecution(ctx, workerSess.ExecutionID, true, "agent container is gone"); err != nil {
		t.Fatal(err)
	}
	gotWorker1, err = store.InboxItem(ctx, worker1)
	if err != nil || gotWorker1.Status != InboxStatusInterrupted || gotWorker1.Detail != "agent container is gone" {
		t.Fatalf("worker1 after confirmed stop = (%+v, %v)", gotWorker1, err)
	}
	if unconfirmedID, err := store.UnconfirmedWorkspaceSession(ctx, workerWorkspace); err != nil || unconfirmedID != 0 {
		t.Fatalf("UnconfirmedWorkspaceSession after confirm = (%d, %v), want 0", unconfirmedID, err)
	}
	if claimedWorker2, ok, err := store.ClaimInbox(ctx, InboxTargetWorker); err != nil || !ok || claimedWorker2.ID != worker2 {
		t.Fatalf("worker2 not unblocked after worker1 confirmed stop: (%+v, %v, %v)", claimedWorker2, ok, err)
	}

	// 2. Live FinishExecution(StopUnconfirmed) keeps running inbox item blocked and resists FinishInboxItem.
	worker2Sess, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: "ready"}, Session{Backend: "pi"}, worker2)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, worker2Sess.ExecutionID, StopUnconfirmed, 1, "docker rm failed", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishInboxItem(ctx, worker2, InboxStatusFailed, "should not overwrite"); err == nil {
		t.Fatal("FinishInboxItem overwrote item linked to stopUnconfirmed execution")
	}
	gotWorker2, err := store.InboxItem(ctx, worker2)
	if err != nil || gotWorker2.Status != InboxStatusRunning || gotWorker2.Detail != "docker rm failed" {
		t.Fatalf("worker2 after StopUnconfirmed = (%+v, %v)", gotWorker2, err)
	}

	// 3. Older stopUnconfirmed execution behind a newer succeeded execution is still detected.
	newerExec, err := store.CreateExecution(ctx, worker2Sess.ID, worker2Sess.Settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, newerExec, Succeeded, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	unfinished, err := store.HasUnfinishedExecution(ctx, worker2Sess.ID)
	if err != nil || !unfinished {
		t.Fatalf("HasUnfinishedExecution with older stopUnconfirmed = (%v, %v), want true", unfinished, err)
	}
	blocking, ok, err := store.UnfinishedSessionExecution(ctx, worker2Sess.ID)
	if err != nil || !ok || blocking.ID != worker2Sess.ExecutionID || blocking.Status != StopUnconfirmed {
		t.Fatalf("UnfinishedSessionExecution = (%+v, %v, %v), want exec %d", blocking, ok, err, worker2Sess.ExecutionID)
	}
}

func TestCommitChiefDecisionAtomicityAndChildren(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.sqlite")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	parentID, err := store.AddManualSignal(ctx, "Ship multi-part change", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimInbox(ctx, InboxTargetChief); err != nil || !ok {
		t.Fatalf("ClaimInbox = (%v, %v)", ok, err)
	}

	// Rejects recursive chief target without altering parent.
	if _, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID: parentID,
		Status:  InboxStatusCompleted,
		Detail:  "recursive",
		Children: []EnqueueInboxItem{
			{Target: InboxTargetChief, Source: InboxSourceChief, Text: "loop"},
		},
		Now: time.Now(),
	}); err == nil {
		t.Fatal("CommitChiefDecision(chief) succeeded, want error")
	}

	// Failure mid-batch rolls back both parent status update and earlier child inserts.
	if _, err := store.db.ExecContext(ctx, `
		CREATE TRIGGER fail_second_child BEFORE INSERT ON inbox_items
		WHEN NEW.target = 'lexy'
		BEGIN
			SELECT RAISE(ABORT, 'simulated insert failure');
		END
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID: parentID,
		Status:  InboxStatusCompleted,
		Detail:  "partial batch",
		Children: []EnqueueInboxItem{
			{Target: "bob", Source: InboxSourceChief, Text: "Task 1"},
			{Target: "lexy", Source: InboxSourceChief, Text: "Task 2"},
		},
		Now: time.Now(),
	}); err == nil {
		t.Fatal("CommitChiefDecision succeeded despite trigger failure")
	}
	if parent, err := store.InboxItem(ctx, parentID); err != nil || parent.Status != InboxStatusRunning || parent.Detail != "" {
		t.Fatalf("parent after rollback = (%+v, %v), want running with empty detail", parent, err)
	}
	if children, err := store.InboxChildren(ctx, parentID); err != nil || len(children) != 0 {
		t.Fatalf("children after rollback = (%+v, %v), want empty", children, err)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER fail_second_child`); err != nil {
		t.Fatal(err)
	}

	// Atomic multi-child commit persists parent detail and all children in order.
	res, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID: parentID,
		Status:  InboxStatusCompleted,
		Detail:  "split across bob and lexy",
		Children: []EnqueueInboxItem{
			{Target: "bob", Source: InboxSourceChief, Text: "Backend task", Harness: "pi", Model: "gpt-5", Effort: "high"},
			{Target: "lexy", Source: InboxSourceChief, Text: "QA task", Harness: "agy"},
			{Target: InboxTargetHuman, Source: InboxSourceChief, Text: "[note] Split into backend and QA."},
		},
		Now: time.Now(),
	})
	if err != nil || len(res.ChildIDs) != 3 {
		t.Fatalf("CommitChiefDecision = (%+v, %v), want 3 child IDs", res, err)
	}
	parent, err := store.InboxItem(ctx, parentID)
	if err != nil || parent.Status != InboxStatusCompleted || parent.Detail != "split across bob and lexy" {
		t.Fatalf("completed parent = (%+v, %v)", parent, err)
	}

	children, err := store.InboxChildren(ctx, parentID)
	if err != nil || len(children) != 3 {
		t.Fatalf("InboxChildren = (%+v, %v), want 3 items", children, err)
	}
	wantTargets := []string{"bob", "lexy", InboxTargetHuman}
	for i, child := range children {
		if child.ID != res.ChildIDs[i] || child.ParentID != parentID || child.Target != wantTargets[i] || child.Status != InboxStatusQueued {
			t.Fatalf("child[%d] = %+v, want id=%d parent=%d target=%s queued", i, child, res.ChildIDs[i], parentID, wantTargets[i])
		}
	}
}

func TestEnumParsingAndStoreBoundaries(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, want := range ExecutionStatuses() {
		if !want.Valid() {
			t.Errorf("ExecutionStatus(%q).Valid() = false", want)
		}
		got, err := ParseExecutionStatus(" " + strings.ToUpper(string(want)) + " ")
		if err != nil || got != want {
			t.Errorf("ParseExecutionStatus(%q) = (%q, %v), want (%q, nil)", want, got, err, want)
		}
	}
	if _, err := ParseExecutionStatus("queued"); err == nil {
		t.Error("ParseExecutionStatus(queued) succeeded, want error")
	}

	for _, want := range InboxStatuses() {
		if !want.Valid() {
			t.Errorf("InboxStatus(%q).Valid() = false", want)
		}
		got, err := ParseInboxStatus(" " + strings.ToUpper(string(want)) + " ")
		if err != nil || got != want {
			t.Errorf("ParseInboxStatus(%q) = (%q, %v), want (%q, nil)", want, got, err, want)
		}
	}
	if _, err := ParseInboxStatus("succeeded"); err == nil {
		t.Error("ParseInboxStatus(succeeded) succeeded, want error")
	}

	if _, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: InboxTargetWorker, Source: "webhook", Text: "bad source"}); err == nil {
		t.Error("EnqueueInbox accepted invalid source")
	}
	if _, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: InboxTargetWorker, Source: InboxSourceManual, Harness: "codex", Text: "bad harness"}); err == nil {
		t.Error("EnqueueInbox accepted invalid harness")
	}

	sess, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Owner: "uid:1", Status: WorkspaceReady}, Session{Backend: "pi"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, sess.ExecutionID, "bogus", 1, "", ""); err == nil {
		t.Error("FinishExecution accepted invalid execution status")
	}
	if err := store.FinishExecution(ctx, sess.ExecutionID, Succeeded, 0, "", "bogusReason"); err == nil {
		t.Error("FinishExecution accepted invalid stop reason")
	}
}

func TestDismissInboxItemAndReplyParent(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	questionID, err := store.EnqueueInbox(ctx, EnqueueInboxItem{
		Target: InboxTargetHuman,
		Source: InboxSourceChief,
		Text:   "[question] Proceed with deploy?",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Replying links parent_id; invalid or missing parents are rejected.
	if _, err := store.EnqueueInbox(ctx, EnqueueInboxItem{
		ParentID: -1,
		Target:   InboxTargetChief,
		Source:   InboxSourceManual,
		Text:     "negative parent",
	}); err == nil {
		t.Fatal("EnqueueInbox accepted negative parent ID")
	}
	if _, err := store.EnqueueInbox(ctx, EnqueueInboxItem{
		ParentID: 99999,
		Target:   InboxTargetChief,
		Source:   InboxSourceManual,
		Text:     "missing parent",
	}); err == nil {
		t.Fatal("EnqueueInbox accepted unknown parent ID")
	}
	replyID, err := store.EnqueueInbox(ctx, EnqueueInboxItem{
		ParentID: questionID,
		Target:   InboxTargetChief,
		Source:   InboxSourceManual,
		Text:     "Yes, go ahead.",
	})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := store.InboxItem(ctx, replyID)
	if err != nil || reply.ParentID != questionID {
		t.Fatalf("reply item = (%+v, %v), want parent %d", reply, err, questionID)
	}

	// Dismissing a queued item transitions it to dismissed; repeat, running, and unknown IDs fail.
	if err := store.DismissInboxItem(ctx, questionID); err != nil {
		t.Fatalf("DismissInboxItem(queued) = %v", err)
	}
	dismissed, err := store.InboxItem(ctx, questionID)
	if err != nil || dismissed.Status != InboxStatusDismissed {
		t.Fatalf("dismissed item = (%+v, %v)", dismissed, err)
	}
	if err := store.DismissInboxItem(ctx, questionID); err == nil {
		t.Fatal("DismissInboxItem succeeded on already dismissed item")
	}
	if _, ok, err := store.ClaimInbox(ctx, InboxTargetChief); err != nil || !ok {
		t.Fatalf("ClaimInbox = (%v, %v)", ok, err)
	}
	if err := store.DismissInboxItem(ctx, replyID); err == nil {
		t.Fatal("DismissInboxItem succeeded on running item")
	}
	if err := store.DismissInboxItem(ctx, 99999); err == nil {
		t.Fatal("DismissInboxItem succeeded on unknown item")
	}
}

func TestInboxItemBySessionAndLatestTerminalStaffItems(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	mustEnqueue := func(item EnqueueInboxItem) int64 {
		t.Helper()
		id, err := store.EnqueueInbox(ctx, item)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	mustClaim := func(target string) {
		t.Helper()
		if _, ok, err := store.ClaimInbox(ctx, target); err != nil || !ok {
			t.Fatalf("ClaimInbox(%s) = (%v, %v)", target, ok, err)
		}
	}

	// Non-staff terminal items are ignored; manual sessions return sql.ErrNoRows.
	chiefID := mustEnqueue(EnqueueInboxItem{Target: InboxTargetChief, Text: "Chief noise"})
	mustClaim(InboxTargetChief)
	if err := store.FinishInboxItem(ctx, chiefID, InboxStatusDismissed, "ignored"); err != nil {
		t.Fatal(err)
	}
	manualSess, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: WorkspaceReady}, Session{Backend: "pi", Title: "Manual"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.InboxItemBySession(ctx, manualSess.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("InboxItemBySession(manual) error = %v, want sql.ErrNoRows", err)
	}

	// Bram completes item 1, then resumes that session (second execution): InboxItemBySession still resolves bram1.
	bram1 := mustEnqueue(EnqueueInboxItem{Target: "bram", Source: InboxSourceChief, Text: "Fix OAuth refresh"})
	mustClaim("bram")
	bramSess, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: WorkspaceReady}, Session{Backend: "pi", Title: "Staff bram item 1"}, bram1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, bramSess.ExecutionID, Succeeded, 0, "PR #220 opened", StopReasonDetachedIdle); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateExecution(ctx, bramSess.ID, bramSess.Settings); err != nil {
		t.Fatal(err)
	}
	linked, err := store.InboxItemBySession(ctx, bramSess.ID)
	if err != nil || linked.ID != bram1 || linked.Status != InboxStatusCompleted ||
		linked.Text != "Fix OAuth refresh" || linked.Detail != "PR #220 opened" ||
		linked.SessionID != bramSess.ID || linked.FinishedAt == 0 {
		t.Fatalf("InboxItemBySession(bramSess) = (%+v, %v)", linked, err)
	}

	// Bob completes item 1 (with FinishedAt), fails item 2 without an execution (FinishedAt == 0),
	// and has item 3 running. Latest terminal must pick bob2 (highest terminal ID).
	bob1 := mustEnqueue(EnqueueInboxItem{Target: "bob", Source: InboxSourceChief, Text: "First task"})
	bob2 := mustEnqueue(EnqueueInboxItem{Target: "bob", Source: InboxSourceChief, Text: "Second task"})
	mustEnqueue(EnqueueInboxItem{Target: "bob", Source: InboxSourceChief, Text: "Third task"})
	mustClaim("bob")
	bobSess, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: WorkspaceReady}, Session{Backend: "pi"}, bob1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, bobSess.ExecutionID, Succeeded, 0, "", StopReasonDetachedIdle); err != nil {
		t.Fatal(err)
	}
	mustClaim("bob")
	if err := store.FinishInboxItem(ctx, bob2, InboxStatusFailed, "workspace unavailable"); err != nil {
		t.Fatal(err)
	}
	mustClaim("bob")

	// Cara has a dismissed item; Lexy has only a queued item.
	cara1 := mustEnqueue(EnqueueInboxItem{Target: "cara", Source: InboxSourceChief, Text: "Stale task"})
	mustClaim("cara")
	if err := store.FinishInboxItem(ctx, cara1, InboxStatusDismissed, "superseded"); err != nil {
		t.Fatal(err)
	}
	mustEnqueue(EnqueueInboxItem{Target: "lexy", Source: InboxSourceChief, Text: "Queued only"})

	latest, err := store.LatestTerminalStaffInboxItems(ctx)
	if err != nil || len(latest) != 3 {
		t.Fatalf("LatestTerminalStaffInboxItems = (%+v, %v), want 3 items", latest, err)
	}
	if latest[0].Target != "bob" || latest[0].ID != bob2 || latest[0].Status != InboxStatusFailed ||
		latest[0].Detail != "workspace unavailable" || latest[0].FinishedAt != 0 {
		t.Fatalf("latest[0] = %+v, want bob item %d failed", latest[0], bob2)
	}
	if latest[1].Target != "bram" || latest[1].ID != bram1 || latest[1].Status != InboxStatusCompleted ||
		latest[1].Detail != "PR #220 opened" || latest[1].SessionID != bramSess.ID || latest[1].FinishedAt == 0 {
		t.Fatalf("latest[1] = %+v, want bram item %d completed", latest[1], bram1)
	}
	if latest[2].Target != "cara" || latest[2].ID != cara1 || latest[2].Status != InboxStatusDismissed ||
		latest[2].Detail != "superseded" {
		t.Fatalf("latest[2] = %+v, want cara item %d dismissed", latest[2], cara1)
	}
}
