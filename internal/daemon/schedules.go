package daemon

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/alexghr/pact/internal/config"
)

type scheduledRun struct {
	cron, timezone string
	next           time.Time
}

// Run separately from triage so a busy Chief doesn't delay delivery.
// Cron has minute resolution. Reload periodically rather than relying on
// file timestamps to notice a replaced config.
func (s *inboxScheduler) runSchedules(ctx context.Context) {
	runs := s.scheduleTick(ctx, s.startupCfg, nil, time.Now())
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cfg, err := loadInboxConfig(s.startupCfg)
			if err != nil {
				s.log().Error("schedule config load failed", "err", err)
				continue
			}
			runs = s.scheduleTick(ctx, cfg, runs, time.Now())
		}
	}
}

// Keep deadlines only for unchanged, enabled schedules. A restart, edit or
// missed minute starts from now, with no backlog to replay.
func (s *inboxScheduler) scheduleTick(ctx context.Context, cfg config.HostConfig, previous map[string]scheduledRun, now time.Time) map[string]scheduledRun {
	if cfg.Chief == nil {
		return nil
	}
	runs := make(map[string]scheduledRun)
	for _, name := range slices.Sorted(maps.Keys(cfg.Triggers)) {
		trigger := cfg.Triggers[name]
		if trigger.Disabled || trigger.Cron == "" {
			continue
		}
		run := previous[name]
		same := run.cron == trigger.Cron && run.timezone == trigger.Timezone
		if same && run.next.After(now) {
			runs[name] = run
			continue
		}

		runs[name] = scheduledRun{cron: trigger.Cron, timezone: trigger.Timezone, next: trigger.NextOccurrence(now)}
		if !same || now.Sub(run.next) >= time.Minute {
			continue
		}

		id, err := s.store.QueueSchedule(ctx, name, trigger, run.next)
		if err != nil {
			s.log().Error("schedule delivery failed", "trigger", name, "err", err)
			continue
		}
		s.log().Info("schedule occurrence queued", "trigger", name, "inbox_id", id)
		signalWake(s.wakeChief)
	}
	return runs
}
