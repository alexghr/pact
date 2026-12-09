package view

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/alexghr/pact/internal/state"
)

func TestWriteInboxListHumanOutput(t *testing.T) {
	exactASCII := strings.Repeat("a", previewMaxRunes)
	longASCII := "Explore issue #205: " + strings.Repeat("word ", 20)
	multiLineShort := "  First line\n\n\tSecond   line\r\nThird line  "
	multiLineLong := "Summary:\n\n" + strings.Repeat("detail line\n", 15)
	utf8FitsRunes := strings.Repeat("日", 40) // 40 runes, 120 bytes (> 80 bytes)
	utf8OverRunes := strings.Repeat("🚀日本語", 30)
	spaceAtBoundary := strings.Repeat("x", previewMaxRunes-2) + " yyyyy"

	items := []state.InboxItem{
		{ID: 1, Target: "chief", Source: "manual", Status: "completed", SessionID: 10, Text: "Fix login bug"},
		{ID: 2, ParentID: 1, Target: "ada", Source: "chief", Status: "running", Text: exactASCII},
		{ID: 3, Target: "worker", Source: "chief", Status: "queued", Text: longASCII},
		{ID: 4, Target: "human", Source: "chief", Status: "queued", Text: multiLineShort},
		{ID: 5, Target: "bram", Source: "chief", Status: "running", SessionID: 12, Text: multiLineLong},
		{ID: 6, Target: "chief", Source: "manual", Status: "queued", Text: utf8FitsRunes},
		{ID: 7, Target: "chief", Source: "manual", Status: "queued", Text: utf8OverRunes},
		{ID: 8, Target: "chief", Source: "manual", Status: "queued", Text: spaceAtBoundary},
	}

	var buf bytes.Buffer
	if err := WriteInboxList(&buf, items, false); err != nil {
		t.Fatalf("WriteInboxList table: %v", err)
	}

	output := buf.String()
	if !utf8.ValidString(output) {
		t.Fatalf("table output is not valid UTF-8: %q", output)
	}

	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(lines) != 1+len(items) {
		t.Fatalf("line count = %d, want %d:\n%s", len(lines), 1+len(items), output)
	}
	if fields := strings.Fields(lines[0]); !reflect.DeepEqual(fields, []string{"ID", "PARENT", "TARGET", "SOURCE", "STATUS", "SESSION", "TEXT"}) {
		t.Fatalf("header = %q", lines[0])
	}

	wantTexts := []string{
		"Fix login bug",
		exactASCII,
		strings.TrimRight(longASCII[:previewMaxRunes-1], " ") + "…",
		"First line Second line Third line",
		strings.TrimRight(strings.Join(strings.Fields(multiLineLong), " ")[:previewMaxRunes-1], " ") + "…",
		utf8FitsRunes,
		string([]rune(utf8OverRunes)[:previewMaxRunes-1]) + "…",
		strings.Repeat("x", previewMaxRunes-2) + "…",
	}

	for i, want := range wantTexts {
		line := lines[i+1]
		quoteStart := strings.IndexByte(line, '"')
		if quoteStart < 0 {
			t.Fatalf("row %d missing quoted text column: %q", i+1, line)
		}
		got, err := strconv.Unquote(line[quoteStart:])
		if err != nil {
			t.Fatalf("row %d unquote %q: %v", i+1, line[quoteStart:], err)
		}
		if got != want {
			t.Errorf("row %d text = %q (runes=%d), want %q (runes=%d)",
				i+1, got, utf8.RuneCountInString(got), want, utf8.RuneCountInString(want))
		}
		if utf8.RuneCountInString(got) > previewMaxRunes {
			t.Errorf("row %d rune count = %d, exceeds %d", i+1, utf8.RuneCountInString(got), previewMaxRunes)
		}
	}

	// Verify parent/session placeholders and numeric IDs in the prefix columns.
	if got := strings.Fields(lines[1])[:6]; !reflect.DeepEqual(got, []string{"1", "-", "chief", "manual", "completed", "10"}) {
		t.Errorf("row 1 columns = %v", got)
	}
	if got := strings.Fields(lines[2])[:6]; !reflect.DeepEqual(got, []string{"2", "1", "ada", "chief", "running", "-"}) {
		t.Errorf("row 2 columns = %v", got)
	}
}

func TestWriteInboxListJSONPreservesFullPrompt(t *testing.T) {
	items := []state.InboxItem{
		{
			ID:     1,
			Target: "ada",
			Source: "chief",
			Status: "running",
			Text:   "  Heading\n\n" + strings.Repeat("🚀 long line ", 20) + "\ttrailing  ",
		},
		{
			ID:     2,
			Target: "chief",
			Source: "manual",
			Status: "queued",
			Text:   "short",
		},
	}

	var buf bytes.Buffer
	if err := WriteInboxList(&buf, items, true); err != nil {
		t.Fatalf("WriteInboxList JSON: %v", err)
	}

	var decoded []state.InboxItem
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("decode JSON: %v (%s)", err, buf.String())
	}
	if !reflect.DeepEqual(decoded, items) {
		t.Fatalf("decoded JSON = %+v, want %+v", decoded, items)
	}
}
