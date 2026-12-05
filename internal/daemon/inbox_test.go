package daemon

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/chief"
	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/hostbridge"
	"github.com/alexghr/pact/internal/session"
	"github.com/alexghr/pact/internal/state"
	"github.com/alexghr/pact/internal/unixhttp"
)

func newInboxTestEnv(t *testing.T, chiefCfg *config.Chief) (string, config.HostConfig, *state.Store) {
	t.Helper()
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
	if chiefCfg != nil {
		cfg.DefaultHarness = "pi"
		cfg.Chief = chiefCfg
		writeHostConfig(t, configPath, cfg)
		if cfg, err = config.Load(configPath); err != nil {
			t.Fatal(err)
		}
	}
	store, err := session.OpenStore(t.Context(), cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return configPath, cfg, store
}

func newTestInboxScheduler(cfg config.HostConfig, store *state.Store) *inboxScheduler {
	var mu sync.Mutex
	var workers sync.WaitGroup
	return &inboxScheduler{
		startupCfg: cfg,
		store:      store,
		mu:         &mu,
		sessions:   make(map[int64]*liveSession),
		workers:    &workers,
		wakeChief:  make(chan struct{}, 4),
		wakeWorker: make(chan struct{}, 4),
	}
}

func writeHostConfig(t *testing.T, path string, cfg config.HostConfig) {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func awaitInboxStatus(t *testing.T, ctx context.Context, store *state.Store, id int64, want string) state.InboxItem {
	t.Helper()
	deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		item, err := store.InboxItem(deadline, id)
		if err != nil {
			t.Fatal(err)
		}
		if item.Status == want {
			return item
		}
		select {
		case <-deadline.Done():
			t.Fatalf("item %d status = %q, want %q (%+v)", id, item.Status, want, item)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func startChiefBridge(t *testing.T, ctx context.Context, handler *chief.Handler) (hostbridge.Bridge, *http.Client, string) {
	t.Helper()
	current := newLiveSession()
	terminal := session.Terminal{Pending: current.pending}
	bridge, err := hostbridge.Start([]hostbridge.Server{
		{Path: "/harness/" + chief.MCPServerName, Handler: terminal.Service(ctx, handler)},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Close() })
	var client *http.Client
	var baseURL string
	if mounts := bridge.ContainerConfig().ReadOnlyMounts; len(mounts) > 0 {
		client = &http.Client{Transport: &http.Transport{DialContext: unixhttp.Dialer(mounts[0].Source)}}
		baseURL = "http://pact"
	} else {
		client = &http.Client{}
		baseURL = strings.Replace(bridge.AgentURL(), "http://host.docker.internal:", "http://127.0.0.1:", 1)
	}
	t.Cleanup(client.CloseIdleConnections)
	return bridge, client, baseURL + "/harness/" + chief.MCPServerName
}

func chiefToolPayload(name string, args map[string]any) []byte {
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": args},
	})
	return payload
}

func postChiefToolHTTP(ctx context.Context, client *http.Client, endpoint, name string, args map[string]any) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(chiefToolPayload(name, args)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

func postChiefToolDirect(handler http.Handler, name string, args map[string]any) string {
	req := httptest.NewRequest(http.MethodPost, "/harness/pact_chief", bytes.NewReader(chiefToolPayload(name, args)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w.Body.String()
}

func TestInboxSchedulersSkipConfigReloadWhenIdle(t *testing.T) {
	_, cfg, store := newInboxTestEnv(t, nil)

	// A FIFO with no writer blocks any ReadFile attempt on config.json while idle.
	fifoPath := filepath.Join(t.TempDir(), "config.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Path = fifoPath
	if err := store.SetInboxEnabled(t.Context(), true); err != nil {
		t.Fatal(err)
	}

	scheduler := newTestInboxScheduler(cfg, store)
	scheduler.wakeChief = make(chan struct{})
	scheduler.wakeWorker = make(chan struct{})
	runCtx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { scheduler.runChief(runCtx) })
	wg.Go(func() { scheduler.runWorker(runCtx) })

	sendWake := func(name string, ch chan struct{}) {
		t.Helper()
		select {
		case ch <- struct{}{}:
		case <-time.After(2 * time.Second):
			if f, err := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				_ = f.Close()
			}
			t.Fatalf("idle %s scheduler blocked reading config.json", name)
		}
	}

	// Enabled with empty queues: each unbuffered send proves a full idle iteration.
	sendWake("chief", scheduler.wakeChief)
	sendWake("worker", scheduler.wakeWorker)

	// Disabled with queued items: still must not reload config.json.
	if err := store.SetInboxEnabled(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddManualSignal(t.Context(), "Queued while disabled", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueInbox(t.Context(), state.EnqueueInboxItem{
		Target: state.InboxTargetWorker, Source: state.InboxSourceManual, Text: "Worker queued while disabled",
	}); err != nil {
		t.Fatal(err)
	}
	sendWake("chief", scheduler.wakeChief)
	sendWake("worker", scheduler.wakeWorker)
	sendWake("chief", scheduler.wakeChief)
	sendWake("worker", scheduler.wakeWorker)

	cancel()
	wg.Wait()
}

func TestDaemonInboxLiveConfigReloadAndSessionLinking(t *testing.T) {
	ctx := t.Context()
	configPath, cfg, store := newInboxTestEnv(t, nil)
	_, stop := serveTestDaemon(t, cfg)

	if err := os.WriteFile(configPath, []byte("{invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	var chiefIDs [2]int64
	for i, text := range []string{"Signal one", "Signal two"} {
		id, err := store.AddManualSignal(ctx, text, "")
		if err != nil {
			t.Fatal(err)
		}
		chiefIDs[i] = id
	}
	workerID, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
		Target: state.InboxTargetWorker, Source: state.InboxSourceManual,
		Text: "Fix flaky test", Harness: "agy", Model: "gemini-pro", Effort: "medium",
	})
	if err != nil {
		t.Fatal(err)
	}
	humanID, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
		Target: state.InboxTargetHuman, Source: state.InboxSourceChief, Text: "Confirm release window",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Enable schedulers without chief config: worker runs, chief items wait.
	writeHostConfig(t, configPath, cfg)
	if err := store.SetInboxEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}

	gotWorker := awaitInboxStatus(t, ctx, store, workerID, state.InboxStatusFailed)
	workerSess, err := store.Session(ctx, gotWorker.SessionID)
	if err != nil || gotWorker.SessionID == 0 || gotWorker.Detail == "" ||
		workerSess.Backend != "agy" || workerSess.Settings.Model != "gemini-pro" ||
		workerSess.Settings.Effort != "medium" || !workerSess.WorkspaceManaged || workerSess.Status != "startupFailed" {
		t.Fatalf("worker item=%+v session=%+v err=%v", gotWorker, workerSess, err)
	}
	if dirs, err := os.ReadDir(cfg.WorkspaceRoot); err != nil || len(dirs) != 1 || dirs[0].Name() != filepath.Base(workerSess.Workspace) {
		t.Fatalf("worker managed workspaces = %v, %v", dirs, err)
	}
	for _, id := range chiefIDs {
		if item, err := store.InboxItem(ctx, id); err != nil || item.Status != state.InboxStatusQueued {
			t.Fatalf("chief item %d claimed before chief config existed: %+v, %v", id, item, err)
		}
	}

	// Live-editing config.json to add chief triggers sequential FIFO triage without restart.
	chiefWorkspace := filepath.Join(t.TempDir(), "chief-desk")
	updated := cfg
	updated.Chief = &config.Chief{
		Harness: "agy", Model: "gemini-fast", Effort: "low",
		Prompt: "Keep briefs crisp.", Workspace: chiefWorkspace,
	}
	writeHostConfig(t, configPath, updated)

	gotChief := [2]state.InboxItem{
		awaitInboxStatus(t, ctx, store, chiefIDs[0], state.InboxStatusFailed),
		awaitInboxStatus(t, ctx, store, chiefIDs[1], state.InboxStatusFailed),
	}
	stop()

	if info, err := os.Stat(chiefWorkspace); err != nil || !info.IsDir() {
		t.Fatalf("chief workspace %s not created: %v", chiefWorkspace, err)
	}
	for i, item := range gotChief {
		sess, err := store.Session(ctx, item.SessionID)
		if err != nil || item.SessionID == 0 || item.Detail == "" ||
			sess.Backend != "agy" || sess.Settings.Model != "gemini-fast" ||
			sess.Settings.Effort != "low" || sess.Workspace != chiefWorkspace || sess.Status != "startupFailed" {
			t.Fatalf("chief item %d = %+v, session = %+v, err = %v", i+1, item, sess, err)
		}
	}
	if !(gotChief[0].SessionID < gotChief[1].SessionID) {
		t.Fatalf("chief sessions not FIFO: %d, %d", gotChief[0].SessionID, gotChief[1].SessionID)
	}
	if humanItem, err := store.InboxItem(ctx, humanID); err != nil || humanItem.Status != state.InboxStatusQueued {
		t.Fatalf("human item changed unexpectedly: %+v, %v", humanItem, err)
	}

	if retried, err := store.RetryInbox(ctx, chiefIDs[0]); err != nil || retried.ParentID != chiefIDs[0] ||
		retried.Target != state.InboxTargetChief || retried.Source != state.InboxSourceRetry {
		t.Fatalf("RetryInbox(chief) = (%+v, %v)", retried, err)
	}
	if retried, err := store.RetryInbox(ctx, workerID); err != nil || retried.ParentID != workerID ||
		retried.Target != state.InboxTargetWorker || retried.Source != state.InboxSourceRetry ||
		retried.Harness != "agy" || retried.Model != "gemini-pro" || retried.Effort != "medium" {
		t.Fatalf("RetryInbox(worker) = (%+v, %v)", retried, err)
	}
}

func TestChiefTriageDecisionsOverHostBridge(t *testing.T) {
	ctx := t.Context()
	chiefWorkspace := filepath.Join(t.TempDir(), "chief")
	if err := os.MkdirAll(chiefWorkspace, 0o700); err != nil {
		t.Fatal(err)
	}
	_, startupCfg, store := newInboxTestEnv(t, &config.Chief{
		Harness: "agy", Model: "gemini-fast", Effort: "low",
		Prompt: "Keep briefs crisp.", Workspace: chiefWorkspace,
	})
	loadedCfg, err := loadInboxConfig(startupCfg)
	if err != nil || loadedCfg.Chief == nil {
		t.Fatalf("loadInboxConfig = (%+v, %v)", loadedCfg, err)
	}
	if err := store.SetInboxEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	scheduler := newTestInboxScheduler(startupCfg, store)

	claimChief := func(text string) state.InboxItem {
		t.Helper()
		id, err := store.AddManualSignal(ctx, text, "")
		if err != nil {
			t.Fatal(err)
		}
		item, ok, err := store.ClaimInbox(ctx, state.InboxTargetChief)
		if err != nil || !ok || item.ID != id {
			t.Fatalf("ClaimInbox = (%+v, %v, %v), want id %d", item, ok, err, id)
		}
		return item
	}
	drainWorkerWake := func() bool {
		select {
		case <-scheduler.wakeWorker:
			return true
		default:
			return false
		}
	}
	findChild := func(parentID int64) state.InboxItem {
		t.Helper()
		items, err := store.InboxItems(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if item.ParentID == parentID {
				return item
			}
		}
		t.Fatalf("no child found for parent %d; items=%+v", parentID, items)
		return state.InboxItem{}
	}

	// 1. Dismiss over real hostbridge.
	itemDismiss := claimChief("Noisy cron alert")
	hDismiss, optsDismiss, err := scheduler.prepareTriage(ctx, loadedCfg, itemDismiss)
	if err != nil {
		t.Fatal(err)
	}
	if optsDismiss.InboxItemID != itemDismiss.ID || optsDismiss.Backend != "agy" ||
		optsDismiss.Model != "gemini-fast" || optsDismiss.Effort != "low" ||
		optsDismiss.Workspace != chiefWorkspace || !strings.Contains(optsDismiss.SystemPrompt, "Keep briefs crisp.") {
		t.Fatalf("unexpected chief options: %+v", optsDismiss)
	}
	_, client, endpoint := startChiefBridge(t, ctx, hDismiss)
	if body, err := postChiefToolHTTP(ctx, client, endpoint, "dismiss", map[string]any{"reason": "expected nightly alert"}); err != nil || strings.Contains(body, `"isError":true`) {
		t.Fatalf("dismiss = %q, %v", body, err)
	}
	scheduler.finishTriage(ctx, ctx, hDismiss, itemDismiss.ID, nil)
	if item, err := store.InboxItem(ctx, itemDismiss.ID); err != nil || item.Status != state.InboxStatusDismissed ||
		item.Detail != "expected nightly alert" || drainWorkerWake() {
		t.Fatalf("dismissed item = %+v, %v", item, err)
	}

	// 2. needs_human_input receives recent inbox context and queues a human child.
	itemHuman := claimChief("Migrate prod?")
	hHuman, optsHuman, err := scheduler.prepareTriage(ctx, loadedCfg, itemHuman)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(optsHuman.Prompt, "expected nightly alert") {
		t.Fatalf("prompt missing recent inbox context: %s", optsHuman.Prompt)
	}
	_, client, endpoint = startChiefBridge(t, ctx, hHuman)
	if body, err := postChiefToolHTTP(ctx, client, endpoint, "needs_human_input", map[string]any{"reason": "confirm maintenance window"}); err != nil || strings.Contains(body, `"isError":true`) {
		t.Fatalf("needs_human_input = %q, %v", body, err)
	}
	scheduler.finishTriage(ctx, ctx, hHuman, itemHuman.ID, nil)
	if item, err := store.InboxItem(ctx, itemHuman.ID); err != nil || item.Status != state.InboxStatusCompleted || drainWorkerWake() {
		t.Fatalf("human parent = %+v, %v", item, err)
	}
	if child := findChild(itemHuman.ID); child.Target != state.InboxTargetHuman || child.Source != state.InboxSourceChief ||
		child.Status != state.InboxStatusQueued || child.Text != "confirm maintenance window" {
		t.Fatalf("human child = %+v", child)
	}

	// 3. dispatch rejects invalid harness, allows retry, enqueues worker child with overrides, and wakes worker.
	itemDispatch := claimChief("Draft PR for bug 1")
	hDispatch, _, err := scheduler.prepareTriage(ctx, loadedCfg, itemDispatch)
	if err != nil {
		t.Fatal(err)
	}
	_, client, endpoint = startChiefBridge(t, ctx, hDispatch)
	if body, err := postChiefToolHTTP(ctx, client, endpoint, "dispatch", map[string]any{"harness": "codex", "brief": "Wrong harness"}); err != nil || !strings.Contains(body, "invalid harness") {
		t.Fatalf("invalid harness reply = %q, %v", body, err)
	}
	if body, err := postChiefToolHTTP(ctx, client, endpoint, "dispatch", map[string]any{
		"harness": "agy", "model": "gpt-6.2-sol", "effort": "high", "brief": "Investigate bug 1 and open a draft PR.",
	}); err != nil || strings.Contains(body, `"isError":true`) {
		t.Fatalf("valid dispatch = %q, %v", body, err)
	}
	scheduler.finishTriage(ctx, ctx, hDispatch, itemDispatch.ID, nil)
	if item, err := store.InboxItem(ctx, itemDispatch.ID); err != nil || item.Status != state.InboxStatusCompleted || !drainWorkerWake() {
		t.Fatalf("dispatched parent = %+v, %v", item, err)
	}
	if child := findChild(itemDispatch.ID); child.Target != state.InboxTargetWorker || child.Source != state.InboxSourceChief ||
		child.Status != state.InboxStatusQueued || child.Text != "Investigate bug 1 and open a draft PR." ||
		child.Harness != "agy" || child.Model != "gpt-6.2-sol" || child.Effort != "high" {
		t.Fatalf("worker child = %+v", child)
	}

	// 4. dispatch with omitted overrides resolves defaultHarness.
	itemDefault := claimChief("Check flaky lint")
	hDefault, _, err := scheduler.prepareTriage(ctx, loadedCfg, itemDefault)
	if err != nil {
		t.Fatal(err)
	}
	_, client, endpoint = startChiefBridge(t, ctx, hDefault)
	if body, err := postChiefToolHTTP(ctx, client, endpoint, "dispatch", map[string]any{"brief": "Reproduce flaky lint."}); err != nil || strings.Contains(body, `"isError":true`) {
		t.Fatalf("default dispatch = %q, %v", body, err)
	}
	scheduler.finishTriage(ctx, ctx, hDefault, itemDefault.ID, nil)
	if child := findChild(itemDefault.ID); child.Harness != "pi" || child.Model != "" || child.Effort != "" || !drainWorkerWake() {
		t.Fatalf("default worker child = %+v", child)
	}

	// 5. Undecided outcomes: silent exit, triage timeout, and daemon cancellation.
	itemSilent := claimChief("Silent failure")
	hSilent, _, err := scheduler.prepareTriage(ctx, loadedCfg, itemSilent)
	if err != nil {
		t.Fatal(err)
	}
	scheduler.finishTriage(ctx, ctx, hSilent, itemSilent.ID, nil)
	if item, err := store.InboxItem(ctx, itemSilent.ID); err != nil || item.Status != state.InboxStatusFailed ||
		!strings.Contains(item.Detail, "without recording a decision") {
		t.Fatalf("silent failure item = %+v, %v", item, err)
	}

	itemTimeout := claimChief("Timed out triage")
	hTimeout, _, err := scheduler.prepareTriage(ctx, loadedCfg, itemTimeout)
	if err != nil {
		t.Fatal(err)
	}
	expiredCtx, cancelExpired := context.WithCancel(ctx)
	cancelExpired()
	scheduler.finishTriage(ctx, expiredCtx, hTimeout, itemTimeout.ID, expiredCtx.Err())
	if item, err := store.InboxItem(ctx, itemTimeout.ID); err != nil || item.Status != state.InboxStatusFailed ||
		item.Detail != "chief triage timed out" {
		t.Fatalf("timed out item = %+v, %v", item, err)
	}

	// 6. Cancelled daemon context rejects decision callbacks safely and marks interrupted.
	itemCancel := claimChief("Cancelled triage")
	stoppedDaemonCtx, cancelDaemon := context.WithCancel(ctx)
	cancelDaemon()
	hCancel, _, err := scheduler.prepareTriage(stoppedDaemonCtx, loadedCfg, itemCancel)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "dispatch", args: map[string]any{"brief": "Late worker"}},
		{name: "dismiss", args: map[string]any{"reason": "Late dismiss"}},
		{name: "needs_human_input", args: map[string]any{"reason": "Late human"}},
	} {
		if body := postChiefToolDirect(hCancel, tc.name, tc.args); !strings.Contains(body, `"isError":true`) || hCancel.Decided() {
			t.Fatalf("%s on cancelled daemon = %q decided=%v", tc.name, body, hCancel.Decided())
		}
	}
	scheduler.finishTriage(stoppedDaemonCtx, stoppedDaemonCtx, hCancel, itemCancel.ID, stoppedDaemonCtx.Err())
	if item, err := store.InboxItem(ctx, itemCancel.ID); err != nil || item.Status != state.InboxStatusInterrupted || drainWorkerWake() {
		t.Fatalf("cancelled item = %+v, %v", item, err)
	}
}

func TestChiefTriageInFlightDecisionTeardownRace(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cancelDaemon bool
	}{
		{name: "triage_timeout_preserves_in_flight_dispatch", cancelDaemon: false},
		{name: "daemon_shutdown_aborts_in_flight_dispatch", cancelDaemon: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chiefWorkspace := filepath.Join(t.TempDir(), "chief")
			if err := os.MkdirAll(chiefWorkspace, 0o700); err != nil {
				t.Fatal(err)
			}
			_, cfg, store := newInboxTestEnv(t, &config.Chief{Workspace: chiefWorkspace})
			if err := store.SetInboxEnabled(t.Context(), true); err != nil {
				t.Fatal(err)
			}
			if _, err := store.AddManualSignal(t.Context(), "Race dispatch with teardown", ""); err != nil {
				t.Fatal(err)
			}
			item, ok, err := store.ClaimInbox(t.Context(), state.InboxTargetChief)
			if err != nil || !ok {
				t.Fatalf("ClaimInbox = (%+v, %v, %v)", item, ok, err)
			}

			scheduler := newTestInboxScheduler(cfg, store)
			daemonCtx, cancelDaemon := context.WithCancel(t.Context())
			defer cancelDaemon()
			triageCtx, cancelTriage := context.WithCancel(daemonCtx)
			defer cancelTriage()

			handler, _, err := scheduler.prepareTriage(daemonCtx, cfg, item)
			if err != nil {
				t.Fatal(err)
			}
			bridge, client, endpoint := startChiefBridge(t, triageCtx, handler)

			// Hold SQLite's writer lock so CompleteInboxAndEnqueue stays in flight until released.
			blockerDB, err := sql.Open("sqlite3", cfg.DatabasePath)
			if err != nil {
				t.Fatal(err)
			}
			defer blockerDB.Close()
			blockerConn, err := blockerDB.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer blockerConn.Close()
			if _, err := blockerConn.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
				t.Fatal(err)
			}
			locked := true
			releaseLock := func() {
				if locked {
					locked = false
					_, _ = blockerConn.ExecContext(context.Background(), "ROLLBACK")
				}
			}
			defer releaseLock()

			dispatchReqDone := make(chan struct{})
			go func() {
				defer close(dispatchReqDone)
				for {
					body, err := postChiefToolHTTP(t.Context(), client, endpoint, "dispatch", map[string]any{
						"harness": "pi", "brief": "Investigate teardown race",
					})
					if err == nil && strings.Contains(body, "another decision call is already in progress") {
						continue
					}
					return
				}
			}()

			probeDeadline := time.After(5 * time.Second)
			for {
				body, err := postChiefToolHTTP(t.Context(), client, endpoint, "dispatch", map[string]any{"harness": "codex", "brief": "probe"})
				if err == nil && strings.Contains(body, "another decision call is already in progress") {
					break
				}
				select {
				case <-probeDeadline:
					t.Fatalf("dispatch did not enter in-flight state: body=%q err=%v", body, err)
				case <-time.After(time.Millisecond):
				}
			}

			if tc.cancelDaemon {
				cancelDaemon()
			} else {
				cancelTriage()
			}
			_ = bridge.Close()

			finishDone := make(chan struct{})
			go func() {
				defer close(finishDone)
				scheduler.finishTriage(daemonCtx, triageCtx, handler, item.ID, triageCtx.Err())
			}()

			if !tc.cancelDaemon {
				closeDeadline := time.After(5 * time.Second)
				for {
					if body := postChiefToolDirect(handler, "dismiss", map[string]any{"reason": "late"}); strings.Contains(body, "triage has ended") {
						break
					}
					select {
					case <-closeDeadline:
						t.Fatal("finishTriage did not close chief handler")
					case <-time.After(time.Millisecond):
					}
				}
				select {
				case <-finishDone:
					t.Fatal("finishTriage returned while dispatch callback was still in flight")
				default:
				}
			}

			releaseLock()

			for name, ch := range map[string]<-chan struct{}{"finishTriage": finishDone, "in-flight HTTP request": dispatchReqDone} {
				select {
				case <-ch:
				case <-time.After(5 * time.Second):
					t.Fatalf("%s did not complete after releasing SQLite lock", name)
				}
			}

			got, err := store.InboxItem(t.Context(), item.ID)
			if err != nil {
				t.Fatal(err)
			}
			items, err := store.InboxItems(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if tc.cancelDaemon {
				if got.Status != state.InboxStatusInterrupted || len(items) != 1 {
					t.Fatalf("daemon-cancelled item = %+v, all items = %+v", got, items)
				}
				if err := store.Close(); err != nil {
					t.Fatalf("store.Close after drain: %v", err)
				}
				return
			}
			if got.Status != state.InboxStatusCompleted || len(items) != 2 ||
				items[1].ParentID != item.ID || items[1].Target != state.InboxTargetWorker ||
				items[1].Text != "Investigate teardown race" || items[1].Status != state.InboxStatusQueued {
				t.Fatalf("triage-timeout outcome = %+v, all items = %+v", got, items)
			}
		})
	}
}

func TestInboxClaimErrorAndWorkerOutcomes(t *testing.T) {
	ctx := t.Context()
	_, cfg, store := newInboxTestEnv(t, nil)
	if err := store.SetInboxEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	id, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
		Target: state.InboxTargetWorker, Source: state.InboxSourceManual, Text: "Trigger claim error",
	})
	if err != nil {
		t.Fatal(err)
	}

	rawDB, err := sql.Open("sqlite3", cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.ExecContext(ctx, `
		CREATE TRIGGER fail_claim_inbox BEFORE UPDATE OF status ON inbox_items
		WHEN NEW.status = 'running'
		BEGIN
			SELECT RAISE(ABORT, 'simulated sqlite claim error');
		END
	`); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimInbox(ctx, state.InboxTargetWorker); err == nil || ok {
		t.Fatalf("ClaimInbox with failing trigger = (%v, %v), want error", ok, err)
	}
	if item, err := store.InboxItem(ctx, id); err != nil || item.Status != state.InboxStatusQueued {
		t.Fatalf("item changed after ClaimInbox error: %+v, %v", item, err)
	}
	if _, err := rawDB.ExecContext(ctx, `DROP TRIGGER fail_claim_inbox`); err != nil {
		t.Fatal(err)
	}

	claimed, ok, err := store.ClaimInbox(ctx, state.InboxTargetWorker)
	if err != nil || !ok {
		t.Fatalf("ClaimInbox = (%+v, %v, %v)", claimed, ok, err)
	}
	scheduler := newTestInboxScheduler(cfg, store)
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	scheduler.executeWorkerItem(cancelledCtx, cfg, claimed)
	if item, err := store.InboxItem(ctx, claimed.ID); err != nil || item.Status != state.InboxStatusInterrupted || item.SessionID != 0 {
		t.Fatalf("interrupted worker item = %+v, %v", item, err)
	}

	for _, tc := range []struct {
		text   string
		runErr error
		want   string
		detail string
	}{
		{text: "Complete worker", want: state.InboxStatusCompleted},
		{text: "Fail worker", runErr: errors.New("exit status 1"), want: state.InboxStatusFailed, detail: "exit status 1"},
	} {
		wid, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
			Target: state.InboxTargetWorker, Source: state.InboxSourceManual, Text: tc.text,
		})
		if err != nil {
			t.Fatal(err)
		}
		item, ok, err := store.ClaimInbox(ctx, state.InboxTargetWorker)
		if err != nil || !ok || item.ID != wid {
			t.Fatalf("ClaimInbox = (%+v, %v, %v)", item, ok, err)
		}
		finishWorkerItem(ctx, store, item.ID, tc.runErr)
		if got, err := store.InboxItem(ctx, item.ID); err != nil || got.Status != tc.want || got.Detail != tc.detail {
			t.Fatalf("finishWorkerItem(%q) = %+v, %v", tc.text, got, err)
		}
	}
}
