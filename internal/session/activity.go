package session

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/alexghr/pact/internal/harness"
)

const maxInspectPostBytes = 1 << 20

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
	if !activity.State.Valid() {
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

// Service counts blocking host POST calls, including approvals that outlive a
// native turn's cancellation. Notification streams and JSON-RPC notifications
// are not work. Execution teardown cancels all in-flight requests before bridge
// cleanup.
func (t Terminal) Service(ctx context.Context, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && t.BeginCall != nil {
			label, track, err := inspectPostCall(r)
			if err != nil {
				http.Error(w, "cannot read request body", http.StatusBadRequest)
				return
			}
			if track {
				release, ok := t.BeginCall(label)
				if !ok {
					http.Error(w, "execution is stopping", http.StatusConflict)
					return
				}
				defer release()
			}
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

type readCloser struct {
	io.Reader
	io.Closer
}

func inspectPostCall(r *http.Request) (string, bool, error) {
	path := r.URL.Path
	if path == "" {
		path = "/"
	}
	if r.Body == nil || r.Body == http.NoBody {
		return path, true, nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxInspectPostBytes+1))
	if err != nil {
		return "", false, err
	}
	if len(data) > maxInspectPostBytes {
		r.Body = readCloser{
			Reader: io.MultiReader(bytes.NewReader(data), r.Body),
			Closer: r.Body,
		}
		return path, true, nil
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(data))

	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(data, &msg) != nil {
		return path, true, nil
	}
	if strings.HasPrefix(msg.Method, "notifications/") && isEmptyJSONID(msg.ID) {
		return "", false, nil
	}
	if msg.Method == "tools/call" && msg.Params.Name != "" {
		return path + " tools/call:" + msg.Params.Name, true, nil
	}
	if msg.Method != "" {
		return path + " " + msg.Method, true, nil
	}
	return path, true, nil
}

func isEmptyJSONID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || string(trimmed) == "null"
}
