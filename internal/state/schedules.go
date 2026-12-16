package state

import (
	"context"
	"encoding/json"
	"time"

	"github.com/alexghr/pact/internal/config"
)

const EventKindScheduleDue = "schedule.due"

// QueueSchedule delivers one occurrence as a new Chief turn. Only the inbox
// item is durable; the daemon decides when the schedule runs.
func (s *Store) QueueSchedule(ctx context.Context, name string, trigger config.Trigger, due time.Time) (int64, error) {
	payload, err := json.Marshal(map[string]string{
		"trigger": name, "cron": trigger.Cron, "timezone": trigger.Timezone,
	})
	if err != nil {
		return 0, err
	}
	return insertChiefSignal(ctx, s.db, chiefSignalRow{
		Text: "Trigger " + name + ": " + trigger.Prompt,
		Event: InboxEvent{
			Kind:       EventKindScheduleDue,
			OccurredAt: due.UnixMilli(),
			Payload:    payload,
			TriggerRef: "trigger " + name,
		},
		CreatedAt: time.Now().UnixMilli(),
		Harness:   trigger.Harness,
		Model:     trigger.Model,
		Effort:    trigger.Effort,
	})
}
