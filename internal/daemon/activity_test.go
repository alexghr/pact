package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/docker"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/pi"
	"github.com/alexghr/pact/internal/session"
	"github.com/alexghr/pact/internal/state"
)

// Run the shipped integration in the real native TUI, with a PTY supplied by
// socat instead of Docker. Attachments still use the daemon's socket protocol.
func TestNativeDetachedIdleLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	home, workspace := t.TempDir(), t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", home)
	t.Setenv("NO_PROXY", "127.0.0.1")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("PI_SKIP_VERSION_CHECK", "1")
	type completion struct {
		body  []byte
		reply chan int
	}
	var completeCompaction, requestApproval atomic.Bool
	requests := make(chan completion, 8)
	offers := make(chan chan struct{}, 4)
	raceEntered := make(chan struct{}, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		request := completion{body: body, reply: make(chan int, 1)}
		if completeCompaction.Load() {
			request.reply <- http.StatusOK
		}
		select {
		case requests <- request:
		case <-r.Context().Done():
			return
		}
		select {
		case status := <-request.reply:
			if status != http.StatusOK {
				http.Error(w, "temporarily unavailable", status)
				return
			}
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if requestApproval.Swap(false) {
			fmt.Fprint(w, `data: {"id":"test","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"gated-command","type":"function","function":{"name":"bash","arguments":"{\"command\":\"touch needs-approval\"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"id\":\"test\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Saved answer.\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"test\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(provider.Close)
	models := fmt.Sprintf(`{"providers":{"idle-test":{"baseUrl":%q,"api":"openai-completions","apiKey":"local","models":[{"id":"test","contextWindow":32768,"maxTokens":4096,"input":["text"]}]}}}`, provider.URL)
	if err := os.WriteFile(filepath.Join(home, "models.json"), []byte(models), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "settings.json"), []byte(`{"compaction":{"keepRecentTokens":1}}`), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(ctx, filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const original = "Remember the codename cobalt-otter."
	signal, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
		Target: state.InboxTargetWorker,
		Source: state.InboxSourceManual,
		Text:   original,
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, ok, err := store.ClaimInbox(ctx, state.InboxTargetWorker)
	if err != nil || !ok || claim.ID != signal {
		t.Fatalf("claim: %+v, %v, %v", claim, ok, err)
	}
	saved, err := store.CreateSession(ctx, state.Workspace{Path: workspace, Status: "ready"}, state.Session{Backend: "pi"}, claim.ID)
	if err != nil {
		t.Fatal(err)
	}
	binding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/race" {
			raceEntered <- struct{}{}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var value harness.Binding
		if json.NewDecoder(r.Body).Decode(&value) != nil || store.BindBackendRef(r.Context(), saved.ExecutionID, value.BackendRef, value.InitialPrompt) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(binding.Close)
	file := filepath.Join(workspace, "unfinished")
	if err := os.WriteFile(file, []byte("retain this workspace"), 0600); err != nil {
		t.Fatal(err)
	}
	// Exercise final-boundary continuation and work queued by a later settled
	// handler, rather than equating the first agent_end with idle.
	continuations := filepath.Join(t.TempDir(), "continuations.ts")
	if err := os.WriteFile(continuations, fmt.Appendf(nil, `export default function(pi) {
		let continued = false, queued = false;
		pi.on("agent_before_settle", (event) => {
			if (continued) return;
			continued = true;
			return { entries: [...event.entries, { type: "custom_message", customType: "continue", content: "Continue once.", display: false }], continue: true };
		});
		pi.on("agent_settled", () => {
			if (!queued) { queued = true; pi.sendUserMessage("Queued continuation."); }
		});
		pi.registerCommand("idle-race", { handler: () => { pi.sendUserMessage("Racing native input."); void fetch(%q); } });
	}`, binding.URL+"/race"), 0600); err != nil {
		t.Fatal(err)
	}
	type observation struct {
		harness.Activity
		shutdown bool
	}
	var native *liveSession
	start := func(current *liveSession, options harness.Options, extra string) (<-chan observation, <-chan error) {
		t.Helper()
		native = current
		observed := make(chan observation, 128)
		terminal := session.Terminal{Report: func(activity harness.Activity) (harness.Control, error) {
			control, err := current.report(activity)
			observed <- observation{activity, control.Shutdown}
			if control.Shutdown {
				release := make(chan struct{})
				offers <- release
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			return control, err
		}}
		activity := httptest.NewServer(http.HandlerFunc(terminal.ServeActivity))
		t.Cleanup(activity.Close)
		options.ActivityURL = activity.URL
		extension, stopPermissions, err := pi.PrepareExtension(t.TempDir(), options, binding.URL, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stopPermissions)
		args := []string{"pi", "--model", "idle-test/test", "--thinking", "off", "--extension", extension}
		if extra != "" {
			args = append(args, "--extension", extra)
		}
		if options.BackendRef != "" {
			args = append(args, "--session", options.BackendRef)
		}
		input, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		inputCtx, stopInput := context.WithCancel(ctx)
		inputDone := make(chan struct{})
		go func() { defer close(inputDone); current.copyInput(inputCtx, writer) }()
		runCtx, stopRun := context.WithCancelCause(ctx)
		command := exec.CommandContext(runCtx, "socat", "-", "EXEC:"+strings.Join(args, " ")+",pty,setsid,ctty,rawer,echo=0")
		command.Dir = saved.Workspace
		command.Stdin, command.Stdout = input, current
		var logs bytes.Buffer
		command.Stderr = &logs
		command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
		command.WaitDelay = 2 * time.Second
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		shutdownDone := make(chan struct{})
		go func() { defer close(shutdownDone); current.awaitShutdown(current.done, stopRun) }()
		done := make(chan error, 1)
		go func() {
			err := command.Wait()
			_ = input.Close()
			stopInput()
			<-inputDone
			_ = writer.Close()
			current.mu.Lock()
			current.err = err
			close(current.done)
			current.mu.Unlock()
			<-shutdownDone
			stopRun(nil)
			if err != nil {
				err = fmt.Errorf("Pi TUI: %w: %s", err, logs.String())
			}
			done <- err
		}()
		t.Cleanup(func() {
			_ = input.Close()
			stopInput()
			select {
			case <-current.done:
			case <-time.After(3 * time.Second):
				_ = command.Process.Signal(syscall.SIGTERM)
				<-current.done
			}
		})
		return observed, done
	}
	await := func(observed <-chan observation, state harness.ActivityState, minimum time.Duration) {
		t.Helper()
		start := time.Now()
		for {
			select {
			case event := <-observed:
				if event.shutdown || event.State == harness.ActivityStopping {
					t.Fatalf("stopped protected %s session: %+v", state, event)
				}
				if event.State == state && time.Since(start) >= minimum {
					return
				}
			case <-ctx.Done():
				native.mu.Lock()
				output := string(native.output)
				native.mu.Unlock()
				t.Fatalf("Pi did not report %s; terminal tail: %q", state, output[max(0, len(output)-2000):])
			}
		}
	}
	current := newLiveSession()
	nextRequest := func() completion {
		t.Helper()
		select {
		case request := <-requests:
			return request
		case <-ctx.Done():
			current.mu.Lock()
			output := string(current.output)
			current.mu.Unlock()
			t.Fatalf("missing native provider request; terminal tail: %q", output[max(0, len(output)-3000):])
			return completion{}
		}
	}
	current.id, current.idleTimeout = saved.ID, 250*time.Millisecond
	observed, done := start(current, harness.Options{
		Prompt: original,
		Permissions: harness.Permissions{Ask: harness.PermissionRules{
			Commands: []string{`^touch\s+needs-approval$`},
		}},
	}, continuations)
	first := nextRequest()
	first.reply <- http.StatusServiceUnavailable
	await(observed, "working", 2*current.idleTimeout) // Retry backoff is work.
	second := nextRequest()
	await(observed, "working", 2*current.idleTimeout) // Silent model call is work.
	attachment, detached := attachNativeTest(t, ctx, current)
	second.reply <- http.StatusOK
	for range 2 { // Boundary continuation, then a later settled handler's queue.
		request := nextRequest()
		await(observed, "working", 2*current.idleTimeout)
		request.reply <- http.StatusOK
	}
	await(observed, "idle", 2*current.idleTimeout) // Attached idle is exempt.
	// A Pact approval must pause the tool and keep the detached TUI alive.
	if err := json.NewEncoder(attachment).Encode(request{Data: []byte("Run the gated command.\r")}); err != nil {
		t.Fatal(err)
	}
	gated := nextRequest()
	requestApproval.Store(true)
	gated.reply <- http.StatusOK
	await(observed, "blocked", 0)
	_ = attachment.Close()
	<-detached
	await(observed, "blocked", 2*current.idleTimeout)
	marker := filepath.Join(workspace, "needs-approval")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("command ran before approval: %v", err)
	}
	attachment, detached = attachNativeTest(t, ctx, current)
	if err := json.NewEncoder(attachment).Encode(request{Data: []byte("\r")}); err != nil {
		t.Fatal(err)
	}
	rejected := nextRequest()
	if !bytes.Contains(rejected.body, []byte("not approved under Pact permissions.ask")) {
		t.Fatalf("model did not receive the denial: %s", rejected.body)
	}
	await(observed, "working", 0)
	rejected.reply <- http.StatusOK
	await(observed, "idle", 0)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("denied command ran: %v", err)
	}
	_ = attachment.Close()
	<-detached
	awaitOffer := func() chan struct{} {
		t.Helper()
		for {
			select {
			case event := <-observed:
				if event.shutdown {
					return <-offers
				}
			case <-ctx.Done():
				t.Fatal("idle deadline did not request shutdown")
			}
		}
	}
	release := awaitOffer()
	if err := current.attach(ctx, nil, nil, docker.TerminalSize{}); err == nil || !strings.Contains(err.Error(), "is stopping") {
		t.Fatalf("deadline admitted an attachment: %v", err)
	}
	// Input already in transit can reach Pi after detach. Hold the expiry reply
	// until native input starts, proving that Pi rejects this stale idle offer.
	current.input <- []byte("/idle-race\r")
	select {
	case <-raceEntered:
	case <-ctx.Done():
		t.Fatal("native input did not race the deadline")
	}
	close(release)
	racing := nextRequest()
	await(observed, "working", 2*current.idleTimeout)
	racing.reply <- http.StatusOK
	close(awaitOffer())
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		current.mu.Lock()
		output, stopping, checking := string(current.output), current.stopping, current.checking
		current.mu.Unlock()
		t.Fatalf("detached idle Pi did not shut down (checking=%t stopping=%t); terminal tail: %q", checking, stopping, output[max(0, len(output)-2000):])
	}
	current.mu.Lock()
	stopped := current.stopping
	current.mu.Unlock()
	if !stopped {
		t.Fatal("Pi exited without acknowledging native idle shutdown")
	}
	item, err := store.InboxItem(ctx, signal)
	if err != nil || item.SessionID != saved.ID || item.DeliveredAt == 0 {
		t.Fatalf("worker did not confirm the brief: %+v, %v", item, err)
	}
	saved, err = store.Session(ctx, item.SessionID)
	if err != nil || saved.BackendRef == "" {
		t.Fatalf("lost saved conversation: %+v, %v", saved, err)
	}
	// This test runs Pi in a host PTY instead of Session.Cleanup. Persist
	// the confirmed exit before asking the daemon to select a resume target.
	if err := store.FinishExecution(ctx, saved.ExecutionID, state.Succeeded, 0, "", "detachedIdle"); err != nil {
		t.Fatal(err)
	}
	_, target, err := resumeTarget(ctx, store, map[int64]*liveSession{saved.ID: current}, saved.ID)
	if err != nil || target != nil {
		t.Fatalf("stopped execution is not reopenable: %p, %v", target, err)
	}
	if err := current.attach(ctx, nil, nil, docker.TerminalSize{}); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("pact resume %d", saved.ID)) {
		t.Fatalf("stopped attachment did not explain how to reopen: %v", err)
	}
	resumed := newLiveSession()
	resumed.id, resumed.idleTimeout = saved.ID, current.idleTimeout
	attachment, detached = attachNativeTest(t, ctx, resumed)
	observed, _ = start(resumed, harness.Options{BackendRef: saved.BackendRef}, "")
	await(observed, "idle", 2*resumed.idleTimeout)
	select {
	case <-requests:
		t.Fatal("reopening replayed a prompt")
	default:
	}
	if _, err := current.report(harness.Activity{Sequence: 1 << 50, State: "stopping"}); err == nil {
		t.Fatal("old execution accepted a late activity report")
	}
	if err := json.NewEncoder(attachment).Encode(request{Data: []byte("/reload\r")}); err != nil {
		t.Fatal(err)
	}
	await(observed, "unknown", 0)
	await(observed, "idle", 0)
	const followUp = "Continue with the saved codename."
	if err := json.NewEncoder(attachment).Encode(request{Data: []byte(followUp + "\r")}); err != nil {
		t.Fatal(err)
	}
	requestBody := nextRequest()
	if bytes.Count(requestBody.body, []byte(original)) != 1 || !bytes.Contains(requestBody.body, []byte(followUp)) || !bytes.Contains(requestBody.body, []byte("Saved answer.")) {
		t.Fatalf("resume lost or replayed the exact conversation: %s", requestBody.body)
	}
	requestBody.reply <- http.StatusOK
	await(observed, "idle", 0)
	if data, err := os.ReadFile(file); err != nil || string(data) != "retain this workspace" {
		t.Fatalf("resume changed workspace: %q, %v", data, err)
	}
	if err := json.NewEncoder(attachment).Encode(request{Data: []byte("/compact\r")}); err != nil {
		t.Fatal(err)
	}
	summary := nextRequest()
	_ = attachment.Close()
	<-detached
	await(observed, "working", 2*resumed.idleTimeout)
	attachment, detached = attachNativeTest(t, ctx, resumed)
	completeCompaction.Store(true)
	summary.reply <- http.StatusOK
	await(observed, "idle", 0)
	if err := json.NewEncoder(attachment).Encode(request{Data: []byte{4}}); err != nil {
		t.Fatal(err)
	}
	_ = attachment.Close()
	<-detached
}

func TestIdleShutdownHostCallsAndEscalation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	current := newLiveSession()
	current.idleTimeout, current.shutdownTimeout = time.Nanosecond, 10*time.Millisecond
	var sequence uint64
	report := func(state harness.ActivityState) harness.Control {
		t.Helper()
		sequence++
		control, err := current.report(harness.Activity{Sequence: sequence, Revision: 1, State: state})
		if err != nil {
			t.Fatal(err)
		}
		return control
	}
	report("idle")
	serviceCtx, stopService := context.WithCancel(ctx)
	defer stopService()
	entered := make(chan string, 3)
	terminal := session.Terminal{BeginCall: current.beginCall}
	service := httptest.NewServer(terminal.Service(serviceCtx, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		entered <- string(body)
		<-r.Context().Done()
	})))
	defer service.Close()
	returned := make(chan struct{}, 3)
	invoke := func(method, path, body string) {
		go func() {
			defer func() { returned <- struct{}{} }()
			request, err := http.NewRequestWithContext(ctx, method, service.URL+path, strings.NewReader(body))
			if err == nil {
				request.Header.Set("Content-Type", "application/json")
				response, err := http.DefaultClient.Do(request)
				if err == nil {
					_ = response.Body.Close()
				}
			}
		}()
	}
	invoke(http.MethodGet, "/mcp/forgejo", "{}")
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("notification stream did not arrive")
	}
	// JSON-RPC notifications over POST must not block idle shutdown either, and
	// their body must still reach the downstream handler intact.
	const notifBody = `{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`
	invoke(http.MethodPost, "/mcp/forgejo", notifBody)
	select {
	case got := <-entered:
		if got != notifBody {
			t.Fatalf("forwarded notification body = %q, want %q", got, notifBody)
		}
	case <-ctx.Done():
		t.Fatal("JSON-RPC notification did not arrive")
	}
	if !report("idle").Shutdown {
		t.Fatal("a notification stream or JSON-RPC notification prevented idle shutdown")
	}
	var logs bytes.Buffer
	testLog, err := NewLogger(&logs, slog.LevelInfo, LogFormatText)
	if err != nil {
		t.Fatal(err)
	}
	current.mu.Lock()
	current.id = 28
	current.logger = testLog.With("component", "session", "session_id", current.id)
	current.mu.Unlock()
	report("working")
	// Partial Stop (fullyIdle=false) keeps working but still logs its detail once.
	sequence++
	if _, err := current.report(harness.Activity{Sequence: sequence, Revision: 2, State: harness.ActivityWorking, Detail: "Stop(fullyIdle=false, reason=NO_TOOL_CALL)"}); err != nil {
		t.Fatal(err)
	}
	// Repeat heartbeat at the same revision must not re-log.
	sequence++
	if _, err := current.report(harness.Activity{Sequence: sequence, Revision: 2, State: harness.ActivityWorking, Detail: "Stop(fullyIdle=false, reason=NO_TOOL_CALL)"}); err != nil {
		t.Fatal(err)
	}
	const callBody = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_issue"}}`
	invoke(http.MethodPost, "/mcp/forgejo", callBody)
	select {
	case got := <-entered:
		if got != callBody {
			t.Fatalf("forwarded tool call body = %q, want %q", got, callBody)
		}
	case <-ctx.Done():
		t.Fatal("host call did not arrive")
	}
	if report("idle").Shutdown {
		t.Fatal("live host call was mistaken for idle")
	}
	// Repeated idle heartbeats while blocked must not spam the blocked log.
	if report("idle").Shutdown {
		t.Fatal("live host call was mistaken for idle on second heartbeat")
	}
	if summary := current.activitySummary(); !strings.Contains(summary, "state=idle") || !strings.Contains(summary, "/mcp/forgejo tools/call:create_issue") {
		t.Fatalf("activitySummary missing active call diagnostics: %s", summary)
	}
	if got := logs.String(); strings.Count(got, "Stop(fullyIdle=false, reason=NO_TOOL_CALL)") != 1 ||
		strings.Count(got, "idle shutdown blocked") != 1 ||
		!strings.Contains(got, "/mcp/forgejo tools/call:create_issue") {
		t.Fatalf("unexpected activity diagnostics log: %q", got)
	}
	stopService()
	<-returned
	<-returned
	<-returned
	if report("idle").Shutdown || !report("idle").Shutdown {
		t.Fatal("host call did not reset the continuous idle interval")
	}
	report("working") // Decline an offer that raced new work.
	if report("idle").Shutdown || !report("idle").Shutdown {
		t.Fatal("new work did not start a fresh idle interval")
	}
	report("stopping")
	response, err := http.Post(service.URL+"/mcp/forgejo", "application/json", strings.NewReader(callBody))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusConflict {
		t.Fatal("stopping execution admitted another host call")
	}
	forceCtx, force := context.WithCancelCause(ctx)
	defer force(nil)
	command := exec.CommandContext(forceCtx, "cat")
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go current.awaitShutdown(exited, force)
	err = command.Wait()
	close(exited)
	cause := context.Cause(forceCtx)
	if err == nil || cause == nil || !strings.Contains(cause.Error(), "native idle shutdown") {
		t.Fatalf("unresponsive native shutdown was not escalated with a visible reason: %v", err)
	}
}

func TestIdleShutdownIgnoresPassiveMCPRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var logs bytes.Buffer
	testLog, err := NewLogger(&logs, slog.LevelInfo, LogFormatText)
	if err != nil {
		t.Fatal(err)
	}
	current := newLiveSession()
	current.id = 86
	current.logger = testLog.With("component", "session", "session_id", current.id)
	current.idleTimeout, current.shutdownTimeout = time.Nanosecond, 10*time.Millisecond
	var sequence uint64
	report := func(rev uint64, state harness.ActivityState, detail string) harness.Control {
		t.Helper()
		sequence++
		control, err := current.report(harness.Activity{
			Sequence: sequence,
			Revision: rev,
			State:    state,
			Detail:   detail,
		})
		if err != nil {
			t.Fatal(err)
		}
		return control
	}

	serviceCtx, stopService := context.WithCancel(ctx)
	defer stopService()

	type inflight struct {
		path    string
		body    string
		release chan struct{}
	}
	held := make(chan inflight, 8)
	var completed atomic.Int32
	terminal := session.Terminal{BeginCall: current.beginCall}
	service := httptest.NewServer(terminal.Service(serviceCtx, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-Hold") == "1" {
			release := make(chan struct{})
			held <- inflight{path: r.URL.Path, body: string(body), release: release}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		completed.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})))
	defer service.Close()

	startHeld := func(path, body string) (inflight, <-chan error) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, service.URL+path, strings.NewReader(body))
			if err != nil {
				done <- err
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Hold", "1")
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
			done <- err
		}()
		select {
		case req := <-held:
			if req.body != body {
				t.Fatalf("forwarded body for %s = %q, want %q", path, req.body, body)
			}
			return req, done
		case <-ctx.Done():
			t.Fatalf("held request %s did not arrive", path)
			return inflight{}, done
		}
	}

	// Open a long-lived MCP subscriptions/listen POST stream that stays open
	// across the entire session until execution teardown.
	const listenBody = `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true}}}`
	_, listenDone := startHeld("/mcp/example", listenBody)

	// Start genuinely active calls while subscriptions/listen is open.
	report(2, harness.ActivityWorking, "PreInvocation")
	const readBody = `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"example://doc/1"}}`
	readCall, readDone := startHeld("/mcp/example", readBody)
	const promptBody = `{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"triage"}}`
	promptCall, promptDone := startHeld("/mcp/example", promptBody)

	// Active calls must block idle shutdown even after Stop(fullyIdle=true),
	// and subscriptions/listen must not appear in pendingCalls.
	if report(42, harness.ActivityIdle, "Stop(fullyIdle=true, reason=NO_TOOL_CALL)").Shutdown {
		t.Fatal("active resources/read and prompts/get did not block idle shutdown")
	}
	if summary := current.activitySummary(); !strings.Contains(summary, "/mcp/example resources/read") ||
		!strings.Contains(summary, "/mcp/example prompts/get") ||
		strings.Contains(summary, "subscriptions/listen") {
		t.Fatalf("unexpected activitySummary while active calls in flight: %s", summary)
	}
	if got := logs.String(); !strings.Contains(got, "idle shutdown blocked") ||
		!strings.Contains(got, "/mcp/example resources/read") ||
		!strings.Contains(got, "/mcp/example prompts/get") ||
		strings.Contains(got, "subscriptions/listen") {
		t.Fatalf("unexpected blocked diagnostics log: %q", got)
	}

	// Finish active calls while leaving subscriptions/listen open.
	close(readCall.release)
	close(promptCall.release)
	if err := <-readDone; err != nil {
		t.Fatalf("resources/read failed: %v", err)
	}
	if err := <-promptDone; err != nil {
		t.Fatalf("prompts/get failed: %v", err)
	}

	// First idle report after active calls drain starts idleSince.
	if report(42, harness.ActivityIdle, "Stop(fullyIdle=true, reason=NO_TOOL_CALL)").Shutdown {
		t.Fatal("first idle heartbeat after active calls drained should start idle interval, not shut down immediately")
	}

	// Passive/background MCP POSTs arriving while idle must reach the handler
	// intact and must not reset idleSince or block shutdown.
	passiveRequests := []struct {
		path string
		body string
	}{
		{"/mcp/example", `{"jsonrpc":"2.0","id":4,"method":"ping"}`},
		{"/mcp/example", `{"jsonrpc":"2.0","id":5,"method":"tools/list"}`},
		{"/mcp/example", `{"jsonrpc":"2.0","id":6,"method":"resources/list"}`},
		{"/mcp/example", `{"jsonrpc":"2.0","id":7,"method":"server/discover"}`},
		{"/mcp/example", `{"jsonrpc":"2.0","id":8,"method":"initialize","params":{}}`},
		{"/mcp/example", `{"jsonrpc":"2.0","method":"notifications/initialized"}`},
		{"/mcp/example", `{"jsonrpc":"2.0","id":"srv-1","result":{"roots":[]}}`},
		{"/harness/pact_chief", `{"jsonrpc":"2.0","id":9,"method":"ping"}`},
	}
	for _, tc := range passiveRequests {
		resp, err := http.Post(service.URL+tc.path, "application/json", strings.NewReader(tc.body))
		if err != nil {
			t.Fatalf("passive POST %s failed: %v", tc.path, err)
		}
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(got) != tc.body {
			t.Fatalf("passive POST %s = %d %q, want 200 %q", tc.path, resp.StatusCode, got, tc.body)
		}
	}

	// Next idle heartbeat must request shutdown promptly despite the open
	// subscriptions/listen stream and intervening passive POSTs.
	if !report(42, harness.ActivityIdle, "Stop(fullyIdle=true, reason=NO_TOOL_CALL)").Shutdown {
		t.Fatalf("idle shutdown did not trigger with only subscriptions/listen open (%s)", current.activitySummary())
	}

	// Once stopping is acknowledged, new active calls must be rejected.
	report(42, harness.ActivityStopping, "")
	before := completed.Load()
	for _, body := range []string{
		readBody,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"create_issue"}}`,
	} {
		resp, err := http.Post(service.URL+"/mcp/example", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("stopping POST failed: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("stopping execution admitted active call %s: status %d", body, resp.StatusCode)
		}
	}
	if completed.Load() != before {
		t.Fatal("rejected active call reached downstream handler")
	}

	// Execution teardown must still cancel the untracked subscriptions/listen stream.
	stopService()
	select {
	case <-listenDone:
	case <-ctx.Done():
		t.Fatal("execution teardown did not cancel open subscriptions/listen stream")
	}
}

func attachNativeTest(t *testing.T, ctx context.Context, current *liveSession) (net.Conn, <-chan error) {
	t.Helper()
	listener, err := net.Listen("unix", filepath.Join(t.TempDir(), "attach.sock"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		defer listener.Close()
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		done <- current.attach(ctx, json.NewDecoder(conn), json.NewEncoder(conn), docker.TerminalSize{Rows: 24, Cols: 80})
	}()
	conn, err := net.Dial("unix", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	decoder := json.NewDecoder(conn)
	var history response
	if err := decoder.Decode(&history); err != nil {
		t.Fatal(err)
	}
	if history.Error != "" {
		t.Fatal(history.Error)
	}
	go func() {
		for decoder.Decode(&response{}) == nil {
		}
	}()
	return conn, done
}
