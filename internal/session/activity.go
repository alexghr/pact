package session

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/alexghr/pact/internal/harness"
)

// ServeActivity accepts only this execution's reports, never a caller-selected
// session ID. The daemon owns the activity and shutdown decision.
func (t Terminal) ServeActivity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return
	}
	var activity harness.Activity
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&activity) != nil || activity.Sequence == 0 {
		http.Error(w, "invalid activity", http.StatusBadRequest)
		return
	}
	switch activity.State {
	case "unknown", "working", "blocked", "idle", "stopping":
	default:
		http.Error(w, "invalid activity state", http.StatusBadRequest)
		return
	}
	control, err := t.Report(activity)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(control)
}

// Service counts host POST calls, including approvals that outlive a native
// turn's cancellation. Notification streams are not work. Execution teardown
// cancels both before bridge cleanup.
func (t Terminal) Service(ctx context.Context, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && t.Pending != nil {
			if !t.Pending(1) {
				http.Error(w, "execution is stopping", http.StatusConflict)
				return
			}
			defer t.Pending(-1)
		}
		requestCtx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(r.Context(), cancel)
		defer stop()
		defer cancel()
		if r.Context().Err() != nil {
			cancel()
		}
		next.ServeHTTP(w, r.WithContext(requestCtx))
	})
}
