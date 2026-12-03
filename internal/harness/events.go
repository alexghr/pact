// Package harness defines Pact launch requests and backend-neutral bindings.
package harness

// Binding identifies the initial native conversation within a Pact session.
// Only the backend interprets BackendRef; no session ID crosses the bridge.
type Binding struct {
	BackendRef    string `json:"backendRef"`
	InitialPrompt bool   `json:"initialPrompt,omitempty"`
}

// Activity is scoped to one execution's private bridge. Sequence orders reports
// across asynchronous hooks and native extension reloads.
type Activity struct {
	Sequence uint64 `json:"sequence"`
	Revision uint64 `json:"revision"`
	State    string `json:"state"`
}

type Control struct {
	Shutdown bool `json:"shutdown"`
}
