package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alexghr/pact/internal/chief"
	"github.com/alexghr/pact/internal/config"
	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/session"
	"github.com/alexghr/pact/internal/state"
)

const (
	chiefTriageTimeout = 5 * time.Minute
	recentInboxLimit   = 10
)

type inboxScheduler struct {
	startupCfg config.HostConfig
	store      *state.Store
	logger     *slog.Logger
	sessionLog *slog.Logger
	mu         *sync.Mutex
	sessions   map[int64]*liveSession
	workers    *sync.WaitGroup
	wakeChief  chan struct{}
	wakeWorker chan struct{}
	wakeStaff  chan struct{}
}

func (s *inboxScheduler) log() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return defaultLogger(nil).With("component", "inbox")
}

// runChief claims and triages queued chief items one at a time on the Chief's
// persistent workspace when a chief section is configured.
func (s *inboxScheduler) runChief(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if s.chiefTick(ctx, time.Now()) {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wakeChief:
		case <-ticker.C:
		}
	}
}

func (s *inboxScheduler) chiefTick(ctx context.Context, now time.Time) bool {
	log := s.log()
	dueWakeup, err := s.store.HasDueTimeWakeup(ctx, now)
	if err != nil && ctx.Err() == nil {
		log.Error("chief wakeup query failed", "err", err)
	}
	ready, err := s.store.HasQueuedInbox(ctx, state.InboxTargetChief)
	if err != nil && ctx.Err() == nil {
		log.Error("inbox query failed", "target", state.InboxTargetChief, "err", err)
	}
	if !dueWakeup && !ready {
		return false
	}
	loaded, err := loadInboxConfig(s.startupCfg)
	if err != nil {
		log.Error("inbox config load failed", "target", state.InboxTargetChief, "err", err)
		return false
	}
	if loaded.Chief == nil {
		return false
	}
	if dueWakeup && s.fireDueWakeups(ctx, now) {
		ready = true
	}
	if !ready {
		return false
	}
	item, ok, err := s.claimChiefInbox(ctx, loaded)
	if err != nil && ctx.Err() == nil {
		log.Error("inbox claim failed", "target", state.InboxTargetChief, "err", err)
	}
	if !ok {
		return false
	}
	log.Info("inbox item claimed", "target", state.InboxTargetChief, "inbox_id", item.ID)
	s.triageItem(ctx, loaded, item)
	return true
}

func (s *inboxScheduler) claimChiefInbox(ctx context.Context, cfg config.HostConfig) (state.InboxItem, bool, error) {
	workspace, err := config.CanonicalPath(chiefWorkspacePath(cfg))
	if err != nil {
		return state.InboxItem{}, false, err
	}

	// The running claim reserves the workspace until the live session is
	// registered. Manual start and cold resume check both under this lock.
	s.mu.Lock()
	defer s.mu.Unlock()
	if activeWorkspaceSession(s.sessions, workspace) != 0 {
		return state.InboxItem{}, false, nil
	}
	if id, err := s.store.UnconfirmedWorkspaceSession(ctx, workspace); id != 0 || err != nil {
		return state.InboxItem{}, false, err
	}
	return s.store.ClaimInbox(ctx, state.InboxTargetChief)
}

func (s *inboxScheduler) fireDueWakeups(ctx context.Context, now time.Time) bool {
	fired, err := s.store.FireDueTimeWakeups(ctx, now)
	if err != nil {
		if ctx.Err() == nil {
			s.log().Error("chief wakeup fire failed", "err", err)
		}
		return false
	}
	for _, w := range fired {
		s.log().Info("chief wakeup fired",
			"wakeup_id", w.ID,
			"inbox_id", w.FiredInboxID,
			"source_inbox_id", w.SourceInboxID,
			"hop", w.Hop,
		)
	}
	return len(fired) > 0
}

// runWorker claims and executes queued worker items one at a time in fresh
// managed workspaces.
func (s *inboxScheduler) runWorker(ctx context.Context) {
	log := s.log()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		ready, err := s.store.HasQueuedInbox(ctx, state.InboxTargetWorker)
		if err != nil && ctx.Err() == nil {
			log.Error("inbox query failed", "target", state.InboxTargetWorker, "err", err)
		}
		if ready {
			loaded, err := loadInboxConfig(s.startupCfg)
			if err != nil {
				log.Error("inbox config load failed", "target", state.InboxTargetWorker, "err", err)
			} else {
				item, ok, err := s.store.ClaimInbox(ctx, state.InboxTargetWorker)
				if err != nil && ctx.Err() == nil {
					log.Error("inbox claim failed", "target", state.InboxTargetWorker, "err", err)
				}
				if ok {
					log.Info("inbox item claimed", "target", state.InboxTargetWorker, "inbox_id", item.ID)
					s.executeWorkerItem(ctx, loaded, item)
					continue
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wakeWorker:
		case <-ticker.C:
		}
	}
}

// runStaff launches queued items for configured staff members concurrently
// across distinct staff while serializing each staff member FIFO on their
// persistent workspace.
func (s *inboxScheduler) runStaff(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if s.drainQueuedStaff(ctx) {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wakeStaff:
		case <-ticker.C:
		}
	}
}

func (s *inboxScheduler) drainQueuedStaff(ctx context.Context) bool {
	log := s.log()
	targets, err := s.store.QueuedStaffTargets(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Error("inbox query failed", "target", "staff", "err", err)
		}
		return false
	}
	if len(targets) == 0 {
		return false
	}
	loaded, err := loadInboxConfig(s.startupCfg)
	if err != nil {
		log.Error("inbox config load failed", "target", "staff", "err", err)
		return false
	}

	progressed := false
	for _, target := range targets {
		member, configured := loaded.Staff[target]
		if !configured {
			item, ok, err := s.store.ClaimInbox(ctx, target)
			if err != nil {
				if ctx.Err() == nil {
					log.Error("inbox claim failed", "target", target, "staff", target, "err", err)
				}
				continue
			}
			if ok {
				finishWorkerItem(ctx, s.store, log, target, item.ID, fmt.Errorf("staff %q is not configured", target))
				progressed = true
			}
			continue
		}

		canonical, err := config.CanonicalPath(staffWorkspacePath(loaded, target, member))
		if err != nil {
			item, ok, claimErr := s.store.ClaimInbox(ctx, target)
			if claimErr == nil && ok {
				finishWorkerItem(ctx, s.store, log, target, item.ID, fmt.Errorf("resolve staff.%s.workspace: %w", target, err))
				progressed = true
			}
			continue
		}

		// Serialize live-workspace and unconfirmed-stop checks with ClaimInbox
		// under the daemon registry lock so manual -w / resume cannot race onto
		// the same staff workspace while an inbox item is being claimed.
		s.mu.Lock()
		if activeWorkspaceSession(s.sessions, canonical) != 0 {
			s.mu.Unlock()
			continue
		}
		unconfirmedID, unconfirmedErr := s.store.UnconfirmedWorkspaceSession(ctx, canonical)
		if unconfirmedErr != nil {
			s.mu.Unlock()
			if ctx.Err() == nil {
				log.Error("staff unconfirmed workspace check failed", "target", target, "staff", target, "err", unconfirmedErr)
			}
			continue
		}
		if unconfirmedID != 0 {
			s.mu.Unlock()
			continue
		}
		item, ok, err := s.store.ClaimInbox(ctx, target)
		s.mu.Unlock()
		if err != nil {
			if ctx.Err() == nil {
				log.Error("inbox claim failed", "target", target, "staff", target, "err", err)
			}
			continue
		}
		if !ok {
			continue
		}
		progressed = true
		log.Info("inbox item claimed", "target", target, "staff", target, "inbox_id", item.ID)
		s.workers.Go(func() { s.executeStaffItem(ctx, loaded, item, member) })
	}
	return progressed
}

func loadInboxConfig(startupCfg config.HostConfig) (config.HostConfig, error) {
	if startupCfg.Path == "" {
		return startupCfg, nil
	}
	return validateSessionConfig(startupCfg, startupCfg.Path)
}

func (s *inboxScheduler) triageItem(ctx context.Context, cfg config.HostConfig, item state.InboxItem) {
	handler, opts, err := s.prepareTriage(ctx, cfg, item)
	if err != nil {
		finishUndecidedTriage(ctx, ctx, s.store, s.log(), item.ID, err)
		return
	}
	defer handler.Close()

	triageCtx, cancelTriage := context.WithTimeoutCause(ctx, chiefTriageTimeout, fmt.Errorf("chief triage timed out after %s: %w", chiefTriageTimeout, context.DeadlineExceeded))
	defer cancelTriage()

	current, err := launchInboxSession(triageCtx, s.store, s.startupCfg.WorkspaceRoot, s.mu, s.sessions, s.workers, opts, s.sessionLog, state.InboxTargetChief)
	if err != nil {
		s.finishTriage(ctx, triageCtx, handler, item.ID, err)
		return
	}

	<-current.done
	current.mu.Lock()
	runErr := current.err
	current.mu.Unlock()
	s.finishTriage(ctx, triageCtx, handler, item.ID, runErr)
}

func (s *inboxScheduler) prepareTriage(ctx context.Context, cfg config.HostConfig, item state.InboxItem) (*chief.Handler, session.Options, error) {
	chiefBackend, chiefModel, chiefEffort, err := cfg.ResolveTargetSettings(state.InboxTargetChief, item.Harness, item.Model, item.Effort)
	if err != nil {
		return nil, session.Options{}, err
	}
	defaultWorkerBackend, _, _, err := cfg.ResolveTargetSettings(state.InboxTargetWorker, "", "", "")
	if err != nil {
		return nil, session.Options{}, err
	}

	staffNames := slices.Sorted(maps.Keys(cfg.Staff))
	hasStaff := len(staffNames) > 0
	roster, err := s.buildStaffRoster(ctx, cfg, staffNames, defaultWorkerBackend)
	if err != nil {
		return nil, session.Options{}, err
	}
	recent := recentInboxContext(ctx, s.store, s.log(), item.ID, recentInboxLimit)

	var wakeupPtr *state.ChiefWakeup
	if item.Source == state.InboxSourceWakeup {
		wakeup, ok, err := s.store.WakeupByFiredInboxID(ctx, item.ID)
		if err != nil {
			return nil, session.Options{}, err
		}
		if !ok {
			return nil, session.Options{}, fmt.Errorf("wakeup record for inbox item #%d not found", item.ID)
		}
		wakeupPtr = &wakeup
	}

	maxDispatches := cfg.Chief.EffectiveMaxDispatchesPerTurn()
	maxHumanMessages := cfg.Chief.EffectiveMaxHumanMessagesPerTurn()

	handler := chief.NewHandler(s.chiefActions(ctx, cfg, item))

	opts := session.Options{
		InboxItemID:  item.ID,
		Workspace:    chiefWorkspacePath(cfg),
		Title:        fmt.Sprintf("Chief triage item %d", item.ID),
		Backend:      chiefBackend,
		Model:        chiefModel,
		Effort:       chiefEffort,
		ConfigPath:   cfg.Path,
		SystemPrompt: chief.SystemPrompt(cfg.Chief.Prompt, defaultWorkerBackend, hasStaff, maxDispatches, maxHumanMessages),
		Prompt: chief.UserPrompt(chief.Signal{
			ID:        item.ID,
			ParentID:  item.ParentID,
			Source:    item.Source,
			Text:      item.Text,
			CreatedAt: item.CreatedAt,
			ClaimedAt: time.Now().UnixMilli(),
			Wakeup:    wakeupPtr,
		}, roster, recent),
		ExtraMCP: map[string]http.Handler{chief.MCPServerName: handler},
	}
	return handler, opts, nil
}

// Interactive runs have no claimed item. They share triage's routing and
// inspection tools but write standalone items and apply wakeup changes directly.
func (s *inboxScheduler) chiefActions(ctx context.Context, cfg config.HostConfig, item state.InboxItem) chief.Actions {
	interactive := item.ID == 0
	record := func(callCtx context.Context, decision state.ChiefDecision) (state.ChiefDecisionResult, error) {
		if interactive {
			ids, err := s.store.EnqueueChiefItems(callCtx, decision.Children)
			return state.ChiefDecisionResult{ChildIDs: ids}, err
		}
		decision.InboxID = item.ID
		decision.Now = time.Now()
		return s.store.CommitChiefDecision(ctx, decision)
	}

	actions := chief.Actions{
		Interactive:             interactive,
		Staff:                   slices.Sorted(maps.Keys(cfg.Staff)),
		MaxDispatchesPerTurn:    cfg.Chief.EffectiveMaxDispatchesPerTurn(),
		MaxHumanMessagesPerTurn: cfg.Chief.EffectiveMaxHumanMessagesPerTurn(),
		WakeupHop:               item.WakeupHop,
		Dispatch: func(callCtx context.Context, req chief.DispatchRequest) ([]chief.CreatedItem, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := callCtx.Err(); err != nil {
				return nil, err
			}
			freshCfg, err := loadInboxConfig(s.startupCfg)
			if err != nil {
				return nil, fmt.Errorf("reload host config: %w", err)
			}
			if err := req.ValidatePolicy(freshCfg); err != nil {
				return nil, err
			}

			children := make([]state.EnqueueInboxItem, 0, len(req.Tasks)+len(req.HumanMessages))
			created := make([]chief.CreatedItem, 0, len(req.Tasks)+len(req.HumanMessages))

			for i, task := range req.Tasks {
				target := task.Staff
				if target == "" {
					target = state.InboxTargetWorker
				}

				backend, model, effort, err := freshCfg.ResolveTargetSettings(target, task.Harness, task.Model, task.Effort)
				if err != nil {
					return nil, fmt.Errorf("task %d (%s): %w", i+1, target, err)
				}
				children = append(children, state.EnqueueInboxItem{
					Target:  target,
					Source:  state.InboxSourceChief,
					Text:    task.Brief,
					Harness: backend,
					Model:   model,
					Effort:  effort,
				})
				created = append(created, chief.CreatedItem{Target: target})
			}

			for _, msg := range req.HumanMessages {
				children = append(children, state.EnqueueInboxItem{
					Target: state.InboxTargetHuman,
					Source: state.InboxSourceChief,
					Text:   chief.FormatHumanMessage(msg.Kind, msg.Text),
				})
				created = append(created, chief.CreatedItem{
					Target: state.InboxTargetHuman,
					Kind:   msg.Kind,
				})
			}

			detail := req.Summary
			if detail == "" {
				detail = summarizeDispatch(req.Tasks, req.HumanMessages)
			}

			res, err := record(callCtx, state.ChiefDecision{
				Status:          state.InboxStatusCompleted,
				Detail:          detail,
				Children:        children,
				ScheduleWakeup:  req.Wakeups.Schedule,
				CancelWakeupIDs: req.Wakeups.CancelIDs,
			})
			if err != nil {
				return nil, err
			}
			for i, id := range res.ChildIDs {
				created[i].ID = id
			}
			if len(freshCfg.Staff) > 0 {
				signalWake(s.wakeStaff)
			} else {
				signalWake(s.wakeWorker)
			}
			if !interactive {
				s.log().Info("chief decision recorded",
					"inbox_id", item.ID,
					"decision", "dispatch",
					"task_count", len(req.Tasks),
					"human_message_count", len(req.HumanMessages),
				)
			}
			logWakeupDecision(s.log(), item.ID, res)
			return created, nil
		},
		Complete: func(callCtx context.Context, req chief.CompleteRequest) (int64, error) {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if err := callCtx.Err(); err != nil {
				return 0, err
			}
			if interactive && req.HumanNote == "" {
				req.HumanNote = req.Summary
			}
			var children []state.EnqueueInboxItem
			if req.HumanNote != "" {
				children = []state.EnqueueInboxItem{{
					Target: state.InboxTargetHuman,
					Source: state.InboxSourceChief,
					Text:   chief.FormatHumanMessage(chief.HumanMessageKindNote, req.HumanNote),
				}}
			}
			res, err := record(callCtx, state.ChiefDecision{
				Status:          state.InboxStatusCompleted,
				Detail:          req.Summary,
				Children:        children,
				ScheduleWakeup:  req.Wakeups.Schedule,
				CancelWakeupIDs: req.Wakeups.CancelIDs,
			})
			if err != nil {
				return 0, err
			}
			var humanID int64
			if len(res.ChildIDs) > 0 {
				humanID = res.ChildIDs[0]
			}
			if !interactive {
				s.log().Info("chief decision recorded", "inbox_id", item.ID, "decision", "complete", "human_note_id", humanID)
			}
			logWakeupDecision(s.log(), item.ID, res)
			return humanID, nil
		},
		Dismiss: func(callCtx context.Context, req chief.DismissRequest) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := callCtx.Err(); err != nil {
				return err
			}
			res, err := record(callCtx, state.ChiefDecision{
				Status:          state.InboxStatusDismissed,
				Detail:          req.Reason,
				ScheduleWakeup:  req.Wakeups.Schedule,
				CancelWakeupIDs: req.Wakeups.CancelIDs,
			})
			if err != nil {
				return err
			}
			s.log().Info("chief decision recorded", "inbox_id", item.ID, "decision", "dismiss")
			logWakeupDecision(s.log(), item.ID, res)
			return nil
		},
		NeedsHumanInput: func(callCtx context.Context, req chief.NeedsHumanInputRequest) (int64, error) {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if err := callCtx.Err(); err != nil {
				return 0, err
			}
			freshCfg, err := loadInboxConfig(s.startupCfg)
			if err != nil {
				return 0, fmt.Errorf("reload host config: %w", err)
			}
			if freshCfg.Chief == nil {
				return 0, errors.New("chief is no longer configured")
			}
			detail := req.Summary
			if detail == "" {
				detail = "requested human input"
			}
			res, err := record(callCtx, state.ChiefDecision{
				Status: state.InboxStatusCompleted,
				Detail: detail,
				Children: []state.EnqueueInboxItem{{
					Target: state.InboxTargetHuman,
					Source: state.InboxSourceChief,
					Text:   chief.FormatHumanMessage(chief.HumanMessageKindQuestion, req.Reason),
				}},
				ScheduleWakeup:  req.Wakeups.Schedule,
				CancelWakeupIDs: req.Wakeups.CancelIDs,
			})
			if err != nil {
				return 0, err
			}
			if !interactive {
				s.log().Info("chief decision recorded", "inbox_id", item.ID, "decision", "needs_human_input", "child_inbox_id", res.ChildIDs[0])
			}
			logWakeupDecision(s.log(), item.ID, res)
			return res.ChildIDs[0], nil
		},
		ListStaff: func(callCtx context.Context) ([]chief.StaffMember, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := callCtx.Err(); err != nil {
				return nil, err
			}
			freshCfg, err := loadInboxConfig(s.startupCfg)
			if err != nil {
				return nil, fmt.Errorf("reload host config: %w", err)
			}
			defaultBackend, _, _, err := freshCfg.ResolveTargetSettings(state.InboxTargetWorker, "", "", "")
			if err != nil {
				return nil, err
			}
			freshNames := slices.Sorted(maps.Keys(freshCfg.Staff))
			return s.buildStaffRoster(callCtx, freshCfg, freshNames, defaultBackend)
		},
		ListInbox: func(callCtx context.Context, filter state.InboxFilter) ([]state.InboxItem, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := callCtx.Err(); err != nil {
				return nil, err
			}
			if filter.Target != "" && !state.IsValidInboxTarget(filter.Target) {
				return nil, fmt.Errorf("invalid target %q (expected chief, worker, human, or staff name)", filter.Target)
			}
			return s.store.InboxItems(callCtx, filter)
		},
		GetInboxItem: func(callCtx context.Context, id int64) (state.InboxItem, []state.InboxItem, error) {
			if err := ctx.Err(); err != nil {
				return state.InboxItem{}, nil, err
			}
			if err := callCtx.Err(); err != nil {
				return state.InboxItem{}, nil, err
			}
			got, err := s.store.InboxItem(callCtx, id)
			if errors.Is(err, sql.ErrNoRows) {
				return state.InboxItem{}, nil, fmt.Errorf("inbox item #%d not found", id)
			}
			if err != nil {
				return state.InboxItem{}, nil, err
			}
			children, err := s.store.InboxChildren(callCtx, id)
			return got, children, err
		},
		ListWakeups: func(callCtx context.Context, status state.WakeupStatus, limit int) ([]state.ChiefWakeup, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := callCtx.Err(); err != nil {
				return nil, err
			}
			return s.store.ChiefWakeups(callCtx, state.WakeupFilter{Status: status, Limit: limit})
		},
	}
	if interactive {
		actions.Dismiss = nil
		actions.DismissInboxItem = s.store.DismissInboxItem
		actions.ScheduleWakeup = s.store.ScheduleChiefWakeup
		actions.CancelWakeup = s.store.CancelChiefWakeup
	}
	return actions
}

func logWakeupDecision(log *slog.Logger, inboxID int64, res state.ChiefDecisionResult) {
	if res.ScheduledWakeup != nil {
		log.Info("chief wakeup scheduled",
			"inbox_id", inboxID,
			"wakeup_id", res.ScheduledWakeup.ID,
			"hop", res.ScheduledWakeup.Hop,
			"wake_at", time.UnixMilli(res.ScheduledWakeup.WakeAt).UTC().Format(time.RFC3339),
		)
	}
	for _, cancelID := range res.CancelledWakeupIDs {
		log.Info("chief wakeup cancelled", "inbox_id", inboxID, "wakeup_id", cancelID)
	}
}

func (s *inboxScheduler) buildStaffRoster(ctx context.Context, cfg config.HostConfig, staffNames []string, defaultWorkerBackend harness.Name) ([]chief.StaffMember, error) {
	if len(staffNames) == 0 {
		return nil, nil
	}

	items, err := s.store.ActiveStaffInboxItems(ctx)
	if err != nil {
		return nil, err
	}
	runningByStaff := make(map[string]state.InboxItem)
	queuedCountByStaff := make(map[string]int)
	queuedByStaff := make(map[string][]chief.StaffQueuedItem)
	for _, item := range items {
		switch item.Status {
		case state.InboxStatusRunning:
			if _, exists := runningByStaff[item.Target]; !exists {
				runningByStaff[item.Target] = item
			}
		case state.InboxStatusQueued:
			queuedCountByStaff[item.Target]++
			if len(queuedByStaff[item.Target]) < chief.MaxStaffQueuedPreview {
				queuedByStaff[item.Target] = append(queuedByStaff[item.Target], chief.StaffQueuedItem{
					ID:    item.ID,
					Brief: item.Text,
				})
			}
		}
	}

	terminalItems, err := s.store.LatestTerminalStaffInboxItems(ctx)
	if err != nil {
		return nil, err
	}
	lastByStaff := make(map[string]state.InboxItem, len(terminalItems))
	for _, item := range terminalItems {
		lastByStaff[item.Target] = item
	}

	roster := make([]chief.StaffMember, 0, len(staffNames))
	for _, name := range staffNames {
		profile := cfg.Staff[name]
		harness := profile.Harness
		if harness == "" {
			harness = defaultWorkerBackend
		}
		canonical, err := config.CanonicalPath(staffWorkspacePath(cfg, name, profile))
		if err != nil {
			return nil, fmt.Errorf("resolve staff %q workspace: %w", name, err)
		}
		entry := chief.StaffMember{
			Name:        name,
			Description: profile.Description,
			Harness:     harness,
			Model:       profile.Model,
			Effort:      profile.Effort,
			QueuedCount: queuedCountByStaff[name],
			Queued:      queuedByStaff[name],
		}
		if last, ok := lastByStaff[name]; ok {
			ts := last.FinishedAt
			if ts == 0 {
				ts = last.CreatedAt
			}
			entry.LastItem = &chief.StaffLastItem{
				ID:        last.ID,
				Status:    last.Status,
				SessionID: last.SessionID,
				Timestamp: ts,
				Brief:     last.Text,
				Detail:    last.Detail,
			}
		}

		if active, ok := runningByStaff[name]; ok {
			entry.Busy = true
			entry.ActiveKind = chief.StaffActiveInbox
			entry.ActiveItemID = active.ID
			entry.ActiveItemStatus = active.Status
			entry.ActiveSessionID = active.SessionID
			entry.ActiveBrief = active.Text
			unconfirmedID, err := s.store.UnconfirmedWorkspaceSession(ctx, canonical)
			if err != nil {
				return nil, fmt.Errorf("check unconfirmed session for staff %q: %w", name, err)
			}
			if unconfirmedID != 0 {
				entry.Unconfirmed = true
				entry.ActiveKind = chief.StaffActiveUnconfirmed
				if entry.ActiveSessionID == 0 {
					entry.ActiveSessionID = unconfirmedID
				}
			}
		} else {
			s.mu.Lock()
			liveID := activeWorkspaceSession(s.sessions, canonical)
			s.mu.Unlock()
			if liveID != 0 {
				entry.Busy = true
				entry.ActiveSessionID = liveID
				if err := s.populateSessionActivity(ctx, &entry, liveID, false); err != nil {
					return nil, err
				}
			}
			if !entry.Busy {
				unconfirmedID, err := s.store.UnconfirmedWorkspaceSession(ctx, canonical)
				if err != nil {
					return nil, fmt.Errorf("check unconfirmed session for staff %q: %w", name, err)
				}
				if unconfirmedID != 0 {
					entry.Busy = true
					entry.Unconfirmed = true
					entry.ActiveSessionID = unconfirmedID
					if err := s.populateSessionActivity(ctx, &entry, unconfirmedID, true); err != nil {
						return nil, err
					}
				}
			}
		}
		roster = append(roster, entry)
	}
	return roster, nil
}

func (s *inboxScheduler) populateSessionActivity(ctx context.Context, entry *chief.StaffMember, sessionID int64, unconfirmed bool) error {
	linked, err := s.store.InboxItemBySession(ctx, sessionID)
	if err == nil {
		entry.ActiveItemID = linked.ID
		entry.ActiveItemStatus = linked.Status
		entry.ActiveBrief = linked.Text
		switch {
		case unconfirmed:
			entry.ActiveKind = chief.StaffActiveUnconfirmed
		case linked.Status == state.InboxStatusRunning:
			entry.ActiveKind = chief.StaffActiveInbox
		default:
			entry.ActiveKind = chief.StaffActiveResumed
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if unconfirmed {
		entry.ActiveKind = chief.StaffActiveUnconfirmed
		entry.ActiveBrief = "unconfirmed previous stop"
		return nil
	}
	entry.ActiveKind = chief.StaffActiveManual
	sess, err := s.store.Session(ctx, sessionID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		entry.ActiveBrief = sess.Title
	}
	return nil
}

func (s *inboxScheduler) finishTriage(daemonCtx, triageCtx context.Context, handler *chief.Handler, itemID int64, runErr error) {
	// Stop accepting new pact_chief calls and wait for any in-flight decision
	// callback to settle before checking Decided or returning to Serve's WaitGroup.
	handler.Close()
	if handler.Decided() {
		return
	}
	finishUndecidedTriage(daemonCtx, triageCtx, s.store, s.log(), itemID, runErr)
}

func finishUndecidedTriage(daemonCtx, triageCtx context.Context, store *state.Store, log *slog.Logger, itemID int64, runErr error) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if daemonCtx.Err() != nil {
		log.Warn("chief triage interrupted", "inbox_id", itemID, "status", state.InboxStatusInterrupted)
		if err := store.FinishInboxItem(cleanupCtx, itemID, state.InboxStatusInterrupted, "daemon stopped while running; safe to retry"); err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Error("failed to interrupt chief inbox item", "inbox_id", itemID, "err", err)
		}
		return
	}

	detail := "chief exited without recording a decision"
	if triageCtx.Err() != nil {
		detail = "chief triage timed out"
	} else if runErr != nil {
		detail = runErr.Error()
	}
	attrs := []slog.Attr{
		slog.Int64("inbox_id", itemID),
		slog.String("status", string(state.InboxStatusFailed)),
		slog.String("detail", detail),
	}
	if runErr != nil {
		attrs = append(attrs, slog.Any("err", runErr))
	}
	log.LogAttrs(context.Background(), slog.LevelError, "chief triage failed without decision", attrs...)
	if err := store.FinishInboxItem(cleanupCtx, itemID, state.InboxStatusFailed, detail); err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Error("failed to fail chief inbox item", "inbox_id", itemID, "err", err)
	}
}

func (s *inboxScheduler) executeWorkerItem(ctx context.Context, cfg config.HostConfig, item state.InboxItem) {
	backend, model, effort, err := cfg.ResolveTargetSettings(state.InboxTargetWorker, item.Harness, item.Model, item.Effort)
	if err != nil {
		finishWorkerItem(ctx, s.store, s.log(), state.InboxTargetWorker, item.ID, err)
		return
	}
	s.runWorkerSession(ctx, state.InboxTargetWorker, item.ID, session.Options{
		InboxItemID: item.ID,
		Title:       fmt.Sprintf("Inbox item %d", item.ID),
		Backend:     backend,
		Model:       model,
		Effort:      effort,
		Prompt:      item.Text,
		ConfigPath:  cfg.Path,
	})
}

func (s *inboxScheduler) executeStaffItem(ctx context.Context, cfg config.HostConfig, item state.InboxItem, member config.Staff) {
	defer signalWake(s.wakeStaff)
	opts, err := staffSessionOptions(cfg, item, member)
	if err != nil {
		finishWorkerItem(ctx, s.store, s.log(), item.Target, item.ID, err)
		return
	}
	s.runWorkerSession(ctx, item.Target, item.ID, opts)
}

func (s *inboxScheduler) runWorkerSession(ctx context.Context, target string, itemID int64, opts session.Options) {
	current, err := launchInboxSession(ctx, s.store, s.startupCfg.WorkspaceRoot, s.mu, s.sessions, s.workers, opts, s.sessionLog, target)
	if err != nil {
		finishWorkerItem(ctx, s.store, s.log(), target, itemID, err)
		return
	}

	<-current.done
	current.mu.Lock()
	runErr := current.err
	current.mu.Unlock()
	finishWorkerItem(ctx, s.store, s.log(), target, itemID, runErr)
}

func staffSessionOptions(cfg config.HostConfig, item state.InboxItem, member config.Staff) (session.Options, error) {
	backend, model, effort, err := cfg.ResolveTargetSettings(item.Target, item.Harness, item.Model, item.Effort)
	if err != nil {
		return session.Options{}, err
	}
	return session.Options{
		InboxItemID:  item.ID,
		Workspace:    staffWorkspacePath(cfg, item.Target, member),
		Title:        fmt.Sprintf("Staff %s item %d", item.Target, item.ID),
		Backend:      backend,
		Model:        model,
		Effort:       effort,
		SystemPrompt: strings.TrimSpace(member.Prompt),
		Prompt:       item.Text,
		ConfigPath:   cfg.Path,
	}, nil
}

func finishWorkerItem(daemonCtx context.Context, store *state.Store, log *slog.Logger, target string, itemID int64, runErr error) {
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

	attrs := []slog.Attr{
		slog.String("target", target),
		slog.Int64("inbox_id", itemID),
		slog.String("status", string(status)),
	}
	if target != "" && target != state.InboxTargetChief && target != state.InboxTargetWorker && target != state.InboxTargetHuman {
		attrs = append(attrs, slog.String("staff", target))
	}
	switch status {
	case state.InboxStatusCompleted:
		log.LogAttrs(context.Background(), slog.LevelInfo, "inbox item finished", attrs...)
	case state.InboxStatusInterrupted:
		log.LogAttrs(context.Background(), slog.LevelWarn, "inbox item interrupted", attrs...)
	case state.InboxStatusFailed:
		attrs = append(attrs, slog.Any("err", runErr))
		log.LogAttrs(context.Background(), slog.LevelError, "inbox item failed", attrs...)
	}

	if err := store.FinishInboxItem(cleanupCtx, itemID, status, detail); err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Error("failed to finish inbox item", "target", target, "inbox_id", itemID, "status", status, "err", err)
	}
}

func summarizeDispatch(tasks []chief.DispatchTask, humanMessages []chief.HumanMessage) string {
	targets := make([]string, 0, len(tasks))
	for _, task := range tasks {
		target := task.Staff
		if target == "" {
			target = state.InboxTargetWorker
		}
		if !slices.Contains(targets, target) {
			targets = append(targets, target)
		}
	}
	summary := fmt.Sprintf("dispatched %d task(s) (%s)", len(tasks), strings.Join(targets, ", "))
	if len(humanMessages) > 0 {
		summary += fmt.Sprintf(" + %d human message(s)", len(humanMessages))
	}
	return summary
}

func recentInboxContext(ctx context.Context, store *state.Store, log *slog.Logger, excludeID int64, limit int) []state.InboxItem {
	items, err := store.InboxItems(ctx, state.InboxFilter{Limit: limit + 1})
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("failed to read recent inbox context", "inbox_id", excludeID, "err", err)
		}
		return nil
	}
	items = slices.DeleteFunc(items, func(item state.InboxItem) bool {
		return item.ID == excludeID
	})
	return items[:min(len(items), limit)]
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
