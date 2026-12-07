package daemon

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/alexghr/pact/internal/harness"
)

// Pi polls as well as reporting transitions. A missing reporter is unknown, not
// evidence that an old idle report remains valid across sleep or disconnection.
const activityLease = 5 * time.Second

func (s *liveSession) report(activity harness.Activity) (harness.Control, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.done:
		return harness.Control{}, errors.New("execution has ended")
	default:
	}
	if s.stopping {
		if activity.State == harness.ActivityStopping {
			return harness.Control{}, nil
		}
		return harness.Control{}, errors.New("execution is stopping")
	}
	if activity.Sequence <= s.sequence {
		return harness.Control{}, errors.New("stale activity report")
	}
	s.sequence = activity.Sequence
	if s.checkTimer != nil {
		s.checkTimer.Stop()
	}
	if activity.State == harness.ActivityStopping {
		if !s.checking || s.client != nil || s.pendingCalls != 0 {
			return harness.Control{}, errors.New("idle shutdown was not requested")
		}
		s.stopping = true
		close(s.shutdown)
		return harness.Control{}, nil
	}
	// A normal report declines an outstanding offer. Pi may have started work
	// while the HTTP reply was in flight; only its synchronous recheck can accept.
	if s.checking {
		s.idleSince = time.Time{}
	}
	s.checking = false
	s.stopFailure = nil
	now := time.Now()
	if activity.Revision != s.revision || now.Sub(s.lastReport) > activityLease || activity.State != harness.ActivityIdle || s.client != nil || s.pendingCalls != 0 {
		s.idleSince = time.Time{}
	}
	s.lastReport = now
	s.revision = activity.Revision
	if activity.State != harness.ActivityIdle || s.client != nil || s.pendingCalls != 0 {
		return harness.Control{}, nil
	}
	if s.idleSince.IsZero() {
		s.idleSince = now
	}
	if now.Sub(s.idleSince) < s.idleTimeout {
		return harness.Control{}, nil
	}
	// Reserve the execution under the attachment lock. No terminal input can be
	// admitted between this decision and Pi accepting or declining the offer.
	s.checking = true
	s.checkTimer = time.AfterFunc(s.shutdownTimeout, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		select {
		case <-s.done:
			return
		default:
		}
		if s.checking && !s.stopping && s.sequence == activity.Sequence {
			s.stopFailure = errors.New("native idle shutdown was not acknowledged; activity is unknown")
			fmt.Fprintf(os.Stderr, "Pact session %d: %v\n", s.id, s.stopFailure)
		}
	})
	return harness.Control{Shutdown: true}, nil
}

func (s *liveSession) pending(delta int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if delta > 0 {
		select {
		case <-s.done:
			return false
		default:
		}
		if s.checking || s.stopping {
			return false
		}
		s.idleSince = time.Time{}
	}
	s.pendingCalls += delta
	return true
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
