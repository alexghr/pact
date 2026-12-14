package state

import "encoding/json"

// InboxEvent is observed data attached to an automated Chief signal. It is
// kept apart from the item text, which holds an operator or Chief note.
//
//	{"kind": "pr.opened", "occurredAt": 1765700000000,
//	 "payload": {"repo": "ag/pact", "number": 12}, "triggerRef": "pr-watch"}
type InboxEvent struct {
	Kind       string          `json:"kind"`
	OccurredAt int64           `json:"occurredAt"`
	Payload    json.RawMessage `json:"payload,omitempty"`
	TriggerRef string          `json:"triggerRef,omitempty"`
}

// DisplayText returns the item text, or the event kind for an event without a note.
func (item InboxItem) DisplayText() string {
	if item.Text == "" && item.Event != nil {
		return "[" + item.Event.Kind + "]"
	}
	return item.Text
}
