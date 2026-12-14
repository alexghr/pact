package state

import (
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func openStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(t.Context(), filepath.Join(os.Getenv("XDG_STATE_HOME"), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func TestCataloguePersists(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := openStore(t)
	files := fstest.MapFS{
		"migrations/0002_records.sql": {Data: []byte("CREATE TABLE records (value TEXT PRIMARY KEY)")},
		"migrations/0003_seed.sql":    {Data: []byte("INSERT INTO records VALUES ('retained')")},
	}
	if err := store.migrate(t.Context(), files); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openStore(t)
	files["migrations/0004_append.sql"] = &fstest.MapFile{
		Data: []byte("INSERT INTO records VALUES ('pending')"),
	}
	// Reapplying the seed would violate its primary key; only the new SQL runs.
	if err := store.migrate(t.Context(), files); err != nil {
		t.Fatalf("repeat migrations with pending SQL: %v", err)
	}
	var values string
	if err := store.db.QueryRowContext(t.Context(),
		"SELECT group_concat(value, ',') FROM (SELECT value FROM records ORDER BY value)",
	).Scan(&values); err != nil {
		t.Fatal(err)
	}
	if values != "pending,retained" {
		t.Fatalf("stored values = %q, want pending,retained", values)
	}
}

func TestMigrationErrorRollsBack(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := openStore(t)
	files := fstest.MapFS{
		"migrations/0002_bad.sql": {Data: []byte("CREATE TABLE partial (id INTEGER); INVALID SQL")},
	}
	err := store.migrate(t.Context(), files)
	if err == nil || !strings.Contains(err.Error(), "0002_bad.sql") {
		t.Fatalf("migration error = %v, want failed migration name", err)
	}
	var count int
	if err := store.db.QueryRowContext(t.Context(),
		"SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'partial'",
	).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("failed migration left a partial table")
	}
	if err := store.db.QueryRowContext(t.Context(),
		"SELECT count(*) FROM schema_version WHERE migration = 'migrations/0002_bad.sql'",
	).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("failed migration was recorded as applied")
	}
	files["migrations/0002_bad.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE partial (id INTEGER)")}
	if err := store.migrate(t.Context(), files); err != nil {
		t.Fatalf("retry corrected migration: %v", err)
	}
}

func TestMigrationChangedAfterApplying(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := openStore(t)
	files := fstest.MapFS{
		"migrations/0002_records.sql": {Data: []byte("CREATE TABLE original (id INTEGER)")},
	}
	if err := store.migrate(t.Context(), files); err != nil {
		t.Fatal(err)
	}
	files["migrations/0002_records.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE changed (id INTEGER)")}
	err := store.migrate(t.Context(), files)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") || !strings.Contains(err.Error(), "0002_records.sql") {
		t.Fatalf("changed migration error = %v, want checksum mismatch and migration name", err)
	}
	var count int
	if err := store.db.QueryRowContext(t.Context(),
		"SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'changed'",
	).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("changed migration was executed")
	}
}

// storeBeforeMigration applies migrations sorted before the `before` prefix, plus
// any later additive ones named in `also` that current queries need to set up
// old state.
func storeBeforeMigration(t *testing.T, before string, also ...string) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite3", path+"?_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := &Store{db: db, path: path}
	old := fstest.MapFS{}
	names, err := fs.Glob(migrations, "migrations/[0-9]*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if name >= "migrations/"+before && !slices.ContainsFunc(also, func(prefix string) bool {
			return strings.HasPrefix(name, "migrations/"+prefix)
		}) {
			continue
		}
		data, err := migrations.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		old[name] = &fstest.MapFile{Data: data}
	}
	if err := store.migrate(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestUpgradeRetainsInteractiveTimeWakeup(t *testing.T) {
	ctx := t.Context()
	store := storeBeforeMigration(t, "0026_")
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO chief_wakeups(id, kind, note, wake_at, hop, created_at)
		VALUES(42, 'time', 'review release', 1000, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if err := store.migrate(ctx, migrations); err != nil {
		t.Fatal(err)
	}
	fired, err := store.FireReadyWakeups(ctx, time.UnixMilli(1000))
	if err != nil || len(fired) != 1 || fired[0].ID != 42 || fired[0].Note != "review release" || fired[0].SourceInboxID != 0 {
		t.Fatalf("upgraded wakeup = %+v, %v", fired, err)
	}
}

func TestUpgradeRetainsSessionBindingAndStorage(t *testing.T) {
	store := storeBeforeMigration(t, "0010_")
	workspace := t.TempDir()
	_, err := store.db.Exec(`
        INSERT INTO shared_storage(singleton,volume,provisioned) VALUES(1,'pact-nix-existing',1);
        INSERT INTO workspaces(id,path,owner,created_at) VALUES(1,?,'operator',1);
        INSERT INTO environments(id,workspace_id,state_volume,nix_volume,created_at,provisioned)
          VALUES('LegacyRoot',1,'pact-state-legacyroot','pact-nix-existing',1,1);
        INSERT INTO sessions(id,environment_id,owner,backend,created_at,title)
          VALUES(9,'LegacyRoot','operator','codex',1,'Retained work');
        INSERT INTO executions(id,session_id,settings,status,created_at,thread_id)
          VALUES(1,9,'{"model":"saved","dind":true,"hostNet":true}','succeeded',1,'original');
        INSERT INTO executions(id,session_id,settings,status,created_at,thread_id)
          VALUES(2,9,'{"model":"saved","dind":true,"hostNet":true}','succeeded',2,'later-native-thread');
        `, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.migrate(t.Context(), migrations); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Session(t.Context(), 9)
	if err != nil {
		t.Fatal(err)
	}
	if saved.BackendRef != "original" || !saved.Settings.Capabilities.DIND || !saved.Settings.Capabilities.HostNetwork || saved.Workspace != workspace || saved.Storage.Key != "LegacyRoot" ||
		saved.Storage.StateVolume != "pact-state-legacyroot" || !saved.Storage.Provisioned {
		t.Fatalf("upgrade changed session identity or storage: %+v", saved)
	}
	if err := store.BindBackendRef(t.Context(), saved.ExecutionID, "another", false); err != nil {
		t.Fatal(err)
	}
	_, err = store.CreateExecution(t.Context(), 9, saved.Settings)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := store.Session(t.Context(), 9)
	if err != nil || resumed.Storage != saved.Storage || resumed.Workspace != workspace {
		t.Fatalf("upgrade lost resume resources: %+v, %v", resumed, err)
	}
}

func TestUpgradeBackfillsFiredWakeupEvents(t *testing.T) {
	ctx := t.Context()
	store := storeBeforeMigration(t, "0028_", "0029_")
	queued, err := store.EnqueueChiefItems(ctx, []EnqueueInboxItem{{Target: "bob", Text: "ship it"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	task, ok, err := store.ClaimInbox(ctx, "bob")
	if err != nil || !ok || task.ID != queued.ChildIDs[0] {
		t.Fatalf("claim: %+v, %v, %v", task, ok, err)
	}
	run, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: "ready"}, Session{Backend: "pi"}, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StartExecution(ctx, run.ExecutionID); err != nil {
		t.Fatal(err)
	}
	if err := store.SetStaffReport(ctx, task.ID, "Picked the stable API."); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, run.ExecutionID, Succeeded, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	longDetail := strings.Repeat("é", maxStaffEndedDetailRunes+5)
	if _, err := store.db.ExecContext(ctx, `
		UPDATE inbox_items SET detail = ? WHERE id = ?;
		INSERT INTO inbox_items(id, target, source, text, status, wakeup_hop, created_at)
		VALUES (50, 'chief', 'wakeup', 'check in', 'completed', 1, 3),
		       (51, 'chief', 'wakeup', 'review result', 'queued', 1, 4);
		INSERT INTO chief_wakeups(id, kind, note, wake_at, watch_inbox_id, hop, status, fired_inbox_id, created_at, fired_at, cancelled_at)
		VALUES (7, 'time', 'check in', 2000, NULL, 1, 'fired', 50, 1, 2001, NULL),
		       (8, 'inbox_end', 'review result', NULL, ?, 1, 'fired', 51, 1, 9999999999999, NULL),
		       (9, 'time', 'later', 5000, NULL, 1, 'pending', NULL, 1, NULL, NULL),
		       (10, 'time', 'dropped', 6000, NULL, 1, 'cancelled', NULL, 1, NULL, 2);
	`, longDetail, task.ID, task.ID); err != nil {
		t.Fatal(err)
	}

	if err := store.migrate(ctx, migrations); err != nil {
		t.Fatal(err)
	}

	timer, err := store.InboxItem(ctx, 50)
	if err != nil || timer.Event == nil || timer.Event.Kind != EventKindTimerDue || timer.Event.OccurredAt != 2000 ||
		timer.Event.TriggerRef != "wakeup #7" || timer.Event.Payload != nil {
		t.Fatalf("backfilled timer = %+v, %v", timer.Event, err)
	}
	finished, err := store.InboxItem(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	watch, err := store.InboxItem(ctx, 51)
	if err != nil || watch.Event == nil || watch.Event.Kind != EventKindStaffEnded ||
		watch.Event.OccurredAt != finished.FinishedAt || watch.Event.TriggerRef != "wakeup #8" {
		t.Fatalf("backfilled watch = %+v, %v", watch.Event, err)
	}
	assertPayload(t, watch.Event.Payload, map[string]any{
		"inboxId": float64(task.ID), "target": "bob", "status": "completed", "sessionId": float64(run.ID),
		"detail": longDetail[:2*maxStaffEndedDetailRunes], "report": "Picked the stable API.",
	})

	wakeups, err := store.ChiefWakeups(ctx, WakeupFilter{})
	if err != nil || len(wakeups) != 4 || wakeups[0].ID != 9 || wakeups[0].Status != WakeupStatusPending {
		t.Fatalf("wakeups after upgrade = %+v, %v", wakeups, err)
	}
	for _, w := range wakeups[1:] {
		switch w.ID {
		case 7, 8:
			if w.Status != WakeupStatusFired || w.FiredInboxID != map[int64]int64{7: 50, 8: 51}[w.ID] {
				t.Fatalf("fired wakeup lost link: %+v", w)
			}
		case 10:
			if w.Status != WakeupStatusCancelled {
				t.Fatalf("cancelled wakeup changed: %+v", w)
			}
		}
	}
	fired, err := store.FireReadyWakeups(ctx, time.UnixMilli(5000))
	if err != nil || len(fired) != 1 || fired[0].ID != 9 {
		t.Fatalf("pending wakeup after upgrade = %+v, %v", fired, err)
	}

	// Upgraded and newly fired deliveries are events that keep their wakeup
	// context and wait behind a newer operator item.
	operator, err := store.AddManualSignal(ctx, "operator", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct{ item, wakeup int64 }{{operator, 0}, {51, 8}, {fired[0].FiredInboxID, 9}} {
		claimed, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
		if err != nil || !ok || claimed.ID != want.item {
			t.Fatalf("claim = (%+v, %v, %v), want item %d", claimed, ok, err, want.item)
		}
		w, linked, err := store.WakeupByFiredInboxID(ctx, claimed.ID)
		if err != nil || linked != (want.wakeup != 0) || w.ID != want.wakeup {
			t.Fatalf("wakeup for item %d = (%+v, %v, %v), want #%d", claimed.ID, w, linked, err, want.wakeup)
		}
		if want.wakeup != 0 && claimed.Source != InboxSourceEvent {
			t.Fatalf("wakeup item %d source = %q, want event", claimed.ID, claimed.Source)
		}
		if err := store.FinishInboxItem(ctx, claimed.ID, InboxStatusCompleted, "done"); err != nil {
			t.Fatal(err)
		}
	}
}
