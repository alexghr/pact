package view

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/state"
)

func TestWriteInboxShowSingleAndMultiline(t *testing.T) {
	created := time.Date(2026, 12, 7, 8, 30, 0, 0, time.UTC)

	t.Run("single-line text and detail render inline without Go quoting", func(t *testing.T) {
		item := state.InboxItem{
			ID:        7,
			Target:    "chief",
			Source:    "manual",
			CreatedAt: created.UnixMilli(),
			Status:    "dismissed",
			Text:      `Fix "login" in C:\repo\auth`,
			Detail:    "duplicate of #6\n",
		}

		var buf bytes.Buffer
		if err := WriteInboxShow(&buf, item, nil, false); err != nil {
			t.Fatalf("WriteInboxShow: %v", err)
		}

		want := strings.Join([]string{
			"Item: 7",
			"Target: chief",
			"Source: manual",
			"Created: 2026-12-07T08:30:00Z",
			"Status: dismissed",
			`Text: Fix "login" in C:\repo\auth`,
			"Detail: duplicate of #6",
		}, "\n") + "\n"
		if got := buf.String(); got != want {
			t.Fatalf("WriteInboxShow mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("multi-line prompt and detail render with real newlines as indented blocks", func(t *testing.T) {
		item := state.InboxItem{
			ID:          12,
			ParentID:    11,
			Target:      "bram",
			Source:      "chief",
			CreatedAt:   created.UnixMilli(),
			Status:      "failed",
			Harness:     "agy",
			Model:       "gemini-4",
			Effort:      "high",
			Text:        "Implement #219 and #221.\r\n\r\nDetails:\n- Keep order descending\n\t- Preserve indentation\nSession: 999\n🚀 日本語\r\n",
			SessionID:   42,
			LaunchedAt:  created.Add(time.Second).UnixMilli(),
			DeliveredAt: created.Add(2 * time.Second).UnixMilli(),
			Detail:      "first error line\nsecond error line\n",
		}

		var buf bytes.Buffer
		if err := WriteInboxShow(&buf, item, nil, false); err != nil {
			t.Fatalf("WriteInboxShow: %v", err)
		}

		want := strings.Join([]string{
			"Item: 12",
			"Parent: 11",
			"Target: bram",
			"Source: chief",
			"Created: 2026-12-07T08:30:00Z",
			"Status: failed",
			"Harness: agy",
			"Model: gemini-4",
			"Effort: high",
			"Text:",
			"  Implement #219 and #221.",
			"",
			"  Details:",
			"  - Keep order descending",
			"  \t- Preserve indentation",
			"  Session: 999",
			"  🚀 日本語",
			"Session: 42",
			"Launch confirmed: true",
			"Delivery confirmed: true",
			"Detail:",
			"  first error line",
			"  second error line",
		}, "\n") + "\n"
		if got := buf.String(); got != want {
			t.Fatalf("WriteInboxShow mismatch:\ngot:\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("event metadata renders apart from the note with an indented payload", func(t *testing.T) {
		item := state.InboxItem{
			ID:        30,
			Target:    "chief",
			Source:    state.InboxSourceEvent,
			CreatedAt: created.UnixMilli(),
			Status:    "queued",
			Text:      "Review API changes only",
			Event: &state.InboxEvent{
				Kind:       "pr.opened",
				OccurredAt: created.Add(-time.Hour).UnixMilli(),
				Payload:    json.RawMessage(`{"repo":"acme/app","labels":["api"]}`),
				TriggerRef: "pr-watch\u202e",
			},
		}

		var buf bytes.Buffer
		if err := WriteInboxShow(&buf, item, nil, false); err != nil {
			t.Fatalf("WriteInboxShow: %v", err)
		}

		want := strings.Join([]string{
			"Item: 30",
			"Target: chief",
			"Source: event",
			"Created: 2026-12-07T08:30:00Z",
			"Status: queued",
			"Text: Review API changes only",
			"Event: pr.opened",
			"Occurred: 2026-12-07T07:30:00Z",
			`Trigger: pr-watch\u202e`,
			"Payload:",
			"  {",
			`    "repo": "acme/app",`,
			`    "labels": [`,
			`      "api"`,
			"    ]",
			"  }",
		}, "\n") + "\n"
		if got := buf.String(); got != want {
			t.Fatalf("WriteInboxShow mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}

		buf.Reset()
		if err := WriteInboxShow(&buf, item, nil, true); err != nil {
			t.Fatalf("WriteInboxShow JSON: %v", err)
		}
		var decoded struct {
			Text  string `json:"text"`
			Event struct {
				Kind       string         `json:"kind"`
				OccurredAt int64          `json:"occurredAt"`
				Payload    map[string]any `json:"payload"`
				TriggerRef string         `json:"triggerRef"`
			} `json:"event"`
		}
		if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded.Text != item.Text || decoded.Event.Kind != "pr.opened" || decoded.Event.OccurredAt != item.Event.OccurredAt ||
			decoded.Event.Payload["repo"] != "acme/app" || decoded.Event.TriggerRef != item.Event.TriggerRef {
			t.Fatalf("JSON event = %+v", decoded)
		}
	})

	t.Run("control characters and invalid UTF-8 are escaped for terminal safety", func(t *testing.T) {
		item := state.InboxItem{
			ID:        15,
			Target:    "chief",
			Source:    "manual",
			CreatedAt: created.UnixMilli(),
			Status:    "failed",
			Text:      "Line 1 \x1b[31mred\x1b[0m\nLine 2\rspoof\x07\x00\u202e\u2028",
			Detail:    "bad byte: \xff",
		}

		var buf bytes.Buffer
		if err := WriteInboxShow(&buf, item, nil, false); err != nil {
			t.Fatalf("WriteInboxShow: %v", err)
		}

		got := buf.String()
		for _, forbidden := range []string{"\x1b", "\r", "\x07", "\x00", "\u202e", "\u2028", "\xff"} {
			if strings.Contains(got, forbidden) {
				t.Errorf("output contains unescaped control/invalid sequence %q:\n%q", forbidden, got)
			}
		}
		wantTextBlock := "Text:\n  Line 1 \\x1b[31mred\\x1b[0m\n  Line 2\\rspoof\\a\\x00\\u202e\\u2028\n"
		if !strings.Contains(got, wantTextBlock) {
			t.Errorf("output missing sanitized text block %q:\n%q", wantTextBlock, got)
		}
		wantDetail := "Detail: bad byte: \\xff\n"
		if !strings.Contains(got, wantDetail) {
			t.Errorf("output missing sanitized detail %q:\n%q", wantDetail, got)
		}
	})
}

func TestWriteInboxShowJSONPreservesRawFields(t *testing.T) {
	item := state.InboxItem{
		ID:          20,
		ParentID:    19,
		Target:      "sam",
		Source:      "chief",
		CreatedAt:   1765096200000,
		Status:      "completed",
		Text:        "Line 1\r\n\x1b[32mok\x1b[0m\n\n",
		Detail:      "raw\ndetail\r\n",
		SessionID:   5,
		LaunchedAt:  1765096201000,
		DeliveredAt: 1765096202000,
	}

	var buf bytes.Buffer
	if err := WriteInboxShow(&buf, item, nil, true); err != nil {
		t.Fatalf("WriteInboxShow JSON: %v", err)
	}

	var decoded state.InboxItem
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("decode JSON: %v (%s)", err, buf.String())
	}
	if !reflect.DeepEqual(decoded, item) {
		t.Fatalf("decoded JSON = %+v, want %+v", decoded, item)
	}
	if strings.Contains(buf.String(), `"children"`) {
		t.Fatalf("empty children unexpectedly serialized in JSON: %s", buf.String())
	}
}

func TestWriteInboxShowChildrenTextAndJSON(t *testing.T) {
	created := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC).UnixMilli()
	parent := state.InboxItem{
		ID:        10,
		Target:    state.InboxTargetChief,
		Source:    state.InboxSourceManual,
		Status:    state.InboxStatusCompleted,
		CreatedAt: created,
		Text:      "Split backend and QA work",
		Detail:    "dispatched 2 tasks + 1 human note",
	}
	children := []state.InboxItem{
		{ID: 11, ParentID: 10, Target: "bob", Source: state.InboxSourceChief, Status: state.InboxStatusRunning, SessionID: 4, CreatedAt: created, Text: "Fix backend\nwith tests"},
		{ID: 12, ParentID: 10, Target: state.InboxTargetHuman, Source: state.InboxSourceChief, Status: state.InboxStatusQueued, CreatedAt: created, Text: "[note] Split into #11 and #12\x1b[31m"},
	}

	var textBuf bytes.Buffer
	if err := WriteInboxShow(&textBuf, parent, children, false); err != nil {
		t.Fatalf("WriteInboxShow text: %v", err)
	}
	gotText := textBuf.String()
	for _, want := range []string{
		"Item: 10",
		"Detail: dispatched 2 tasks + 1 human note",
		"Children:",
		"ID", "TARGET", "SOURCE", "STATUS", "SESSION", "TEXT",
		"11", "bob", "running", "4", `"Fix backend with tests"`,
		"12", "human", "queued", "-", `"[note] Split into #11 and #12\x1b[31m"`,
	} {
		if !strings.Contains(gotText, want) {
			t.Fatalf("WriteInboxShow text missing %q:\n%s", want, gotText)
		}
	}
	if strings.Contains(gotText, "\x1b") {
		t.Fatalf("WriteInboxShow text leaked raw escape sequence:\n%q", gotText)
	}

	var jsonBuf bytes.Buffer
	if err := WriteInboxShow(&jsonBuf, parent, children, true); err != nil {
		t.Fatalf("WriteInboxShow JSON: %v", err)
	}
	var decoded struct {
		state.InboxItem
		Children []state.InboxItem `json:"children"`
	}
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("decode JSON: %v (%s)", err, jsonBuf.String())
	}
	if !reflect.DeepEqual(decoded.InboxItem, parent) || !reflect.DeepEqual(decoded.Children, children) {
		t.Fatalf("decoded JSON = %+v, want parent=%+v children=%+v", decoded, parent, children)
	}
}
