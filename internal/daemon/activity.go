package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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

type activityLog struct {
	level slog.Level
	msg   string
	attrs []slog.Attr
}

func (s *liveSession) report(activity harness.Activity) (harness.Control, error) {
	var logs []activityLog
	var logger *slog.Logger
	var sessionID int64
	defer func() {
		emitActivityLogs(logger, sessionID, logs)
	}()

	s.mu.Lock()
	defer s.mu.Unlock()
	logger = s.logger
	sessionID = s.id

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
		logs = append(logs, activityLog{
			level: slog.LevelWarn,
			msg:   "activity report rejected",
			attrs: []slog.Attr{
				slog.Uint64("seq", activity.Sequence),
				slog.Uint64("rev", activity.Revision),
				slog.String("state", string(activity.State)),
				slog.Any("err", err),
			},
		})
		return harness.Control{}, err
	}
	if activity.Sequence <= s.sequence {
		err := errors.New("stale activity report")
		logs = append(logs, activityLog{
			level: slog.LevelWarn,
			msg:   "activity report rejected",
			attrs: []slog.Attr{
				slog.Uint64("seq", activity.Sequence),
				slog.Uint64("rev", activity.Revision),
				slog.String("state", string(activity.State)),
				slog.Uint64("last_seq", s.sequence),
				slog.Any("err", err),
			},
		})
		return harness.Control{}, err
	}
	s.sequence = activity.Sequence
	if activity.State != harness.ActivityUnknown {
		s.markReady()
	}
	if s.checkTimer != nil {
		s.checkTimer.Stop()
	}
	prevState := s.lastState
	prevRev := s.revision
	if activity.State == harness.ActivityStopping {
		if !s.checking || s.client != nil || len(s.activeCalls) != 0 {
			err := errors.New("idle shutdown was not requested")
			logs = append(logs, activityLog{
				level: slog.LevelWarn,
				msg:   "activity report rejected",
				attrs: []slog.Attr{
					slog.Uint64("seq", activity.Sequence),
					slog.Uint64("rev", activity.Revision),
					slog.String("state", string(activity.State)),
					slog.Bool("checking", s.checking),
					slog.Bool("attached", s.client != nil),
					slog.Int("pending_count", len(s.activeCalls)),
					slog.Any("err", err),
				},
			})
			return harness.Control{}, err
		}
		s.lastState = activity.State
		s.lastDetail = activity.Detail
		s.stopping = true
		close(s.shutdown)
		logs = append(logs, activityTransitionLog(prevState, activity))
		return harness.Control{}, nil
	}
	// A normal report declines an outstanding offer. Pi may have started work
	// while the HTTP reply was in flight; only its synchronous recheck can accept.
	if s.checking {
		s.idleSince = time.Time{}
		logs = append(logs, activityLog{
			level: slog.LevelInfo,
			msg:   "idle shutdown offer declined",
			attrs: []slog.Attr{
				slog.Uint64("rev", activity.Revision),
				slog.String("state", string(activity.State)),
			},
		})
	}
	s.checking = false
	s.stopFailure = nil
	now := time.Now()
	s.lastState = activity.State
	s.lastDetail = activity.Detail
	if activity.State != prevState || (activity.Revision != prevRev && strings.HasPrefix(activity.Detail, "Stop(")) {
		logs = append(logs, activityTransitionLog(prevState, activity))
	} else if logger != nil && logger.Enabled(context.Background(), slog.LevelDebug) {
		attrs := []slog.Attr{
			slog.Uint64("seq", activity.Sequence),
			slog.Uint64("rev", activity.Revision),
			slog.String("state", string(activity.State)),
			slog.Bool("attached", s.client != nil),
			slog.Int("pending_count", len(s.activeCalls)),
		}
		if activity.Detail != "" {
			attrs = append(attrs, slog.String("detail", activity.Detail))
		}
		logs = append(logs, activityLog{
			level: slog.LevelDebug,
			msg:   "activity heartbeat",
			attrs: attrs,
		})
	}
	if activity.Revision != prevRev || now.Sub(s.lastReport) > activityLease || activity.State != harness.ActivityIdle || s.client != nil || len(s.activeCalls) != 0 {
		s.idleSince = time.Time{}
	}
	s.lastReport = now
	s.revision = activity.Revision
	if activity.State == harness.ActivityIdle && s.client == nil && len(s.activeCalls) != 0 {
		if !s.idleBlockedLogged {
			s.idleBlockedLogged = true
			logs = append(logs, activityLog{
				level: slog.LevelInfo,
				msg:   "idle shutdown blocked",
				attrs: []slog.Attr{
					slog.Int("pending_count", len(s.activeCalls)),
					slog.String("pending_calls", formatActiveCalls(s.activeCalls, now)),
				},
			})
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
	logs = append(logs, activityLog{
		level: slog.LevelInfo,
		msg:   "requesting idle shutdown",
		attrs: []slog.Attr{
			slog.Uint64("rev", activity.Revision),
			slog.Duration("idle_for", now.Sub(s.idleSince).Round(time.Millisecond)),
		},
	})
	s.checkTimer = time.AfterFunc(s.shutdownTimeout, func() {
		var stopErr error
		var timerLogger *slog.Logger
		var timerSessionID int64
		s.mu.Lock()
		timerLogger = s.logger
		timerSessionID = s.id
		select {
		case <-s.done:
		default:
			if s.checking && !s.stopping && s.sequence == activity.Sequence {
				s.stopFailure = errors.New("native idle shutdown was not acknowledged; activity is unknown")
				stopErr = s.stopFailure
			}
		}
		s.mu.Unlock()
		if stopErr != nil {
			emitActivityLogs(timerLogger, timerSessionID, []activityLog{{
				level: slog.LevelWarn,
				msg:   "idle shutdown acknowledgement timed out",
				attrs: []slog.Attr{slog.Any("err", stopErr)},
			}})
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
	s.markReady()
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

type activitySnapshot struct {
	state        string
	detail       string
	seq          uint64
	rev          uint64
	lastReport   string
	idleSince    string
	attached     bool
	checking     bool
	stopping     bool
	pendingCalls string
}

func (s *liveSession) snapshotActivity() activitySnapshot {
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
	return activitySnapshot{
		state:        state,
		detail:       s.lastDetail,
		seq:          s.sequence,
		rev:          s.revision,
		lastReport:   lastReport,
		idleSince:    idleSince,
		attached:     s.client != nil,
		checking:     s.checking,
		stopping:     s.stopping,
		pendingCalls: formatActiveCalls(s.activeCalls, now),
	}
}

func (s *liveSession) activityAttrs() []slog.Attr {
	snap := s.snapshotActivity()
	attrs := make([]slog.Attr, 0, 10)
	attrs = append(attrs, slog.String("state", snap.state))
	if snap.detail != "" {
		attrs = append(attrs, slog.String("detail", snap.detail))
	}
	attrs = append(attrs,
		slog.Uint64("seq", snap.seq),
		slog.Uint64("rev", snap.rev),
		slog.String("last_report", snap.lastReport),
		slog.String("idle_since", snap.idleSince),
		slog.Bool("attached", snap.attached),
		slog.Bool("checking", snap.checking),
		slog.Bool("stopping", snap.stopping),
		slog.String("pending_calls", snap.pendingCalls),
	)
	return attrs
}

func (s *liveSession) activitySummary() string {
	snap := s.snapshotActivity()
	var b strings.Builder
	fmt.Fprintf(&b, "activity: state=%s", snap.state)
	if snap.detail != "" {
		fmt.Fprintf(&b, ", detail=%s", snap.detail)
	}
	fmt.Fprintf(&b, ", seq=%d, rev=%d, lastReport=%s, idleSince=%s, attached=%t, checking=%t, stopping=%t, pendingCalls=%s",
		snap.seq, snap.rev, snap.lastReport, snap.idleSince, snap.attached, snap.checking, snap.stopping, snap.pendingCalls)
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
		s.mu.Lock()
		logger := s.logger
		sessionID := s.id
		timeout := s.shutdownTimeout
		s.mu.Unlock()
		emitActivityLogs(logger, sessionID, []activityLog{{
			level: slog.LevelWarn,
			msg:   "escalating unresponsive idle shutdown",
			attrs: []slog.Attr{slog.Duration("shutdown_timeout", timeout)},
		}})
		force(fmt.Errorf("native idle shutdown did not exit within %s", timeout))
	}
}

func activityTransitionLog(prev harness.ActivityState, activity harness.Activity) activityLog {
	attrs := make([]slog.Attr, 0, 4)
	if prev != "" {
		attrs = append(attrs, slog.String("prev_state", string(prev)))
	}
	attrs = append(attrs,
		slog.String("state", string(activity.State)),
		slog.Uint64("rev", activity.Revision),
	)
	if activity.Detail != "" {
		attrs = append(attrs, slog.String("detail", activity.Detail))
	}
	return activityLog{
		level: slog.LevelInfo,
		msg:   "activity transition",
		attrs: attrs,
	}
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

func emitActivityLogs(logger *slog.Logger, sessionID int64, entries []activityLog) {
	if len(entries) == 0 {
		return
	}
	if logger == nil {
		logger = defaultLogger(nil).With("component", "session", "session_id", sessionID)
	}
	for _, entry := range entries {
		logger.LogAttrs(context.Background(), entry.level, entry.msg, entry.attrs...)
	}
}
