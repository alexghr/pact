package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/config"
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
	if _, err := store.EnqueueInbox(ctx, EnqueueInboxItem{
		Target: InboxTargetHuman, Source: InboxSourceManual, Text: content, RequestKey: "build-request",
	}); err == nil {
		t.Fatal("reused key accepted a different recipient")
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

	// Completing chief item with a staff child unlocks the chief queue and populates the staff queue.
	staffRes, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID: ids[0],
		Status:  InboxStatusCompleted,
		Detail:  "routed to bob",
		Children: []EnqueueInboxItem{{
			Target:  "bob",
			Source:  InboxSourceChief,
			Text:    "Draft a PR for signal 1",
			Harness: "agy",
			Model:   "gpt-6.2-sol",
			Effort:  "high",
		}},
		Now: time.Now(),
	})
	if err != nil || len(staffRes.ChildIDs) != 1 {
		t.Fatalf("CommitChiefDecision = (%+v, %v)", staffRes, err)
	}
	staffItemID := staffRes.ChildIDs[0]
	if parent, err := store.InboxItem(ctx, ids[0]); err != nil || parent.Status != InboxStatusCompleted || parent.Detail != "routed to bob" {
		t.Fatalf("completed chief parent = (%+v, %v)", parent, err)
	}

	// Both chief and staff targets can run concurrently (1 each).
	staffClaim, ok, err := store.ClaimInbox(ctx, "bob")
	if err != nil || !ok || staffClaim.ID != staffItemID || staffClaim.ParentID != ids[0] ||
		staffClaim.Source != InboxSourceChief || staffClaim.Harness != "agy" ||
		staffClaim.Model != "gpt-6.2-sol" || staffClaim.Effort != "high" {
		t.Fatalf("staff claim = (%+v, %v, %v)", staffClaim, ok, err)
	}
	chiefClaim2, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
	if err != nil || !ok || chiefClaim2.ID != ids[1] {
		t.Fatalf("second chief claim = (%+v, %v, %v)", chiefClaim2, ok, err)
	}

	// Finishing a chief execution must not alter a running chief item, while
	// finishing a staff execution transitions the staff item automatically.
	if err := store.FinishExecution(ctx, chiefSess.ExecutionID, Succeeded, 0, "", "detachedIdle"); err != nil {
		t.Fatal(err)
	}
	staffSess, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: "ready"}, Session{Backend: "agy"}, staffItemID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StartExecution(ctx, staffSess.ExecutionID); err != nil {
		t.Fatal(err)
	}
	if err := store.BindBackendRef(ctx, staffSess.ExecutionID, "staff-conv", true); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, staffSess.ExecutionID, Succeeded, 0, "", "detachedIdle"); err != nil {
		t.Fatal(err)
	}
	staffDone, err := store.InboxItem(ctx, staffItemID)
	if err != nil || staffDone.Status != InboxStatusCompleted || staffDone.SessionID != staffSess.ID ||
		staffDone.AcceptedAt == 0 || staffDone.LaunchedAt == 0 || staffDone.DeliveredAt == 0 {
		t.Fatalf("completed staff item = %+v, %v", staffDone, err)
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
	store := storeBeforeMigration(t, "0021_")
	_, err := store.db.ExecContext(ctx, `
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
	if err != nil || workerItem.Target != "worker" || workerItem.Status != InboxStatusRunning ||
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
		Target:   "bob",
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

	for _, bad := range []string{"../escape", "-bad", "bob smith", "Chief", "Human"} {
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
	for _, target := range []string{InboxTargetChief, InboxTargetHuman} {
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

	// 1. Unlinked running chief item, launched unverifiable staff item,
	//    unstarted staff item, and already-finished chief execution item.
	unlinkedChief, err := store.AddManualSignal(ctx, "Unlinked chief", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimInbox(ctx, InboxTargetChief); err != nil || !ok {
		t.Fatalf("claim chief: %v, %v", ok, err)
	}

	lexy1, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: "lexy", Text: "Lexy 1"})
	if err != nil {
		t.Fatal(err)
	}
	lexy2, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: "lexy", Text: "Lexy 2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimInbox(ctx, "lexy"); err != nil || !ok {
		t.Fatalf("claim lexy1: %v, %v", ok, err)
	}
	lexyWorkspace := t.TempDir()
	lexySess, err := store.CreateSession(ctx, Workspace{Path: lexyWorkspace, Status: "ready"}, Session{Backend: "pi"}, lexy1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordExecutionRuntime(ctx, lexySess.ExecutionID, "engine-a", "container-1"); err != nil {
		t.Fatal(err)
	}
	if err := store.StartExecution(ctx, lexySess.ExecutionID); err != nil {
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

	// Unconfirmed recovery keeps lexy1 running/blocked; confirmed stop interrupts bob1 and unblocks bob2.
	if err := store.RecoverExecution(ctx, lexySess.ExecutionID, false, "container may still run"); err != nil {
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
	gotLexy1, err := store.InboxItem(ctx, lexy1)
	if err != nil || gotLexy1.Status != InboxStatusRunning || gotLexy1.Detail != "container may still run" {
		t.Fatalf("unconfirmed lexy1 after RecoverInbox = (%+v, %v)", gotLexy1, err)
	}
	if _, ok, err := store.ClaimInbox(ctx, "lexy"); err != nil || ok {
		t.Fatalf("unconfirmed lexy1 did not block lexy2: ok=%v err=%v", ok, err)
	}
	if unconfirmedID, err := store.UnconfirmedWorkspaceSession(ctx, lexyWorkspace); err != nil || unconfirmedID != lexySess.ID {
		t.Fatalf("UnconfirmedWorkspaceSession = (%d, %v), want %d", unconfirmedID, err, lexySess.ID)
	}

	gotBob1, err := store.InboxItem(ctx, bob1)
	if err != nil || gotBob1.Status != InboxStatusInterrupted || gotBob1.Detail != "daemon stopped before starting" {
		t.Fatalf("confirmed stopped bob1 = (%+v, %v)", gotBob1, err)
	}
	if claimedBob2, ok, err := store.ClaimInbox(ctx, "bob"); err != nil || !ok || claimedBob2.ID != bob2 {
		t.Fatalf("bob2 not unblocked after confirmed stop: (%+v, %v, %v)", claimedBob2, ok, err)
	}

	// Confirming lexy1 later transitions both execution and inbox item to interrupted and unblocks lexy2.
	if err := store.RecoverExecution(ctx, lexySess.ExecutionID, true, "agent container is gone"); err != nil {
		t.Fatal(err)
	}
	gotLexy1, err = store.InboxItem(ctx, lexy1)
	if err != nil || gotLexy1.Status != InboxStatusInterrupted || gotLexy1.Detail != "agent container is gone" {
		t.Fatalf("lexy1 after confirmed stop = (%+v, %v)", gotLexy1, err)
	}
	if unconfirmedID, err := store.UnconfirmedWorkspaceSession(ctx, lexyWorkspace); err != nil || unconfirmedID != 0 {
		t.Fatalf("UnconfirmedWorkspaceSession after confirm = (%d, %v), want 0", unconfirmedID, err)
	}
	if claimedLexy2, ok, err := store.ClaimInbox(ctx, "lexy"); err != nil || !ok || claimedLexy2.ID != lexy2 {
		t.Fatalf("lexy2 not unblocked after lexy1 confirmed stop: (%+v, %v, %v)", claimedLexy2, ok, err)
	}

	// 2. Live FinishExecution(StopUnconfirmed) keeps running inbox item blocked and resists FinishInboxItem.
	lexy2Sess, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: "ready"}, Session{Backend: "pi"}, lexy2)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, lexy2Sess.ExecutionID, StopUnconfirmed, 1, "docker rm failed", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishInboxItem(ctx, lexy2, InboxStatusFailed, "should not overwrite"); err == nil {
		t.Fatal("FinishInboxItem overwrote item linked to stopUnconfirmed execution")
	}
	gotLexy2, err := store.InboxItem(ctx, lexy2)
	if err != nil || gotLexy2.Status != InboxStatusRunning || gotLexy2.Detail != "docker rm failed" {
		t.Fatalf("lexy2 after StopUnconfirmed = (%+v, %v)", gotLexy2, err)
	}

	// 3. Older stopUnconfirmed execution behind a newer succeeded execution is still detected.
	newerExec, err := store.CreateExecution(ctx, lexy2Sess.ID, lexy2Sess.Settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, newerExec, Succeeded, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	unfinished, err := store.HasUnfinishedExecution(ctx, lexy2Sess.ID)
	if err != nil || !unfinished {
		t.Fatalf("HasUnfinishedExecution with older stopUnconfirmed = (%v, %v), want true", unfinished, err)
	}
	blocking, ok, err := store.UnfinishedSessionExecution(ctx, lexy2Sess.ID)
	if err != nil || !ok || blocking.ID != lexy2Sess.ExecutionID || blocking.Status != StopUnconfirmed {
		t.Fatalf("UnfinishedSessionExecution = (%+v, %v, %v), want exec %d", blocking, ok, err, lexy2Sess.ExecutionID)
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

	if _, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: "bob", Source: "webhook", Text: "bad source"}); err == nil {
		t.Error("EnqueueInbox accepted invalid source")
	}
	if _, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: "bob", Source: InboxSourceManual, Harness: "codex", Text: "bad harness"}); err == nil {
		t.Error("EnqueueInbox accepted invalid harness")
	}
	for _, bad := range []string{"", " \t\n ", string([]byte{0xff, 0xfe})} {
		if err := ValidateInboxText(bad); err == nil {
			t.Errorf("ValidateInboxText(%q) succeeded, want error", bad)
		}
		if _, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: "bob", Source: InboxSourceManual, Text: bad}); err == nil {
			t.Errorf("EnqueueInbox(%q) succeeded, want error", bad)
		}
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

func TestDismissInboxItems(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	enqueue := func(target, text string) int64 {
		t.Helper()
		id, err := store.EnqueueInbox(ctx, EnqueueInboxItem{
			Target: target,
			Source: InboxSourceManual,
			Text:   text,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	id1 := enqueue(InboxTargetHuman, "one")
	id2 := enqueue(InboxTargetHuman, "two")
	id3 := enqueue(InboxTargetHuman, "three")
	id4 := enqueue(InboxTargetHuman, "four")
	id5 := enqueue(InboxTargetHuman, "five")
	runningID := enqueue(InboxTargetChief, "active")

	if _, ok, err := store.ClaimInbox(ctx, InboxTargetChief); err != nil || !ok {
		t.Fatalf("ClaimInbox = (%v, %v)", ok, err)
	}

	// Single ID dismissal succeeds.
	if err := store.DismissInboxItems(ctx, []int64{id1}); err != nil {
		t.Fatalf("DismissInboxItems(single) = %v", err)
	}
	if item, err := store.InboxItem(ctx, id1); err != nil || item.Status != InboxStatusDismissed {
		t.Fatalf("item %d = (%+v, %v), want dismissed", id1, item, err)
	}

	// Multiple IDs with a duplicate dismiss all queued items without error.
	if err := store.DismissInboxItems(ctx, []int64{id2, id3, id2}); err != nil {
		t.Fatalf("DismissInboxItems(multiple) = %v", err)
	}
	for _, id := range []int64{id2, id3} {
		if item, err := store.InboxItem(ctx, id); err != nil || item.Status != InboxStatusDismissed {
			t.Fatalf("item %d = (%+v, %v), want dismissed", id, item, err)
		}
	}

	// Partial failure dismisses remaining queued items and reports every failing ID.
	err = store.DismissInboxItems(ctx, []int64{id4, 99999, runningID, id1, id5})
	if err == nil {
		t.Fatal("DismissInboxItems(partial) succeeded, want error")
	}
	for _, want := range []string{
		"unknown inbox item 99999",
		fmt.Sprintf("inbox item %d has status %q", runningID, InboxStatusRunning),
		fmt.Sprintf("inbox item %d has status %q", id1, InboxStatusDismissed),
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("DismissInboxItems error = %q, want substring %q", err, want)
		}
	}
	for _, id := range []int64{id4, id5} {
		if item, err := store.InboxItem(ctx, id); err != nil || item.Status != InboxStatusDismissed {
			t.Fatalf("item %d = (%+v, %v), want dismissed", id, item, err)
		}
	}
	if item, err := store.InboxItem(ctx, runningID); err != nil || item.Status != InboxStatusRunning {
		t.Fatalf("running item %d = (%+v, %v), want running", runningID, item, err)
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

func TestEventTriggersSelectEventsFromSubscribedSources(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	triggers := map[string]config.Trigger{
		"pactReviews": {Source: "forge", Kind: "review.submitted", Match: map[string]any{"repository": "ag/pact"}},
		"rejections": {Source: "forge", Kind: "review.submitted", Match: map[string]any{"approved": false},
			Prompt: "Decide whether the review needs follow-up."},
		"bigPull": {Source: "forge", Kind: "pull.opened", Match: map[string]any{"number": int64(9007199254740992)}},
	}
	var keys int
	publish := func(kind, payload string, triggers map[string]config.Trigger) InboxItem {
		t.Helper()
		keys++
		source := "forge"
		if kind == "ci.failed" {
			source = "home-ci"
		}
		id, err := store.PublishEvent(ctx, InboxEvent{
			Kind: kind, Source: source, Key: fmt.Sprint("event-", keys), OccurredAt: 1765700000000, Payload: json.RawMessage(payload),
		}, triggers)
		if err != nil {
			t.Fatal(err)
		}
		if id == 0 {
			return InboxItem{}
		}
		item, err := store.InboxItem(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return item
	}

	for _, kind := range []string{EventKindScheduleDue, EventKindTimerDue, EventKindStaffEnded} {
		if _, err := store.PublishEvent(ctx, InboxEvent{Kind: kind, Source: "forge", Key: kind, OccurredAt: 1}, nil); err == nil {
			t.Fatalf("published event used Pact's kind %s", kind)
		}
	}

	// Overlapping triggers yield one item that keeps each trigger's intent.
	both := publish("review.submitted", `{"repository":"ag/pact","approved":false}`, triggers)
	if both.ID == 0 || both.Text != "Trigger pactReviews\nTrigger rejections: Decide whether the review needs follow-up." ||
		both.Event.TriggerRef != "trigger pactReviews (+1 more)" || both.WakeupHop != 0 || both.ParentID != 0 {
		t.Fatalf("event matched by both triggers = %+v (event %+v)", both, both.Event)
	}
	one := publish("review.submitted", `{"repository":"ag/other","approved":false}`, triggers)
	if one.Text != "Trigger rejections: Decide whether the review needs follow-up." || one.Event.TriggerRef != "trigger rejections" {
		t.Fatalf("event matched by one trigger = %+v (event %+v)", one, one.Event)
	}
	// Integers compare exactly, beyond float64 precision.
	if pull := publish("pull.opened", `{"number":9007199254740992}`, triggers); pull.ID == 0 {
		t.Fatal("exact integer did not match")
	}

	// Other events from the subscribed source are ignored.
	for _, ignored := range []InboxItem{
		publish("review.submitted", `{"repository":"ag/other","approved":true}`, triggers),
		publish("review.submitted", `{"repository":"ag/other"}`, triggers),
		publish("review.submitted", `{"repo":"ag/pact"}`, triggers),
		publish("pull.opened", `{"repository":"ag/pact"}`, triggers),
		publish("pull.opened", `{"number":9007199254740993}`, triggers),
		publish("pull.opened", `{"number":"9007199254740992"}`, triggers),
	} {
		if ignored.ID != 0 {
			t.Fatalf("ignored event queued: %+v", ignored)
		}
	}
	// A source without triggers keeps explicit delivery, whatever its numbers.
	if explicit := publish("ci.failed", `{"job":"test","size":1e400}`, triggers); explicit.ID == 0 || explicit.Text != "" || explicit.Event.TriggerRef != "" {
		t.Fatalf("explicit event = %+v", explicit)
	}

	// Triggers are read from config on each publish: once removed, the
	// source's events are delivered explicitly.
	if explicit := publish("review.submitted", `{"repository":"ag/other"}`, nil); explicit.ID == 0 || explicit.Text != "" {
		t.Fatalf("event after removing triggers = %+v", explicit)
	}
}

func TestPublishedEventsPersistDeduplicateAndYieldToOperator(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.sqlite")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Payload fields that look like routing cannot redirect or escalate the signal.
	event := InboxEvent{
		Kind:       "ci.failed",
		Source:     "home-ci",
		Key:        "run-421",
		OccurredAt: 1765700000000,
		Payload:    json.RawMessage(`{"job": "test", "target": "bob", "hop": 3, "harness": "claude"}`),
	}
	eventID, err := store.PublishEvent(ctx, event, nil)
	if err != nil {
		t.Fatal(err)
	}
	manualID, err := store.AddManualSignal(ctx, "Operator instruction", "")
	if err != nil {
		t.Fatal(err)
	}

	// Restart: a republished event (reformatted payload, later run of the
	// script) resolves to the same item.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err = Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	republished := event
	republished.OccurredAt += 60_000
	republished.Payload = json.RawMessage(`{"job":"test","target":"bob","hop":3,"harness":"claude"}`)
	if id, err := store.PublishEvent(ctx, republished, nil); err != nil || id != eventID {
		t.Fatalf("republish = (%d, %v), want (%d, nil)", id, err, eventID)
	}
	changed := event
	changed.Payload = json.RawMessage(`{"job":"lint"}`)
	if _, err := store.PublishEvent(ctx, changed, nil); err == nil {
		t.Fatal("reused event key accepted a different payload")
	}

	// A new key, or the same key from another source, is a new signal.
	nextRun := event
	nextRun.Key = "run-422"
	otherSource := event
	otherSource.Source = "nightly"
	var distinct []int64
	for _, e := range []InboxEvent{nextRun, otherSource} {
		id, err := store.PublishEvent(ctx, e, nil)
		if err != nil {
			t.Fatal(err)
		}
		distinct = append(distinct, id)
	}
	if distinct[0] == eventID || distinct[1] == eventID || distinct[0] == distinct[1] {
		t.Fatalf("distinct events share IDs: %d, %v", eventID, distinct)
	}

	saved, err := store.InboxItem(ctx, eventID)
	if err != nil {
		t.Fatal(err)
	}
	want := InboxEvent{Kind: "ci.failed", Source: "home-ci", Key: "run-421", OccurredAt: 1765700000000,
		Payload: json.RawMessage(`{"job":"test","target":"bob","hop":3,"harness":"claude"}`)}
	if saved.Target != InboxTargetChief || saved.Source != InboxSourceEvent || saved.ParentID != 0 ||
		saved.Text != "" || saved.WakeupHop != 0 || saved.Harness != "" || saved.Model != "" ||
		saved.Event == nil || !reflect.DeepEqual(*saved.Event, want) {
		t.Fatalf("saved event = %+v (event %+v)", saved, saved.Event)
	}

	// The operator's item, though newer, is claimed before the queued event.
	first, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
	if err != nil || !ok || first.ID != manualID || first.Event != nil {
		t.Fatalf("first claim = (%+v, %v, %v), want manual item %d", first, ok, err, manualID)
	}
	if err := store.FinishInboxItem(ctx, manualID, InboxStatusCompleted, "done"); err != nil {
		t.Fatal(err)
	}
	second, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
	if err != nil || !ok || second.ID != eventID || second.Event == nil {
		t.Fatalf("second claim = (%+v, %v, %v), want event %d", second, ok, err, eventID)
	}

	before, err := store.InboxItems(ctx, InboxFilter{})
	if err != nil {
		t.Fatal(err)
	}
	valid := InboxEvent{Kind: "ci.failed", Source: "home-ci", Key: "run-9", OccurredAt: 1}
	for name, mutate := range map[string]func(*InboxEvent){
		"kind":       func(e *InboxEvent) { e.Kind = "CI Failed" },
		"source":     func(e *InboxEvent) { e.Source = "" },
		"source/":    func(e *InboxEvent) { e.Source = "home/ci" },
		"key":        func(e *InboxEvent) { e.Key = "" },
		"key spaces": func(e *InboxEvent) { e.Key = " run-9" },
		"key line":   func(e *InboxEvent) { e.Key = "run\n9" },
		"key long":   func(e *InboxEvent) { e.Key = strings.Repeat("k", MaxEventKeyRunes+1) },
		"time":       func(e *InboxEvent) { e.OccurredAt = 0 },
		"UTF-8":      func(e *InboxEvent) { e.Payload = json.RawMessage("{\"job\":\"\xff\"}") },
		"truncated":  func(e *InboxEvent) { e.Payload = json.RawMessage(`{"job":`) },
		"array":      func(e *InboxEvent) { e.Payload = json.RawMessage(`[1]`) },
		"oversized": func(e *InboxEvent) {
			e.Payload = json.RawMessage(`{"x":"` + strings.Repeat("a", MaxEventPayloadBytes) + `"}`)
		},
		"trailing": func(e *InboxEvent) {
			e.Payload = json.RawMessage(`{}` + strings.Repeat(" ", MaxEventPayloadBytes-2) + `junk`)
		},
		"nesting": func(e *InboxEvent) {
			e.Payload = json.RawMessage(`{"a":` + strings.Repeat("[", MaxEventPayloadDepth) + strings.Repeat("]", MaxEventPayloadDepth) + `}`)
		},
	} {
		bad := valid
		mutate(&bad)
		if _, err := store.PublishEvent(ctx, bad, nil); err == nil {
			t.Errorf("%s: invalid event accepted", name)
		}
	}
	after, err := store.InboxItems(ctx, InboxFilter{})
	if err != nil || len(after) != len(before) {
		t.Fatalf("invalid events changed the inbox: %d items before, %d after (%v)", len(before), len(after), err)
	}
	if _, err := store.EnqueueInbox(ctx, EnqueueInboxItem{Target: "bob", Source: InboxSourceEvent, Text: "spoofed"}); err == nil {
		t.Fatal("manual enqueue accepted the event source")
	}

}
