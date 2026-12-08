package daemon

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/session"
	"github.com/alexghr/pact/internal/state"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type jsonLogRecord struct {
	Time         string `json:"time"`
	Level        string `json:"level"`
	Msg          string `json:"msg"`
	Component    string `json:"component"`
	Socket       string `json:"socket"`
	SessionID    int64  `json:"session_id"`
	ExecutionID  int64  `json:"execution_id"`
	InboxID      int64  `json:"inbox_id"`
	Target       string `json:"target"`
	Staff        string `json:"staff"`
	Status       string `json:"status"`
	State        string `json:"state"`
	PrevState    string `json:"prev_state"`
	Detail       string `json:"detail"`
	PendingCount int    `json:"pending_count"`
	PendingCalls string `json:"pending_calls"`
	Err          string `json:"err"`
}

func decodeJSONLogs(t *testing.T, raw string) []jsonLogRecord {
	t.Helper()
	var records []jsonLogRecord
	for line := range strings.SplitSeq(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec jsonLogRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid JSON log line %q: %v", line, err)
		}
		if _, err := time.Parse(time.RFC3339Nano, rec.Time); err != nil {
			t.Fatalf("log line %q has invalid RFC3339 time %q: %v", line, rec.Time, err)
		}
		if rec.Level == "" || rec.Msg == "" {
			t.Fatalf("log line %q missing level or msg", line)
		}
		records = append(records, rec)
	}
	return records
}

func TestParseLogOptionsRejectsInvalidValues(t *testing.T) {
	if _, err := ParseLogLevel("verbose"); err == nil {
		t.Fatal("ParseLogLevel accepted invalid level")
	}
	if _, err := ParseLogFormat("xml"); err == nil {
		t.Fatal("ParseLogFormat accepted invalid format")
	}
	if _, err := NewLogger(nil, slog.LevelInfo, LogFormat("xml")); err == nil {
		t.Fatal("NewLogger accepted invalid format")
	}
}

func TestDaemonStructuredLoggingLifecycleRecoveryAndInbox(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := config.InitEmptyConfig(configPath); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}

	// Seed an unfinished execution and an inbox item for an unconfigured staff
	// member to exercise startup recovery and inbox error logging end to end.
	ctx := t.Context()
	store, err := session.OpenStore(ctx, cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	unstarted, err := store.CreateSession(ctx, state.Workspace{Path: t.TempDir(), Status: "ready"}, state.Session{Backend: harness.Pi}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetInboxEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	const secretPrompt = "top-secret-prompt-body-must-not-log"
	staffItemID, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
		Target: "ghost",
		Source: state.InboxSourceManual,
		Text:   secretPrompt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	var jsonOut syncBuffer
	jsonLogger, err := NewLogger(&jsonOut, slog.LevelInfo, LogFormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	socket, stop := serveTestDaemonWithLogger(t, cfg, jsonLogger)

	// Wait until the inbox scheduler finishes failing the unconfigured staff item.
	verifyStore, err := session.OpenStore(ctx, cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer verifyStore.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		item, err := verifyStore.InboxItem(ctx, staffItemID)
		if err != nil {
			t.Fatal(err)
		}
		if item.Status == state.InboxStatusFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("inbox item %d did not reach failed status; got %s", staffItemID, item.Status)
		}
		time.Sleep(25 * time.Millisecond)
	}
	stop()

	rawJSON := jsonOut.String()
	if strings.Contains(rawJSON, secretPrompt) {
		t.Fatalf("daemon logs leaked raw inbox prompt text: %s", rawJSON)
	}
	records := decodeJSONLogs(t, rawJSON)

	var sawRecovery, sawListening, sawInboxFail, sawStopping, sawStopped bool
	for _, rec := range records {
		switch {
		case rec.Component == "recovery" && rec.Msg == "recovered unfinished execution":
			if rec.SessionID == unstarted.ID && rec.ExecutionID == unstarted.ExecutionID && rec.Status == string(state.Interrupted) {
				sawRecovery = true
			}
		case rec.Component == "daemon" && rec.Msg == "daemon listening":
			if rec.Level == "INFO" && rec.Socket == socket {
				sawListening = true
			}
		case rec.Component == "inbox" && rec.Msg == "inbox item failed":
			if rec.Level == "ERROR" && rec.InboxID == staffItemID && rec.Target == "ghost" && rec.Staff == "ghost" && strings.Contains(rec.Err, "not configured") {
				sawInboxFail = true
			}
		case rec.Component == "daemon" && rec.Msg == "daemon stopping":
			sawStopping = true
		case rec.Component == "daemon" && rec.Msg == "daemon stopped":
			sawStopped = true
		}
	}
	if !sawRecovery || !sawListening || !sawInboxFail || !sawStopping || !sawStopped {
		t.Fatalf("missing expected lifecycle logs (recovery=%t listening=%t inboxFail=%t stopping=%t stopped=%t):\n%s",
			sawRecovery, sawListening, sawInboxFail, sawStopping, sawStopped, rawJSON)
	}

	// Verify default text format emits readable RFC3339 timestamped key=value lines.
	var textOut syncBuffer
	textLogger, err := NewLogger(&textOut, slog.LevelInfo, LogFormatText)
	if err != nil {
		t.Fatal(err)
	}
	_, stopText := serveTestDaemonWithLogger(t, cfg, textLogger)
	stopText()
	textLogs := textOut.String()
	if !strings.Contains(textLogs, "time=") ||
		!strings.Contains(textLogs, "level=INFO") ||
		!strings.Contains(textLogs, `msg="daemon listening"`) ||
		!strings.Contains(textLogs, "component=daemon") {
		t.Fatalf("text format daemon logs missing expected structured fields:\n%s", textLogs)
	}
}

func TestActivityStructuredLoggingAndLevelFiltering(t *testing.T) {
	runScenario := func(level slog.Level) []jsonLogRecord {
		t.Helper()
		var out syncBuffer
		logger, err := NewLogger(&out, level, LogFormatJSON)
		if err != nil {
			t.Fatal(err)
		}

		current := newLiveSession()
		current.id = 42
		current.idleTimeout = time.Nanosecond
		current.shutdownTimeout = 15 * time.Millisecond
		current.logger = logger.With("component", "session", "session_id", current.id)

		if _, err := current.report(harness.Activity{Sequence: 1, Revision: 1, State: harness.ActivityWorking, Detail: "PreInvocation"}); err != nil {
			t.Fatal(err)
		}
		// Repeated heartbeat at the same state/revision only logs at debug level.
		if _, err := current.report(harness.Activity{Sequence: 2, Revision: 1, State: harness.ActivityWorking, Detail: "PreInvocation"}); err != nil {
			t.Fatal(err)
		}
		// Stale sequence is rejected and logged at WARN.
		if _, err := current.report(harness.Activity{Sequence: 2, Revision: 1, State: harness.ActivityWorking}); err == nil {
			t.Fatal("stale activity report was accepted")
		}

		release, ok := current.beginCall("/mcp/forgejo tools/call:create_issue")
		if !ok {
			t.Fatal("beginCall failed")
		}
		if _, err := current.report(harness.Activity{Sequence: 3, Revision: 2, State: harness.ActivityIdle, Detail: "Stop(fullyIdle=true)"}); err != nil {
			t.Fatal(err)
		}
		release()

		if _, err := current.report(harness.Activity{Sequence: 4, Revision: 2, State: harness.ActivityIdle}); err != nil {
			t.Fatal(err)
		}
		control, err := current.report(harness.Activity{Sequence: 5, Revision: 2, State: harness.ActivityIdle})
		if err != nil || !control.Shutdown {
			t.Fatalf("expected idle shutdown offer, got (%+v, %v)", control, err)
		}

		// Wait for unacknowledged shutdown warning timer to fire.
		deadline := time.Now().Add(time.Second)
		for !strings.Contains(out.String(), "idle shutdown acknowledgement timed out") {
			if time.Now().After(deadline) {
				t.Fatalf("acknowledgement timeout warning did not log:\n%s", out.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
		return decodeJSONLogs(t, out.String())
	}

	// At INFO: transitions, blocked call, stale warn, shutdown request, timeout warn; no debug heartbeat.
	infoRecords := runScenario(slog.LevelInfo)
	var sawTransition, sawBlocked, sawStaleWarn, sawShutdownReq, sawTimeoutWarn, sawHeartbeat bool
	for _, rec := range infoRecords {
		if rec.Component != "session" || rec.SessionID != 42 {
			t.Fatalf("record missing session context: %+v", rec)
		}
		switch rec.Msg {
		case "activity transition":
			if rec.State == string(harness.ActivityIdle) && rec.PrevState == string(harness.ActivityWorking) {
				sawTransition = true
			}
		case "idle shutdown blocked":
			if rec.PendingCount == 1 && strings.Contains(rec.PendingCalls, "/mcp/forgejo tools/call:create_issue") {
				sawBlocked = true
			}
		case "activity report rejected":
			if rec.Level == "WARN" && strings.Contains(rec.Err, "stale") {
				sawStaleWarn = true
			}
		case "requesting idle shutdown":
			sawShutdownReq = true
		case "idle shutdown acknowledgement timed out":
			if rec.Level == "WARN" && strings.Contains(rec.Err, "not acknowledged") {
				sawTimeoutWarn = true
			}
		case "activity heartbeat":
			sawHeartbeat = true
		}
	}
	if !sawTransition || !sawBlocked || !sawStaleWarn || !sawShutdownReq || !sawTimeoutWarn {
		t.Fatalf("INFO logs missing expected diagnostics (transition=%t blocked=%t stale=%t req=%t timeout=%t)",
			sawTransition, sawBlocked, sawStaleWarn, sawShutdownReq, sawTimeoutWarn)
	}
	if sawHeartbeat {
		t.Fatal("DEBUG activity heartbeat leaked into INFO logs")
	}

	// At DEBUG: heartbeat record is emitted.
	debugRecords := runScenario(slog.LevelDebug)
	for _, rec := range debugRecords {
		if rec.Level == "DEBUG" && rec.Msg == "activity heartbeat" {
			sawHeartbeat = true
			break
		}
	}
	if !sawHeartbeat {
		t.Fatal("DEBUG logs did not include activity heartbeat")
	}

	// At WARN: INFO records are filtered out while WARN records remain.
	warnRecords := runScenario(slog.LevelWarn)
	if len(warnRecords) == 0 {
		t.Fatal("WARN logs unexpectedly empty")
	}
	for _, rec := range warnRecords {
		if rec.Level != "WARN" && rec.Level != "ERROR" {
			t.Fatalf("WARN logger emitted %s record: %+v", rec.Level, rec)
		}
	}
}
