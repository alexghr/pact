package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/state"
)

func TestManagedLaunchFailureCanResume(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// A real unreachable endpoint fails startup before any agent can run.
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "missing.sock"))
	store, err := state.Open(t.Context(), filepath.Join(os.Getenv("XDG_STATE_HOME"), "pact", "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := New(t.Context(), store, t.TempDir(), Options{Title: "Investigate deployment errors", Model: "saved", Capabilities: state.Capabilities{DIND: true, HostNetwork: true}}); err == nil {
		t.Fatal("launch succeeded without Docker")
	}
	sessions, err := store.Sessions(t.Context(), state.SessionFilter{})
	if err != nil || len(sessions) != 1 || sessions[0].Status != "startupFailed" || !sessions[0].WorkspaceManaged {
		t.Fatalf("failed managed launch lost its session: %+v, %v", sessions, err)
	}
	session := sessions[0]
	file := filepath.Join(session.Workspace, "unfinished")
	if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(t.Context(), store, session.ID, RestoreOptions{}); err == nil {
		t.Fatal("resume succeeded without Docker")
	}
	after, err := store.Session(t.Context(), session.ID)
	if err != nil || after.Storage != session.Storage || after.Workspace != session.Workspace {
		t.Fatalf("resume changed retained environment: %+v, %v", after, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "keep" {
		t.Fatalf("failed resume changed workspace files: %q, %v", data, err)
	}
}

func TestRecoverExecutionsOutcomes(t *testing.T) {
	ctx := t.Context()
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "missing.sock"))

	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	store, err := state.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 1. Unstarted execution (never crossed RecordExecutionRuntime).
	unstarted, err := store.CreateSession(ctx, state.Workspace{Path: t.TempDir(), Status: "ready"}, state.Session{Backend: "pi"}, 0)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Tracked execution whose Docker engine is unreachable.
	tracked, err := store.CreateSession(ctx, state.Workspace{Path: t.TempDir(), Status: "ready"}, state.Session{Backend: "pi"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordExecutionRuntime(ctx, tracked.ExecutionID, "old-engine", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if err := store.StartExecution(ctx, tracked.ExecutionID); err != nil {
		t.Fatal(err)
	}

	// 3. Pre-tracking execution (docker_engine IS NULL, simulating upgrade from before 0022).
	preTracking, err := store.CreateSession(ctx, state.Workspace{Path: t.TempDir(), Status: "ready"}, state.Session{Backend: "pi"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.ExecContext(ctx, "UPDATE executions SET docker_engine = NULL, status = 'running' WHERE id = ?", preTracking.ExecutionID); err != nil {
		t.Fatal(err)
	}

	// 4. stopUnconfirmed execution lacking recorded container metadata must stay stopUnconfirmed.
	missingMeta, err := store.CreateSession(ctx, state.Workspace{Path: t.TempDir(), Status: "ready"}, state.Session{Backend: "pi"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, missingMeta.ExecutionID, state.StopUnconfirmed, 1, "remove failed", ""); err != nil {
		t.Fatal(err)
	}

	if err := RecoverExecutions(ctx, store, nil); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		sessionID  int64
		wantStatus state.ExecutionStatus
		wantError  string
	}{
		{"unstarted", unstarted.ID, state.Interrupted, "before starting the agent container"},
		{"tracked unreachable", tracked.ID, state.StopUnconfirmed, "cannot verify agent container"},
		{"pre-tracking", preTracking.ID, state.StopUnconfirmed, "previous Pact version did not record"},
		{"missing metadata", missingMeta.ID, state.StopUnconfirmed, "agent container identity is missing"},
	}
	for _, tc := range cases {
		got, err := store.Session(ctx, tc.sessionID)
		if err != nil || got.Status != tc.wantStatus || !strings.Contains(got.Error, tc.wantError) {
			t.Fatalf("%s: session = (%+v, %v), want status=%s error containing %q", tc.name, got, err, tc.wantStatus, tc.wantError)
		}
	}
}

func TestLaunchSystemPrompt(t *testing.T) {
	ctx := t.Context()
	store, err := state.Open(ctx, filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	create := func(title string, backend harness.Name, inboxID int64) state.Session {
		t.Helper()
		rec, err := store.CreateSession(ctx, state.Workspace{Path: t.TempDir(), Status: state.WorkspaceReady}, state.Session{
			Title: title, Backend: backend,
		}, inboxID)
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}

	t.Run("regular untitled session omits default title", func(t *testing.T) {
		rec := create("", "pi", 0)
		s := &Session{store: store, Record: rec}
		got, err := s.launchSystemPrompt(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := "# Pact session\n\n- Session ID: " + strconv.FormatInt(rec.ID, 10) +
			"\n- Resume: `pact resume " + strconv.FormatInt(rec.ID, 10) + "`\n- Harness: pi"
		if got != want {
			t.Fatalf("got:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("regular titled session normalizes multiline title", func(t *testing.T) {
		rec := create("  Fix\n# Injected\tbug  ", "claude", 0)
		s := &Session{store: store, Record: rec}
		got, err := s.launchSystemPrompt(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(got, "- Title: Fix # Injected bug") || strings.Contains(got, "\n# Injected") {
			t.Fatalf("unexpected multiline title prompt:\n%s", got)
		}
	})

	t.Run("interactive chief appends session metadata after role prompt", func(t *testing.T) {
		rec := create("Chief session", "agy", 0)
		s := &Session{store: store, Record: rec, profile: state.InboxTargetChief, systemPrompt: "# Chief of Staff\n\nManage staff.\n"}
		got, err := s.launchSystemPrompt(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := "# Chief of Staff\n\nManage staff.\n\n# Pact session\n\n- Session ID: " + strconv.FormatInt(rec.ID, 10) +
			"\n- Resume: `pact resume " + strconv.FormatInt(rec.ID, 10) + "`\n- Harness: agy\n- Role: chief\n- Title: Chief session"
		if got != want {
			t.Fatalf("got:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("interactive staff appends session metadata after staff prompt", func(t *testing.T) {
		rec := create("Staff ada session", "pi", 0)
		s := &Session{store: store, Record: rec, profile: "ada", systemPrompt: "Review carefully."}
		got, err := s.launchSystemPrompt(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := "Review carefully.\n\n# Pact session\n\n- Session ID: " + strconv.FormatInt(rec.ID, 10) +
			"\n- Resume: `pact resume " + strconv.FormatInt(rec.ID, 10) + "`\n- Harness: pi\n- Staff: ada\n- Title: Staff ada session"
		if got != want {
			t.Fatalf("got:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("inbox staff and chief sessions include inbox item and preserve it on resume", func(t *testing.T) {
		chiefItemID, err := store.AddManualSignal(ctx, "Triage release", "")
		if err != nil {
			t.Fatal(err)
		}
		claimedChief, ok, err := store.ClaimInbox(ctx, state.InboxTargetChief)
		if err != nil || !ok || claimedChief.ID != chiefItemID {
			t.Fatalf("ClaimInbox(chief) = (%+v, %v, %v)", claimedChief, ok, err)
		}
		chiefRec := create("Chief triage item "+strconv.FormatInt(chiefItemID, 10), "agy", chiefItemID)

		staffItemID, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
			Target: "ada", Source: state.InboxSourceChief, Text: "Implement feature",
		})
		if err != nil {
			t.Fatal(err)
		}
		claimedStaff, ok, err := store.ClaimInbox(ctx, "ada")
		if err != nil || !ok || claimedStaff.ID != staffItemID {
			t.Fatalf("ClaimInbox(ada) = (%+v, %v, %v)", claimedStaff, ok, err)
		}
		staffRec := create("Staff ada item "+strconv.FormatInt(staffItemID, 10), "claude", staffItemID)

		// Initial chief triage launch.
		chiefSess := &Session{store: store, Record: chiefRec, profile: state.InboxTargetChief, systemPrompt: "# Chief of Staff\n\nTriage."}
		gotChief, err := chiefSess.launchSystemPrompt(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"# Chief of Staff",
			"- Session ID: " + strconv.FormatInt(chiefRec.ID, 10),
			"- Resume: `pact resume " + strconv.FormatInt(chiefRec.ID, 10) + "`",
			"- Harness: agy",
			"- Role: chief",
			"- Inbox item: #" + strconv.FormatInt(chiefItemID, 10),
		} {
			if !strings.Contains(gotChief, want) {
				t.Fatalf("chief prompt missing %q:\n%s", want, gotChief)
			}
		}

		// Resumed staff inbox session recovers staff name and inbox item from SQLite
		// even when RestoreOptions.Profile is empty (e.g. staff removed from config)
		// or the workspace now maps to another staff member, and does not duplicate
		// the session section.
		restored, err := restoreRecord(ctx, store, staffRec.ID)
		if err != nil {
			t.Fatal(err)
		}
		wantResumed := "# Pact session\n\n- Session ID: " + strconv.FormatInt(staffRec.ID, 10) +
			"\n- Resume: `pact resume " + strconv.FormatInt(staffRec.ID, 10) + "`\n- Harness: claude\n- Staff: ada\n- Title: Staff ada item " +
			strconv.FormatInt(staffItemID, 10) + "\n- Inbox item: #" + strconv.FormatInt(staffItemID, 10)
		for _, workspaceProfile := range []string{"", "bob"} {
			resumedStaff := &Session{store: store, Record: restored, profile: workspaceProfile}
			gotResumed, err := resumedStaff.launchSystemPrompt(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if gotResumed != wantResumed {
				t.Fatalf("resumed staff prompt (workspace profile %q):\n%s\nwant:\n%s", workspaceProfile, gotResumed, wantResumed)
			}
			if strings.Contains(gotResumed, "bob") {
				t.Fatalf("resumed staff prompt leaked workspace profile bob:\n%s", gotResumed)
			}
			if strings.Count(gotResumed, "# Pact session") != 1 {
				t.Fatalf("resumed prompt duplicated session section:\n%s", gotResumed)
			}
		}
	})
}

func TestStartupTimeoutAndPreReadyCleanupStatus(t *testing.T) {
	ctx := t.Context()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "missing.sock"))

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := config.InitEmptyConfig(configPath); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(ctx, filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	newSession := func() *Session {
		t.Helper()
		rec, err := store.CreateSession(ctx, state.Workspace{Path: t.TempDir(), Status: state.WorkspaceReady}, state.Session{Backend: harness.Pi}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return &Session{store: store, Record: rec, configPath: configPath}
	}

	// 1. A startup timeout cause (wrapping ErrStartupTimeout and DeadlineExceeded)
	//    must record startupFailed rather than interrupted.
	timeoutSess := newSession()
	timeoutCtx, cancelTimeout := context.WithCancelCause(ctx)
	cancelTimeout(fmt.Errorf("chief %w after 15m0s: %w", ErrStartupTimeout, context.DeadlineExceeded))
	runErr := timeoutSess.StartTerminal(timeoutCtx, Terminal{
		Report: func(harness.Activity) (harness.Control, error) { return harness.Control{}, nil },
	})
	if err := timeoutSess.Cleanup(runErr, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Session(ctx, timeoutSess.Record.ID); err != nil || got.Status != state.StartupFailed {
		t.Fatalf("timeout startup session = (%+v, %v), want startupFailed", got, err)
	}

	// 2. Daemon cancellation (non-deadline) records interrupted.
	cancelSess := newSession()
	cancelCtx, cancelDaemon := context.WithCancel(ctx)
	cancelDaemon()
	runErr = cancelSess.StartTerminal(cancelCtx, Terminal{
		Report: func(harness.Activity) (harness.Control, error) { return harness.Control{}, nil },
	})
	if err := cancelSess.Cleanup(runErr, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Session(ctx, cancelSess.Record.ID); err != nil || got.Status != state.Interrupted {
		t.Fatalf("cancelled startup session = (%+v, %v), want interrupted", got, err)
	}

	// 3. Container started with activity bridge: failing before agent ready
	//    records startupFailed; failing after agent ready records failed.
	preReady := newSession()
	preReady.started = true
	preReady.hasActivityBridge = true
	if err := preReady.Cleanup(errors.New("nix shell exited 1"), ""); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Session(ctx, preReady.Record.ID); err != nil || got.Status != state.StartupFailed {
		t.Fatalf("pre-ready container failure = (%+v, %v), want startupFailed", got, err)
	}

	postReady := newSession()
	postReady.started = true
	postReadyTerm := Terminal{
		Report: func(harness.Activity) (harness.Control, error) { return harness.Control{}, nil },
	}
	_, stopPostReady := postReady.configureReadiness(ctx, &postReadyTerm)
	if _, err := postReadyTerm.Report(harness.Activity{Sequence: 1, Revision: 1, State: harness.ActivityWorking}); err != nil {
		t.Fatal(err)
	}
	stopPostReady()
	if err := postReady.Cleanup(errors.New("agent crashed"), ""); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Session(ctx, postReady.Record.ID); err != nil || got.Status != state.Failed {
		t.Fatalf("post-ready container failure = (%+v, %v), want failed", got, err)
	}

	// 4. Automated inbox runs that exit cleanly (exit 0) before readiness must
	//    record startupFailed and not complete undelivered staff work, while
	//    preserving interruption, unconfirmed-stop, and manual-session behavior.
	newStaffRun := func(text string) (*Session, int64) {
		t.Helper()
		itemID, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
			Target: "ada", Source: state.InboxSourceChief, Text: text,
		})
		if err != nil {
			t.Fatal(err)
		}
		claimed, ok, err := store.ClaimInbox(ctx, "ada")
		if err != nil || !ok || claimed.ID != itemID {
			t.Fatalf("ClaimInbox(ada) = (%+v, %v, %v)", claimed, ok, err)
		}
		rec, err := store.CreateSession(ctx, state.Workspace{Path: t.TempDir(), Status: state.WorkspaceReady}, state.Session{Backend: harness.Pi}, itemID)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.StartExecution(ctx, rec.ExecutionID); err != nil {
			t.Fatal(err)
		}
		return &Session{
			store:             store,
			Record:            rec,
			configPath:        configPath,
			inboxItemID:       itemID,
			started:           true,
			hasActivityBridge: true,
		}, itemID
	}

	cleanPreReady, cleanItemID := newStaffRun("Undelivered clean exit")
	if err := cleanPreReady.Cleanup(nil, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Session(ctx, cleanPreReady.Record.ID); err != nil || got.Status != state.StartupFailed {
		t.Fatalf("pre-ready clean exit session = (%+v, %v), want startupFailed", got, err)
	}
	if got, err := store.InboxItem(ctx, cleanItemID); err != nil || got.Status != state.InboxStatusFailed || got.DeliveredAt != 0 {
		t.Fatalf("pre-ready clean exit inbox item = (%+v, %v), want failed with delivered_at=0", got, err)
	}

	interruptedPreReady, interruptedItemID := newStaffRun("Interrupted before ready")
	interruptedPreReady.interrupted = true
	if err := interruptedPreReady.Cleanup(nil, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Session(ctx, interruptedPreReady.Record.ID); err != nil || got.Status != state.Interrupted {
		t.Fatalf("interrupted pre-ready clean exit session = (%+v, %v), want interrupted", got, err)
	}
	if got, err := store.InboxItem(ctx, interruptedItemID); err != nil || got.Status != state.InboxStatusInterrupted {
		t.Fatalf("interrupted pre-ready clean exit inbox item = (%+v, %v), want interrupted", got, err)
	}

	unconfirmedPreReady, unconfirmedItemID := newStaffRun("Unconfirmed stop before ready")
	unconfirmedPreReady.containerID = "missing-container"
	if err := unconfirmedPreReady.Cleanup(nil, ""); err == nil {
		t.Fatal("Cleanup with unreachable Docker remove unexpectedly succeeded")
	}
	if got, err := store.Session(ctx, unconfirmedPreReady.Record.ID); err != nil || got.Status != state.StopUnconfirmed {
		t.Fatalf("unconfirmed pre-ready session = (%+v, %v), want stopUnconfirmed", got, err)
	}
	if got, err := store.InboxItem(ctx, unconfirmedItemID); err != nil || got.Status != state.InboxStatusRunning {
		t.Fatalf("unconfirmed pre-ready inbox item = (%+v, %v), want running", got, err)
	}

	manualPreReady := newSession()
	manualPreReady.started = true
	manualPreReady.hasActivityBridge = true
	if err := manualPreReady.Cleanup(nil, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Session(ctx, manualPreReady.Record.ID); err != nil || got.Status != state.Succeeded {
		t.Fatalf("manual pre-ready clean exit session = (%+v, %v), want succeeded", got, err)
	}

	// 5. Late readiness signals (binding or activity) arriving after the startup
	//    timeout cancels the run must not reclassify the execution as failed.
	lateSess := newSession()
	lateSess.started = true
	lateCtx, cancelLate := context.WithCancelCause(ctx)
	var readyCalls int
	lateTerm := Terminal{
		AgentReady: func() { readyCalls++ },
		Report:     func(harness.Activity) (harness.Control, error) { return harness.Control{}, nil },
	}
	markReady, stopLate := lateSess.configureReadiness(lateCtx, &lateTerm)
	bindingServer := httptest.NewServer(sessionBinding(store, lateSess.Record.ExecutionID, markReady))
	defer bindingServer.Close()

	startupTimeoutErr := fmt.Errorf("chief %w after 15m0s: %w", ErrStartupTimeout, context.DeadlineExceeded)
	cancelLate(startupTimeoutErr)
	stopLate()

	resp, err := http.Post(bindingServer.URL, "application/json", strings.NewReader(`{"backendRef":"late-conv","initialPrompt":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("binding status = %d, want %d", resp.StatusCode, http.StatusNoContent)
	}
	if _, err := lateTerm.Report(harness.Activity{Sequence: 1, Revision: 1, State: harness.ActivityWorking}); err != nil {
		t.Fatal(err)
	}
	if readyCalls != 0 {
		t.Fatalf("AgentReady called %d times after startup timeout, want 0", readyCalls)
	}
	if err := lateSess.Cleanup(context.Cause(lateCtx), ""); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Session(ctx, lateSess.Record.ID); err != nil || got.Status != state.StartupFailed {
		t.Fatalf("late-ready startup timeout session = (%+v, %v), want startupFailed", got, err)
	}

	// Even if a readiness signal won the race right as the startup timer fired,
	// ErrStartupTimeout remains authoritative over post-boot classification.
	racedSess := newSession()
	racedSess.started = true
	racedSess.hasActivityBridge = true
	racedSess.startupState.Store(startupReady)
	if err := racedSess.Cleanup(startupTimeoutErr, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Session(ctx, racedSess.Record.ID); err != nil || got.Status != state.StartupFailed {
		t.Fatalf("raced startup timeout session = (%+v, %v), want startupFailed", got, err)
	}
}
