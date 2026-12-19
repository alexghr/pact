package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/session"
	"github.com/alexghr/pact/internal/state"
	"go.yaml.in/yaml/v4"
)

func TestStartStaffProfile(t *testing.T) {
	ctx := t.Context()
	path, startup, store := newInboxTestEnv(t, nil)
	scheduler := newTestInboxScheduler(startup, store)

	// Profiles added after daemon startup must be available to new requests.
	cfg := startup
	cfg.Staff = map[string]config.Staff{
		"Bob": {Harness: "pi", Model: "staff-model", Effort: "high", Prompt: "  Review carefully.\n"},
		"Amy": {},
	}
	writeHostConfig(t, path, cfg)
	fresh, err := validateSessionConfig(startup, path)
	if err != nil {
		t.Fatal(err)
	}

	opts, err := scheduler.prepareStart(ctx, fresh, request{Staff: "Bob", Options: &session.Options{}})
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(fresh.WorkspaceRoot, "staff", "Bob")
	info, err := os.Stat(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 || opts.Workspace != workspace {
		t.Fatalf("staff workspace = %s (%v), want private directory %s", opts.Workspace, info.Mode(), workspace)
	}
	if opts.Backend != "pi" || opts.Model != "staff-model" || opts.Effort != "high" ||
		opts.Profile != "Bob" || opts.SystemPrompt != "Review carefully." || opts.Title != "Staff Bob session" {
		t.Fatalf("staff profile options = %+v", opts)
	}

	for _, tc := range []struct {
		name                  string
		opts                  session.Options
		wantModel, wantEffort string
	}{
		{"explicit settings", session.Options{Model: "override", Effort: "low"}, "override", "low"},
		{"switched harness", session.Options{Backend: "agy"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := scheduler.prepareStart(t.Context(), fresh, request{Staff: "Bob", Options: &tc.opts})
			if err != nil || got.Model != tc.wantModel || got.Effort != tc.wantEffort ||
				(tc.opts.Backend != "" && got.Backend != tc.opts.Backend) {
				t.Fatalf("profile overrides = %+v, %v", got, err)
			}
		})
	}

	for _, tc := range []struct {
		req  request
		want string
	}{
		{request{Staff: "bob", Options: &session.Options{}}, `unknown staff "bob" (configured staff: Amy, Bob)`},
		{request{Staff: "../Bob", Options: &session.Options{}}, "invalid staff name"},
		{request{Chief: true, Options: &session.Options{}}, "requires a configured chief"},
		{request{Staff: "Bob", Chief: true, Options: &session.Options{}}, "mutually exclusive"},
		{request{Staff: "Bob", Options: &session.Options{Workspace: workspace}}, "mutually exclusive"},
		{request{Chief: true, Options: &session.Options{Workspace: workspace}}, "mutually exclusive"},
	} {
		if _, err := scheduler.prepareStart(ctx, fresh, tc.req); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("prepareStart(%+v) error = %v, want %q", tc.req, err, tc.want)
		}
	}
}

func TestRolePermissionsInheritance(t *testing.T) {
	ctx := t.Context()
	path, startup, store := newInboxTestEnv(t, nil)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString(`
permissions:
  mcp:
    allow: &default_mcp
      forgejo: ['^get_issue$']
    ask:
      forgejo: ['^create_']
  commands:
    ask: ['\bgit\b.*\bpush\b']
staff:
  amy: {}
  bob:
    permissions:
      mcp:
        allow: {}
      commands:
        ask: []
  lexy:
    permissions:
      mcp:
        allow:
          <<: *default_mcp
          alerts: ['.*']
          forgejo: []
`)
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
	profiles, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := newTestInboxScheduler(startup, store)
	for _, tc := range []struct {
		name                    string
		forgejo, alerts, askCmd bool
	}{
		{"amy", true, false, true},
		{"bob", false, false, false},
		{"lexy", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(perms *harness.Permissions) {
				t.Helper()
				if perms == nil {
					t.Fatalf("missing resolved permissions for %s", tc.name)
				}
				matcher, err := harness.CompilePermissions(*perms)
				if err != nil {
					t.Fatal(err)
				}
				if matcher.AllowsMCPServer("forgejo") != tc.forgejo ||
					matcher.AllowsMCPServer("alerts") != tc.alerts ||
					(tc.forgejo && (!matcher.AllowsMCP("forgejo", "get_issue") || matcher.AllowsMCP("forgejo", "delete_repo"))) ||
					(matcher.EvaluateCommand("git push") == harness.PermissionAsk) != tc.askCmd ||
					matcher.EvaluateMCP("forgejo", "create_issue") != harness.PermissionAsk {
					t.Fatalf("unexpected permissions for %s: %+v", tc.name, *perms)
				}
			}
			named, err := scheduler.prepareStart(ctx, profiles, request{Staff: tc.name, Options: &session.Options{}})
			if err != nil {
				t.Fatal(err)
			}
			check(named.Permissions)
			manual, err := scheduler.prepareStart(ctx, profiles, request{Options: &session.Options{Workspace: named.Workspace}})
			if err != nil {
				t.Fatal(err)
			}
			check(manual.Permissions)
			inbox, err := staffSessionOptions(profiles, state.InboxItem{Target: tc.name}, profiles.Staff[tc.name], store)
			if err != nil {
				t.Fatal(err)
			}
			check(inbox.Permissions)
		})
	}
}

func TestResumeSelectsLiveOrSavedSession(t *testing.T) {
	store, err := state.Open(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	saved, err := store.CreateSession(t.Context(), state.Workspace{Path: t.TempDir(), Status: "ready"}, state.Session{Backend: "pi"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	current := newLiveSession()
	sessions := map[int64]*liveSession{saved.ID: current}
	for _, id := range []int64{saved.ID, 0} {
		selected, live, err := resumeTarget(t.Context(), store, sessions, id)
		if err != nil || selected.ID != saved.ID || live != current {
			t.Fatalf("resume %d did not reuse active run: %+v, %p, %v", id, selected, live, err)
		}
	}
	scheduler := inboxScheduler{store: store, sessions: sessions}
	for _, id := range []int64{saved.ID, 0} {
		selected, live, err := scheduler.provision(t.Context(), config.HostConfig{}, request{SessionID: id})
		if err != nil || selected != saved.ID || live != current {
			t.Fatalf("attach %d did not join active run: %d, %p, %v", id, selected, live, err)
		}
	}
	close(current.done)
	// Before FinishExecution commits, resume and attach must reject the unowned run
	// even while the finished liveSession remains in the in-memory registry.
	if _, _, err := resumeTarget(t.Context(), store, sessions, saved.ID); err == nil || !strings.Contains(err.Error(), "unconfirmed stop") {
		t.Fatalf("resume with unfinished execution = %v, want unconfirmed stop", err)
	}
	if _, live, err := scheduler.provision(t.Context(), config.HostConfig{}, request{SessionID: saved.ID}); err != nil || live != nil {
		t.Fatalf("attach with finished liveSession = (%p, %v), want (nil, nil)", live, err)
	}
	if err := closedSessionError(t.Context(), store, saved.ID); err == nil || !strings.Contains(err.Error(), "unconfirmed stop") {
		t.Fatalf("attach with unfinished execution = %v, want unconfirmed stop", err)
	}

	if err := store.FinishExecution(t.Context(), saved.ExecutionID, state.Succeeded, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	// Attach without an ID selects the stopped session and reports it instead of restoring it.
	if selected, live, err := scheduler.provision(t.Context(), config.HostConfig{}, request{}); err != nil || selected != saved.ID || live != nil {
		t.Fatalf("attach to stopped last session = (%d, %p, %v), want (%d, nil, nil)", selected, live, err, saved.ID)
	}
	if err := closedSessionError(t.Context(), store, saved.ID); err == nil || !strings.Contains(err.Error(), "is stopped") {
		t.Fatalf("attach to stopped session = %v, want stopped", err)
	}
	for _, owned := range []map[int64]*liveSession{sessions, nil} {
		selected, live, err := resumeTarget(t.Context(), store, owned, saved.ID)
		if err != nil || selected.ID != saved.ID || live != nil {
			t.Fatalf("completed or previously owned session cannot restore: %+v, %p, %v", selected, live, err)
		}
	}

	// An older stopUnconfirmed execution behind a newer succeeded execution must
	// still block both resume and attach, surface the blocking execution ID and
	// error detail, and omit restart advice when runtime metadata is missing.
	older, err := store.CreateSession(t.Context(), state.Workspace{Path: t.TempDir(), Status: "ready"}, state.Session{Backend: "pi"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite3", store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.ExecContext(t.Context(), "UPDATE executions SET docker_engine = NULL, status = 'stopUnconfirmed', error = 'legacy run' WHERE id = ?", older.ExecutionID); err != nil {
		t.Fatal(err)
	}
	newerExec, err := store.CreateExecution(t.Context(), older.ID, older.Settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(t.Context(), newerExec, state.Succeeded, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	for name, checkErr := range map[string]error{
		"resume": func() error { _, _, err := resumeTarget(t.Context(), store, nil, older.ID); return err }(),
		"attach": closedSessionError(t.Context(), store, older.ID),
	} {
		if checkErr == nil || !strings.Contains(checkErr.Error(), "unconfirmed stop") ||
			!strings.Contains(checkErr.Error(), fmt.Sprintf("execution %d", older.ExecutionID)) ||
			!strings.Contains(checkErr.Error(), "legacy run") ||
			strings.Contains(checkErr.Error(), "restarting the daemon") {
			t.Fatalf("%s with older pre-tracking stopUnconfirmed = %v", name, checkErr)
		}
	}
}

func TestDaemonSocketLifecycle(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", shortRuntimeDir(t))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := config.InitEmptyConfig(configPath); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	socket, stop := serveTestDaemon(t, cfg)

	// A contender using this runtime directory must leave the listener usable.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := Serve(ctx, cfg, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("second daemon took over a live socket")
	}
	for _, id := range []int64{0, 999} {
		resume, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		_ = resume.SetDeadline(time.Now().Add(time.Second))
		if err := json.NewEncoder(resume).Encode(request{ResumeID: &id, ConfigPath: configPath, Detach: true}); err != nil {
			t.Fatal(err)
		}
		var result response
		err = json.NewDecoder(resume).Decode(&result)
		_ = resume.Close()
		if err != nil {
			t.Fatal(err)
		}
		want := "no sessions to resume"
		if id != 0 {
			want = "unknown session 999"
		}
		if !strings.Contains(result.Error, want) {
			t.Fatalf("resume %d without a saved session: %+v", id, result)
		}
	}
	attach, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	_ = attach.SetDeadline(time.Now().Add(time.Second))
	if err := json.NewEncoder(attach).Encode(request{}); err != nil {
		t.Fatal(err)
	}
	var attached response
	err = json.NewDecoder(attach).Decode(&attached)
	_ = attach.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(attached.Error, "no sessions to attach") {
		t.Fatalf("attach without a saved session: %+v", attached)
	}
	otherPath := filepath.Join(t.TempDir(), "config.yaml")
	other := cfg
	other.DatabasePath = filepath.Join(t.TempDir(), "other.db")
	other.WorkspaceRoot = filepath.Join(t.TempDir(), "workspaces")
	data, err := yaml.Dump(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	id := int64(0)
	for _, req := range []request{
		{Options: &session.Options{ConfigPath: otherPath}, Detach: true},
		{ResumeID: &id, ConfigPath: otherPath, Detach: true},
	} {
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		if err := json.NewEncoder(conn).Encode(req); err != nil {
			t.Fatal(err)
		}
		var result response
		err = json.NewDecoder(conn).Decode(&result)
		_ = conn.Close()
		if err != nil || !strings.Contains(result.Error, "restart it with pact --config") {
			t.Fatalf("mismatched storage config: %+v, %v", result, err)
		}
	}
	for _, path := range []string{other.DatabasePath, other.WorkspaceRoot} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("rejected request created storage at %s: %v", path, err)
		}
	}
	// A client that has not sent its command must not prevent daemon shutdown.
	pending, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Close()
	stop()
}

func TestDaemonRecoversInboxAndLocksCatalogue(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", shortRuntimeDir(t))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "missing.sock"))
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := config.InitEmptyConfig(configPath); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store, err := state.Open(ctx, cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	chiefID, err := store.AddManualSignal(ctx, "The build took 40 minutes.", "")
	if err != nil {
		t.Fatal(err)
	}
	lexyID, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
		Target: "lexy",
		Source: state.InboxSourceManual,
		Text:   "Investigate the build time.",
	})
	if err != nil {
		t.Fatal(err)
	}
	unstartedID, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
		Target: "bob",
		Source: state.InboxSourceManual,
		Text:   "Compare previous build timings.",
	})
	if err != nil {
		t.Fatal(err)
	}
	queuedID, err := store.AddManualSignal(ctx, "A second build was also slow.", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimInbox(ctx, state.InboxTargetChief); err != nil || !ok {
		t.Fatalf("claim chief: %v, %v", ok, err)
	}
	if _, ok, err := store.ClaimInbox(ctx, "lexy"); err != nil || !ok {
		t.Fatalf("claim lexy: %v, %v", ok, err)
	}
	if _, ok, err := store.ClaimInbox(ctx, "bob"); err != nil || !ok {
		t.Fatalf("claim bob: %v, %v", ok, err)
	}

	// A launched staff run and a run that never crossed the start boundary both
	// look unfinished in the catalogue, but only the former may still be live.
	lexySess, err := store.CreateSession(ctx, state.Workspace{Path: t.TempDir(), Status: "ready"}, state.Session{Backend: "pi"}, lexyID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordExecutionRuntime(ctx, lexySess.ExecutionID, "old-engine", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if err := store.StartExecution(ctx, lexySess.ExecutionID); err != nil {
		t.Fatal(err)
	}
	unstartedSess, err := store.CreateSession(ctx, state.Workspace{Path: t.TempDir(), Status: "ready"}, state.Session{Backend: "pi"}, unstartedID)
	if err != nil {
		t.Fatal(err)
	}
	socket, stop := serveTestDaemon(t, cfg)

	for id, want := range map[int64]state.ExecutionStatus{
		lexySess.ID:      state.StopUnconfirmed,
		unstartedSess.ID: state.Interrupted,
	} {
		run, err := store.Session(ctx, id)
		if err != nil || run.Status != want || run.Error == "" {
			t.Fatalf("session %d after startup: %+v, %v", id, run, err)
		}
	}

	// Both resume and attach over the daemon socket reject a stopUnconfirmed session.
	send := func(req request) response {
		t.Helper()
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if err := json.NewEncoder(conn).Encode(req); err != nil {
			t.Fatal(err)
		}
		var reply response
		if err := json.NewDecoder(conn).Decode(&reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	if reply := send(request{ResumeID: &lexySess.ID, ConfigPath: configPath, Detach: true}); !strings.Contains(reply.Error, "unconfirmed stop") {
		t.Fatalf("resume of possibly live staff session: %+v", reply)
	}
	if reply := send(request{SessionID: lexySess.ID}); !strings.Contains(reply.Error, "unconfirmed stop") {
		t.Fatalf("attach of possibly live staff session: %+v", reply)
	}

	// Unlinked and confirmed-stopped items become interrupted; the unverifiable
	// staff item stays running to keep its target queue blocked.
	for id, want := range map[int64]state.InboxStatus{
		chiefID:     state.InboxStatusInterrupted,
		lexyID:      state.InboxStatusRunning,
		unstartedID: state.InboxStatusInterrupted,
		queuedID:    state.InboxStatusQueued,
	} {
		item, err := store.InboxItem(ctx, id)
		if err != nil || item.Status != want {
			t.Fatalf("after startup want %s: %+v, %v", want, item, err)
		}
	}
	// Claim a fresh item while the daemon owns the catalogue.
	// A second daemon in another runtime directory must fail to lock and leave it untouched.
	claimed, ok, err := store.ClaimInbox(ctx, state.InboxTargetChief)
	if err != nil || !ok || claimed.ID != queuedID {
		t.Fatalf("claim queued chief item: %+v, %v, %v", claimed, ok, err)
	}

	t.Setenv("XDG_RUNTIME_DIR", shortRuntimeDir(t))
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := Serve(short, cfg, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), cfg.DatabasePath) {
		t.Fatalf("a second daemon must not reconcile this catalogue: %v", err)
	}
	item, err := store.InboxItem(ctx, queuedID)
	if err != nil || item.Status != state.InboxStatusRunning {
		t.Fatalf("second daemon changed an active item: %+v, %v", item, err)
	}

	// Confirming the old staff container stopped transitions the item to interrupted.
	if err := store.RecoverExecution(ctx, lexySess.ExecutionID, true, "agent container is gone"); err != nil {
		t.Fatal(err)
	}
	if got, err := store.InboxItem(ctx, lexyID); err != nil || got.Status != state.InboxStatusInterrupted {
		t.Fatalf("staff item after confirmed stop = (%+v, %v)", got, err)
	}

	// A killed daemon leaves its socket on disk without a listener; restarting
	// cleans up the stale socket and recovers running items.
	stop()
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	old.SetUnlinkOnClose(false)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", filepath.Dir(filepath.Dir(socket)))
	serveTestDaemon(t, cfg)

	recovered, err := store.InboxItem(ctx, queuedID)
	if err != nil || recovered.Status != state.InboxStatusInterrupted {
		t.Fatalf("after restart want interrupted: %+v, %v", recovered, err)
	}
}

// shortRuntimeDir allocates a short temp directory so Unix domain sockets stay
// within Linux's 107-byte sun_path limit when TMPDIR is long (e.g. in CI).
func shortRuntimeDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "pact-rt-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func serveTestDaemon(t *testing.T, cfg config.HostConfig) (string, func()) {
	t.Helper()
	return serveTestDaemonWithLogger(t, cfg, slog.New(slog.DiscardHandler))
}

func serveTestDaemonWithLogger(t *testing.T, cfg config.HostConfig, logger *slog.Logger) (string, func()) {
	t.Helper()
	socket, err := socketPath(true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, cfg, logger)
		close(done)
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("daemon did not release its clients")
		}
		if _, err := os.Stat(socket); !os.IsNotExist(err) {
			t.Fatalf("daemon socket remains after shutdown: %v", err)
		}
	})
	t.Cleanup(stop)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var conn net.Conn
	for conn == nil {
		conn, _ = net.Dial("unix", socket)
		if conn != nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("daemon exited before listening: %v", err)
		case <-ctx.Done():
			t.Fatal("daemon did not start listening")
		case <-ticker.C:
		}
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if err := json.NewEncoder(conn).Encode(request{SessionID: 999}); err != nil {
		t.Fatal(err)
	}
	var reply response
	if err := json.NewDecoder(conn).Decode(&reply); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply.Error, "unknown session 999") {
		t.Fatalf("unknown session response: %+v", reply)
	}

	return socket, stop
}

func TestDaemonSetupValidationAndIsolation(t *testing.T) {
	ctx := t.Context()
	t.Setenv("XDG_RUNTIME_DIR", shortRuntimeDir(t))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "missing.sock"))

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := config.InitEmptyConfig(configPath); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(ctx, cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	otherPath := filepath.Join(t.TempDir(), "other.yaml")
	other := cfg
	other.DatabasePath = filepath.Join(t.TempDir(), "other.db")
	other.WorkspaceRoot = filepath.Join(t.TempDir(), "other-workspaces")
	otherBytes, err := yaml.Dump(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherPath, otherBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	socket, _ := serveTestDaemon(t, cfg)
	send := func(req request) response {
		t.Helper()
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if err := json.NewEncoder(conn).Encode(req); err != nil {
			t.Fatal(err)
		}
		var reply response
		if err := json.NewDecoder(conn).Decode(&reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}

	cases := []struct {
		name string
		req  request
		want string
	}{
		{
			name: "detached setup rejected",
			req:  request{Setup: "agy", ConfigPath: configPath, Detach: true},
			want: "standalone",
		},
		{
			name: "combined with start options rejected",
			req:  request{Setup: "agy", ConfigPath: configPath, Options: &session.Options{ConfigPath: configPath}},
			want: "standalone",
		},
		{
			name: "pi setup rejected",
			req:  request{Setup: "pi", ConfigPath: configPath},
			want: "only supported for agy",
		},
		{
			name: "unknown harness rejected",
			req:  request{Setup: "codex", ConfigPath: configPath},
			want: "unsupported harness",
		},
		{
			name: "mismatched storage config rejected",
			req:  request{Setup: "agy", ConfigPath: otherPath},
			want: "restart it with pact --config",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply := send(tc.req)
			if !strings.Contains(reply.Error, tc.want) {
				t.Fatalf("reply = %+v, want error containing %q", reply, tc.want)
			}
		})
	}
	for _, path := range []string{other.DatabasePath, other.WorkspaceRoot} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("rejected setup request created storage at %s: %v", path, err)
		}
	}

	// Valid agy setup reaches daemon-side Docker/Nix preparation without creating a session or workspace.
	reply := send(request{Setup: "agy", ConfigPath: configPath})
	if reply.Error == "" || reply.SessionID != 0 {
		t.Fatalf("expected Docker preparation error without session ID, got %+v", reply)
	}
	sessions, err := store.Sessions(ctx, state.SessionFilter{})
	if err != nil || len(sessions) != 0 {
		t.Fatalf("setup created persisted sessions: %+v, %v", sessions, err)
	}
	if _, err := os.Stat(cfg.WorkspaceRoot); !os.IsNotExist(err) {
		t.Fatalf("setup created managed workspaces directory: %v", err)
	}
}

func TestEphemeralAttachDeliversCompletedOutcome(t *testing.T) {
	current := newLiveSession()
	current.ephemeral = true
	_, _ = current.Write([]byte("login failed\n"))
	current.err = errors.New("incomplete login")
	close(current.done)

	socket := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		done <- current.attach(t.Context(), json.NewDecoder(conn), json.NewEncoder(conn), docker.TerminalSize{Rows: 24, Cols: 80})
	}()

	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))

	decoder := json.NewDecoder(conn)
	var output strings.Builder
	var final response
	for {
		var msg response
		if err := decoder.Decode(&msg); err != nil {
			t.Fatal(err)
		}
		output.Write(msg.Data)
		if msg.Done {
			final = msg
			break
		}
	}
	if output.String() != "login failed\n" || final.Error != "incomplete login" {
		t.Fatalf("output=%q final=%+v", output.String(), final)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Exercise the actual attachment transport with a real process: disconnecting
// a terminal must leave its input open and retain output for the next client.
func TestDetachKeepsProcess(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	current := newLiveSession()
	input, writer := io.Pipe()
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		current.copyInput(ctx, writer)
	}()
	cmd := exec.CommandContext(ctx, "cat")
	cmd.Stdin, cmd.Stdout = input, current
	defer func() {
		_ = writer.Close()
		_ = input.Close()
		cancel()
		<-inputDone
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	socket := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	attach := func() (net.Conn, *json.Decoder, <-chan error) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				done <- err
				return
			}
			defer conn.Close()
			done <- current.attach(ctx, json.NewDecoder(conn), json.NewEncoder(conn), docker.TerminalSize{Rows: 24, Cols: 80})
		}()
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		return conn, json.NewDecoder(conn), done
	}
	readUntil := func(decoder *json.Decoder, target string) string {
		t.Helper()
		var output strings.Builder
		for !strings.Contains(output.String(), target) {
			var message response
			if err := decoder.Decode(&message); err != nil {
				t.Fatal(err)
			}
			output.Write(message.Data)
		}
		return output.String()
	}
	// Queue input before the process reads anything. Socket EOF must still
	// release this attachment without closing the session's input pipe.
	pending, pendingDecoder, disconnected := attach()
	var history response
	if err := pendingDecoder.Decode(&history); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(pending).Encode(request{Data: []byte("before startup\n")}); err != nil {
		t.Fatal(err)
	}
	_ = pending.Close()
	select {
	case err := <-disconnected:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked input prevented attachment release")
	}
	first, decoder, done := attach()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	readUntil(decoder, "before startup\n")
	if err := json.NewEncoder(first).Encode(request{Data: []byte("first\n")}); err != nil {
		t.Fatal(err)
	}
	readUntil(decoder, "first\n")
	_ = first.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("while detached\n")); err != nil {
		t.Fatal(err)
	}
	second, decoder, done := attach()
	if err := json.NewEncoder(second).Encode(request{Data: []byte("second\n")}); err != nil {
		t.Fatal(err)
	}
	output := readUntil(decoder, "second\n")
	if !strings.Contains(output, "first\n") || !strings.Contains(output, "while detached\n") {
		t.Fatalf("reattachment lost output: %q", output)
	}
	if _, err := writer.Write([]byte("last output\n")); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	close(current.done)
	var final strings.Builder
	for {
		var message response
		if err := decoder.Decode(&message); err != nil {
			t.Fatal(err)
		}
		final.Write(message.Data)
		if message.Done {
			break
		}
	}
	if !strings.Contains(final.String(), "last output\n") {
		t.Fatalf("process exit lost its final output: %q", final.String())
	}
	_ = second.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRejectUnsafeSocketDirectory(t *testing.T) {
	for _, name := range []string{"public", "symlink"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_RUNTIME_DIR", shortRuntimeDir(t))
			socket, err := socketPath(true)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Dir(socket)
			switch name {
			case "public":
				err = os.Chmod(dir, 0777)
			case "symlink":
				err = os.Rename(dir, dir+"-real")
				if err == nil {
					err = os.Symlink(dir+"-real", dir)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, create := range []bool{false, true} {
				if _, err := socketPath(create); err == nil {
					t.Fatalf("unsafe socket directory accepted (create=%t)", create)
				}
			}
		})
	}
}
