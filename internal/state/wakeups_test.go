package state

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/config"
)

func TestWakeupValidation(t *testing.T) {
	for _, valid := range []struct {
		raw  string
		want time.Duration
	}{
		{"5m", 5 * time.Minute},
		{" 30m ", 30 * time.Minute},
		{"2h", 2 * time.Hour},
		{"1d12h", 36 * time.Hour},
		{"7d", 7 * 24 * time.Hour},
	} {
		got, err := ParseWakeupDelay(valid.raw)
		if err != nil || got != valid.want {
			t.Fatalf("ParseWakeupDelay(%q) = (%v, %v), want (%v, nil)", valid.raw, got, err, valid.want)
		}
	}

	for _, invalid := range []string{"", "4m59s", "0s", "-5m", "7d1s", "8d", "tomorrow"} {
		if got, err := ParseWakeupDelay(invalid); err == nil {
			t.Fatalf("ParseWakeupDelay(%q) = %v, want error", invalid, got)
		}
	}

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for _, validAt := range []struct {
		raw  string
		want time.Time
	}{
		{"2026-12-08T12:05:00Z", now.Add(5 * time.Minute)},
		{" 2026-12-08T14:00:00+01:00 ", now.Add(time.Hour)},
		{"2026-12-15T12:00:00Z", now.Add(7 * 24 * time.Hour)},
	} {
		got, err := ParseWakeupTime(validAt.raw, now)
		if err != nil || !got.Equal(validAt.want) {
			t.Fatalf("ParseWakeupTime(%q) = (%v, %v), want (%v, nil)", validAt.raw, got, err, validAt.want)
		}
	}
	for _, invalidAt := range []string{"", "not-a-time", "2026-12-08T11:59:00Z", "2026-12-08T12:00:00Z", "2026-12-08T12:04:59Z", "2026-12-15T12:00:01Z"} {
		if got, err := ParseWakeupTime(invalidAt, now); err == nil {
			t.Fatalf("ParseWakeupTime(%q) = %v, want error", invalidAt, got)
		}
	}
	if _, err := ParseWakeupSchedule("10m", "2026-12-08T12:10:00Z", "note", now); err == nil {
		t.Fatal("expected error when both delay and at are provided")
	}
	if _, err := ParseWakeupSchedule("", "", "note", now); err == nil {
		t.Fatal("expected error when neither delay nor at is provided")
	}
	if got, err := ParseWakeupSchedule("15m", "", "check CI", now); err != nil || got.Delay != 15*time.Minute || !got.WakeAt.IsZero() || got.Note != "check CI" {
		t.Fatalf("ParseWakeupSchedule(delay) = (%+v, %v)", got, err)
	}
	if got, err := ParseWakeupSchedule("", "2026-12-08T12:15:00Z", "check CI", now); err != nil || got.Delay != 0 || !got.WakeAt.Equal(now.Add(15*time.Minute)) || got.Note != "check CI" {
		t.Fatalf("ParseWakeupSchedule(at) = (%+v, %v)", got, err)
	}

	okNote := strings.Repeat("é", MaxWakeupNoteRunes)
	got, err := ValidateWakeupNote("  " + okNote + "\n")
	if err != nil || got != okNote {
		t.Fatalf("ValidateWakeupNote(140 runes) = (%q, %v), want (%q, nil)", got, err, okNote)
	}
	if _, err := ValidateWakeupNote(strings.Repeat("é", MaxWakeupNoteRunes+1)); err == nil {
		t.Fatal("expected error for 141-rune note")
	}
	if _, err := ValidateWakeupNote("   "); err == nil {
		t.Fatal("expected error for blank note")
	}
	if _, err := ValidateWakeupNote(string([]byte{0xff, 0xfe})); err == nil {
		t.Fatal("expected error for invalid UTF-8 note")
	}
}

func TestWakeupHopLimit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := openStore(t)
	ctx := t.Context()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	if _, err := store.AddManualSignal(ctx, "start work", ""); err != nil {
		t.Fatal(err)
	}

	// Chain hop 0 -> 1 -> 2 -> 3, mixing timers with a staff watch.
	var current InboxItem
	for wantHop := 1; wantHop <= MaxWakeupHops; wantHop++ {
		var ok bool
		var err error
		current, ok, err = store.ClaimInbox(ctx, InboxTargetChief)
		if err != nil || !ok {
			t.Fatalf("hop %d ClaimInbox = (%+v, %v, %v)", wantHop, current, ok, err)
		}
		decision := ChiefDecision{
			InboxID: current.ID,
			Status:  InboxStatusCompleted,
			Detail:  "scheduled follow-up",
			ScheduleWakeup: &WakeupSchedule{
				WakeAt: now.Add(5 * time.Minute),
				Note:   "check progress",
			},
			Now: now,
		}
		watch := wantHop == 2
		if watch {
			decision.Children = []EnqueueInboxItem{{Target: "bob", Text: "check release"}}
			decision.ScheduleWakeup = &WakeupSchedule{WatchChild: 1, Note: "review release"}
		}
		res, err := store.CommitChiefDecision(ctx, decision)
		if err != nil || res.ScheduledWakeup == nil {
			t.Fatalf("hop %d CommitChiefDecision = (%+v, %v)", wantHop, res, err)
		}
		if res.ScheduledWakeup.Hop != wantHop {
			t.Fatalf("wakeup hop = %d, want %d", res.ScheduledWakeup.Hop, wantHop)
		}
		if watch {
			task, ok, err := store.ClaimInbox(ctx, "bob")
			if err != nil || !ok {
				t.Fatalf("claim watched task: %v, %v", ok, err)
			}
			if err := store.FinishInboxItem(ctx, task.ID, InboxStatusCompleted, "released"); err != nil {
				t.Fatal(err)
			}
		} else {
			now = now.Add(5 * time.Minute)
		}
		fired, err := store.FireReadyWakeups(ctx, now)
		if err != nil || len(fired) != 1 {
			t.Fatalf("hop %d FireReadyWakeups = (%+v, %v), want 1 fired", wantHop, fired, err)
		}
		item, err := store.InboxItem(ctx, fired[0].FiredInboxID)
		if err != nil {
			t.Fatal(err)
		}
		wantKind := EventKindTimerDue
		if watch {
			wantKind = EventKindStaffEnded
		}
		if item.Source != InboxSourceEvent || item.WakeupHop != wantHop || item.ParentID != current.ID || item.Event == nil || item.Event.Kind != wantKind {
			t.Fatalf("fired item = %+v, want source=event hop=%d parent=%d kind=%s", item, wantHop, current.ID, wantKind)
		}
	}

	// Hop 3 cannot schedule a 4th hop; failed commit leaves the item running.
	hop3, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
	if err != nil || !ok || hop3.WakeupHop != MaxWakeupHops {
		t.Fatalf("claim hop 3 = (%+v, %v, %v)", hop3, ok, err)
	}
	if _, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID: hop3.ID,
		Status:  InboxStatusCompleted,
		Detail:  "hop 4",
		ScheduleWakeup: &WakeupSchedule{
			WakeAt: now.Add(5 * time.Minute),
			Note:   "hop 4",
		},
		Now: now,
	}); err == nil {
		t.Fatal("expected hop 3 wakeup scheduling to be rejected")
	}
	if _, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID: hop3.ID, Status: InboxStatusCompleted, Now: now,
		Children:       []EnqueueInboxItem{{Target: "bob", Text: "check release"}},
		ScheduleWakeup: &WakeupSchedule{WatchChild: 1, Note: "watch hop 4"},
	}); err == nil {
		t.Fatal("staff watch bypassed hop limit")
	}
	if _, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID: hop3.ID, Status: InboxStatusCompleted, Now: now,
		ScheduleWakeup: &WakeupSchedule{Note: "watch hop 4", Event: &EventWatch{
			Source: "forge", Kind: "pull.merged", Match: map[string]any{"number": 42.0}, ExpiresIn: time.Hour,
		}},
	}); err == nil {
		t.Fatal("event watch bypassed hop limit")
	}
	if children, err := store.InboxChildren(ctx, hop3.ID); err != nil || len(children) != 0 {
		t.Fatalf("rejected watch dispatched children: %+v, %v", children, err)
	}
	stillRunning, err := store.InboxItem(ctx, hop3.ID)
	if err != nil || stillRunning.Status != InboxStatusRunning {
		t.Fatalf("hop 3 item after rejected commit = (%+v, %v), want running", stillRunning, err)
	}
}

func TestInteractiveWatchWaitsForConfirmedStop(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := openStore(t)
	ctx := t.Context()
	res, err := store.EnqueueChiefItems(ctx, []EnqueueInboxItem{
		{Target: "amy", Text: "unwatched"},
		{Target: "bob", Text: "watched"},
	}, &WakeupSchedule{WatchChild: 2, Note: "review result"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DismissInboxItem(ctx, res.ChildIDs[0]); err != nil {
		t.Fatal(err)
	}
	task, ok, err := store.ClaimInbox(ctx, "bob")
	if err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}
	run, err := store.CreateSession(ctx, Workspace{Path: t.TempDir(), Status: "ready"}, Session{Backend: "pi"}, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecoverExecution(ctx, run.ExecutionID, false, "possibly running"); err != nil {
		t.Fatal(err)
	}
	if ready, err := store.HasReadyWakeup(ctx, time.Now()); err != nil || ready {
		t.Fatalf("ready before confirmed stop: %v, %v", ready, err)
	}
	if err := store.RecoverExecution(ctx, run.ExecutionID, true, "stopped"); err != nil {
		t.Fatal(err)
	}
	fired, err := store.FireReadyWakeups(ctx, time.Now())
	if err != nil || len(fired) != 1 || fired[0].WatchInboxID != task.ID || fired[0].Hop != 1 || fired[0].SourceInboxID != 0 {
		t.Fatalf("recovered watch: %+v, %v", fired, err)
	}
	if again, err := store.FireReadyWakeups(ctx, time.Now()); err != nil || len(again) != 0 {
		t.Fatalf("repeated fire: %+v, %v", again, err)
	}
}

func TestEventWatchesFireOnceAndExpire(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := openStore(t)
	ctx := t.Context()

	triggers := map[string]config.Trigger{"pactMerges": {Source: "forge", Kind: "pull.merged", Match: map[string]any{"repository": "ag/pact"}}}
	watch := func(repository string, number int64, expiresIn time.Duration, now time.Time) (ChiefWakeup, error) {
		return store.ScheduleChiefWakeup(ctx, WakeupSchedule{Note: fmt.Sprintf("%s#%v merged", repository, number), Event: &EventWatch{
			Source: "forge", Kind: "pull.merged", Match: map[string]any{"repository": repository, "number": number}, ExpiresIn: expiresIn,
		}}, now)
	}
	var keys int
	publishMerge := func(repository string, number int64) int64 {
		t.Helper()
		keys++
		id, err := store.PublishEvent(ctx, InboxEvent{
			Kind: "pull.merged", Source: "forge", Key: fmt.Sprint("merge-", keys), OccurredAt: time.Now().UnixMilli(),
			Payload: json.RawMessage(fmt.Sprintf(`{"repository":%q,"number":%d}`, repository, number)),
		}, triggers)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Two watches, from different turns and hops, and a trigger matching one
	// event yield one item that keeps every note and fires both watches. It
	// continues the older watch's chain at the higher hop.
	now := time.Now()
	older, err := store.AddManualSignal(ctx, "older turn", "")
	if err != nil {
		t.Fatal(err)
	}
	newer, err := store.AddManualSignal(ctx, "newer turn", "")
	if err != nil {
		t.Fatal(err)
	}
	first, err := watch("ag/pact", 42, time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	second, err := watch("ag/pact", 42, time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		UPDATE chief_wakeups SET source_inbox_id = CASE id WHEN ? THEN ? ELSE ? END, hop = CASE id WHEN ? THEN 1 ELSE 3 END
		WHERE id IN (?, ?)
	`, first.ID, older, newer, first.ID, first.ID, second.ID); err != nil {
		t.Fatal(err)
	}
	id := publishMerge("ag/pact", 42)
	item, err := store.InboxItem(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	wantText := fmt.Sprintf("Watch #%d: ag/pact#42 merged\nWatch #%d: ag/pact#42 merged\nTrigger pactMerges", first.ID, second.ID)
	if item.Source != InboxSourceEvent || item.ParentID != older || item.WakeupHop != 3 || item.Text != wantText ||
		item.Event.TriggerRef != fmt.Sprintf("wakeup #%d (+2 more)", first.ID) {
		t.Fatalf("watched event item = %+v (event %+v)", item, item.Event)
	}
	fired, err := store.ChiefWakeups(ctx, WakeupFilter{Status: WakeupStatusFired})
	if err != nil || len(fired) != 2 || fired[0].FiredInboxID != id || fired[1].FiredInboxID != id {
		t.Fatalf("fired watches = (%+v, %v), want both on item %d", fired, err, id)
	}
	// Triage reports the final-hop watch, so Chief cannot chain past the limit.
	if w, ok, err := store.WakeupByFiredInboxID(ctx, id); err != nil || !ok || w.ID != second.ID || w.Hop != 3 || w.WatchMatch["number"] != int64(42) {
		t.Fatalf("WakeupByFiredInboxID = (%+v, %v, %v)", w, ok, err)
	}

	// Integer IDs compare exactly, beyond float64 precision.
	big, err := watch("ag/big", 9007199254740992, time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if id := publishMerge("ag/big", 9007199254740993); id != 0 {
		t.Fatalf("adjacent ID fired watch #%d as item %d", big.ID, id)
	}
	if id := publishMerge("ag/big", 9007199254740992); id == 0 {
		t.Fatal("exact ID did not fire the watch")
	}
	// Tool input arrives as float64, so integers it cannot represent exactly
	// are rejected rather than rounded.
	if _, err := ParseEventWatch("forge", "pull.merged", map[string]any{"number": 9007199254740992.0}, "1h", "big"); err == nil {
		t.Fatal("ParseEventWatch accepted an inexact integer")
	}
	if sched, err := ParseEventWatch("forge", "pull.merged", map[string]any{"number": 42.0}, "1h", "small"); err != nil || sched.Event.Match["number"] != int64(42) {
		t.Fatalf("ParseEventWatch(42) = (%+v, %v)", sched.Event, err)
	}

	// Neither history nor observations dated at or beyond expiry consume
	// a pending watch. A subsequent in-window event still fires it.
	window, err := watch("ag/docs", 6, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []int64{window.CreatedAt - 1, window.ExpiresAt, window.ExpiresAt + 1} {
		id, err := store.PublishEvent(ctx, InboxEvent{
			Kind: "pull.merged", Source: "forge", Key: fmt.Sprint("outside-", at), OccurredAt: at,
			Payload: json.RawMessage(`{"repository":"ag/docs","number":6}`),
		}, triggers)
		if err != nil || id != 0 {
			t.Fatalf("out-of-window event at %d = (%d, %v), want ignored", at, id, err)
		}
	}
	if id := publishMerge("ag/docs", 6); id == 0 {
		t.Fatal("in-window merge did not fire watch")
	}

	// A cancelled watch never fires.
	cancelled, err := watch("ag/docs", 7, time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CancelChiefWakeup(ctx, cancelled.ID); err != nil {
		t.Fatal(err)
	}
	if id := publishMerge("ag/docs", 7); id != 0 {
		t.Fatalf("cancelled watch fired item %d", id)
	}

	// Expired watches never fire and stop counting toward the pending limit.
	hourAgo := now.Add(-time.Hour)
	for range DefaultMaxPendingWakeups {
		if _, err := watch("ag/docs", 8, 5*time.Minute, hourAgo); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := watch("ag/docs", 9, 5*time.Minute, hourAgo); err == nil {
		t.Fatal("pending limit ignored")
	}
	if ready, err := store.HasReadyWakeup(ctx, now); err != nil || !ready {
		t.Fatalf("expired watches not ready for expiry: %v, %v", ready, err)
	}
	if fired, err := store.FireReadyWakeups(ctx, now); err != nil || len(fired) != 0 {
		t.Fatalf("expiry fired wakeups: %+v, %v", fired, err)
	}
	if expired, err := store.ChiefWakeups(ctx, WakeupFilter{Status: WakeupStatusExpired}); err != nil || len(expired) != DefaultMaxPendingWakeups {
		t.Fatalf("expired watches = (%d, %v), want %d", len(expired), err, DefaultMaxPendingWakeups)
	}
	if id := publishMerge("ag/docs", 8); id != 0 {
		t.Fatalf("expired watch fired item %d", id)
	}
	if _, err := watch("ag/docs", 9, time.Hour, now); err != nil {
		t.Fatalf("watch after expiry: %v", err)
	}
}

func TestWakeupFiringPriorityCancelAndCap(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := openStore(t)
	ctx := t.Context()

	// Direct EnqueueInbox callers cannot spoof a wakeup's event source.
	if _, err := store.EnqueueInbox(ctx, EnqueueInboxItem{
		Target: InboxTargetChief,
		Source: InboxSourceEvent,
		Text:   "spoofed wakeup",
	}); err == nil {
		t.Fatal("expected EnqueueInbox with source=event to be rejected")
	}

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	scheduleViaDecision := func(wakeAt time.Time, note string, cancelIDs ...int64) ChiefDecisionResult {
		t.Helper()
		if _, err := store.AddManualSignal(ctx, "turn: "+note, ""); err != nil {
			t.Fatal(err)
		}
		claimed, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
		if err != nil || !ok {
			t.Fatalf("ClaimInbox = (%+v, %v, %v)", claimed, ok, err)
		}
		var sched *WakeupSchedule
		if !wakeAt.IsZero() {
			sched = &WakeupSchedule{WakeAt: wakeAt, Note: note}
		}
		res, err := store.CommitChiefDecision(ctx, ChiefDecision{
			InboxID:         claimed.ID,
			Status:          InboxStatusCompleted,
			Detail:          "done",
			ScheduleWakeup:  sched,
			CancelWakeupIDs: cancelIDs,
			Now:             now,
		})
		if err != nil {
			t.Fatalf("CommitChiefDecision(%s): %v", note, err)
		}
		return res
	}

	w1 := scheduleViaDecision(now.Add(5*time.Minute), "first followup").ScheduledWakeup
	w2 := scheduleViaDecision(now.Add(10*time.Minute), "cancelled followup").ScheduledWakeup

	// Cancelling a missing wakeup rolls back the entire decision (item remains running).
	if _, err := store.AddManualSignal(ctx, "bad cancel", ""); err != nil {
		t.Fatal(err)
	}
	badTurn, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
	if err != nil || !ok {
		t.Fatalf("ClaimInbox = (%+v, %v, %v)", badTurn, ok, err)
	}
	if _, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID:         badTurn.ID,
		Status:          InboxStatusCompleted,
		Detail:          "cancel missing",
		CancelWakeupIDs: []int64{99999},
		Now:             now,
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("CommitChiefDecision(missing cancel) = %v, want sql.ErrNoRows", err)
	}
	// Rejects an absolute wakeup whose wakeAt is shorter than 5m at commit time.
	if _, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID: badTurn.ID,
		Status:  InboxStatusCompleted,
		Detail:  "too soon at commit",
		ScheduleWakeup: &WakeupSchedule{
			WakeAt: now.Add(4 * time.Minute),
			Note:   "too soon",
		},
		Now: now,
	}); err == nil {
		t.Fatal("expected CommitChiefDecision to reject wakeAt < 5m from commit Now")
	}
	// Cancel w2 cleanly in the same turn.
	if _, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID:         badTurn.ID,
		Status:          InboxStatusCompleted,
		Detail:          "cancelled w2",
		CancelWakeupIDs: []int64{w2.ID},
		Now:             now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("CommitChiefDecision(cancel w2): %v", err)
	}

	// Not due yet.
	if fired, err := store.FireReadyWakeups(ctx, now.Add(4*time.Minute)); err != nil || len(fired) != 0 {
		t.Fatalf("early FireReadyWakeups = (%+v, %v), want none", fired, err)
	}

	// Due wakeup fires once; cancelled w2 never fires.
	fired, err := store.FireReadyWakeups(ctx, now.Add(15*time.Minute))
	if err != nil || len(fired) != 1 || fired[0].ID != w1.ID {
		t.Fatalf("FireReadyWakeups = (%+v, %v), want only wakeup #%d", fired, err, w1.ID)
	}
	if again, err := store.FireReadyWakeups(ctx, now.Add(20*time.Minute)); err != nil || len(again) != 0 {
		t.Fatalf("repeat FireReadyWakeups = (%+v, %v), want none", again, err)
	}

	// Manual chief signal queued after a fired wakeup is claimed first.
	manualID, err := store.AddManualSignal(ctx, "urgent operator instruction", "")
	if err != nil {
		t.Fatal(err)
	}
	first, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
	if err != nil || !ok || first.ID != manualID {
		t.Fatalf("first ClaimInbox = (%+v, %v, %v), want manual #%d before wakeup #%d", first, ok, err, manualID, fired[0].FiredInboxID)
	}
	if err := store.FinishInboxItem(ctx, manualID, InboxStatusCompleted, "handled"); err != nil {
		t.Fatal(err)
	}
	second, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
	if err != nil || !ok || second.ID != fired[0].FiredInboxID {
		t.Fatalf("second ClaimInbox = (%+v, %v, %v), want wakeup #%d", second, ok, err, fired[0].FiredInboxID)
	}
	if err := store.FinishInboxItem(ctx, second.ID, InboxStatusCompleted, "handled wakeup"); err != nil {
		t.Fatal(err)
	}

	// Pending wakeup cap: 10 pending allowed, 11th rejected, cancel+schedule in same decision succeeds.
	var firstCapID int64
	for i := range DefaultMaxPendingWakeups {
		res := scheduleViaDecision(now.Add(time.Hour), "cap check")
		if i == 0 {
			firstCapID = res.ScheduledWakeup.ID
		}
	}
	if _, err := store.AddManualSignal(ctx, "over cap", ""); err != nil {
		t.Fatal(err)
	}
	overCapTurn, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
	if err != nil || !ok {
		t.Fatalf("ClaimInbox = (%+v, %v, %v)", overCapTurn, ok, err)
	}
	if _, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID: overCapTurn.ID,
		Status:  InboxStatusCompleted,
		Detail:  "over cap",
		ScheduleWakeup: &WakeupSchedule{
			WakeAt: now.Add(time.Hour),
			Note:   "over cap",
		},
		Now: now,
	}); err == nil {
		t.Fatal("expected error exceeding pending wakeup cap")
	}
	if _, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID:         overCapTurn.ID,
		Status:          InboxStatusCompleted,
		Detail:          "replace wakeup at cap",
		CancelWakeupIDs: []int64{firstCapID},
		ScheduleWakeup: &WakeupSchedule{
			WakeAt: now.Add(2 * time.Hour),
			Note:   "replacement",
		},
		Now: now,
	}); err != nil {
		t.Fatalf("cancel+schedule at cap failed: %v", err)
	}
}

func TestChiefWakeupsOrderingAndLimit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := openStore(t)
	ctx := t.Context()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	schedule := func(wakeAt time.Time, note string) ChiefWakeup {
		t.Helper()
		if _, err := store.AddManualSignal(ctx, note, ""); err != nil {
			t.Fatal(err)
		}
		claimed, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
		if err != nil || !ok {
			t.Fatalf("ClaimInbox = (%+v, %v, %v)", claimed, ok, err)
		}
		res, err := store.CommitChiefDecision(ctx, ChiefDecision{
			InboxID:        claimed.ID,
			Status:         InboxStatusCompleted,
			Detail:         "done",
			ScheduleWakeup: &WakeupSchedule{WakeAt: wakeAt, Note: note},
			Now:            now,
		})
		if err != nil {
			t.Fatal(err)
		}
		return *res.ScheduledWakeup
	}

	firedOld := schedule(now.Add(5*time.Minute), "fired old")
	cancelledMid := schedule(now.Add(20*time.Minute), "cancelled mid")
	firedNew := schedule(now.Add(15*time.Minute), "fired new")
	pendingLate := schedule(now.Add(2*time.Hour), "pending late")
	pendingEarly := schedule(now.Add(time.Hour), "pending early")

	if _, err := store.FireReadyWakeups(ctx, now.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Cancel cancelledMid via a committed decision at now+10m.
	if _, err := store.AddManualSignal(ctx, "cancel mid", ""); err != nil {
		t.Fatal(err)
	}
	cancelTurn, ok, err := store.ClaimInbox(ctx, InboxTargetChief)
	if err != nil || !ok {
		t.Fatalf("ClaimInbox = (%+v, %v, %v)", cancelTurn, ok, err)
	}
	if _, err := store.CommitChiefDecision(ctx, ChiefDecision{
		InboxID:         cancelTurn.ID,
		Status:          InboxStatusCompleted,
		Detail:          "cancel",
		CancelWakeupIDs: []int64{cancelledMid.ID},
		Now:             now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FireReadyWakeups(ctx, now.Add(16*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Unfiltered: pending earliest-first, then non-pending newest-first.
	all, err := store.ChiefWakeups(ctx, WakeupFilter{})
	if err != nil {
		t.Fatal(err)
	}
	wantAll := []int64{pendingEarly.ID, pendingLate.ID, firedNew.ID, cancelledMid.ID, firedOld.ID}
	if len(all) != len(wantAll) {
		t.Fatalf("ChiefWakeups(all) len = %d, want %d", len(all), len(wantAll))
	}
	for i, wantID := range wantAll {
		if all[i].ID != wantID {
			t.Fatalf("ChiefWakeups(all)[%d].ID = %d, want %d (got %+v)", i, all[i].ID, wantID, all)
		}
	}

	// Status-filtered fired wakeups come newest-first and honor Limit.
	firedList, err := store.ChiefWakeups(ctx, WakeupFilter{Status: WakeupStatusFired, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(firedList) != 1 || firedList[0].ID != firedNew.ID {
		t.Fatalf("ChiefWakeups(fired, limit=1) = %+v, want only #%d", firedList, firedNew.ID)
	}
}

func TestFiredWakeupsCarryEvents(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := openStore(t)
	ctx := t.Context()
	now := time.Now()

	timer, err := store.ScheduleChiefWakeup(ctx, WakeupSchedule{Delay: 5 * time.Minute, Note: "check in"}, now)
	if err != nil {
		t.Fatal(err)
	}
	watched, err := store.EnqueueChiefItems(ctx, []EnqueueInboxItem{{Target: "bob", Text: "ship it"}},
		&WakeupSchedule{WatchChild: 1, Note: "review result"})
	if err != nil {
		t.Fatal(err)
	}
	dismissed, err := store.EnqueueChiefItems(ctx, []EnqueueInboxItem{{Target: "amy", Text: "obsolete"}},
		&WakeupSchedule{WatchChild: 1, Note: "never launched"})
	if err != nil {
		t.Fatal(err)
	}

	task, ok, err := store.ClaimInbox(ctx, "bob")
	if err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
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
	if err := store.DismissInboxItem(ctx, dismissed.ChildIDs[0]); err != nil {
		t.Fatal(err)
	}

	fireAt := now.Add(10 * time.Minute)
	fired, err := store.FireReadyWakeups(ctx, fireAt)
	if err != nil || len(fired) != 3 {
		t.Fatalf("FireReadyWakeups = %+v, %v", fired, err)
	}
	events := map[int64]*InboxEvent{}
	firedItems := map[int64]int64{}
	for _, w := range fired {
		firedItems[w.ID] = w.FiredInboxID
		item, err := store.InboxItem(ctx, w.FiredInboxID)
		if err != nil || item.Event == nil {
			t.Fatalf("fired item #%d = %+v, %v", w.FiredInboxID, item, err)
		}
		if item.Event.TriggerRef != fmt.Sprintf("wakeup #%d", w.ID) {
			t.Fatalf("trigger = %q for wakeup #%d", item.Event.TriggerRef, w.ID)
		}
		events[w.ID] = item.Event
	}

	if e := events[timer.ID]; e.Kind != EventKindTimerDue || e.OccurredAt != timer.WakeAt || e.Payload != nil {
		t.Fatalf("timer event = %+v", e)
	}

	finished, err := store.InboxItem(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	e := events[watched.ScheduledWakeup.ID]
	if e.Kind != EventKindStaffEnded || e.OccurredAt != finished.FinishedAt {
		t.Fatalf("watch event = %+v, want finished at %d", e, finished.FinishedAt)
	}
	assertPayload(t, e.Payload, map[string]any{
		"inboxId": float64(task.ID), "target": "bob", "status": "completed",
		"sessionId": float64(run.ID), "report": "Picked the stable API.",
	})

	e = events[dismissed.ScheduledWakeup.ID]
	if e.Kind != EventKindStaffEnded || e.OccurredAt != fireAt.UnixMilli() {
		t.Fatalf("dismissed watch event = %+v", e)
	}
	assertPayload(t, e.Payload, map[string]any{
		"inboxId": float64(dismissed.ChildIDs[0]), "target": "amy", "status": "dismissed",
	})

	// Resuming the watched session neither fires again nor rewrites the signal.
	resumed, err := store.CreateExecution(ctx, run.ID, run.Settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StartExecution(ctx, resumed); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, resumed, Failed, 1, "crashed", ""); err != nil {
		t.Fatal(err)
	}
	if again, err := store.FireReadyWakeups(ctx, fireAt.Add(time.Hour)); err != nil || len(again) != 0 {
		t.Fatalf("fired again after resume: %+v, %v", again, err)
	}
	signal, err := store.InboxItem(ctx, firedItems[watched.ScheduledWakeup.ID])
	if err != nil || !bytes.Equal(signal.Event.Payload, events[watched.ScheduledWakeup.ID].Payload) {
		t.Fatalf("signal after resume = %+v, %v", signal.Event, err)
	}
}

func assertPayload(t *testing.T, raw json.RawMessage, want map[string]any) {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil || !maps.Equal(got, want) {
		t.Fatalf("payload = %s (%v), want %v", raw, err, want)
	}
}
