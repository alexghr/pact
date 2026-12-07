// Package chief implements Pact's Chief of Staff triage MCP server and prompts.
package chief

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/state"
)

// HumanMessageKind classifies an operator message queued alongside dispatch tasks.
type HumanMessageKind string

// StaffStatus reports live availability for a configured staff member.
type StaffStatus string

const (
	MCPServerName = "pact_chief"

	DefaultMaxDispatchesPerTurn    = 3
	DefaultMaxHumanMessagesPerTurn = 1

	DefaultListInboxLimit = 20
	MaxListInboxLimit     = 50

	HumanMessageKindNote     HumanMessageKind = "note"
	HumanMessageKindQuestion HumanMessageKind = "question"

	StaffStatusIdle        StaffStatus = "idle"
	StaffStatusBusy        StaffStatus = "busy"
	StaffStatusUnconfirmed StaffStatus = "unconfirmed"

	maxBriefBytes        = 64 * 1024
	maxHumanMessageBytes = 16 * 1024
	maxSummaryBytes      = 4 * 1024
	readPreviewRunes     = 240
)

// HumanMessageKinds returns all valid operator message kinds in canonical order.
func HumanMessageKinds() []HumanMessageKind {
	return []HumanMessageKind{HumanMessageKindNote, HumanMessageKindQuestion}
}

// Valid reports whether k is a valid operator message kind.
func (k HumanMessageKind) Valid() bool {
	switch k {
	case HumanMessageKindNote, HumanMessageKindQuestion:
		return true
	default:
		return false
	}
}

// ParseHumanMessageKind trims whitespace and matches a raw operator message kind case-insensitively.
func ParseHumanMessageKind(raw string) (HumanMessageKind, error) {
	switch HumanMessageKind(strings.ToLower(strings.TrimSpace(raw))) {
	case HumanMessageKindNote:
		return HumanMessageKindNote, nil
	case HumanMessageKindQuestion:
		return HumanMessageKindQuestion, nil
	default:
		return "", fmt.Errorf("invalid kind %q (expected %q or %q)", raw, HumanMessageKindNote, HumanMessageKindQuestion)
	}
}

// Valid reports whether s is a valid staff availability status.
func (s StaffStatus) Valid() bool {
	switch s {
	case StaffStatusIdle, StaffStatusBusy, StaffStatusUnconfirmed:
		return true
	default:
		return false
	}
}

type DispatchTask struct {
	Staff   string       `json:"staff,omitempty"`
	Harness harness.Name `json:"harness,omitempty"`
	Model   string       `json:"model,omitempty"`
	Effort  string       `json:"effort,omitempty"`
	Brief   string       `json:"brief"`
}

type HumanMessage struct {
	Kind HumanMessageKind `json:"kind"`
	Text string           `json:"text"`
}

type DispatchRequest struct {
	Tasks         []DispatchTask `json:"tasks"`
	HumanMessages []HumanMessage `json:"humanMessages,omitempty"`
	Summary       string         `json:"summary,omitempty"`
}

type CreatedItem struct {
	ID     int64
	Target string
	Kind   HumanMessageKind
}

type StaffMember struct {
	Name            string
	Description     string
	Harness         harness.Name
	Model           string
	Effort          string
	Busy            bool
	Unconfirmed     bool
	ActiveSessionID int64
	ActiveBrief     string
	QueuedCount     int
}

// Status derives the staff member's live availability status.
func (m StaffMember) Status() StaffStatus {
	switch {
	case m.Unconfirmed:
		return StaffStatusUnconfirmed
	case m.Busy:
		return StaffStatusBusy
	default:
		return StaffStatusIdle
	}
}

type Signal struct {
	ID        int64
	ParentID  int64
	Source    state.InboxSource
	Text      string
	CreatedAt int64
}

type RecentItem struct {
	ID        int64
	ParentID  int64
	Target    string
	Source    state.InboxSource
	Status    state.InboxStatus
	SessionID int64
	Detail    string
	Text      string
}

type InboxListQuery struct {
	Target   string
	Status   state.InboxStatus
	ParentID int64
	Limit    int
}

type InboxItemSummary struct {
	ID        int64
	ParentID  int64
	Target    string
	Source    state.InboxSource
	Status    state.InboxStatus
	SessionID int64
	Harness   harness.Name
	Model     string
	Effort    string
	CreatedAt int64
	Detail    string
	Text      string
}

type InboxItemDetail struct {
	Item     InboxItemSummary
	Children []InboxItemSummary
}

type Actions struct {
	Staff                   []string
	MaxDispatchesPerTurn    int
	MaxHumanMessagesPerTurn int
	Dispatch                func(ctx context.Context, req DispatchRequest) ([]CreatedItem, error)
	Complete                func(ctx context.Context, summary string) error
	Dismiss                 func(ctx context.Context, reason string) error
	NeedsHumanInput         func(ctx context.Context, reason, summary string) (int64, error)
	ListStaff               func(ctx context.Context) ([]StaffMember, error)
	ListInbox               func(ctx context.Context, query InboxListQuery) ([]InboxItemSummary, error)
	GetInboxItem            func(ctx context.Context, id int64) (InboxItemDetail, error)
}

type decisionState int

const (
	decisionPending decisionState = iota
	decisionInProgress
	decisionCommitted
)

// Handler serves Streamable HTTP MCP for one Chief of Staff triage run.
// Read-only inspection tools may be called any number of times before or after
// the single atomic write commit (complete, dispatch, needs_human_input, or dismiss).
type Handler struct {
	actions          Actions
	maxDispatches    int
	maxHumanMessages int

	mu       sync.Mutex
	state    decisionState
	closed   bool
	inFlight sync.WaitGroup
}

func NewHandler(actions Actions) *Handler {
	if len(actions.Staff) > 0 {
		actions.Staff = slices.Clone(actions.Staff)
		slices.Sort(actions.Staff)
	}
	maxDispatches := actions.MaxDispatchesPerTurn
	if maxDispatches <= 0 {
		maxDispatches = DefaultMaxDispatchesPerTurn
	}
	maxHumanMessages := actions.MaxHumanMessagesPerTurn
	if maxHumanMessages <= 0 {
		maxHumanMessages = DefaultMaxHumanMessagesPerTurn
	}
	return &Handler{
		actions:          actions,
		maxDispatches:    maxDispatches,
		maxHumanMessages: maxHumanMessages,
	}
}

func (h *Handler) Decided() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state == decisionCommitted
}

// Close rejects new tool calls and waits for any in-flight tool callback to
// settle before returning.
func (h *Handler) Close() {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.inFlight.Wait()
}

// FormatHumanMessage prefixes a human inbox item body with its kind tag
// ("[note]" or "[question]") unless the text already begins with that tag.
func FormatHumanMessage(kind HumanMessageKind, text string) string {
	text = strings.TrimSpace(text)
	prefix := "[" + string(kind) + "]"
	if len(text) >= len(prefix) && strings.EqualFold(text[:len(prefix)], prefix) {
		return text
	}
	return prefix + " " + text
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return
	}

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	encoding := r.Header.Get("Content-Encoding")
	if err != nil || mediaType != "application/json" || (encoding != "" && encoding != "identity") {
		http.Error(w, "MCP messages require uncompressed application/json", http.StatusUnsupportedMediaType)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	_ = r.Body.Close()
	if err != nil {
		status := http.StatusBadRequest
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, "cannot read MCP message (maximum 1 MiB)", status)
		return
	}

	var req struct {
		JSONRPC string         `json:"jsonrpc"`
		ID      jsontext.Value `json:"id"`
		Method  string         `json:"method"`
		Params  jsontext.Value `json:"params"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		http.Error(w, "expected a single MCP message object", http.StatusBadRequest)
		return
	}
	if len(req.ID) == 0 || strings.HasPrefix(req.Method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params, &params)
		}
		version := params.ProtocolVersion
		if version == "" {
			version = "2025-03-26"
		}
		writeResult(w, req.ID, map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": "pact-chief", "version": "1"},
		})
	case "ping":
		writeResult(w, req.ID, map[string]any{})
	case "tools/list":
		writeResult(w, req.ID, map[string]any{"tools": toolDefinitions(h.actions.Staff, h.maxDispatches, h.maxHumanMessages)})
	case "tools/call":
		h.handleToolCall(w, r, req.ID, req.Params)
	default:
		writeError(w, req.ID, -32601, fmt.Sprintf("unknown MCP method %q", req.Method))
	}
}

func (h *Handler) handleToolCall(w http.ResponseWriter, r *http.Request, id, rawParams jsontext.Value) {
	var params struct {
		Name      string         `json:"name"`
		Arguments jsontext.Value `json:"arguments"`
	}
	if err := json.Unmarshal(rawParams, &params); err != nil || params.Name == "" {
		writeError(w, id, -32602, "tools/call requires a tool name")
		return
	}
	args := params.Arguments
	if len(args) == 0 {
		args = jsontext.Value(`{}`)
	}

	switch params.Name {
	case "list_staff":
		h.handleListStaff(w, r, id, args)
		return
	case "list_inbox":
		h.handleListInbox(w, r, id, args)
		return
	case "get_inbox_item":
		h.handleGetInboxItem(w, r, id, args)
		return
	}

	switch params.Name {
	case "dispatch", "complete", "dismiss", "needs_human_input":
		h.mu.Lock()
		stateErr := h.writeStateErrorLocked()
		h.mu.Unlock()
		if stateErr != "" {
			writeToolResult(w, id, stateErr, true)
			return
		}
	}

	var run func(context.Context) (string, error)
	switch params.Name {
	case "dispatch":
		input, err := h.parseDispatchArgs(args)
		if err != nil {
			writeToolResult(w, id, err.Error(), true)
			return
		}
		if h.actions.Dispatch == nil {
			writeToolResult(w, id, "dispatch action is unavailable", true)
			return
		}
		run = func(ctx context.Context) (string, error) {
			created, err := h.actions.Dispatch(ctx, input)
			if err != nil {
				return "", err
			}
			return formatDispatchReply(created), nil
		}
	case "complete":
		var input struct {
			Summary string `json:"summary"`
		}
		if err := json.Unmarshal(args, &input, json.RejectUnknownMembers(true)); err != nil {
			writeToolResult(w, id, fmt.Sprintf("invalid complete arguments: %v", err), true)
			return
		}
		summary := strings.TrimSpace(input.Summary)
		if summary == "" || !utf8.ValidString(summary) {
			writeToolResult(w, id, "complete requires a nonempty UTF-8 summary", true)
			return
		}
		if len(summary) > maxSummaryBytes {
			writeToolResult(w, id, fmt.Sprintf("complete summary exceeds maximum length of %d bytes", maxSummaryBytes), true)
			return
		}
		if h.actions.Complete == nil {
			writeToolResult(w, id, "complete action is unavailable", true)
			return
		}
		run = func(ctx context.Context) (string, error) {
			if err := h.actions.Complete(ctx, summary); err != nil {
				return "", err
			}
			return "Completed inbox item. You may now finish your turn.", nil
		}
	case "dismiss":
		var input struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(args, &input, json.RejectUnknownMembers(true)); err != nil {
			writeToolResult(w, id, fmt.Sprintf("invalid dismiss arguments: %v", err), true)
			return
		}
		reason := strings.TrimSpace(input.Reason)
		if reason == "" || !utf8.ValidString(reason) {
			writeToolResult(w, id, "dismiss requires a nonempty UTF-8 reason", true)
			return
		}
		if len(reason) > maxSummaryBytes {
			writeToolResult(w, id, fmt.Sprintf("dismiss reason exceeds maximum length of %d bytes", maxSummaryBytes), true)
			return
		}
		if h.actions.Dismiss == nil {
			writeToolResult(w, id, "dismiss action is unavailable", true)
			return
		}
		run = func(ctx context.Context) (string, error) {
			if err := h.actions.Dismiss(ctx, reason); err != nil {
				return "", err
			}
			return "Dismissed inbox item. You may now finish your turn.", nil
		}
	case "needs_human_input":
		var input struct {
			Reason  string `json:"reason"`
			Summary string `json:"summary,omitempty"`
		}
		if err := json.Unmarshal(args, &input, json.RejectUnknownMembers(true)); err != nil {
			writeToolResult(w, id, fmt.Sprintf("invalid needs_human_input arguments: %v", err), true)
			return
		}
		reason := strings.TrimSpace(input.Reason)
		if reason == "" || !utf8.ValidString(reason) {
			writeToolResult(w, id, "needs_human_input requires a nonempty UTF-8 reason", true)
			return
		}
		if len(reason) > maxHumanMessageBytes {
			writeToolResult(w, id, fmt.Sprintf("needs_human_input reason exceeds maximum length of %d bytes", maxHumanMessageBytes), true)
			return
		}
		summary := strings.TrimSpace(input.Summary)
		if !utf8.ValidString(summary) {
			writeToolResult(w, id, "needs_human_input summary must be valid UTF-8", true)
			return
		}
		if len(summary) > maxSummaryBytes {
			writeToolResult(w, id, fmt.Sprintf("needs_human_input summary exceeds maximum length of %d bytes", maxSummaryBytes), true)
			return
		}
		if h.actions.NeedsHumanInput == nil {
			writeToolResult(w, id, "needs_human_input action is unavailable", true)
			return
		}
		run = func(ctx context.Context) (string, error) {
			itemID, err := h.actions.NeedsHumanInput(ctx, reason, summary)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Queued human inbox item #%d. You may update your desk notes in /home/pact/workspace with this item ID and finish your turn.", itemID), nil
		}
	default:
		writeError(w, id, -32602, fmt.Sprintf("unknown tool %q", params.Name))
		return
	}

	h.runWriteDecision(w, r, id, run)
}

func (h *Handler) parseDispatchArgs(args jsontext.Value) (DispatchRequest, error) {
	var raw struct {
		Tasks []struct {
			Staff   *string `json:"staff,omitempty"`
			Harness string  `json:"harness,omitempty"`
			Model   string  `json:"model,omitempty"`
			Effort  string  `json:"effort,omitempty"`
			Brief   string  `json:"brief"`
		} `json:"tasks"`
		HumanMessages []struct {
			Kind string `json:"kind,omitempty"`
			Text string `json:"text"`
		} `json:"humanMessages,omitempty"`
		Summary string `json:"summary,omitempty"`
	}
	if err := json.Unmarshal(args, &raw, json.RejectUnknownMembers(true)); err != nil {
		return DispatchRequest{}, fmt.Errorf("invalid dispatch arguments: %v", err)
	}
	if len(raw.Tasks) == 0 {
		return DispatchRequest{}, errors.New("dispatch requires at least one task in tasks")
	}
	if len(raw.Tasks) > h.maxDispatches {
		return DispatchRequest{}, fmt.Errorf("too many tasks in one turn: requested %d, limit is %d; consolidate tasks or ask the human operator", len(raw.Tasks), h.maxDispatches)
	}
	if len(raw.HumanMessages) > h.maxHumanMessages {
		return DispatchRequest{}, fmt.Errorf("too many humanMessages in one turn: requested %d, limit is %d; combine into fewer messages", len(raw.HumanMessages), h.maxHumanMessages)
	}

	summary := strings.TrimSpace(raw.Summary)
	if !utf8.ValidString(summary) {
		return DispatchRequest{}, errors.New("dispatch summary must be valid UTF-8")
	}
	if len(summary) > maxSummaryBytes {
		return DispatchRequest{}, fmt.Errorf("dispatch summary exceeds maximum length of %d bytes", maxSummaryBytes)
	}

	tasks := make([]DispatchTask, 0, len(raw.Tasks))
	for i, item := range raw.Tasks {
		var harnessName harness.Name
		if strings.TrimSpace(item.Harness) != "" {
			var err error
			harnessName, err = harness.ParseName(item.Harness)
			if err != nil {
				return DispatchRequest{}, fmt.Errorf("task %d: %w", i+1, err)
			}
		}
		task := DispatchTask{
			Harness: harnessName,
			Model:   strings.TrimSpace(item.Model),
			Effort:  strings.TrimSpace(item.Effort),
			Brief:   strings.TrimSpace(item.Brief),
		}
		if len(h.actions.Staff) == 0 {
			if item.Staff != nil {
				return DispatchRequest{}, fmt.Errorf("task %d: staff is not configured; omit the staff parameter", i+1)
			}
		} else {
			if item.Staff == nil || strings.TrimSpace(*item.Staff) == "" {
				return DispatchRequest{}, fmt.Errorf("task %d: dispatch requires staff (available: %s)", i+1, strings.Join(h.actions.Staff, ", "))
			}
			task.Staff = strings.TrimSpace(*item.Staff)
			if strings.EqualFold(task.Staff, state.InboxTargetChief) {
				return DispatchRequest{}, fmt.Errorf("task %d: target %q is forbidden (no recursive fan-out)", i+1, task.Staff)
			}
			if !slices.Contains(h.actions.Staff, task.Staff) {
				return DispatchRequest{}, fmt.Errorf("task %d: unknown staff %q (available: %s)", i+1, task.Staff, strings.Join(h.actions.Staff, ", "))
			}
		}
		if task.Brief == "" || !utf8.ValidString(task.Brief) {
			return DispatchRequest{}, fmt.Errorf("task %d: dispatch requires a nonempty UTF-8 brief", i+1)
		}
		if len(task.Brief) > maxBriefBytes {
			return DispatchRequest{}, fmt.Errorf("task %d: brief exceeds maximum length of %d bytes", i+1, maxBriefBytes)
		}
		tasks = append(tasks, task)
	}

	var messages []HumanMessage
	if len(raw.HumanMessages) > 0 {
		messages = make([]HumanMessage, 0, len(raw.HumanMessages))
	}
	for i, item := range raw.HumanMessages {
		kind := HumanMessageKindNote
		if strings.TrimSpace(item.Kind) != "" {
			var err error
			kind, err = ParseHumanMessageKind(item.Kind)
			if err != nil {
				return DispatchRequest{}, fmt.Errorf("humanMessages[%d]: %w", i+1, err)
			}
		}
		text := strings.TrimSpace(item.Text)
		if text == "" || !utf8.ValidString(text) {
			return DispatchRequest{}, fmt.Errorf("humanMessages[%d]: text must be nonempty valid UTF-8", i+1)
		}
		if len(text) > maxHumanMessageBytes {
			return DispatchRequest{}, fmt.Errorf("humanMessages[%d]: text exceeds maximum length of %d bytes", i+1, maxHumanMessageBytes)
		}
		messages = append(messages, HumanMessage{Kind: kind, Text: text})
	}

	return DispatchRequest{
		Tasks:         tasks,
		HumanMessages: messages,
		Summary:       summary,
	}, nil
}

func formatDispatchReply(created []CreatedItem) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Committed %d inbox item(s):", len(created))
	for _, item := range created {
		switch item.Target {
		case state.InboxTargetHuman:
			if item.Kind != "" {
				fmt.Fprintf(&b, "\n- #%d -> human (%s)", item.ID, item.Kind)
			} else {
				fmt.Fprintf(&b, "\n- #%d -> human", item.ID)
			}
		case state.InboxTargetWorker:
			fmt.Fprintf(&b, "\n- #%d -> worker", item.ID)
		default:
			fmt.Fprintf(&b, "\n- #%d -> staff %q", item.ID, item.Target)
		}
	}
	b.WriteString("\nYou may update your desk notes in /home/pact/workspace with these item IDs and finish your turn.")
	return b.String()
}

func (h *Handler) handleListStaff(w http.ResponseWriter, r *http.Request, id, args jsontext.Value) {
	var input struct{}
	if err := json.Unmarshal(args, &input, json.RejectUnknownMembers(true)); err != nil {
		writeToolResult(w, id, fmt.Sprintf("invalid list_staff arguments: %v", err), true)
		return
	}
	if h.actions.ListStaff == nil {
		writeToolResult(w, id, "list_staff action is unavailable", true)
		return
	}
	h.runReadTool(w, r, id, func(ctx context.Context) (string, error) {
		staff, err := h.actions.ListStaff(ctx)
		if err != nil {
			return "", err
		}
		type staffView struct {
			Name            string       `json:"name"`
			Description     string       `json:"description,omitempty"`
			Harness         harness.Name `json:"harness,omitempty"`
			Model           string       `json:"model,omitempty"`
			Effort          string       `json:"effort,omitempty"`
			Status          StaffStatus  `json:"status"`
			ActiveSessionID int64        `json:"activeSessionId,omitempty"`
			ActiveBrief     string       `json:"activeBrief,omitempty"`
			QueuedCount     int          `json:"queuedCount"`
		}
		views := make([]staffView, 0, len(staff))
		for _, member := range staff {
			views = append(views, staffView{
				Name:            member.Name,
				Description:     strings.Join(strings.Fields(member.Description), " "),
				Harness:         member.Harness,
				Model:           member.Model,
				Effort:          member.Effort,
				Status:          member.Status(),
				ActiveSessionID: member.ActiveSessionID,
				ActiveBrief:     truncateSummary(member.ActiveBrief, readPreviewRunes),
				QueuedCount:     member.QueuedCount,
			})
		}
		return marshalToolJSON(map[string]any{"staff": views})
	})
}

func (h *Handler) handleListInbox(w http.ResponseWriter, r *http.Request, id, args jsontext.Value) {
	var raw struct {
		Target   string `json:"target,omitempty"`
		Status   string `json:"status,omitempty"`
		ParentID *int64 `json:"parentId,omitempty"`
		Limit    *int   `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(args, &raw, json.RejectUnknownMembers(true)); err != nil {
		writeToolResult(w, id, fmt.Sprintf("invalid list_inbox arguments: %v", err), true)
		return
	}
	limit := DefaultListInboxLimit
	if raw.Limit != nil {
		if *raw.Limit < 1 || *raw.Limit > MaxListInboxLimit {
			writeToolResult(w, id, fmt.Sprintf("limit must be between 1 and %d", MaxListInboxLimit), true)
			return
		}
		limit = *raw.Limit
	}
	var parentID int64
	if raw.ParentID != nil {
		if *raw.ParentID < 1 {
			writeToolResult(w, id, "parentId must be a positive integer", true)
			return
		}
		parentID = *raw.ParentID
	}
	var status state.InboxStatus
	if strings.TrimSpace(raw.Status) != "" {
		var err error
		status, err = state.ParseInboxStatus(raw.Status)
		if err != nil {
			writeToolResult(w, id, err.Error(), true)
			return
		}
	}
	if h.actions.ListInbox == nil {
		writeToolResult(w, id, "list_inbox action is unavailable", true)
		return
	}

	query := InboxListQuery{
		Target:   strings.TrimSpace(raw.Target),
		Status:   status,
		ParentID: parentID,
		Limit:    limit,
	}
	h.runReadTool(w, r, id, func(ctx context.Context) (string, error) {
		items, err := h.actions.ListInbox(ctx, query)
		if err != nil {
			return "", err
		}
		views := make([]inboxSummaryView, 0, len(items))
		for _, item := range items {
			views = append(views, toInboxSummaryView(item))
		}
		return marshalToolJSON(map[string]any{"items": views})
	})
}

func (h *Handler) handleGetInboxItem(w http.ResponseWriter, r *http.Request, id, args jsontext.Value) {
	var raw struct {
		ID *int64 `json:"id"`
	}
	if err := json.Unmarshal(args, &raw, json.RejectUnknownMembers(true)); err != nil {
		writeToolResult(w, id, fmt.Sprintf("invalid get_inbox_item arguments: %v", err), true)
		return
	}
	if raw.ID == nil || *raw.ID < 1 {
		writeToolResult(w, id, "get_inbox_item requires a positive integer id", true)
		return
	}
	if h.actions.GetInboxItem == nil {
		writeToolResult(w, id, "get_inbox_item action is unavailable", true)
		return
	}

	itemID := *raw.ID
	h.runReadTool(w, r, id, func(ctx context.Context) (string, error) {
		detail, err := h.actions.GetInboxItem(ctx, itemID)
		if err != nil {
			return "", err
		}
		children := make([]inboxSummaryView, 0, len(detail.Children))
		for _, child := range detail.Children {
			children = append(children, toInboxSummaryView(child))
		}
		type detailView struct {
			ID        int64              `json:"id"`
			ParentID  int64              `json:"parentId,omitempty"`
			Target    string             `json:"target"`
			Source    state.InboxSource  `json:"source"`
			Status    state.InboxStatus  `json:"status"`
			SessionID int64              `json:"sessionId,omitempty"`
			Harness   harness.Name       `json:"harness,omitempty"`
			Model     string             `json:"model,omitempty"`
			Effort    string             `json:"effort,omitempty"`
			CreatedAt string             `json:"createdAt,omitempty"`
			Text      string             `json:"text"`
			Detail    string             `json:"detail,omitempty"`
			Children  []inboxSummaryView `json:"children"`
		}
		return marshalToolJSON(detailView{
			ID:        detail.Item.ID,
			ParentID:  detail.Item.ParentID,
			Target:    detail.Item.Target,
			Source:    detail.Item.Source,
			Status:    detail.Item.Status,
			SessionID: detail.Item.SessionID,
			Harness:   detail.Item.Harness,
			Model:     detail.Item.Model,
			Effort:    detail.Item.Effort,
			CreatedAt: formatTimestamp(detail.Item.CreatedAt),
			Text:      detail.Item.Text,
			Detail:    detail.Item.Detail,
			Children:  children,
		})
	})
}

type inboxSummaryView struct {
	ID          int64             `json:"id"`
	ParentID    int64             `json:"parentId,omitempty"`
	Target      string            `json:"target"`
	Source      state.InboxSource `json:"source"`
	Status      state.InboxStatus `json:"status"`
	SessionID   int64             `json:"sessionId,omitempty"`
	Harness     harness.Name      `json:"harness,omitempty"`
	Model       string            `json:"model,omitempty"`
	Effort      string            `json:"effort,omitempty"`
	CreatedAt   string            `json:"createdAt,omitempty"`
	Detail      string            `json:"detail,omitempty"`
	TextPreview string            `json:"textPreview"`
}

func toInboxSummaryView(item InboxItemSummary) inboxSummaryView {
	return inboxSummaryView{
		ID:          item.ID,
		ParentID:    item.ParentID,
		Target:      item.Target,
		Source:      item.Source,
		Status:      item.Status,
		SessionID:   item.SessionID,
		Harness:     item.Harness,
		Model:       item.Model,
		Effort:      item.Effort,
		CreatedAt:   formatTimestamp(item.CreatedAt),
		Detail:      truncateSummary(item.Detail, readPreviewRunes),
		TextPreview: truncateSummary(item.Text, readPreviewRunes),
	}
}

func formatTimestamp(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func marshalToolJSON(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (h *Handler) runReadTool(w http.ResponseWriter, r *http.Request, id jsontext.Value, run func(context.Context) (string, error)) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		writeToolResult(w, id, "triage has ended", true)
		return
	}
	h.inFlight.Add(1)
	h.mu.Unlock()

	var (
		message string
		err     error
	)
	func() {
		defer h.inFlight.Done()
		message, err = run(r.Context())
	}()
	if err != nil {
		writeToolResult(w, id, err.Error(), true)
		return
	}
	writeToolResult(w, id, message, false)
}

func (h *Handler) writeStateErrorLocked() string {
	if h.closed {
		return "triage has ended"
	}
	switch h.state {
	case decisionCommitted:
		return "a decision has already been recorded for this inbox item"
	case decisionInProgress:
		return "another decision call is already in progress"
	default:
		return ""
	}
}

func (h *Handler) runWriteDecision(w http.ResponseWriter, r *http.Request, id jsontext.Value, run func(context.Context) (string, error)) {
	h.mu.Lock()
	if stateErr := h.writeStateErrorLocked(); stateErr != "" {
		h.mu.Unlock()
		writeToolResult(w, id, stateErr, true)
		return
	}
	h.state = decisionInProgress
	h.inFlight.Add(1)
	h.mu.Unlock()

	var (
		message string
		err     error
	)
	func() {
		defer h.inFlight.Done()
		committed := false
		defer func() {
			h.mu.Lock()
			if committed {
				h.state = decisionCommitted
			} else {
				h.state = decisionPending
			}
			h.mu.Unlock()
		}()
		message, err = run(r.Context())
		committed = err == nil
	}()
	if err != nil {
		writeToolResult(w, id, err.Error(), true)
		return
	}
	writeToolResult(w, id, message, false)
}

func SystemPrompt(customPrompt string, defaultHarness harness.Name, hasStaff bool, maxDispatches, maxHumanMessages int) string {
	if defaultHarness == "" {
		defaultHarness = harness.Pi
	}
	if maxDispatches <= 0 {
		maxDispatches = DefaultMaxDispatchesPerTurn
	}
	if maxHumanMessages <= 0 {
		maxHumanMessages = DefaultMaxHumanMessagesPerTurn
	}

	var b strings.Builder
	b.WriteString("# Chief of Staff\n\n")
	b.WriteString("You are Pact's Chief of Staff. Your job is to quickly triage one incoming inbox item: handle small, non-code tasks directly when cheap and safe, or decide whether to dispatch work to agent(s) (optionally with an operator note or question), escalate to the human operator, or dismiss it.\n\n")
	b.WriteString("## Persistent desk\n\n")
	b.WriteString("`/home/pact/workspace` persists across triage runs. Check existing notes there when relevant to recall operator preferences, active projects, or routing patterns, and keep brief, organized notes (including created child item IDs returned by your decision tool) when something is worth remembering. Keep this desk clean: use a temporary directory (for example under `/tmp`) for any ephemeral git clone or rebase rather than cloning repositories into `/home/pact/workspace`.\n\n")
	b.WriteString("## Direct handling vs. dispatch\n\n")
	b.WriteString("You may handle a task directly without dispatching another agent only when it involves no code changes, requires minimal research, and can be completed in roughly one command or action (for example: creating an issue, rebasing a clean PR, updating issue/PR metadata, or answering a brief lookup).\n\n")
	b.WriteString("Dispatch instead whenever the task involves code changes, non-trivial research, or multi-step engineering—or if a quick task hits surprises (such as rebase conflicts, failing checks, or broader investigation). If a direct attempt hits a surprise, stop and dispatch it with what you learned (or ask the human operator if a decision is needed).\n\n")
	b.WriteString("## Read-only inspection tools\n\n")
	b.WriteString("Before or after recording your decision, you may call these read-only `pact_chief` tools as many times as needed:\n")
	b.WriteString("- `list_staff`: Refresh live staff availability (`idle`, `busy`, or `unconfirmed`), active session ID and brief, queued counts, and defaults.\n")
	b.WriteString("- `list_inbox`: Inspect recent or filtered inbox items by `target`, `status`, `parentId`, and `limit` (default 20, max 50).\n")
	b.WriteString("- `get_inbox_item`: Read the full text, detail, linked session ID, and children of a specific inbox item.\n\n")
	b.WriteString("## Decision contract\n\n")
	b.WriteString("Before finishing your turn, commit **exactly one** write decision from `pact_chief` (`complete`, `dispatch`, `needs_human_input`, or `dismiss`):\n")
	b.WriteString("- `complete`: Mark the item completed after handling an eligible small task directly. Supply a concise `summary` of what was done or found (including any created IDs, URLs, or answers).\n")
	if hasStaff {
		fmt.Fprintf(&b, "- `dispatch`: Atomically completes this item and queues `1` to `%d` tasks in `tasks` for configured `staff` members, plus up to `%d` optional operator message(s) in `humanMessages` (`kind: \"note\"` for non-blocking breakdowns/caveats or `kind: \"question\"` when some groundwork can start while one decision needs operator input), and an optional triage `summary`. Tasks assigned to **distinct staff members run in parallel**, while multiple tasks assigned to the **same staff member serialize FIFO** on that member's persistent workspace; spread independent work across distinct idle staff when parallelism is desired. Each task requires `staff` and a clear, self-contained `brief` (workers have their own role prompt and persistent workspace, but do not see your Chief desk notes unless you include them), plus optional `harness` (`\"pi\"` or `\"agy\"`), `model`, and `effort` (omitting them uses that staff member's defaults, then `%s`).\n", maxDispatches, maxHumanMessages, defaultHarness)
	} else {
		fmt.Fprintf(&b, "- `dispatch`: Atomically completes this item and queues `1` to `%d` tasks in `tasks` for the `worker` target in fresh managed workspaces (anonymous `worker` items run sequentially FIFO), plus up to `%d` optional operator message(s) in `humanMessages` (`kind: \"note\"` or `\"question\"`), and an optional triage `summary`. Each task requires a clear, self-contained `brief` (workers do not see your workspace notes unless you include them), plus optional `harness` (`\"pi\"` or `\"agy\"`, default `%s`), `model`, and `effort`.\n", maxDispatches, maxHumanMessages, defaultHarness)
	}
	b.WriteString("- `needs_human_input`: Queue a standalone blocking question or request in the `human` inbox when no groundwork can safely begin until the operator provides missing context or a decision.\n")
	b.WriteString("- `dismiss`: Mutually exclusive with `complete`, `dispatch`, and `needs_human_input`. Dismiss the item when no action, worker, or human follow-up is needed (noise, FYI, or duplicate of active work).\n")
	fmt.Fprintf(&b, "\nNever target `chief` recursively. If a request requires more than %d tasks, consolidate related work or ask the human operator how to prioritize.\n", maxDispatches)

	if trimmed := strings.TrimSpace(customPrompt); trimmed != "" {
		b.WriteString("\n## Operator instructions\n\n")
		b.WriteString(trimmed)
		b.WriteString("\n")
	}
	return b.String()
}

func UserPrompt(signal Signal, staff []StaffMember, recent []RecentItem) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Triage inbox item #%d.\n", signal.ID)
	if signal.ParentID != 0 {
		fmt.Fprintf(&b, "Parent: #%d\n", signal.ParentID)
	}
	fmt.Fprintf(&b, "Source: %s\n", signal.Source)
	if signal.CreatedAt > 0 {
		fmt.Fprintf(&b, "Received: %s\n", time.UnixMilli(signal.CreatedAt).UTC().Format(time.RFC3339))
	}
	b.WriteString("\nSignal text:\n<<<SIGNAL\n")
	b.WriteString(signal.Text)
	if !strings.HasSuffix(signal.Text, "\n") {
		b.WriteString("\n")
	}
	b.WriteString("SIGNAL>>>\n")

	if len(staff) > 0 {
		b.WriteString("\nStaff roster:\n")
		for _, member := range staff {
			writeStaffLine(&b, member)
		}
	}

	if len(recent) > 0 {
		b.WriteString("\nRecent inbox activity:\n")
		for _, item := range recent {
			summary := item.Text
			if item.Detail != "" {
				summary = item.Detail
			}
			summary = truncateSummary(summary, 140)
			if item.SessionID != 0 {
				fmt.Fprintf(&b, "- #%d [%s/%s] (session %d): %s\n", item.ID, item.Target, item.Status, item.SessionID, summary)
			} else {
				fmt.Fprintf(&b, "- #%d [%s/%s]: %s\n", item.ID, item.Target, item.Status, summary)
			}
		}
	}
	b.WriteString("\nYou may call read-only `pact_chief` tools (`list_staff`, `list_inbox`, `get_inbox_item`) as needed, then commit exactly one decision (`complete`, `dispatch`, `needs_human_input`, or `dismiss`) and finish.")
	return b.String()
}

func writeStaffLine(b *strings.Builder, member StaffMember) {
	fmt.Fprintf(b, "- %s", member.Name)
	if desc := strings.Join(strings.Fields(member.Description), " "); desc != "" {
		fmt.Fprintf(b, ": %s", desc)
	}
	defaults := make([]string, 0, 3)
	if member.Harness != "" {
		defaults = append(defaults, "harness="+string(member.Harness))
	}
	if member.Model != "" {
		defaults = append(defaults, "model="+member.Model)
	}
	if member.Effort != "" {
		defaults = append(defaults, "effort="+member.Effort)
	}
	if len(defaults) > 0 {
		fmt.Fprintf(b, " (defaults: %s)", strings.Join(defaults, ", "))
	}

	status := StaffStatusIdle
	var details []string
	if member.Busy {
		status = StaffStatusBusy
		brief := truncateSummary(member.ActiveBrief, 140)
		switch {
		case member.ActiveSessionID != 0 && brief != "":
			details = append(details, fmt.Sprintf("session %d: %q", member.ActiveSessionID, brief))
		case member.ActiveSessionID != 0:
			details = append(details, fmt.Sprintf("session %d", member.ActiveSessionID))
		case brief != "":
			details = append(details, fmt.Sprintf("%q", brief))
		}
	}
	if member.QueuedCount > 0 {
		details = append(details, fmt.Sprintf("%d queued", member.QueuedCount))
	}
	if len(details) > 0 {
		fmt.Fprintf(b, " — %s (%s)\n", status, strings.Join(details, ", "))
	} else {
		fmt.Fprintf(b, " — %s\n", status)
	}
}

func truncateSummary(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit-1]) + "…"
}

func toolDefinitions(staff []string, maxDispatches, maxHumanMessages int) []map[string]any {
	dispatchDesc := fmt.Sprintf("Atomically complete this triage item and queue 1..%d worker task(s) (plus up to %d optional operator message(s)). Call at most one write decision tool per triage.", maxDispatches, maxHumanMessages)
	taskRequired := []string{"brief"}
	harnessDesc := "Worker harness to run. Omit to use Pact's defaultHarness."
	modelDesc := "Model name for the selected harness. Omit to use the harness default."
	effortDesc := "Reasoning effort for the selected harness (e.g. low, medium, high, xhigh, max). Omit to use the harness default."
	if len(staff) > 0 {
		dispatchDesc = fmt.Sprintf("Atomically complete this triage item and queue 1..%d staff task(s) (plus up to %d optional operator message(s)). Tasks for distinct staff run in parallel; multiple tasks for the same staff serialize FIFO. Call at most one write decision tool per triage.", maxDispatches, maxHumanMessages)
		taskRequired = []string{"staff", "brief"}
		harnessDesc = "Optional harness override. Omit to use the staff member's default harness (or Pact's defaultHarness)."
		modelDesc = "Optional model override. Omit to use the staff member's default model."
		effortDesc = "Optional reasoning effort override (e.g. low, medium, high, xhigh, max). Omit to use the staff member's default effort."
	}

	taskProperties := map[string]any{
		"brief": map[string]any{
			"type":        "string",
			"description": "Self-contained actionable instructions for the worker session.",
		},
		"harness": map[string]any{
			"type":        "string",
			"enum":        harness.Names(),
			"description": harnessDesc,
		},
		"model": map[string]any{
			"type":        "string",
			"description": modelDesc,
		},
		"effort": map[string]any{
			"type":        "string",
			"description": effortDesc,
		},
	}
	if len(staff) > 0 {
		taskProperties["staff"] = map[string]any{
			"type":        "string",
			"enum":        staff,
			"description": "Configured staff profile name to assign this task to.",
		}
	}

	return []map[string]any{
		{
			"name":        "dispatch",
			"description": dispatchDesc,
			"inputSchema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"tasks"},
				"properties": map[string]any{
					"tasks": map[string]any{
						"type":        "array",
						"minItems":    1,
						"maxItems":    maxDispatches,
						"description": fmt.Sprintf("Tasks to enqueue atomically (1 to %d).", maxDispatches),
						"items": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"required":             taskRequired,
							"properties":           taskProperties,
						},
					},
					"humanMessages": map[string]any{
						"type":        "array",
						"maxItems":    maxHumanMessages,
						"description": fmt.Sprintf("Optional operator messages to enqueue atomically alongside tasks (up to %d).", maxHumanMessages),
						"items": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"required":             []string{"text"},
							"properties": map[string]any{
								"kind": map[string]any{
									"type":        "string",
									"enum":        HumanMessageKinds(),
									"description": "Message kind: \"note\" (default, non-blocking breakdown/caveat) or \"question\" (blocking operator input).",
								},
								"text": map[string]any{
									"type":        "string",
									"description": "Message body for the operator's human inbox.",
								},
							},
						},
					},
					"summary": map[string]any{
						"type":        "string",
						"description": "Optional brief triage summary recorded in the parent inbox item's detail.",
					},
				},
			},
		},
		{
			"name":        "complete",
			"description": "Mark the current inbox item completed after handling an eligible small, non-code task directly without queueing worker or human follow-up. Mutually exclusive with dispatch, needs_human_input, and dismiss.",
			"inputSchema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"summary"},
				"properties": map[string]any{
					"summary": map[string]any{
						"type":        "string",
						"description": "Brief summary of what was done or found, including any created IDs, URLs, or answers.",
					},
				},
			},
		},
		{
			"name":        "dismiss",
			"description": "Dismiss the current inbox item without acting or queueing worker or human follow-up. Mutually exclusive with complete, dispatch, and needs_human_input.",
			"inputSchema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"reason"},
				"properties": map[string]any{
					"reason": map[string]any{
						"type":        "string",
						"description": "Brief explanation of why no action or follow-up is needed.",
					},
				},
			},
		},
		{
			"name":        "needs_human_input",
			"description": "Queue a standalone blocking question in the human inbox when operator clarification or a decision is needed before any worker can act.",
			"inputSchema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"reason"},
				"properties": map[string]any{
					"reason": map[string]any{
						"type":        "string",
						"description": "What information, clarification, or decision is needed from the operator.",
					},
					"summary": map[string]any{
						"type":        "string",
						"description": "Optional brief triage summary recorded in the parent inbox item's detail.",
					},
				},
			},
		},
		{
			"name":        "list_staff",
			"description": "Read-only. Return live staff availability (idle, busy, or unconfirmed), active session ID and brief, queued counts, and defaults.",
			"inputSchema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{},
			},
		},
		{
			"name":        "list_inbox",
			"description": "Read-only. List inbox items (newest first) with optional target, status, parentId, and bounded limit filters.",
			"inputSchema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"target": map[string]any{
						"type":        "string",
						"description": "Optional target filter (chief, worker, human, or staff name).",
					},
					"status": map[string]any{
						"type":        "string",
						"enum":        state.InboxStatuses(),
						"description": "Optional status filter.",
					},
					"parentId": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Optional parent inbox item ID filter.",
					},
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"maximum":     MaxListInboxLimit,
						"description": fmt.Sprintf("Maximum number of items to return (default %d, max %d).", DefaultListInboxLimit, MaxListInboxLimit),
					},
				},
			},
		},
		{
			"name":        "get_inbox_item",
			"description": "Read-only. Read full details (text, detail, status, sessionId, and children) for one inbox item.",
			"inputSchema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"id"},
				"properties": map[string]any{
					"id": map[string]any{
						"type":        "integer",
						"minimum":     1,
						"description": "Inbox item ID to inspect.",
					},
				},
			},
		},
	}
}

func writeResult(w http.ResponseWriter, id jsontext.Value, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func writeToolResult(w http.ResponseWriter, id jsontext.Value, text string, isError bool) {
	result := map[string]any{
		"content": []map[string]string{{"type": "text", "text": text}},
	}
	if isError {
		result["isError"] = true
	}
	writeResult(w, id, result)
}

func writeError(w http.ResponseWriter, id jsontext.Value, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	})
}
