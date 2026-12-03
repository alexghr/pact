package state

import (
	"path/filepath"
	"testing"
)

func TestInboxAdmissionUnderCompetingClaims(t *testing.T) {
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
		ids[i], err = store.AddManualSignal(ctx, "Investigate a build", "")
		if err != nil {
			t.Fatal(err)
		}
	}
	store := stores[0]
	noClaim := func() {
		t.Helper()
		if claim, ok, err := store.ClaimInbox(ctx); err != nil || ok {
			t.Fatalf("expected no claim, got %+v, %v", claim, err)
		}
	}
	noClaim() // An installation starts paused.
	if err := store.ConfigureInbox(ctx, true, 2); err != nil {
		t.Fatal(err)
	}

	type result struct {
		claim InboxClaim
		ok    bool
		err   error
	}
	start := make(chan struct{})
	results := make(chan result, len(stores))
	for _, s := range stores {
		go func() {
			<-start
			claim, ok, err := s.ClaimInbox(ctx)
			results <- result{claim, ok, err}
		}()
	}
	close(start)
	claimed := map[int64]int64{}
	for range stores {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.ok {
			if _, found := claimed[r.claim.SignalID]; found {
				t.Fatalf("inbox item claimed twice: %+v", r.claim)
			}
			claimed[r.claim.SignalID] = r.claim.AttemptID
		}
	}
	if len(claimed) != 2 || claimed[ids[0]] == 0 || claimed[ids[1]] == 0 {
		t.Fatalf("want two oldest submissions, got %v", claimed)
	}
	items, err := store.InboxItems(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || !items[0].HoldsSlot || !items[1].HoldsSlot ||
		items[2].Status != "queued" || !items[2].WaitingForCapacity {
		t.Fatalf("unexpected inbox under load: %+v", items)
	}

	// Untouched reservations keep their attempt IDs across recovery. Only one
	// reasoning turn may take each reservation.
	if err := store.RecoverInbox(ctx); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range claimed {
		if err := store.BeginInboxTriage(ctx, attempt); err != nil {
			t.Fatal(err)
		}
		if err := store.BeginInboxTriage(ctx, attempt); err == nil {
			t.Fatal("two triage turns took the same slot")
		}
	}
	if err := store.ConfigureInbox(ctx, false, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.FailInboxTriage(ctx, claimed[ids[0]], "model unavailable"); err != nil {
		t.Fatal(err)
	}
	noClaim() // Pausing prevents a new claim even after release.
	if err := store.ConfigureInbox(ctx, true, 0); err != nil {
		t.Fatal(err)
	}
	next, ok, err := store.ClaimInbox(ctx)
	if err != nil || !ok || next.SignalID != ids[2] {
		t.Fatalf("resume should admit the third item: %+v, %v, %v", next, ok, err)
	}

	if err := store.RetryInbox(ctx, ids[0]); err != nil {
		t.Fatal(err)
	}
	worker := claimed[ids[1]]
	if err := store.FinishInboxDispatch(ctx, worker, true, "too early"); err == nil {
		t.Fatal("worker outcome accepted before dispatch")
	}
	brief := &WorkerBrief{AttemptID: worker, Text: "Investigate the build time."}
	workspace := Workspace{Path: t.TempDir(), Status: "ready"}
	saved, err := store.CreateSession(ctx, workspace, Session{Backend: "pi"}, brief)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: "ready"}, Session{Backend: "pi"}, brief); err == nil {
		t.Fatal("duplicate acceptance created another worker")
	}
	sessions, err := store.Sessions(ctx, "")
	if err != nil || len(sessions) != 1 || sessions[0].ID != saved.ID {
		t.Fatalf("duplicate left extra sessions: %+v, %v", sessions, err)
	}
	if err := store.StartExecution(ctx, saved.ExecutionID); err != nil {
		t.Fatal(err)
	}
	noClaim() // Handoff retains the same slot.
	if err := store.FinishInboxDispatch(ctx, worker, true, "build ready"); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishInboxDispatch(ctx, worker, false, "late report"); err == nil {
		t.Fatal("late worker outcome replaced a terminal result")
	}
	item, err := store.InboxItem(ctx, ids[1])
	if err != nil || item.Status != "succeeded" || item.Detail != "build ready" || item.HoldsSlot || item.SessionID != saved.ID || item.Brief != brief.Text || item.LaunchedAt == 0 || item.DeliveredAt != 0 {
		t.Fatalf("completed work: %+v, %v", item, err)
	}
	retry, ok, err := store.ClaimInbox(ctx)
	if err != nil || !ok || retry.SignalID != ids[0] || retry.AttemptID <= next.AttemptID {
		t.Fatalf("retry should be a new attempt for the original item: %+v, %v, %v", retry, ok, err)
	}
}
