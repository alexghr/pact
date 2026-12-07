package state

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	validSessionStatusesHint = "starting, running, stopUnconfirmed, succeeded, failed, startupFailed, interrupted"
	validInboxStatusesHint   = "queued, running, completed, dismissed, failed, interrupted"
)

var (
	// activeSessionStatuses matches unfinished executions that are live or need
	// operator attention, mirroring UnfinishedExecutions.
	activeSessionStatuses = []ExecutionStatus{Starting, Running, StopUnconfirmed}
	activeInboxStatuses   = []string{InboxStatusQueued, InboxStatusRunning}
)

// BuildSessionFilter resolves list flags into a SessionFilter.
// When none of all, statuses, or since is set, it defaults to active sessions
// (starting, running, stopUnconfirmed).
func BuildSessionFilter(workspace string, statuses []string, since string, all bool, now time.Time) (SessionFilter, error) {
	parsedStatuses, err := parseStatusList(statuses, parseSessionStatus, "session", validSessionStatusesHint)
	if err != nil {
		return SessionFilter{}, err
	}

	var sinceTime time.Time
	if since != "" {
		sinceTime, err = ParseSince(since, now)
		if err != nil {
			return SessionFilter{}, err
		}
	}

	if len(parsedStatuses) == 0 && !all && since == "" {
		parsedStatuses = slices.Clone(activeSessionStatuses)
	}

	return SessionFilter{
		Workspace: workspace,
		Statuses:  parsedStatuses,
		Since:     sinceTime,
	}, nil
}

// BuildInboxFilter resolves list flags into an InboxFilter.
// When none of all, statuses, since, or parentID is set, it defaults to active
// items (queued, running).
func BuildInboxFilter(target string, parentID int64, statuses []string, since string, all bool, now time.Time) (InboxFilter, error) {
	if target != "" && !IsValidInboxTarget(target) {
		return InboxFilter{}, fmt.Errorf("invalid target %q (expected chief, worker, human, or staff name)", target)
	}
	if parentID < 0 {
		return InboxFilter{}, fmt.Errorf("invalid parent ID %d (must be positive)", parentID)
	}

	parsedStatuses, err := parseStatusList(statuses, parseInboxStatus, "inbox", validInboxStatusesHint)
	if err != nil {
		return InboxFilter{}, err
	}

	var sinceTime time.Time
	if since != "" {
		sinceTime, err = ParseSince(since, now)
		if err != nil {
			return InboxFilter{}, err
		}
	}

	if len(parsedStatuses) == 0 && !all && since == "" && parentID == 0 {
		parsedStatuses = slices.Clone(activeInboxStatuses)
	}

	return InboxFilter{
		Target:   target,
		ParentID: parentID,
		Statuses: parsedStatuses,
		Since:    sinceTime,
	}, nil
}

// ParseSince parses a --since value relative to now.
// Supported forms: "today", "yesterday", positive durations (Go units plus
// "d" and "w", e.g. 30m, 2h, 7d, 2w, 1d12h), local dates/datetimes
// (YYYY-MM-DD, YYYY-MM-DD[T ]HH:MM[:SS]), and RFC3339 timestamps.
func ParseSince(value string, now time.Time) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, errors.New("since value must not be empty")
	}

	loc := now.Location()
	switch strings.ToLower(value) {
	case "today":
		y, m, d := now.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, loc), nil
	case "yesterday":
		y, m, d := now.AddDate(0, 0, -1).Date()
		return time.Date(y, m, d, 0, 0, 0, 0, loc), nil
	}

	if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return t, nil
	}

	for _, layout := range []string{
		time.DateOnly,
		"2006-01-02T15:04:05",
		time.DateTime,
		"2006-01-02T15:04",
		"2006-01-02 15:04",
	} {
		if t, err := time.ParseInLocation(layout, value, loc); err == nil {
			return t, nil
		}
	}

	if d, ok := parseSinceDuration(value); ok {
		if d <= 0 {
			return time.Time{}, fmt.Errorf("invalid since duration %q: must be positive", value)
		}
		return now.Add(-d), nil
	}

	return time.Time{}, fmt.Errorf("invalid since value %q (expected today, yesterday, duration like 2h or 7d, YYYY-MM-DD, or RFC3339 timestamp)", value)
}

func parseSinceDuration(s string) (time.Duration, bool) {
	if d, err := time.ParseDuration(s); err == nil {
		return d, true
	}

	// Support day ('d') and week ('w') units, optionally followed by a Go duration (e.g. 7d, 2w, 1d12h).
	rest := s
	var total time.Duration
	var matched bool
	for len(rest) > 0 {
		i := 0
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		if i == 0 || i >= len(rest) {
			break
		}

		var unit time.Duration
		switch rest[i] {
		case 'w':
			unit = 7 * 24 * time.Hour
		case 'd':
			unit = 24 * time.Hour
		default:
			unit = 0
		}
		if unit == 0 {
			break
		}

		n, err := strconv.ParseInt(rest[:i], 10, 64)
		if err != nil {
			return 0, false
		}
		if n > math.MaxInt64/int64(unit) || total > math.MaxInt64-time.Duration(n)*unit {
			return 0, false
		}
		total += time.Duration(n) * unit
		rest = rest[i+1:]
		matched = true
	}
	if !matched {
		return 0, false
	}

	if rest != "" {
		if rest[0] == '+' || rest[0] == '-' {
			return 0, false
		}
		d, err := time.ParseDuration(rest)
		if err != nil || d < 0 || total > math.MaxInt64-d {
			return 0, false
		}
		total += d
	}

	return total, true
}

func parseStatusList[T comparable](raw []string, parse func(string) (T, bool), kind, validHint string) ([]T, error) {
	if len(raw) == 0 {
		return nil, nil
	}

	parsed := make([]T, 0, len(raw))
	for _, entry := range raw {
		for token := range strings.SplitSeq(entry, ",") {
			token = strings.TrimSpace(token)
			status, ok := parse(token)
			if !ok {
				return nil, fmt.Errorf("invalid %s status %q (expected one of: %s)", kind, token, validHint)
			}
			if !slices.Contains(parsed, status) {
				parsed = append(parsed, status)
			}
		}
	}
	return parsed, nil
}

func parseSessionStatus(raw string) (ExecutionStatus, bool) {
	var status ExecutionStatus
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "starting":
		status = Starting
	case "running":
		status = Running
	case "stopunconfirmed":
		status = StopUnconfirmed
	case "succeeded":
		status = Succeeded
	case "failed":
		status = Failed
	case "startupfailed":
		status = StartupFailed
	case "interrupted":
		status = Interrupted
	default:
		return "", false
	}
	return status, true
}

func parseInboxStatus(raw string) (string, bool) {
	var status string
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case InboxStatusQueued:
		status = InboxStatusQueued
	case InboxStatusRunning:
		status = InboxStatusRunning
	case InboxStatusCompleted:
		status = InboxStatusCompleted
	case InboxStatusDismissed:
		status = InboxStatusDismissed
	case InboxStatusFailed:
		status = InboxStatusFailed
	case InboxStatusInterrupted:
		status = InboxStatusInterrupted
	default:
		return "", false
	}
	return status, true
}

func placeholders(n int) string {
	return strings.Repeat("?,", n-1) + "?"
}
