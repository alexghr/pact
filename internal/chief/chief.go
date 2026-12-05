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
)

const MCPServerName = "pact_chief"

type DispatchRequest struct {
	Staff   string `json:"staff,omitempty"`
	Harness string `json:"harness,omitempty"`
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Brief   string `json:"brief"`
}

type StaffMember struct {
	Name            string
	Description     string
	Harness         string
	Model           string
	Effort          string
	Busy            bool
	ActiveSessionID int64
	ActiveBrief     string
	QueuedCount     int
}

type Signal struct {
	ID        int64
	ParentID  int64
	Source    string
	Text      string
	CreatedAt int64
}

type RecentItem struct {
	ID        int64
	ParentID  int64
	Target    string
	Source    string
	Status    string
	SessionID int64
	Detail    string
	Text      string
}

type Actions struct {
	Staff           []string
	Dispatch        func(ctx context.Context, req DispatchRequest) (int64, error)
	Dismiss         func(ctx context.Context, reason string) error
	NeedsHumanInput func(ctx context.Context, reason string) (int64, error)
}

type decisionState int

const (
	decisionPending decisionState = iota
	decisionInProgress
	decisionCommitted
)

// Handler serves Streamable HTTP MCP for one Chief of Staff triage run.
type Handler struct {
	actions Actions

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
	return &Handler{actions: actions}
}

func (h *Handler) Decided() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state == decisionCommitted
}

// Close rejects new decision calls and waits for any in-flight decision
// callback to settle before returning.
func (h *Handler) Close() {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.inFlight.Wait()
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
		writeResult(w, req.ID, map[string]any{"tools": toolDefinitions(h.actions.Staff)})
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

	var run func(context.Context) (string, error)
	switch params.Name {
	case "dispatch":
		var raw struct {
			Staff   *string `json:"staff,omitempty"`
			Harness string  `json:"harness,omitempty"`
			Model   string  `json:"model,omitempty"`
			Effort  string  `json:"effort,omitempty"`
			Brief   string  `json:"brief"`
		}
		if err := json.Unmarshal(args, &raw, json.RejectUnknownMembers(true)); err != nil {
			writeToolResult(w, id, fmt.Sprintf("invalid dispatch arguments: %v", err), true)
			return
		}
		input := DispatchRequest{
			Harness: strings.TrimSpace(raw.Harness),
			Model:   strings.TrimSpace(raw.Model),
			Effort:  strings.TrimSpace(raw.Effort),
			Brief:   strings.TrimSpace(raw.Brief),
		}
		if len(h.actions.Staff) == 0 {
			if raw.Staff != nil {
				writeToolResult(w, id, "staff is not configured; omit the staff parameter", true)
				return
			}
		} else {
			if raw.Staff == nil || strings.TrimSpace(*raw.Staff) == "" {
				writeToolResult(w, id, fmt.Sprintf("dispatch requires staff (available: %s)", strings.Join(h.actions.Staff, ", ")), true)
				return
			}
			input.Staff = strings.TrimSpace(*raw.Staff)
			if !slices.Contains(h.actions.Staff, input.Staff) {
				writeToolResult(w, id, fmt.Sprintf("unknown staff %q (available: %s)", input.Staff, strings.Join(h.actions.Staff, ", ")), true)
				return
			}
		}
		if input.Brief == "" {
			writeToolResult(w, id, "dispatch requires a nonempty brief", true)
			return
		}
		if h.actions.Dispatch == nil {
			writeToolResult(w, id, "dispatch action is unavailable", true)
			return
		}
		run = func(ctx context.Context) (string, error) {
			itemID, err := h.actions.Dispatch(ctx, input)
			if err != nil {
				return "", err
			}
			if input.Staff != "" {
				return fmt.Sprintf("Queued inbox item #%d for staff %q. You may now finish your turn.", itemID, input.Staff), nil
			}
			return fmt.Sprintf("Queued worker inbox item #%d. You may now finish your turn.", itemID), nil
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
		if reason == "" {
			writeToolResult(w, id, "dismiss requires a nonempty reason", true)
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
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(args, &input, json.RejectUnknownMembers(true)); err != nil {
			writeToolResult(w, id, fmt.Sprintf("invalid needs_human_input arguments: %v", err), true)
			return
		}
		reason := strings.TrimSpace(input.Reason)
		if reason == "" {
			writeToolResult(w, id, "needs_human_input requires a nonempty reason", true)
			return
		}
		if h.actions.NeedsHumanInput == nil {
			writeToolResult(w, id, "needs_human_input action is unavailable", true)
			return
		}
		run = func(ctx context.Context) (string, error) {
			itemID, err := h.actions.NeedsHumanInput(ctx, reason)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Queued human inbox item #%d. You may now finish your turn.", itemID), nil
		}
	default:
		writeError(w, id, -32602, fmt.Sprintf("unknown tool %q", params.Name))
		return
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		writeToolResult(w, id, "triage has ended", true)
		return
	}
	switch h.state {
	case decisionCommitted:
		h.mu.Unlock()
		writeToolResult(w, id, "a decision has already been recorded for this inbox item", true)
		return
	case decisionInProgress:
		h.mu.Unlock()
		writeToolResult(w, id, "another decision call is already in progress", true)
		return
	case decisionPending:
		h.state = decisionInProgress
		h.inFlight.Add(1)
		h.mu.Unlock()
	}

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

func SystemPrompt(customPrompt, defaultHarness string, hasStaff bool) string {
	if defaultHarness == "" {
		defaultHarness = "pi"
	}
	var b strings.Builder
	b.WriteString("# Chief of Staff\n\n")
	b.WriteString("You are Pact's Chief of Staff. Your job is to quickly triage one incoming inbox item and decide whether to queue work for a worker agent, queue a question for the human operator, or dismiss it.\n\n")
	b.WriteString("## Persistent desk\n\n")
	b.WriteString("`/home/pact/workspace` persists across triage runs. Check existing notes there when relevant to recall operator preferences, active projects, or routing patterns, and keep brief, organized notes when something is worth remembering.\n\n")
	b.WriteString("## Decision contract\n\n")
	b.WriteString("Do not implement the task yourself. Before finishing your turn, call **exactly one** tool from the `pact_chief` MCP server:\n")
	if hasStaff {
		fmt.Fprintf(&b, "- `dispatch`: Queue a brief for one configured `staff` member from the roster in the triage prompt. Each staff member owns a persistent workspace and runs one execution at a time; if they are busy, Pact runs their queued items in order once their current execution stops. Supply `staff` and a clear, self-contained `brief` (workers have their own role prompt and persistent workspace, but do not see your Chief desk notes unless you include them), plus optional `harness` (`\"pi\"` or `\"agy\"`), `model`, and `effort` (omitting `harness`/`model`/`effort` uses that staff member's defaults, then `%s`).\n", defaultHarness)
	} else {
		fmt.Fprintf(&b, "- `dispatch`: Queue a brief for the `worker` target in a fresh managed workspace. Supply a clear, self-contained `brief` (the worker does not see your workspace notes unless you include them), plus optional `harness` (`\"pi\"` or `\"agy\"`, default `%s`), `model`, and `effort`.\n", defaultHarness)
	}
	b.WriteString("- `needs_human_input`: Queue a question or request for the `human` inbox when the item appears important but requires missing context or an operator decision before useful groundwork can begin.\n")
	b.WriteString("- `dismiss`: Dismiss the item when no worker or human follow-up is needed (noise, FYI, or duplicate of active work).\n")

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
	b.WriteString("\nCall exactly one `pact_chief` tool (`dispatch`, `needs_human_input`, or `dismiss`) and then finish.")
	return b.String()
}

func writeStaffLine(b *strings.Builder, member StaffMember) {
	fmt.Fprintf(b, "- %s", member.Name)
	if desc := strings.Join(strings.Fields(member.Description), " "); desc != "" {
		fmt.Fprintf(b, ": %s", desc)
	}
	defaults := make([]string, 0, 3)
	if member.Harness != "" {
		defaults = append(defaults, "harness="+member.Harness)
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

	status := "idle"
	var details []string
	if member.Busy {
		status = "busy"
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

func toolDefinitions(staff []string) []map[string]any {
	dispatchDesc := "Queue a brief into the worker inbox for Pact's worker scheduler to run. Call at most one decision tool per triage."
	required := []string{"brief"}
	harnessDesc := "Worker harness to run. Omit to use Pact's defaultHarness."
	modelDesc := "Model name for the selected harness. Omit to use the harness default."
	effortDesc := "Reasoning effort for the selected harness (e.g. low, medium, high, xhigh, max). Omit to use the harness default."
	if len(staff) > 0 {
		dispatchDesc = "Queue a brief for a configured persistent staff profile. Runs immediately if idle, or in FIFO order once busy work finishes. Call at most one decision tool per triage."
		required = []string{"staff", "brief"}
		harnessDesc = "Optional harness override. Omit to use the staff member's default harness (or Pact's defaultHarness)."
		modelDesc = "Optional model override. Omit to use the staff member's default model."
		effortDesc = "Optional reasoning effort override (e.g. low, medium, high, xhigh, max). Omit to use the staff member's default effort."
	}
	properties := map[string]any{
		"brief": map[string]any{
			"type":        "string",
			"description": "Self-contained actionable instructions for the worker session.",
		},
		"harness": map[string]any{
			"type":        "string",
			"enum":        []string{"pi", "agy"},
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
		properties["staff"] = map[string]any{
			"type":        "string",
			"enum":        staff,
			"description": "Configured staff profile name to assign this work to.",
		}
	}
	return []map[string]any{
		{
			"name":        "dispatch",
			"description": dispatchDesc,
			"inputSchema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             required,
				"properties":           properties,
			},
		},
		{
			"name":        "dismiss",
			"description": "Dismiss the current inbox item without queueing worker or human follow-up. The item and reason remain recorded in the database.",
			"inputSchema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"reason"},
				"properties": map[string]any{
					"reason": map[string]any{
						"type":        "string",
						"description": "Brief explanation of why no worker should be started.",
					},
				},
			},
		},
		{
			"name":        "needs_human_input",
			"description": "Queue a follow-up item in the human inbox when operator clarification or a decision is needed before a worker can act.",
			"inputSchema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"reason"},
				"properties": map[string]any{
					"reason": map[string]any{
						"type":        "string",
						"description": "What information, clarification, or decision is needed from the operator.",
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
