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
	"github.com/alexghr/pact/internal/docker"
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

func TestNixCacheConfigAndAgentIsolation(t *testing.T) {
	// Empty and nil slices represent the same daemon configuration and must not
	// trigger spurious pact-nix recreation.
	if got, want := nixConfigHash(config.Nix{}, nixNetrc{}), nixConfigHash(config.Nix{
		Substituters:      []string{},
		TrustedPublicKeys: []string{},
	}, nixNetrc{}); got != want {
		t.Fatalf("nil vs empty nixConfigHash differed: %q != %q", got, want)
	}

	// Reordering substituters changes cache priority and must invalidate the hash.
	orderA := nixConfigHash(config.Nix{Substituters: []string{"https://a.example.com", "https://b.example.com"}}, nixNetrc{})
	orderB := nixConfigHash(config.Nix{Substituters: []string{"https://b.example.com", "https://a.example.com"}}, nixNetrc{})
	if orderA == orderB {
		t.Fatalf("reordered substituters produced identical hash %q", orderA)
	}

	// Moving a value across fields must not collide.
	inSubs := nixConfigHash(config.Nix{Substituters: []string{"https://a.example.com"}}, nixNetrc{})
	inKeys := nixConfigHash(config.Nix{TrustedPublicKeys: []string{"https://a.example.com"}}, nixNetrc{})
	if inSubs == inKeys {
		t.Fatalf("distinct nix fields produced identical hash %q", inSubs)
	}

	// Adding, removing, or rotating netrc contents invalidates the daemon hash,
	// while relocating an identical netrc file does not.
	noNetrc := nixConfigHash(config.Nix{}, nixNetrc{})
	netrcA := nixConfigHash(config.Nix{NetrcFile: "/tmp/a"}, nixNetrc{present: true, content: []byte("machine cache.example.com\npassword tok-a\n")})
	netrcAMoved := nixConfigHash(config.Nix{NetrcFile: "/tmp/b"}, nixNetrc{present: true, content: []byte("machine cache.example.com\npassword tok-a\n")})
	netrcB := nixConfigHash(config.Nix{NetrcFile: "/tmp/a"}, nixNetrc{present: true, content: []byte("machine cache.example.com\npassword tok-b\n")})
	if noNetrc == netrcA || netrcA == netrcB {
		t.Fatalf("netrc hash failed to distinguish absent/rotated credentials: none=%q a=%q b=%q", noNetrc, netrcA, netrcB)
	}
	if netrcA != netrcAMoved {
		t.Fatalf("relocated identical netrc produced different hash: %q != %q", netrcA, netrcAMoved)
	}

	// readNixNetrc follows symlinks (such as agenix secrets) and rejects
	// missing files, directories, and oversized files.
	if got, err := readNixNetrc(""); err != nil || got.present {
		t.Fatalf("readNixNetrc(\"\") = (%+v, %v), want absent without error", got, err)
	}
	dir := t.TempDir()
	realNetrc := filepath.Join(dir, "real-netrc")
	wantBytes := []byte("machine cache.example.com\npassword secret-token\n")
	if err := os.WriteFile(realNetrc, wantBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	linkNetrc := filepath.Join(dir, "netrc-link")
	if err := os.Symlink(realNetrc, linkNetrc); err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []string{realNetrc, linkNetrc} {
		got, err := readNixNetrc(candidate)
		if err != nil || !got.present || string(got.content) != string(wantBytes) {
			t.Fatalf("readNixNetrc(%q) = (%+v, %v), want present %q", candidate, got, err, wantBytes)
		}
	}
	if _, err := readNixNetrc(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("readNixNetrc(missing) succeeded, want error")
	}
	if _, err := readNixNetrc(dir); err == nil {
		t.Fatal("readNixNetrc(directory) succeeded, want error")
	}
	oversized := filepath.Join(dir, "oversized")
	if err := os.WriteFile(oversized, make([]byte, maxNixNetrcBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readNixNetrc(oversized); err == nil {
		t.Fatal("readNixNetrc(oversized) succeeded, want error")
	}

	// Daemon env references only the fixed container netrc path when present,
	// never exposing the host path or token value.
	nixCfg := config.Nix{
		Substituters:      []string{"https://cache.example.com/main", "https://devenv.cachix.org"},
		TrustedPublicKeys: []string{"cache.example.com-1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="},
		NetrcFile:         realNetrc,
	}
	daemonEnvWithNetrc := nixDaemonEnv(nixCfg, true)
	foundNetrcEnv := false
	for _, env := range daemonEnvWithNetrc {
		if env == "PACT_NIX_NETRC_FILE="+nixNetrcContainerPath {
			foundNetrcEnv = true
		}
		if strings.Contains(env, realNetrc) || strings.Contains(env, "secret-token") {
			t.Fatalf("daemon env leaked host netrc path or secret: %q", env)
		}
	}
	if !foundNetrcEnv {
		t.Fatalf("daemon env %v missing PACT_NIX_NETRC_FILE=%s", daemonEnvWithNetrc, nixNetrcContainerPath)
	}
	for _, env := range nixDaemonEnv(nixCfg, false) {
		if strings.HasPrefix(env, "PACT_NIX_NETRC_FILE=") {
			t.Fatalf("daemon env set PACT_NIX_NETRC_FILE when netrc is absent: %q", env)
		}
	}

	// Agent containers receive extra-substituters so client overrides preserve
	// global caches, but must never receive extra-trusted-public-keys (which
	// causes nix-daemon to warn for untrusted clients) or netrc credentials.
	var agent docker.ContainerConfig
	configureStorage(Nix{Volume: "pact-nix", Config: nixCfg}, &agent)

	wantSubEnv := "PACT_NIX_SUBSTITUTERS=https://cache.example.com/main https://devenv.cachix.org"
	foundSub := false
	for _, env := range agent.Env {
		if env == wantSubEnv {
			foundSub = true
		}
		if strings.HasPrefix(env, "PACT_NIX_TRUSTED_PUBLIC_KEYS=") || strings.HasPrefix(env, "PACT_NIX_NETRC_FILE=") {
			t.Fatalf("agent container received daemon-only Nix env: %q", env)
		}
	}
	if !foundSub {
		t.Fatalf("agent container env %v missing %q", agent.Env, wantSubEnv)
	}
	for _, mount := range agent.Mounts {
		if mount.Source == realNetrc || mount.Target == nixNetrcContainerPath {
			t.Fatalf("agent container received netrc mount: %+v", mount)
		}
	}

	// Idle detection excludes pact-nix itself and reports other volume users.
	selfID := strings.Repeat("a", 64)
	otherID := strings.Repeat("b", 64)
	if others := otherVolumeContainers([]string{selfID}, selfID); len(others) != 0 {
		t.Fatalf("otherVolumeContainers(only self) = %v, want empty", others)
	}
	if others := otherVolumeContainers([]string{selfID, otherID}, selfID); len(others) != 1 || others[0] != otherID {
		t.Fatalf("otherVolumeContainers(self + other) = %v, want [%s]", others, otherID)
	}
}

func TestNixCoordinatorSerializationAndReservations(t *testing.T) {
	ctx := t.Context()
	coord := newNixCoordinator()
	hashA := nixConfigHash(config.Nix{Substituters: []string{"https://a.example.com"}}, nixNetrc{})
	hashB := nixConfigHash(config.Nix{Substituters: []string{"https://b.example.com"}}, nixNetrc{})

	// 1. Concurrent preparations serialize on reconcile; a contender with a
	//    different config is rejected once the first reserves hashA.
	entered := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstErr := make(chan error, 1)
	var leaseA1 func()
	go func() {
		var err error
		leaseA1, err = coord.acquire(ctx, hashA, func(context.Context) error {
			close(entered)
			<-releaseFirst
			return nil
		})
		firstErr <- err
	}()
	<-entered

	// Waiting for reconciliation respects context cancellation.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := coord.acquire(cancelCtx, hashB, func(context.Context) error {
		t.Error("cancelled acquire ran prepare")
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled acquire err = %v, want context.Canceled", err)
	}

	contenderDone := make(chan error, 1)
	contenderPrepared := false
	go func() {
		_, err := coord.acquire(ctx, hashB, func(context.Context) error {
			contenderPrepared = true
			return nil
		})
		contenderDone <- err
	}()

	close(releaseFirst)
	if err := <-firstErr; err != nil {
		t.Fatalf("first acquire err = %v", err)
	}
	if err := <-contenderDone; err == nil || !strings.Contains(err.Error(), "active session or setup") {
		t.Fatalf("conflicting acquire err = %v, want active session or setup error", err)
	}
	if contenderPrepared {
		t.Fatal("conflicting acquire ran prepare while hashA was reserved")
	}

	// 2. A second reservation for the same config succeeds; double-releasing the
	//    first must not clear the second reservation.
	leaseA2, err := coord.acquire(ctx, hashA, func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("matching acquire err = %v", err)
	}
	leaseA1()
	leaseA1()
	if _, err := coord.acquire(ctx, hashB, func(context.Context) error {
		t.Error("conflicting acquire ran prepare while second hashA reservation was held")
		return nil
	}); err == nil {
		t.Fatal("conflicting acquire succeeded while second hashA reservation was held")
	}

	// 3. Releasing all reservations allows switching to hashB, and a failed
	//    prepare leaves no stale reservation behind.
	leaseA2()
	if _, err := coord.acquire(ctx, hashB, func(context.Context) error {
		return errors.New("boom")
	}); err == nil {
		t.Fatal("failing prepare unexpectedly succeeded")
	}
	if coord.activeCount() != 0 {
		t.Fatalf("activeCount after failed prepare = %d, want 0", coord.activeCount())
	}

	leaseB, err := coord.acquire(ctx, hashB, func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("acquire hashB after idle err = %v", err)
	}

	// 4. Session.Cleanup and Setup.Close release reservations idempotently.
	store, err := state.Open(ctx, filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	rec, err := store.CreateSession(ctx, state.Workspace{Path: t.TempDir(), Status: state.WorkspaceReady}, state.Session{Backend: harness.Pi}, 0)
	if err != nil {
		t.Fatal(err)
	}
	leaseB2, err := coord.acquire(ctx, hashB, func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("second hashB acquire err = %v", err)
	}
	sess := &Session{store: store, Record: rec, nix: Nix{release: leaseB}}
	setup := &Setup{nix: Nix{release: leaseB2}}
	if err := sess.Cleanup(nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := sess.Cleanup(nil, ""); err != nil {
		t.Fatal(err)
	}
	if coord.activeCount() != 1 {
		t.Fatalf("activeCount after session cleanup = %d, want 1 (setup still active)", coord.activeCount())
	}
	setup.Close()
	setup.Close()
	if coord.activeCount() != 0 {
		t.Fatalf("activeCount after setup close = %d, want 0", coord.activeCount())
	}
}
