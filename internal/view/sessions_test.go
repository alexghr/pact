package view

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alexghr/pact/internal/state"
)

func TestWriteSessionListTableRendering(t *testing.T) {
	updated := time.Date(2026, 12, 8, 7, 10, 0, 0, time.UTC).UnixMilli()
	longRoot := "Customers report duplicate billing webhooks: " + strings.Repeat("word ", 20)
	unicodeMultiLine := "  Line 1\r\n\t" + strings.Repeat("🚀日本語", 25) + "\x1b[31mred\x1b[0m"
	exactRunes := strings.Repeat("a", previewMaxRunes)

	sessions := []state.Session{
		{ID: 44, Backend: "pi", Status: state.Running, UpdatedAt: updated, Title: "Staff cleo item 87"},
		{ID: 43, Backend: "agy", Status: state.Running, UpdatedAt: updated, Title: "Chief triage item 85"},
		{ID: 42, Backend: "pi", Status: state.Succeeded, UpdatedAt: updated, Title: "Inbox item 84"},
		{ID: 41, Backend: "pi", Status: state.Running, UpdatedAt: updated, Title: "Staff bob item 88"},
		{ID: 40, Backend: "pi", Status: state.Running, UpdatedAt: updated, Title: "  Interactive\n\tsession\u2028bad byte: \xff  "},
	}
	inboxes := map[int64]state.SessionInbox{
		44: {
			InboxRef: state.InboxRef{
				ID: 87, ParentID: 85, Target: "cleo", Source: state.InboxSourceChief,
				Status: state.InboxStatusRunning, Text: "Investigate webhook retry loop in billing service",
			},
			Root: &state.InboxRef{
				ID: 85, Target: state.InboxTargetChief, Source: state.InboxSourceManual,
				Status: state.InboxStatusCompleted, Text: longRoot,
			},
		},
		43: {
			InboxRef: state.InboxRef{
				ID: 85, Target: state.InboxTargetChief, Source: state.InboxSourceManual,
				Status: state.InboxStatusRunning, Text: unicodeMultiLine,
			},
		},
		42: {
			InboxRef: state.InboxRef{
				ID: 84, Target: state.InboxTargetWorker, Source: state.InboxSourceManual,
				Status: state.InboxStatusCompleted, Text: exactRunes,
			},
		},
		41: {
			// Missing parent: Root is nil even though ParentID is set.
			InboxRef: state.InboxRef{
				ID: 88, ParentID: 70, Target: "bob", Source: state.InboxSourceChief,
				Status: state.InboxStatusRunning, Text: "Fix backend timeout",
			},
		},
	}

	var buf bytes.Buffer
	if err := WriteSessionList(&buf, sessions, inboxes, false); err != nil {
		t.Fatalf("WriteSessionList: %v", err)
	}

	output := buf.String()
	if !utf8.ValidString(output) {
		t.Fatalf("output is not valid UTF-8: %q", output)
	}
	if strings.Contains(output, "\x1b") {
		t.Fatalf("output leaked raw escape sequence: %q", output)
	}

	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(lines) != 1+len(sessions) {
		t.Fatalf("line count = %d, want %d:\n%s", len(lines), 1+len(sessions), output)
	}
	if fields := strings.Fields(lines[0]); !reflect.DeepEqual(fields, []string{"SESSION", "HARNESS", "STATUS", "UPDATED", "SUMMARY"}) {
		t.Fatalf("header = %q", lines[0])
	}

	wantSummaries := []string{
		"cleo (#87 ← #85): " + strings.TrimRight(longRoot[:previewMaxRunes-1], " ") + "…",
		"chief (#85): Line 1 " + strings.Repeat("🚀日本語", 18) + "…",
		"worker (#84): " + exactRunes,
		"bob (#88): Fix backend timeout",
		`Interactive session bad byte: \xff`,
	}

	summaryCol := strings.Index(lines[0], "SUMMARY")
	if summaryCol < 0 {
		t.Fatalf("missing SUMMARY header: %q", lines[0])
	}
	for i, want := range wantSummaries {
		line := lines[i+1]
		if len(line) < summaryCol {
			t.Fatalf("row %d shorter than summary column %d: %q", i+1, summaryCol, line)
		}
		got := line[summaryCol:]
		if got != want {
			t.Errorf("row %d summary = %q, want %q", i+1, got, want)
		}
	}
	// Verify Unicode preview stayed strictly within rune limit.
	chiefPreview := strings.TrimPrefix(lines[2][summaryCol:], "chief (#85): ")
	if got := utf8.RuneCountInString(chiefPreview); got != previewMaxRunes {
		t.Errorf("chief preview rune count = %d, want %d (%q)", got, previewMaxRunes, chiefPreview)
	}
}

func TestWriteSessionListJSONBackwardsCompatibleAndAdditive(t *testing.T) {
	// Empty list encodes as [] rather than null.
	var emptyBuf bytes.Buffer
	if err := WriteSessionList(&emptyBuf, []state.Session{}, nil, true); err != nil {
		t.Fatalf("WriteSessionList empty JSON: %v", err)
	}
	if strings.TrimSpace(emptyBuf.String()) != "[]" {
		t.Fatalf("empty JSON = %q, want []", emptyBuf.String())
	}

	sessions := []state.Session{
		{
			ID: 10, Title: "Interactive session", UpdatedAt: 1765096200000,
			Workspace: "/ws/manual", WorkspaceManaged: true, WorkspaceStatus: state.WorkspaceReady,
			Backend: "pi", CreatedAt: 1765096100000, Status: state.Running,
			Settings: state.Settings{Model: "gpt-5"},
		},
		{
			ID: 11, Title: "Staff cleo item 87", UpdatedAt: 1765096300000,
			Workspace: "/ws/cleo", WorkspaceManaged: false, WorkspaceStatus: state.WorkspaceReady,
			Backend: "agy", BackendRef: "conv-11", CreatedAt: 1765096200000, Status: state.Running,
			Settings: state.Settings{Model: "gemini-4", Effort: "high"},
		},
	}
	fullBrief := "Line 1\n" + strings.Repeat("full brief ", 20)
	fullRoot := "Original operator prompt\n" + strings.Repeat("root detail ", 20)
	inboxes := map[int64]state.SessionInbox{
		11: {
			InboxRef: state.InboxRef{
				ID: 87, ParentID: 85, Target: "cleo", Source: state.InboxSourceChief,
				Status: state.InboxStatusRunning, Text: fullBrief,
			},
			Root: &state.InboxRef{
				ID: 85, Target: state.InboxTargetChief, Source: state.InboxSourceManual,
				Status: state.InboxStatusCompleted, Text: fullRoot,
			},
		},
	}

	var buf bytes.Buffer
	if err := WriteSessionList(&buf, sessions, inboxes, true); err != nil {
		t.Fatalf("WriteSessionList JSON: %v", err)
	}

	var raw []map[string]any
	if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw JSON: %v", err)
	}
	if len(raw) != 2 {
		t.Fatalf("JSON array len = %d, want 2", len(raw))
	}
	if _, hasInbox := raw[0]["inbox"]; hasInbox {
		t.Fatalf("manual session unexpectedly includes inbox key: %v", raw[0])
	}

	var decoded []sessionView
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("decode typed JSON: %v", err)
	}
	if !reflect.DeepEqual(decoded[0].Session, sessions[0]) || decoded[0].Inbox != nil {
		t.Fatalf("manual session decoded = %+v, want %+v", decoded[0], sessions[0])
	}
	wantInbox := inboxes[11]
	if !reflect.DeepEqual(decoded[1].Session, sessions[1]) || !reflect.DeepEqual(decoded[1].Inbox, &wantInbox) {
		t.Fatalf("inbox session decoded = %+v, want session=%+v inbox=%+v", decoded[1], sessions[1], wantInbox)
	}
}

func TestWriteSessionShowTextAndJSON(t *testing.T) {
	updated := time.Date(2026, 12, 8, 7, 10, 0, 0, time.UTC)
	stopped := updated.Add(2 * time.Minute)
	rec := state.Session{
		ID:               42,
		Title:            "Staff cleo item 87",
		UpdatedAt:        updated.UnixMilli(),
		Workspace:        "/home/pact/staff/cleo",
		WorkspaceManaged: false,
		WorkspaceStatus:  state.WorkspaceReady,
		Backend:          "pi",
		BackendRef:       "/state/conv-42.jsonl",
		CreatedAt:        updated.Add(-time.Minute).UnixMilli(),
		Status:           state.Succeeded,
		StopReason:       state.StopReasonDetachedIdle,
		StoppedAt:        stopped.UnixMilli(),
	}
	linked := &state.SessionInbox{
		ID: 87, ParentID: 85, Target: "cleo", Source: state.InboxSourceChief,
		Status: state.InboxStatusCompleted, Text: "Investigate\nwebhook \x1b[31mretry\x1b[0m loop",
		Root: &state.InboxRef{
			ID: 85, Target: state.InboxTargetChief, Source: state.InboxSourceManual,
			Status: state.InboxStatusCompleted, Text: "Customers report duplicate billing webhooks",
		},
	}
	blocking := &state.UnfinishedExecution{
		ID:     99,
		Status: state.StopUnconfirmed,
		Error:  "docker rm timed out",
	}

	t.Run("dispatched inbox session text", func(t *testing.T) {
		var buf bytes.Buffer
		if err := WriteSessionShow(&buf, rec, linked, blocking, false); err != nil {
			t.Fatalf("WriteSessionShow: %v", err)
		}
		want := strings.Join([]string{
			"Session: 42",
			"Title: Staff cleo item 87",
			"Updated: 2026-12-08T07:10:00Z",
			"Workspace: /home/pact/staff/cleo",
			"Harness: pi",
			"Backend ref: /state/conv-42.jsonl",
			"Status: succeeded",
			"Workspace managed: false",
			"Workspace status: ready",
			"Inbox item: 87 (target: cleo, source: chief, status: completed)",
			`Inbox brief: Investigate webhook \x1b[31mretry\x1b[0m loop`,
			"Originating item: 85 (target: chief, source: manual, status: completed)",
			"Originating brief: Customers report duplicate billing webhooks",
			"Stop reason: detachedIdle",
			"Stopped: 2026-12-08T07:12:00Z",
			"Blocking execution: 99 (stopUnconfirmed)",
			"Blocking error: docker rm timed out",
		}, "\n") + "\n"
		if got := buf.String(); got != want {
			t.Fatalf("WriteSessionShow mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("direct root inbox session omits originating lines", func(t *testing.T) {
		direct := &state.SessionInbox{InboxRef: *linked.Root}
		var buf bytes.Buffer
		if err := WriteSessionShow(&buf, rec, direct, nil, false); err != nil {
			t.Fatalf("WriteSessionShow direct: %v", err)
		}
		got := buf.String()
		if !strings.Contains(got, "Inbox item: 85 (target: chief, source: manual, status: completed)\n") {
			t.Fatalf("missing Inbox item line:\n%s", got)
		}
		if strings.Contains(got, "Originating item:") || strings.Contains(got, "Originating brief:") {
			t.Fatalf("direct root item unexpectedly rendered Originating lines:\n%s", got)
		}
	})

	t.Run("manual session omits inbox lines in text and JSON", func(t *testing.T) {
		var textBuf, jsonBuf bytes.Buffer
		if err := WriteSessionShow(&textBuf, rec, nil, nil, false); err != nil {
			t.Fatalf("WriteSessionShow manual text: %v", err)
		}
		if strings.Contains(textBuf.String(), "Inbox item:") {
			t.Fatalf("manual session rendered inbox lines:\n%s", textBuf.String())
		}

		if err := WriteSessionShow(&jsonBuf, rec, nil, nil, true); err != nil {
			t.Fatalf("WriteSessionShow manual JSON: %v", err)
		}
		if strings.Contains(jsonBuf.String(), `"inbox"`) {
			t.Fatalf("manual JSON unexpectedly serialized inbox: %s", jsonBuf.String())
		}
	})

	t.Run("inbox session JSON preserves raw fields", func(t *testing.T) {
		var buf bytes.Buffer
		if err := WriteSessionShow(&buf, rec, linked, blocking, true); err != nil {
			t.Fatalf("WriteSessionShow JSON: %v", err)
		}
		var decoded sessionView
		if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
			t.Fatalf("decode JSON: %v", err)
		}
		if !reflect.DeepEqual(decoded.Session, rec) || !reflect.DeepEqual(decoded.Inbox, linked) {
			t.Fatalf("decoded JSON = %+v, want session=%+v inbox=%+v", decoded, rec, linked)
		}
	})
}
