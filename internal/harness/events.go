// Package harness defines Pact launch requests and backend-neutral bindings.
package harness

// ActivityState reports an agent runtime's lifecycle state on the activity bridge.
type ActivityState string

const (
	ActivityUnknown  ActivityState = "unknown"
	ActivityWorking  ActivityState = "working"
	ActivityBlocked  ActivityState = "blocked"
	ActivityIdle     ActivityState = "idle"
	ActivityStopping ActivityState = "stopping"
)

// Valid reports whether s is a valid activity state.
func (s ActivityState) Valid() bool {
	switch s {
	case ActivityUnknown, ActivityWorking, ActivityBlocked, ActivityIdle, ActivityStopping:
		return true
	default:
		return false
	}
}

// Binding identifies the initial native conversation within a Pact session.
// Only the backend interprets BackendRef; no session ID crosses the bridge.
type Binding struct {
	BackendRef    string `json:"backendRef"`
	InitialPrompt bool   `json:"initialPrompt,omitempty"`
}

// Activity is scoped to one execution's private bridge. Sequence orders reports
// across asynchronous hooks and native extension reloads.
type Activity struct {
	Sequence uint64        `json:"sequence"`
	Revision uint64        `json:"revision"`
	State    ActivityState `json:"state"`
	Detail   string        `json:"detail,omitempty"`
}

type Control struct {
	Shutdown bool `json:"shutdown"`
}
