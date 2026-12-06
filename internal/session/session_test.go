package session

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexghr/pact/internal/state"
)

func TestManagedLaunchFailureCanResume(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// A real unreachable endpoint fails startup before any agent can run.
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "missing.sock"))
	store, err := OpenStore(t.Context(), filepath.Join(os.Getenv("XDG_STATE_HOME"), "pact", "sessions.db"))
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
	if _, err := Restore(t.Context(), store, session.ID, ""); err == nil {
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
	store, err := OpenStore(ctx, dbPath)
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

	if err := RecoverExecutions(ctx, store); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		sessionID  int64
		wantStatus string
		wantError  string
	}{
		{"unstarted", unstarted.ID, string(state.Interrupted), "before starting the agent container"},
		{"tracked unreachable", tracked.ID, string(state.StopUnconfirmed), "cannot verify agent container"},
		{"pre-tracking", preTracking.ID, string(state.StopUnconfirmed), "previous Pact version did not record"},
		{"missing metadata", missingMeta.ID, string(state.StopUnconfirmed), "agent container identity is missing"},
	}
	for _, tc := range cases {
		got, err := store.Session(ctx, tc.sessionID)
		if err != nil || got.Status != tc.wantStatus || !strings.Contains(got.Error, tc.wantError) {
			t.Fatalf("%s: session = (%+v, %v), want status=%s error containing %q", tc.name, got, err, tc.wantStatus, tc.wantError)
		}
	}
}
