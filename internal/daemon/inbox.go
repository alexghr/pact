package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/alexghr/pact/internal/chief"
	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/session"
	"github.com/alexghr/pact/internal/state"
)

const (
	chiefTriageTimeout = 5 * time.Minute
	chiefIdleTimeout   = 3 * time.Second
	recentInboxLimit   = 10
)

type inboxSessionRun struct {
	Done <-chan struct{}
	Err  func() error
}

type inboxSessionLauncher func(ctx context.Context, cfg config.HostConfig, opts session.Options, idleTimeout time.Duration) (inboxSessionRun, error)

// runChief claims and triages queued chief items one at a time on the Chief's
// persistent workspace when a chief section is configured.
func runChief(ctx context.Context, startupCfg config.HostConfig, store *state.Store, wakeChief, wakeWorker chan struct{}, launch inboxSessionLauncher) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		loaded, err := loadInboxConfig(startupCfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "chief config: %v\n", err)
		} else if loaded.Chief != nil {
			item, ok, err := store.ClaimInbox(ctx, state.InboxTargetChief)
			if err != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "chief claim inbox: %v\n", err)
			}
			if ok {
				triageItem(ctx, loaded, store, item, wakeWorker, launch)
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-wakeChief:
		case <-ticker.C:
		}
	}
}

// runWorker claims and executes queued worker items one at a time in fresh
// managed workspaces.
func runWorker(ctx context.Context, startupCfg config.HostConfig, store *state.Store, wakeWorker chan struct{}, launch inboxSessionLauncher) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		loaded, err := loadInboxConfig(startupCfg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "worker config: %v\n", err)
		} else {
			item, ok, err := store.ClaimInbox(ctx, state.InboxTargetWorker)
			if err != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "worker claim inbox: %v\n", err)
			}
			if ok {
				executeWorkerItem(ctx, loaded, store, item, launch)
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-wakeWorker:
		case <-ticker.C:
		}
	}
}

func loadInboxConfig(startupCfg config.HostConfig) (config.HostConfig, error) {
	if startupCfg.Path == "" {
		return startupCfg, nil
	}
	return validateSessionConfig(startupCfg, startupCfg.Path)
}

func triageItem(ctx context.Context, cfg config.HostConfig, store *state.Store, item state.InboxItem, wakeWorker chan struct{}, launch inboxSessionLauncher) {
	chiefBackend, chiefModel, chiefEffort, err := cfg.ResolveTargetSettings(state.InboxTargetChief, item.Harness, item.Model, item.Effort)
	if err != nil {
		finishUndecidedTriage(ctx, ctx, store, item.ID, err)
		return
	}
	defaultWorkerBackend, _, _, err := cfg.ResolveTargetSettings(state.InboxTargetWorker, "", "", "")
	if err != nil {
		finishUndecidedTriage(ctx, ctx, store, item.ID, err)
		return
	}

	recent := recentInboxContext(ctx, store, item.ID, recentInboxLimit)

	handler := chief.NewHandler(chief.Actions{
		Dispatch: func(callCtx context.Context, req chief.DispatchRequest) (int64, error) {
			backend, model, effort, err := cfg.ResolveTargetSettings(state.InboxTargetWorker, req.Harness, req.Model, req.Effort)
			if err != nil {
				return 0, err
			}
			childID, err := store.CompleteInboxAndEnqueue(callCtx, item.ID, state.EnqueueInboxItem{
				Target:  state.InboxTargetWorker,
				Source:  state.InboxSourceChief,
				Text:    req.Brief,
				Harness: backend,
				Model:   model,
				Effort:  effort,
			})
			if err != nil {
				return 0, err
			}
			signalWake(wakeWorker)
			return childID, nil
		},
		Dismiss: func(callCtx context.Context, reason string) error {
			return store.FinishInboxItem(callCtx, item.ID, state.InboxStatusDismissed, reason)
		},
		NeedsHumanInput: func(callCtx context.Context, reason string) (int64, error) {
			return store.CompleteInboxAndEnqueue(callCtx, item.ID, state.EnqueueInboxItem{
				Target: state.InboxTargetHuman,
				Source: state.InboxSourceChief,
				Text:   reason,
			})
		},
	})

	opts := session.Options{
		InboxItemID:  item.ID,
		Workspace:    cfg.Chief.Workspace,
		Title:        fmt.Sprintf("Chief triage item %d", item.ID),
		Backend:      chiefBackend,
		Model:        chiefModel,
		Effort:       chiefEffort,
		ConfigPath:   cfg.Path,
		SystemPrompt: chief.SystemPrompt(cfg.Chief.Prompt, defaultWorkerBackend),
		Prompt: chief.UserPrompt(chief.Signal{
			ID:        item.ID,
			ParentID:  item.ParentID,
			Source:    item.Source,
			Text:      item.Text,
			CreatedAt: item.CreatedAt,
		}, recent),
		ExtraMCP: map[string]http.Handler{chief.MCPServerName: handler},
	}

	triageCtx, cancelTriage := context.WithTimeout(ctx, chiefTriageTimeout)
	defer cancelTriage()

	run, err := launch(triageCtx, cfg, opts, chiefIdleTimeout)
	if err != nil {
		finishUndecidedTriage(ctx, triageCtx, store, item.ID, err)
		return
	}

	<-run.Done
	if !handler.Decided() {
		finishUndecidedTriage(ctx, triageCtx, store, item.ID, run.Err())
	}
}

func finishUndecidedTriage(daemonCtx, triageCtx context.Context, store *state.Store, itemID int64, runErr error) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if daemonCtx.Err() != nil {
		if err := store.FinishInboxItem(cleanupCtx, itemID, state.InboxStatusInterrupted, "daemon stopped while running; safe to retry"); err != nil && !errors.Is(err, sql.ErrNoRows) {
			fmt.Fprintf(os.Stderr, "interrupt chief item %d: %v\n", itemID, err)
		}
		return
	}

	detail := "chief exited without recording a decision"
	if triageCtx.Err() != nil {
		detail = "chief triage timed out"
	} else if runErr != nil {
		detail = runErr.Error()
	}
	if err := store.FinishInboxItem(cleanupCtx, itemID, state.InboxStatusFailed, detail); err != nil && !errors.Is(err, sql.ErrNoRows) {
		fmt.Fprintf(os.Stderr, "fail chief item %d: %v\n", itemID, err)
	}
}

func executeWorkerItem(ctx context.Context, cfg config.HostConfig, store *state.Store, item state.InboxItem, launch inboxSessionLauncher) {
	backend, model, effort, err := cfg.ResolveTargetSettings(state.InboxTargetWorker, item.Harness, item.Model, item.Effort)
	if err != nil {
		finishWorkerItem(ctx, store, item.ID, err)
		return
	}

	opts := session.Options{
		InboxItemID: item.ID,
		Title:       fmt.Sprintf("Inbox item %d", item.ID),
		Backend:     backend,
		Model:       model,
		Effort:      effort,
		Prompt:      item.Text,
		ConfigPath:  cfg.Path,
	}

	run, err := launch(ctx, cfg, opts, 0)
	if err != nil {
		finishWorkerItem(ctx, store, item.ID, err)
		return
	}

	<-run.Done
	finishWorkerItem(ctx, store, item.ID, run.Err())
}

func finishWorkerItem(daemonCtx context.Context, store *state.Store, itemID int64, runErr error) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	status := state.InboxStatusCompleted
	detail := ""
	switch {
	case daemonCtx.Err() != nil:
		status = state.InboxStatusInterrupted
		detail = "daemon stopped while running; safe to retry"
	case runErr != nil:
		status = state.InboxStatusFailed
		detail = runErr.Error()
	}
	if err := store.FinishInboxItem(cleanupCtx, itemID, status, detail); err != nil && !errors.Is(err, sql.ErrNoRows) {
		fmt.Fprintf(os.Stderr, "finish worker item %d: %v\n", itemID, err)
	}
}

func recentInboxContext(ctx context.Context, store *state.Store, excludeID int64, limit int) []chief.RecentItem {
	items, err := store.InboxItems(ctx)
	if err != nil {
		if ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "read recent inbox context: %v\n", err)
		}
		return nil
	}
	recent := make([]chief.RecentItem, 0, min(len(items), limit))
	for i := len(items) - 1; i >= 0 && len(recent) < limit; i-- {
		item := items[i]
		if item.ID == excludeID {
			continue
		}
		recent = append(recent, chief.RecentItem{
			ID:        item.ID,
			ParentID:  item.ParentID,
			Target:    item.Target,
			Source:    item.Source,
			Status:    item.Status,
			SessionID: item.SessionID,
			Detail:    item.Detail,
			Text:      item.Text,
		})
	}
	return recent
}

func signalWake(ch chan struct{}) {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}
