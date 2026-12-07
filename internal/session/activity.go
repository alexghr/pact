package session

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
	"net/http"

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

// Service tracks active MCP work POSTs that should block detached idle shutdown
// (including approvals that outlive a native turn's cancellation) and rejects
// new tracked calls once shutdown is reserved. Passive listeners (such as GET
// event streams and POST subscriptions/listen), notifications, keepalives, and
// discovery/list requests are not tracked, while execution teardown still
// cancels every in-flight request before bridge cleanup.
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
	if r.Body == nil || r.Body == http.NoBody {
		return "", false, nil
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
		return "", false, nil
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(data))

	var msg struct {
		Method string         `json:"method"`
		Params jsontext.Value `json:"params"`
	}
	if jsonv2.Unmarshal(data, &msg) != nil {
		return "", false, nil
	}

	path := r.URL.Path
	if path == "" {
		path = "/"
	}
	switch msg.Method {
	case "tools/call":
		var params struct {
			Name string `json:"name"`
		}
		if len(msg.Params) > 0 && jsonv2.Unmarshal(msg.Params, &params) == nil && params.Name != "" {
			return path + " tools/call:" + params.Name, true, nil
		}
		return path + " tools/call", true, nil
	case "resources/read", "prompts/get", "completion/complete", "tasks/result", "tasks/update", "tasks/cancel":
		return path + " " + msg.Method, true, nil
	default:
		return "", false, nil
	}
}
