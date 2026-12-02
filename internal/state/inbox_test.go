package state

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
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
		if item.Text != content || item.Source != "manual" || item.Status != "queued" || item.CreatedAt <= 0 {
			t.Fatalf("invalid saved item: %+v", item)
		}
	}
	shown, err := store.InboxItem(ctx, first)
	if err != nil || shown != items[0] {
		t.Fatalf("show = (%+v, %v), want (%+v, nil)", shown, err, items[0])
	}
	sessions, err := store.Sessions(ctx, "")
	if err != nil || len(sessions) != 0 {
		t.Fatalf("inbox operations created sessions: %+v, %v", sessions, err)
	}
}
