package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	"github.com/alexghr/pact/internal/session"
	"github.com/alexghr/pact/internal/state"
)

func TestResumeSelectsLiveOrSavedSession(t *testing.T) {
	store, err := state.Open(t.Context(), filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	saved, err := store.CreateSession(t.Context(), state.Workspace{Path: t.TempDir(), Status: "ready"}, state.Session{Backend: "pi"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	current := newLiveSession()
	sessions := map[int64]*liveSession{saved.ID: current}
	for _, id := range []int64{saved.ID, 0} {
		selected, live, err := resumeTarget(t.Context(), store, sessions, id)
		if err != nil || selected != saved.ID || live != current {
			t.Fatalf("resume %d did not reuse active run: %d, %p, %v", id, selected, live, err)
		}
	}
	close(current.done)
	for _, owned := range []map[int64]*liveSession{sessions, nil} {
		selected, live, err := resumeTarget(t.Context(), store, owned, saved.ID)
		if err != nil || selected != saved.ID || live != nil {
			t.Fatalf("completed or previously owned session cannot restore: %d, %p, %v", selected, live, err)
		}
	}
}

func TestDaemonSocketLifecycle(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	configPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(configPath, []byte("{}"), 0600); err != nil {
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
	if err := Serve(ctx, cfg); err == nil {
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
	otherPath := filepath.Join(t.TempDir(), "config.json")
	other := cfg
	other.DatabasePath = filepath.Join(t.TempDir(), "other.db")
	other.WorkspaceRoot = filepath.Join(t.TempDir(), "workspaces")
	data, err := json.Marshal(other)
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

func TestDaemonAdmitsAndRecoversInbox(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	cfg := config.HostConfig{DatabasePath: filepath.Join(t.TempDir(), "catalogue.db")}
	ctx := t.Context()
	store, err := session.OpenStore(ctx, cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	add := func(text string) int64 {
		t.Helper()
		id, err := store.AddManualSignal(ctx, text, "")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	reservation := func(id int64) state.InboxItem {
		t.Helper()
		timeout, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		for {
			item, err := store.InboxItem(timeout, id)
			if err != nil {
				t.Fatal(err)
			}
			if item.Status == "reserved" && item.HoldsSlot {
				return item
			}
			select {
			case <-timeout.Done():
				t.Fatalf("daemon did not reserve signal: %+v", item)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}

	// Enable with an existing backlog, then insert while the daemon is idle.
	socket, stop := serveTestDaemon(t, cfg)
	firstID := add("The build took 40 minutes.")
	if err := store.ConfigureInbox(ctx, true, 2); err != nil {
		t.Fatal(err)
	}
	first := reservation(firstID)
	second := reservation(add("Investigate the build."))
	for _, item := range []state.InboxItem{first, second} {
		if err := store.BeginInboxTriage(ctx, item.AttemptID); err != nil {
			t.Fatal(err)
		}
	}
	brief := state.WorkerBrief{AttemptID: first.AttemptID, Text: "Investigate the build time."}
	saved, err := store.CreateSession(ctx, state.Workspace{Path: t.TempDir(), Status: "ready"}, state.Session{Backend: "pi"}, &brief)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ConfigureInbox(ctx, false, 0); err != nil {
		t.Fatal(err)
	}
	thirdID := add("A second build was also slow.")

	// A killed daemon leaves its socket on disk without a listener.
	stop()
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	old.SetUnlinkOnClose(false)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	serveTestDaemon(t, cfg)

	for id, want := range map[int64]string{first.ID: "uncertain", second.ID: "interrupted", thirdID: "queued"} {
		item, err := store.InboxItem(ctx, id)
		if err != nil || item.Status != want || item.HoldsSlot != (id == first.ID) {
			t.Fatalf("after restart want %s: %+v, %v", want, item, err)
		}
	}
	if id, err := store.WorkerSession(ctx, brief); err != nil || id != saved.ID {
		t.Fatalf("lost worker identity after restart: %d, %v", id, err)
	}
	if err := store.RetryInbox(ctx, first.ID); err == nil {
		t.Fatal("ambiguous dispatch unexpectedly retryable")
	}
	if err := store.ConfigureInbox(ctx, true, 0); err != nil {
		t.Fatal(err)
	}
	third := reservation(thirdID)
	if err := store.BeginInboxTriage(ctx, third.AttemptID); err != nil {
		t.Fatal(err)
	}
	if err := store.RetryInbox(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	waiting, err := store.InboxItem(ctx, second.ID)
	if err != nil || !waiting.WaitingForCapacity {
		t.Fatalf("uncertain dispatch must still count toward capacity: %+v, %v", waiting, err)
	}

	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := Serve(short, cfg); err == nil || !strings.Contains(err.Error(), cfg.DatabasePath) {
		t.Fatalf("a second daemon must not reconcile this catalogue: %v", err)
	}
	item, err := store.InboxItem(ctx, third.ID)
	if err != nil || item.Status != "triaging" {
		t.Fatalf("second daemon changed an active claim: %+v, %v", item, err)
	}

	if err := store.FinishInboxDispatch(ctx, first.AttemptID, false, "worker exited with an error"); err != nil {
		t.Fatal(err)
	}
	if err := store.RetryInbox(ctx, first.ID); err == nil {
		t.Fatal("a failed worker may have acted; it must not be replayed")
	}
	retry := reservation(second.ID)
	if retry.AttemptID == second.AttemptID || retry.Source != second.Source || retry.Text != second.Text {
		t.Fatalf("expected a new attempt on the original signal: %+v", retry)
	}
}

func TestDispatchRecoversWorkerAfterDisconnect(t *testing.T) {
	ctx := t.Context()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "missing.sock"))
	configPath := filepath.Join(t.TempDir(), "config.json")
	if err := config.InitEmptyConfig(configPath); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.OpenStore(ctx, cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id, err := store.AddManualSignal(ctx, "The build took 40 minutes.", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ConfigureInbox(ctx, true, 1); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := store.ClaimInbox(ctx)
	if err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}
	socket, stop := serveTestDaemon(t, cfg)
	submit := func(brief string) net.Conn {
		t.Helper()
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		req := request{Worker: &state.WorkerBrief{AttemptID: claim.AttemptID, Text: brief}, ConfigPath: configPath, Detach: true}
		if err := json.NewEncoder(conn).Encode(req); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	const brief = "Find the slow build step."
	_ = submit(brief).Close() // Lose the reply; daemon owns the launch.
	timeout, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var item state.InboxItem
	for {
		item, err = store.InboxItem(timeout, id)
		if err != nil {
			t.Fatal(err)
		}
		if item.Status == "workerFailed" {
			break
		}
		select {
		case <-timeout.Done():
			t.Fatalf("lost launch failure: %+v", item)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if item.SessionID == 0 || item.Brief != brief || item.Detail == "" || item.DeliveredAt != 0 || item.LaunchedAt != 0 || item.HoldsSlot {
		t.Fatalf("launch failure lost acceptance or reported delivery: %+v", item)
	}
	stop()
	serveTestDaemon(t, cfg)
	for _, text := range []string{brief, "Replace the brief"} {
		conn := submit(text)
		var reply response
		err := json.NewDecoder(conn).Decode(&reply)
		_ = conn.Close()
		if err != nil {
			t.Fatal(err)
		}
		if text == brief && (reply.SessionID != item.SessionID || reply.Error != "") || text != brief && reply.Error == "" {
			t.Fatalf("unexpected retry response: %+v", reply)
		}
	}
	sessions, err := store.Sessions(ctx, "")
	if err != nil || len(sessions) != 1 || sessions[0].ID != item.SessionID {
		t.Fatalf("retry replaced the worker: %+v, %v", sessions, err)
	}
	dirs, err := os.ReadDir(cfg.WorkspaceRoot)
	if err != nil || len(dirs) != 1 || dirs[0].Name() != filepath.Base(sessions[0].Workspace) {
		t.Fatalf("retry replaced the workspace: %v, %v", dirs, err)
	}
}

func serveTestDaemon(t *testing.T, cfg config.HostConfig) (string, func()) {
	t.Helper()
	socket, err := socketPath(true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, cfg)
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
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "missing.sock"))

	configPath := filepath.Join(t.TempDir(), "config.json")
	if err := config.InitEmptyConfig(configPath); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := session.OpenStore(ctx, cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	otherPath := filepath.Join(t.TempDir(), "other.json")
	other := cfg
	other.DatabasePath = filepath.Join(t.TempDir(), "other.db")
	other.WorkspaceRoot = filepath.Join(t.TempDir(), "other-workspaces")
	otherBytes, err := json.Marshal(other)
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
	sessions, err := store.Sessions(ctx, "")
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
			t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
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
