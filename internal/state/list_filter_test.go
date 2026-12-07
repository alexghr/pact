package state

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestParseSince(t *testing.T) {
	loc := time.FixedZone("CET", 3600)
	now := time.Date(2026, 12, 6, 15, 30, 0, 0, loc)

	tests := []struct {
		name  string
		input string
		want  time.Time
	}{
		{name: "today", input: "today", want: time.Date(2026, 12, 6, 0, 0, 0, 0, loc)},
		{name: "today case-insensitive", input: " Today ", want: time.Date(2026, 12, 6, 0, 0, 0, 0, loc)},
		{name: "yesterday", input: "yesterday", want: time.Date(2026, 12, 5, 0, 0, 0, 0, loc)},
		{name: "go duration", input: "2h30m", want: time.Date(2026, 12, 6, 13, 0, 0, 0, loc)},
		{name: "days", input: "7d", want: now.Add(-7 * 24 * time.Hour)},
		{name: "weeks", input: "2w", want: now.Add(-14 * 24 * time.Hour)},
		{name: "days and hours", input: "1d12h", want: now.Add(-36 * time.Hour)},
		{name: "local date", input: "2026-12-01", want: time.Date(2026, 12, 1, 0, 0, 0, 0, loc)},
		{name: "local datetime space", input: "2026-12-06 08:15:30", want: time.Date(2026, 12, 6, 8, 15, 30, 0, loc)},
		{name: "local datetime T short", input: "2026-12-06T08:15", want: time.Date(2026, 12, 6, 8, 15, 0, 0, loc)},
		{name: "rfc3339 utc", input: "2026-12-06T10:00:00Z", want: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)},
		{name: "rfc3339 offset", input: "2026-12-06T12:00:00+02:00", want: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)},
		{name: "rfc3339 nano", input: "2026-12-06T10:00:00.25Z", want: time.Date(2026, 12, 6, 10, 0, 0, 250_000_000, time.UTC)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseSince(tc.input, now)
			if err != nil {
				t.Fatalf("ParseSince(%q): %v", tc.input, err)
			}
			if !got.Equal(tc.want) {
				t.Fatalf("ParseSince(%q) = %s, want %s", tc.input, got, tc.want)
			}
		})
	}

	invalid := []string{
		"",
		"   ",
		"0s",
		"0d",
		"-2h",
		"-1d",
		"1d-2h",
		"1d+2h",
		"999999999999999d",
		"not-a-time",
		"tomorrow",
	}
	for _, input := range invalid {
		if got, err := ParseSince(input, now); err == nil {
			t.Errorf("ParseSince(%q) succeeded with %s, want error", input, got)
		}
	}
}

func TestSessionListFilters(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := t.Context()
	store := openStore(t)

	loc := time.FixedZone("UTC+2", 2*3600)
	now := time.Date(2026, 12, 6, 14, 0, 0, 0, loc)
	wsA := t.TempDir()
	wsB := t.TempDir()

	insertSession := func(workspace string, status ExecutionStatus, ts time.Time) int64 {
		t.Helper()
		sess := createSession(t, store, workspace)
		ms := ts.UnixMilli()
		if _, err := store.db.ExecContext(ctx, `UPDATE sessions SET created_at = ? WHERE id = ?`, ms, sess.ID); err != nil {
			t.Fatal(err)
		}
		var startedAt, finishedAt any
		switch status {
		case Starting:
		case Running, StopUnconfirmed:
			startedAt = ms
		default:
			startedAt = ms
			finishedAt = ms
		}
		if _, err := store.db.ExecContext(ctx, `
			UPDATE executions SET status = ?, created_at = ?, started_at = ?, finished_at = ?
			WHERE id = ?
		`, string(status), ms, startedAt, finishedAt, sess.ExecutionID); err != nil {
			t.Fatal(err)
		}
		return sess.ID
	}

	// Active sessions (various ages)
	idStarting := insertSession(wsA, Starting, now.Add(-30*time.Minute))
	idRunning := insertSession(wsA, Running, now.Add(-48*time.Hour))
	idUnconfirmed := insertSession(wsB, StopUnconfirmed, now.Add(-72*time.Hour))

	// Finished sessions (today vs older)
	idSucceededToday := insertSession(wsA, Succeeded, time.Date(2026, 12, 6, 0, 0, 0, 0, loc)) // exact midnight boundary
	idFailedJustBeforeToday := insertSession(wsA, Failed, time.Date(2026, 12, 6, 0, 0, 0, 0, loc).Add(-time.Millisecond))
	idInterruptedRecent := insertSession(wsB, Interrupted, now.Add(-90*time.Minute))
	idStartupFailedOld := insertSession(wsB, StartupFailed, now.Add(-10*24*time.Hour))

	// Re-run session: older execution failed 5 days ago, latest execution succeeded 10 minutes ago.
	idResumed := insertSession(wsA, Failed, now.Add(-5*24*time.Hour))
	resumedMs := now.Add(-10 * time.Minute).UnixMilli()
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO executions(session_id, settings, status, created_at, started_at, finished_at, docker_engine)
		VALUES (?, '{}', 'succeeded', ?, ?, ?, '')
	`, idResumed, resumedMs, resumedMs, resumedMs); err != nil {
		t.Fatal(err)
	}

	queryIDs := func(workspace string, statuses []string, since string, all bool) []int64 {
		t.Helper()
		filter, err := BuildSessionFilter(workspace, statuses, since, all, now)
		if err != nil {
			t.Fatalf("BuildSessionFilter: %v", err)
		}
		sessions, err := store.Sessions(ctx, filter)
		if err != nil {
			t.Fatalf("store.Sessions: %v", err)
		}
		ids := make([]int64, 0, len(sessions))
		for _, s := range sessions {
			ids = append(ids, s.ID)
		}
		return ids
	}

	// Default shows only active sessions (starting, running, stopUnconfirmed), newest first.
	wantDefault := []int64{idStarting, idRunning, idUnconfirmed}
	if got := queryIDs("", nil, "", false); !slices.Equal(got, wantDefault) {
		t.Errorf("default sessions = %v, want %v", got, wantDefault)
	}

	// -a / --all returns every session.
	wantAll := []int64{idResumed, idStarting, idInterruptedRecent, idSucceededToday, idFailedJustBeforeToday, idRunning, idUnconfirmed, idStartupFailedOld}
	if got := queryIDs("", nil, "", true); !slices.Equal(got, wantAll) {
		t.Errorf("all sessions = %v, want %v", got, wantAll)
	}

	// Explicit --status overrides active-only default, supports comma-separated, repeated, case-insensitive, and deduplicates.
	wantStatus := []int64{idInterruptedRecent, idFailedJustBeforeToday, idStartupFailedOld}
	if got := queryIDs("", []string{"interrupted,failed", "startupfailed", "FAILED"}, "", false); !slices.Equal(got, wantStatus) {
		t.Errorf("status filter = %v, want %v", got, wantStatus)
	}

	// --since today disables active-only default, includes exact midnight boundary, excludes 1ms before midnight, and uses latest execution updated_at.
	wantToday := []int64{idResumed, idStarting, idInterruptedRecent, idSucceededToday}
	if got := queryIDs("", nil, "today", false); !slices.Equal(got, wantToday) {
		t.Errorf("since today = %v, want %v", got, wantToday)
	}

	// Combined --since + --status + --workspace applies all predicates.
	wantCombined := []int64{idResumed, idSucceededToday}
	if got := queryIDs(wsA, []string{"succeeded"}, "today", false); !slices.Equal(got, wantCombined) {
		t.Errorf("combined filter = %v, want %v", got, wantCombined)
	}

	// Empty filtered result encodes as JSON [] rather than null.
	emptyFilter, err := BuildSessionFilter(filepath.Join(t.TempDir(), "missing"), nil, "", true, now)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := store.Sessions(ctx, emptyFilter)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(empty)
	if err != nil || string(encoded) != "[]" {
		t.Errorf("empty JSON = (%q, %v), want []", encoded, err)
	}

	// Invalid status and since values are rejected.
	for _, bad := range [][]string{{""}, {"running,"}, {"bogus"}} {
		if _, err := BuildSessionFilter("", bad, "", false, now); err == nil {
			t.Errorf("BuildSessionFilter(%v) succeeded, want error", bad)
		}
	}
	if _, err := BuildSessionFilter("", nil, "bad-time", false, now); err == nil {
		t.Error("BuildSessionFilter with bad since succeeded, want error")
	}
}

func TestInboxListFilters(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := t.Context()
	store := openStore(t)

	loc := time.FixedZone("UTC-5", -5*3600)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, loc)

	insertItem := func(target string, status InboxStatus, ts time.Time) int64 {
		t.Helper()
		id, err := store.EnqueueInbox(ctx, EnqueueInboxItem{
			Target: target,
			Source: InboxSourceManual,
			Text:   target + " " + string(status),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE inbox_items SET status = ?, created_at = ? WHERE id = ?`, status, ts.UnixMilli(), id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	insertChild := func(parentID int64, target string, status InboxStatus, ts time.Time) int64 {
		t.Helper()
		id, err := store.EnqueueInbox(ctx, EnqueueInboxItem{
			ParentID: parentID,
			Target:   target,
			Source:   InboxSourceChief,
			Text:     target + " child " + string(status),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE inbox_items SET status = ?, created_at = ? WHERE id = ?`, status, ts.UnixMilli(), id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	midnight := time.Date(2026, 12, 6, 0, 0, 0, 0, loc)
	idQueuedOld := insertItem(InboxTargetHuman, InboxStatusQueued, now.Add(-3*24*time.Hour))
	idRunningRecent := insertItem("bob", InboxStatusRunning, now.Add(-30*time.Minute))
	idCompletedMidnight := insertItem(InboxTargetChief, InboxStatusCompleted, midnight)
	idDismissedBeforeMidnight := insertItem(InboxTargetChief, InboxStatusDismissed, midnight.Add(-time.Millisecond))
	idFailedRecent := insertItem("bob", InboxStatusFailed, now.Add(-2*time.Hour))
	idFailedRecentTie := insertItem("bob", InboxStatusFailed, now.Add(-2*time.Hour))
	idInterruptedOld := insertItem(InboxTargetWorker, InboxStatusInterrupted, now.Add(-48*time.Hour))
	idChildCompleted := insertChild(idCompletedMidnight, "bob", InboxStatusCompleted, now.Add(-45*time.Minute))
	idChildQueued := insertChild(idCompletedMidnight, "lexy", InboxStatusQueued, now.Add(-40*time.Minute))

	queryIDs := func(target string, parentID int64, statuses []string, since string, all bool) []int64 {
		t.Helper()
		filter, err := BuildInboxFilter(target, parentID, statuses, since, all, now)
		if err != nil {
			t.Fatalf("BuildInboxFilter: %v", err)
		}
		items, err := store.InboxItems(ctx, filter)
		if err != nil {
			t.Fatalf("store.InboxItems: %v", err)
		}
		ids := make([]int64, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.ID)
		}
		return ids
	}

	// Default shows only active items (queued, running), newest first.
	wantDefault := []int64{idRunningRecent, idChildQueued, idQueuedOld}
	if got := queryIDs("", 0, nil, "", false); !slices.Equal(got, wantDefault) {
		t.Errorf("default inbox = %v, want %v", got, wantDefault)
	}

	// Target filter with default active statuses still shows queued human items regardless of age.
	if got := queryIDs(InboxTargetHuman, 0, nil, "", false); !slices.Equal(got, []int64{idQueuedOld}) {
		t.Errorf("default human inbox = %v, want [%d]", got, idQueuedOld)
	}

	// -a / --all returns every item, newest first with id DESC tie-breaking.
	wantAll := []int64{idRunningRecent, idChildQueued, idChildCompleted, idFailedRecentTie, idFailedRecent, idCompletedMidnight, idDismissedBeforeMidnight, idInterruptedOld, idQueuedOld}
	if got := queryIDs("", 0, nil, "", true); !slices.Equal(got, wantAll) {
		t.Errorf("all inbox = %v, want %v", got, wantAll)
	}

	// --parent disables active-only default to show all children of that parent, and combines with --status.
	if got := queryIDs("", idCompletedMidnight, nil, "", false); !slices.Equal(got, []int64{idChildQueued, idChildCompleted}) {
		t.Errorf("parent filter = %v, want [%d %d]", got, idChildQueued, idChildCompleted)
	}
	if got := queryIDs("", idCompletedMidnight, []string{"completed"}, "", false); !slices.Equal(got, []int64{idChildCompleted}) {
		t.Errorf("parent + status filter = %v, want [%d]", got, idChildCompleted)
	}

	// Limit bounds result count newest-first.
	limited, err := store.InboxItems(ctx, InboxFilter{Limit: 2})
	if err != nil || len(limited) != 2 || limited[0].ID != idRunningRecent || limited[1].ID != idChildQueued {
		t.Errorf("limited inbox = (%+v, %v), want [%d %d]", limited, err, idRunningRecent, idChildQueued)
	}

	// --status overrides default active filter and supports comma-separated + repeated values.
	wantStatus := []int64{idFailedRecentTie, idFailedRecent, idInterruptedOld}
	if got := queryIDs("", 0, []string{"failed,INTERRUPTED", "failed"}, "", false); !slices.Equal(got, wantStatus) {
		t.Errorf("status filter = %v, want %v", got, wantStatus)
	}

	// --since today disables active-only default and checks exact midnight boundary.
	wantToday := []int64{idRunningRecent, idChildQueued, idChildCompleted, idFailedRecentTie, idFailedRecent, idCompletedMidnight}
	if got := queryIDs("", 0, nil, "today", false); !slices.Equal(got, wantToday) {
		t.Errorf("since today = %v, want %v", got, wantToday)
	}

	// Combined --target + --status + --since.
	if got := queryIDs("bob", 0, []string{"failed"}, "3h", false); !slices.Equal(got, []int64{idFailedRecentTie, idFailedRecent}) {
		t.Errorf("combined filter = %v, want [%d %d]", got, idFailedRecentTie, idFailedRecent)
	}

	// Empty result encodes as JSON [].
	emptyFilter, err := BuildInboxFilter("bob", 0, []string{"dismissed"}, "", false, now)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := store.InboxItems(ctx, emptyFilter)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(empty)
	if err != nil || string(encoded) != "[]" {
		t.Errorf("empty JSON = (%q, %v), want []", encoded, err)
	}

	// Invalid target, parent ID, status, and since are rejected.
	if _, err := BuildInboxFilter("bad target!", 0, nil, "", false, now); err == nil {
		t.Error("BuildInboxFilter with bad target succeeded, want error")
	}
	if _, err := BuildInboxFilter("", -1, nil, "", false, now); err == nil {
		t.Error("BuildInboxFilter with negative parentID succeeded, want error")
	}
	for _, bad := range [][]string{{""}, {"queued,"}, {"succeeded"}} {
		if _, err := BuildInboxFilter("", 0, bad, "", false, now); err == nil {
			t.Errorf("BuildInboxFilter(%v) succeeded, want error", bad)
		}
	}
	if _, err := BuildInboxFilter("", 0, nil, "0m", false, now); err == nil {
		t.Error("BuildInboxFilter with zero duration succeeded, want error")
	}
}
