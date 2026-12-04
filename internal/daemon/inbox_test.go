package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/chief"
	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/session"
	"github.com/alexghr/pact/internal/state"
)

func callChiefTool(t *testing.T, handler http.Handler, name string, args map[string]any) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/harness/pact_chief", strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("chief tool %s status = %d: %s", name, w.Code, w.Body.String())
	}
	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Result.IsError {
		t.Fatalf("chief tool %s failed: %s (%v)", name, w.Body.String(), err)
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

func awaitChildItem(t *testing.T, ctx context.Context, store *state.Store, parentID int64, wantStatus string) state.InboxItem {
	t.Helper()
	deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		items, err := store.InboxItems(deadline)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if item.ParentID == parentID && (wantStatus == "" || item.Status == wantStatus) {
				return item
			}
		}
		select {
		case <-deadline.Done():
			t.Fatalf("no child of item %d reached status %q; items = %+v", parentID, wantStatus, items)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func trackMaxConcurrency(inFlight, maxSeen *atomic.Int32) func() {
	n := inFlight.Add(1)
	for {
		prev := maxSeen.Load()
		if n <= prev || maxSeen.CompareAndSwap(prev, n) {
			break
		}
	}
	return func() { inFlight.Add(-1) }
}

func TestInboxChiefAndWorkerSchedulersEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	root := t.TempDir()
	chiefWorkspace := filepath.Join(root, "chief")
	store, err := session.OpenStore(ctx, filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SetInboxEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}

	cfg := config.HostConfig{
		WorkspaceRoot:  root,
		DefaultHarness: "pi",
		Chief: &config.Chief{
			Harness:   "agy",
			Model:     "gemini-fast",
			Effort:    "low",
			Prompt:    "Keep briefs crisp.",
			Workspace: chiefWorkspace,
		},
	}

	var chiefInFlight, maxChiefConcurrent atomic.Int32
	var workerInFlight, maxWorkerConcurrent atomic.Int32
	var mu sync.Mutex
	var workerRuns []session.Options

	launch := func(runCtx context.Context, _ config.HostConfig, opts session.Options, _ time.Duration) (inboxSessionRun, error) {
		isChief := opts.ExtraMCP != nil && opts.ExtraMCP[chief.MCPServerName] != nil
		var release func()
		if isChief {
			release = trackMaxConcurrency(&chiefInFlight, &maxChiefConcurrent)
			if opts.Backend != "agy" || opts.Model != "gemini-fast" || opts.Effort != "low" || opts.Workspace != chiefWorkspace {
				t.Errorf("unexpected chief options: %+v", opts)
			}
			if !strings.Contains(opts.SystemPrompt, "Keep briefs crisp.") {
				t.Errorf("chief system prompt missing custom prompt: %s", opts.SystemPrompt)
			}
		} else {
			release = trackMaxConcurrency(&workerInFlight, &maxWorkerConcurrent)
			mu.Lock()
			workerRuns = append(workerRuns, opts)
			mu.Unlock()
		}

		wsPath := opts.Workspace
		if wsPath == "" {
			wsPath = t.TempDir()
		}
		saved, err := store.CreateSession(runCtx, state.Workspace{Path: wsPath, Status: "ready"}, state.Session{
			Title:    opts.Title,
			Backend:  opts.Backend,
			Settings: state.Settings{Model: opts.Model, Effort: opts.Effort},
		}, opts.InboxItemID)
		if err != nil {
			release()
			return inboxSessionRun{}, err
		}

		done := make(chan struct{})
		go func() {
			defer func() {
				release()
				close(done)
			}()
			_ = store.StartExecution(context.Background(), saved.ExecutionID)
			if isChief {
				handler := opts.ExtraMCP[chief.MCPServerName]
				switch {
				case strings.Contains(opts.Prompt, "<<<SIGNAL\nDraft PR for bug 1\nSIGNAL>>>"):
					callChiefTool(t, handler, "dispatch", map[string]any{
						"harness": "agy",
						"model":   "gpt-6.2-sol",
						"effort":  "high",
						"brief":   "Investigate bug 1 and open a draft PR.",
					})
				case strings.Contains(opts.Prompt, "<<<SIGNAL\nCheck flaky lint\nSIGNAL>>>"):
					callChiefTool(t, handler, "dispatch", map[string]any{
						"brief": "Reproduce and fix the flaky lint check.",
					})
				case strings.Contains(opts.Prompt, "<<<SIGNAL\nNoisy cron alert\nSIGNAL>>>"):
					callChiefTool(t, handler, "dismiss", map[string]any{"reason": "expected nightly alert"})
				case strings.Contains(opts.Prompt, "<<<SIGNAL\nMigrate prod?\nSIGNAL>>>"):
					callChiefTool(t, handler, "needs_human_input", map[string]any{"reason": "confirm maintenance window"})
				case strings.Contains(opts.Prompt, "<<<SIGNAL\nSilent failure\nSIGNAL>>>") && !strings.Contains(opts.Prompt, "Source: retry"):
					// First attempt exits without recording a decision.
				case strings.Contains(opts.Prompt, "<<<SIGNAL\nSilent failure\nSIGNAL>>>") && strings.Contains(opts.Prompt, "Source: retry"):
					callChiefTool(t, handler, "dismiss", map[string]any{"reason": "handled on retry"})
				}
				_ = store.FinishExecution(context.Background(), saved.ExecutionID, state.Succeeded, 0, "", "detachedIdle")
				return
			}

			// Worker session confirms delivery and finishes cleanly.
			_ = store.BindBackendRef(context.Background(), saved.ExecutionID, "worker-conv", true)
			_ = store.FinishExecution(context.Background(), saved.ExecutionID, state.Succeeded, 0, "", "detachedIdle")
		}()

		return inboxSessionRun{Done: done, Err: func() error { return nil }}, nil
	}

	wakeChief := make(chan struct{}, 1)
	wakeWorker := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Go(func() { runChief(ctx, cfg, store, wakeChief, wakeWorker, launch) })
	wg.Go(func() { runWorker(ctx, cfg, store, wakeWorker, launch) })
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	idDispatch, err := store.AddManualSignal(ctx, "Draft PR for bug 1", "")
	if err != nil {
		t.Fatal(err)
	}
	idDefaultWorker, err := store.AddManualSignal(ctx, "Check flaky lint", "")
	if err != nil {
		t.Fatal(err)
	}
	idDismiss, err := store.AddManualSignal(ctx, "Noisy cron alert", "")
	if err != nil {
		t.Fatal(err)
	}
	idHuman, err := store.AddManualSignal(ctx, "Migrate prod?", "")
	if err != nil {
		t.Fatal(err)
	}
	idSilent, err := store.AddManualSignal(ctx, "Silent failure", "")
	if err != nil {
		t.Fatal(err)
	}
	signalWake(wakeChief)

	gotDispatch := awaitInboxStatus(t, ctx, store, idDispatch, state.InboxStatusCompleted)
	gotDefault := awaitInboxStatus(t, ctx, store, idDefaultWorker, state.InboxStatusCompleted)
	gotDismiss := awaitInboxStatus(t, ctx, store, idDismiss, state.InboxStatusDismissed)
	gotHumanParent := awaitInboxStatus(t, ctx, store, idHuman, state.InboxStatusCompleted)
	gotSilent := awaitInboxStatus(t, ctx, store, idSilent, state.InboxStatusFailed)

	// Dispatched worker items complete end-to-end with lineage and delivery evidence.
	worker1 := awaitChildItem(t, ctx, store, idDispatch, state.InboxStatusCompleted)
	if worker1.Target != state.InboxTargetWorker || worker1.Source != state.InboxSourceChief ||
		worker1.Text != "Investigate bug 1 and open a draft PR." ||
		worker1.Harness != "agy" || worker1.Model != "gpt-6.2-sol" || worker1.Effort != "high" ||
		worker1.SessionID == 0 || worker1.LaunchedAt == 0 || worker1.DeliveredAt == 0 {
		t.Fatalf("worker1 = %+v", worker1)
	}

	worker2 := awaitChildItem(t, ctx, store, idDefaultWorker, state.InboxStatusCompleted)
	if worker2.Target != state.InboxTargetWorker || worker2.Source != state.InboxSourceChief ||
		worker2.Harness != "pi" || worker2.Model != "" || worker2.Effort != "" ||
		worker2.SessionID == 0 || worker2.DeliveredAt == 0 {
		t.Fatalf("worker2 = %+v", worker2)
	}

	if gotDispatch.SessionID == 0 || gotDefault.SessionID == 0 {
		t.Fatalf("chief items missing session IDs: dispatch=%+v default=%+v", gotDispatch, gotDefault)
	}
	if gotDismiss.Detail != "expected nightly alert" || gotDismiss.SessionID == 0 {
		t.Fatalf("dismissed item = %+v", gotDismiss)
	}

	// needs_human_input completes the chief item and queues a human inbox child.
	if gotHumanParent.SessionID == 0 {
		t.Fatalf("human parent missing session ID: %+v", gotHumanParent)
	}
	humanChild := awaitChildItem(t, ctx, store, idHuman, state.InboxStatusQueued)
	if humanChild.Target != state.InboxTargetHuman || humanChild.Source != state.InboxSourceChief ||
		humanChild.Text != "confirm maintenance window" || humanChild.SessionID != 0 {
		t.Fatalf("human child = %+v", humanChild)
	}

	// Silent chief exit marks failed; RetryInbox creates a new child item that chief processes.
	if !strings.Contains(gotSilent.Detail, "without recording a decision") {
		t.Fatalf("silent failure item = %+v", gotSilent)
	}
	retried, err := store.RetryInbox(ctx, idSilent)
	if err != nil || retried.ParentID != idSilent || retried.Source != state.InboxSourceRetry || retried.Target != state.InboxTargetChief {
		t.Fatalf("RetryInbox = (%+v, %v)", retried, err)
	}
	signalWake(wakeChief)
	retriedDone := awaitInboxStatus(t, ctx, store, retried.ID, state.InboxStatusDismissed)
	if retriedDone.Detail != "handled on retry" {
		t.Fatalf("retried item = %+v", retriedDone)
	}

	// Human item remains queued (never claimed by either scheduler).
	humanStillQueued, err := store.InboxItem(ctx, humanChild.ID)
	if err != nil || humanStillQueued.Status != state.InboxStatusQueued {
		t.Fatalf("human item changed unexpectedly: %+v, %v", humanStillQueued, err)
	}

	mu.Lock()
	gotWorkers := append([]session.Options(nil), workerRuns...)
	mu.Unlock()
	if len(gotWorkers) != 2 || gotWorkers[0].Backend != "agy" || gotWorkers[0].Model != "gpt-6.2-sol" || gotWorkers[0].Effort != "high" ||
		gotWorkers[1].Backend != "pi" {
		t.Fatalf("workerRuns = %+v", gotWorkers)
	}
	if maxChiefConcurrent.Load() != 1 || maxWorkerConcurrent.Load() != 1 {
		t.Fatalf("concurrency exceeded 1: chief=%d worker=%d", maxChiefConcurrent.Load(), maxWorkerConcurrent.Load())
	}
}

func TestWorkerSchedulerFailureAndRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	store, err := session.OpenStore(ctx, filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SetInboxEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}

	cfg := config.HostConfig{WorkspaceRoot: t.TempDir(), DefaultHarness: "pi"}
	var attempts atomic.Int32
	launch := func(runCtx context.Context, _ config.HostConfig, opts session.Options, _ time.Duration) (inboxSessionRun, error) {
		if attempts.Add(1) == 1 {
			return inboxSessionRun{}, errors.New("docker daemon unavailable")
		}
		saved, err := store.CreateSession(runCtx, state.Workspace{Path: t.TempDir(), Status: "ready"}, state.Session{
			Title:    opts.Title,
			Backend:  opts.Backend,
			Settings: state.Settings{Model: opts.Model, Effort: opts.Effort},
		}, opts.InboxItemID)
		if err != nil {
			return inboxSessionRun{}, err
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = store.FinishExecution(context.Background(), saved.ExecutionID, state.Succeeded, 0, "", "")
		}()
		return inboxSessionRun{Done: done, Err: func() error { return nil }}, nil
	}

	wakeWorker := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Go(func() { runWorker(ctx, cfg, store, wakeWorker, launch) })
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	id, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
		Target:  state.InboxTargetWorker,
		Source:  state.InboxSourceManual,
		Text:    "Fix flaky test",
		Harness: "agy",
		Model:   "gemini-pro",
		Effort:  "medium",
	})
	if err != nil {
		t.Fatal(err)
	}
	signalWake(wakeWorker)

	failed := awaitInboxStatus(t, ctx, store, id, state.InboxStatusFailed)
	if !strings.Contains(failed.Detail, "docker daemon unavailable") {
		t.Fatalf("failed worker item = %+v", failed)
	}

	retried, err := store.RetryInbox(ctx, id)
	if err != nil || retried.ParentID != id || retried.Target != state.InboxTargetWorker ||
		retried.Source != state.InboxSourceRetry || retried.Harness != "agy" ||
		retried.Model != "gemini-pro" || retried.Effort != "medium" {
		t.Fatalf("retried worker item = %+v, %v", retried, err)
	}
	signalWake(wakeWorker)

	completed := awaitInboxStatus(t, ctx, store, retried.ID, state.InboxStatusCompleted)
	if completed.SessionID == 0 {
		t.Fatalf("completed retry missing session ID: %+v", completed)
	}
}

func TestSchedulersRunConcurrentlyAndMarkInterruptedOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	root := t.TempDir()
	store, err := session.OpenStore(ctx, filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.SetInboxEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}

	chiefID, err := store.AddManualSignal(ctx, "Long triage", "")
	if err != nil {
		t.Fatal(err)
	}
	workerID, err := store.EnqueueInbox(ctx, state.EnqueueInboxItem{
		Target: state.InboxTargetWorker,
		Source: state.InboxSourceManual,
		Text:   "Long worker task",
	})
	if err != nil {
		t.Fatal(err)
	}

	chiefStarted := make(chan struct{})
	workerStarted := make(chan struct{})
	launch := func(runCtx context.Context, _ config.HostConfig, opts session.Options, _ time.Duration) (inboxSessionRun, error) {
		wsPath := opts.Workspace
		if wsPath == "" {
			wsPath = t.TempDir()
		}
		saved, err := store.CreateSession(runCtx, state.Workspace{Path: wsPath, Status: "ready"}, state.Session{Backend: opts.Backend}, opts.InboxItemID)
		if err != nil {
			return inboxSessionRun{}, err
		}
		if opts.InboxItemID == chiefID {
			close(chiefStarted)
		} else {
			close(workerStarted)
		}
		done := make(chan struct{})
		go func() {
			<-runCtx.Done()
			_ = store.FinishExecution(context.Background(), saved.ExecutionID, state.Interrupted, 1, "cancelled", "")
			close(done)
		}()
		return inboxSessionRun{Done: done, Err: func() error { return runCtx.Err() }}, nil
	}

	cfg := config.HostConfig{
		WorkspaceRoot: root,
		Chief:         &config.Chief{Workspace: filepath.Join(root, "chief")},
	}
	wakeChief := make(chan struct{}, 1)
	wakeWorker := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Go(func() { runChief(ctx, cfg, store, wakeChief, wakeWorker, launch) })
	wg.Go(func() { runWorker(ctx, cfg, store, wakeWorker, launch) })
	signalWake(wakeChief)
	signalWake(wakeWorker)

	// Both schedulers run concurrently without blocking one another.
	<-chiefStarted
	<-workerStarted
	cancel()
	wg.Wait()

	for _, id := range []int64{chiefID, workerID} {
		item, err := store.InboxItem(t.Context(), id)
		if err != nil || item.Status != state.InboxStatusInterrupted {
			t.Fatalf("cancelled item %d = %+v, %v", id, item, err)
		}
		retried, err := store.RetryInbox(t.Context(), id)
		if err != nil || retried.ParentID != id || retried.Source != state.InboxSourceRetry {
			t.Fatalf("RetryInbox(%d) after interrupt = (%+v, %v)", id, retried, err)
		}
	}
}
