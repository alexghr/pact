package inbox

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/state"
)

func TestWriteShowSingleAndMultiline(t *testing.T) {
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
		if err := WriteShow(&buf, item, false); err != nil {
			t.Fatalf("WriteShow: %v", err)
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
			t.Fatalf("WriteShow mismatch:\ngot:\n%s\nwant:\n%s", got, want)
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
		if err := WriteShow(&buf, item, false); err != nil {
			t.Fatalf("WriteShow: %v", err)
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
			t.Fatalf("WriteShow mismatch:\ngot:\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("control characters and invalid UTF-8 are escaped for terminal safety", func(t *testing.T) {
		item := state.InboxItem{
			ID:        15,
			Target:    "chief",
			Source:    "manual",
			CreatedAt: created.UnixMilli(),
			Status:    "failed",
			Text:      "Line 1 \x1b[31mred\x1b[0m\nLine 2\rspoof\x07\x00\u202e",
			Detail:    "bad byte: \xff",
		}

		var buf bytes.Buffer
		if err := WriteShow(&buf, item, false); err != nil {
			t.Fatalf("WriteShow: %v", err)
		}

		got := buf.String()
		for _, forbidden := range []string{"\x1b", "\r", "\x07", "\x00", "\u202e", "\xff"} {
			if strings.Contains(got, forbidden) {
				t.Errorf("output contains unescaped control/invalid sequence %q:\n%q", forbidden, got)
			}
		}
		wantTextBlock := "Text:\n  Line 1 \\x1b[31mred\\x1b[0m\n  Line 2\\rspoof\\a\\x00\\u202e\n"
		if !strings.Contains(got, wantTextBlock) {
			t.Errorf("output missing sanitized text block %q:\n%q", wantTextBlock, got)
		}
		wantDetail := "Detail: bad byte: \\xff\n"
		if !strings.Contains(got, wantDetail) {
			t.Errorf("output missing sanitized detail %q:\n%q", wantDetail, got)
		}
	})
}

func TestWriteShowJSONPreservesRawFields(t *testing.T) {
	item := state.InboxItem{
		ID:          20,
		ParentID:    19,
		Target:      "worker",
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
	if err := WriteShow(&buf, item, true); err != nil {
		t.Fatalf("WriteShow JSON: %v", err)
	}

	var decoded state.InboxItem
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("decode JSON: %v (%s)", err, buf.String())
	}
	if !reflect.DeepEqual(decoded, item) {
		t.Fatalf("decoded JSON = %+v, want %+v", decoded, item)
	}
}
