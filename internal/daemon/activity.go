package daemon

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alexghr/pact/internal/harness"
)

// Pi polls as well as reporting transitions. A missing reporter is unknown, not
// evidence that an old idle report remains valid across sleep or disconnection.
const activityLease = 5 * time.Second

type activeCall struct {
	label   string
	started time.Time
}

func (s *liveSession) report(activity harness.Activity) (harness.Control, error) {
	var logs []string
	var logOut io.Writer
	defer func() {
		writeSessionLogs(logOut, logs)
	}()

	s.mu.Lock()
	defer s.mu.Unlock()
	logOut = s.logWriter

	select {
	case <-s.done:
		return harness.Control{}, errors.New("execution has ended")
	default:
	}
	if s.stopping {
		if activity.State == harness.ActivityStopping {
			return harness.Control{}, nil
		}
		err := errors.New("execution is stopping")
		logs = append(logs, fmt.Sprintf("Pact session %d: rejected activity report (seq=%d, rev=%d, state=%s): %v", s.id, activity.Sequence, activity.Revision, activity.State, err))
		return harness.Control{}, err
	}
	if activity.Sequence <= s.sequence {
		err := errors.New("stale activity report")
		logs = append(logs, fmt.Sprintf("Pact session %d: rejected activity report (seq=%d, rev=%d, state=%s, lastSeq=%d): %v", s.id, activity.Sequence, activity.Revision, activity.State, s.sequence, err))
		return harness.Control{}, err
	}
	s.sequence = activity.Sequence
	if s.checkTimer != nil {
		s.checkTimer.Stop()
	}
	prevState := s.lastState
	prevRev := s.revision
	if activity.State == harness.ActivityStopping {
		if !s.checking || s.client != nil || len(s.activeCalls) != 0 {
			err := errors.New("idle shutdown was not requested")
			logs = append(logs, fmt.Sprintf("Pact session %d: rejected activity report (seq=%d, rev=%d, state=%s, checking=%t, attached=%t, pendingCalls=%d): %v",
				s.id, activity.Sequence, activity.Revision, activity.State, s.checking, s.client != nil, len(s.activeCalls), err))
			return harness.Control{}, err
		}
		s.lastState = activity.State
		s.lastDetail = activity.Detail
		s.stopping = true
		close(s.shutdown)
		logs = append(logs, formatActivityTransition(s.id, prevState, activity))
		return harness.Control{}, nil
	}
	// A normal report declines an outstanding offer. Pi may have started work
	// while the HTTP reply was in flight; only its synchronous recheck can accept.
	if s.checking {
		s.idleSince = time.Time{}
		logs = append(logs, fmt.Sprintf("Pact session %d: idle shutdown offer declined (rev=%d, state=%s)", s.id, activity.Revision, activity.State))
	}
	s.checking = false
	s.stopFailure = nil
	now := time.Now()
	s.lastState = activity.State
	s.lastDetail = activity.Detail
	if activity.State != prevState || (activity.Revision != prevRev && strings.HasPrefix(activity.Detail, "Stop(")) {
		logs = append(logs, formatActivityTransition(s.id, prevState, activity))
	}
	if activity.Revision != prevRev || now.Sub(s.lastReport) > activityLease || activity.State != harness.ActivityIdle || s.client != nil || len(s.activeCalls) != 0 {
		s.idleSince = time.Time{}
	}
	s.lastReport = now
	s.revision = activity.Revision
	if activity.State == harness.ActivityIdle && s.client == nil && len(s.activeCalls) != 0 {
		if !s.idleBlockedLogged {
			s.idleBlockedLogged = true
			logs = append(logs, fmt.Sprintf("Pact session %d: idle shutdown blocked by pendingCalls=%s", s.id, formatActiveCalls(s.activeCalls, now)))
		}
		return harness.Control{}, nil
	}
	s.idleBlockedLogged = false
	if activity.State != harness.ActivityIdle || s.client != nil {
		return harness.Control{}, nil
	}
	if s.idleSince.IsZero() {
		s.idleSince = now
	}
	if s.idleTimeout <= 0 || now.Sub(s.idleSince) < s.idleTimeout {
		return harness.Control{}, nil
	}
	// Reserve the execution under the attachment lock. No terminal input can be
	// admitted between this decision and Pi accepting or declining the offer.
	s.checking = true
	logs = append(logs, fmt.Sprintf("Pact session %d: requesting idle shutdown (rev=%d, idleFor=%s)", s.id, activity.Revision, now.Sub(s.idleSince).Round(time.Millisecond)))
	s.checkTimer = time.AfterFunc(s.shutdownTimeout, func() {
		var msg string
		var out io.Writer
		s.mu.Lock()
		out = s.logWriter
		select {
		case <-s.done:
		default:
			if s.checking && !s.stopping && s.sequence == activity.Sequence {
				s.stopFailure = errors.New("native idle shutdown was not acknowledged; activity is unknown")
				msg = fmt.Sprintf("Pact session %d: %v", s.id, s.stopFailure)
			}
		}
		s.mu.Unlock()
		if msg != "" {
			writeSessionLogs(out, []string{msg})
		}
	})
	return harness.Control{Shutdown: true}, nil
}

func (s *liveSession) beginCall(label string) (func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.done:
		return nil, false
	default:
	}
	if s.checking || s.stopping {
		return nil, false
	}
	s.idleSince = time.Time{}
	if s.activeCalls == nil {
		s.activeCalls = make(map[uint64]activeCall)
	}
	s.nextCallID++
	id := s.nextCallID
	s.activeCalls[id] = activeCall{label: label, started: time.Now()}
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			delete(s.activeCalls, id)
			if len(s.activeCalls) == 0 {
				s.idleBlockedLogged = false
			}
			s.mu.Unlock()
		})
	}, true
}

func (s *liveSession) activitySummary() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	state := string(s.lastState)
	if state == "" {
		state = "none"
	}
	lastReport := "never"
	if !s.lastReport.IsZero() {
		lastReport = now.Sub(s.lastReport).Round(time.Second).String() + " ago"
	}
	idleSince := "never"
	if !s.idleSince.IsZero() {
		idleSince = now.Sub(s.idleSince).Round(time.Second).String() + " ago"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "activity: state=%s", state)
	if s.lastDetail != "" {
		fmt.Fprintf(&b, ", detail=%s", s.lastDetail)
	}
	fmt.Fprintf(&b, ", seq=%d, rev=%d, lastReport=%s, idleSince=%s, attached=%t, checking=%t, stopping=%t, pendingCalls=%s",
		s.sequence, s.revision, lastReport, idleSince, s.client != nil, s.checking, s.stopping, formatActiveCalls(s.activeCalls, now))
	return b.String()
}

// Only an acknowledged native shutdown permits forced escalation. An offer
// without acknowledgement is uncertain: never kill possibly active work.
func (s *liveSession) awaitShutdown(exited <-chan struct{}, force func(error)) {
	select {
	case <-s.shutdown:
	case <-exited:
		return
	}
	timer := time.NewTimer(s.shutdownTimeout)
	defer timer.Stop()
	select {
	case <-exited:
	case <-timer.C:
		force(fmt.Errorf("native idle shutdown did not exit within %s", s.shutdownTimeout))
	}
}

func formatActivityTransition(sessionID int64, prev harness.ActivityState, activity harness.Activity) string {
	var b strings.Builder
	if prev == "" {
		fmt.Fprintf(&b, "Pact session %d: activity %s (rev=%d", sessionID, activity.State, activity.Revision)
	} else {
		fmt.Fprintf(&b, "Pact session %d: activity %s -> %s (rev=%d", sessionID, prev, activity.State, activity.Revision)
	}
	if activity.Detail != "" {
		fmt.Fprintf(&b, ", detail=%s", activity.Detail)
	}
	b.WriteByte(')')
	return b.String()
}

func formatActiveCalls(calls map[uint64]activeCall, now time.Time) string {
	if len(calls) == 0 {
		return "0"
	}
	ids := slices.Sorted(maps.Keys(calls))
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		call := calls[id]
		parts = append(parts, fmt.Sprintf("%s (%s)", call.label, now.Sub(call.started).Round(time.Second)))
	}
	return fmt.Sprintf("%d [%s]", len(calls), strings.Join(parts, ", "))
}

func writeSessionLogs(w io.Writer, lines []string) {
	if len(lines) == 0 {
		return
	}
	if w == nil {
		w = os.Stderr
	}
	for _, line := range lines {
		fmt.Fprintln(w, line)
	}
}
