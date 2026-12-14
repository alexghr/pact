package chief

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/pi"
	"github.com/alexghr/pact/internal/state"
)

func postMCP(t *testing.T, handler http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/harness/pact_chief", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

type rpcToolResponse struct {
	Result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	} `json:"result"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func assertStructuredContentParity(t *testing.T, resp rpcToolResponse) {
	t.Helper()
	if len(resp.Result.Content) != 1 || resp.Result.Content[0].Type != "text" {
		t.Fatalf("expected single text content block, got %+v", resp.Result.Content)
	}
	if len(resp.Result.StructuredContent) == 0 {
		t.Fatalf("missing structuredContent in %+v", resp)
	}
	var fromText, fromStructured any
	if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &fromText); err != nil {
		t.Fatalf("unmarshal content[0].text: %v (%s)", err, resp.Result.Content[0].Text)
	}
	if err := json.Unmarshal(resp.Result.StructuredContent, &fromStructured); err != nil {
		t.Fatalf("unmarshal structuredContent: %v (%s)", err, resp.Result.StructuredContent)
	}
	if fromStructured == nil || !reflect.DeepEqual(fromText, fromStructured) {
		t.Fatalf("structuredContent = %s, content[0].text = %s", resp.Result.StructuredContent, resp.Result.Content[0].Text)
	}
}

func decodeToolResponse(t *testing.T, w *httptest.ResponseRecorder) rpcToolResponse {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var resp rpcToolResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v (%s)", err, w.Body.String())
	}
	return resp
}

func TestHandlerProtocolAndDecisions(t *testing.T) {
	t.Run("handshake and methods", func(t *testing.T) {
		h := NewHandler(Actions{})

		get := httptest.NewRequest(http.MethodGet, "/harness/pact_chief", nil)
		gw := httptest.NewRecorder()
		h.ServeHTTP(gw, get)
		if gw.Code != http.StatusMethodNotAllowed || gw.Header().Get("Allow") != "POST" {
			t.Fatalf("GET status = %d Allow=%q, want 405 POST", gw.Code, gw.Header().Get("Allow"))
		}

		del := httptest.NewRequest(http.MethodDelete, "/harness/pact_chief", nil)
		dw := httptest.NewRecorder()
		h.ServeHTTP(dw, del)
		if dw.Code != http.StatusMethodNotAllowed || dw.Header().Get("Allow") != "POST" {
			t.Fatalf("DELETE status = %d Allow=%q, want 405 POST", dw.Code, dw.Header().Get("Allow"))
		}

		initW := postMCP(t, h, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
		if initW.Code != http.StatusOK || !strings.Contains(initW.Body.String(), `"2025-06-18"`) ||
			!strings.HasPrefix(initW.Header().Get("Content-Type"), "application/json") ||
			initW.Header().Get("Mcp-Session-Id") != "" ||
			strings.Contains(initW.Body.String(), `"listChanged":true`) ||
			strings.Contains(initW.Body.String(), `"logging"`) {
			t.Fatalf("initialize = %d headers=%v %s", initW.Code, initW.Header(), initW.Body.String())
		}

		notifW := postMCP(t, h, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
		if notifW.Code != http.StatusAccepted {
			t.Fatalf("notification status = %d, want 202", notifW.Code)
		}

		pingW := postMCP(t, h, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
		if pingW.Code != http.StatusOK {
			t.Fatalf("ping status = %d", pingW.Code)
		}

		listW := postMCP(t, h, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
		if listW.Code != http.StatusOK {
			t.Fatalf("tools/list = %d %s", listW.Code, listW.Body.String())
		}
		for _, tool := range []string{`"dispatch"`, `"complete"`, `"dismiss"`, `"needs_human_input"`} {
			if strings.Contains(listW.Body.String(), tool) {
				t.Fatalf("tools/list advertised unavailable %s: %s", tool, listW.Body.String())
			}
		}

		// Stateless 2026-07-28 discovery (used by agy) succeeds without opening a session
		// or advertising listChanged subscriptions.
		const meta2026 = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"agy-test","version":"1"}}`
		discoverReq := httptest.NewRequest(http.MethodPost, "/harness/pact_chief", strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"server/discover","params":{`+meta2026+`}}`))
		discoverReq.Header.Set("Content-Type", "application/json")
		discoverReq.Header.Set("Accept", "application/json, text/event-stream")
		discoverReq.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		discoverReq.Header.Set("Mcp-Method", "server/discover")
		discoverW := httptest.NewRecorder()
		h.ServeHTTP(discoverW, discoverReq)
		if discoverW.Code != http.StatusOK || !strings.Contains(discoverW.Body.String(), `"2026-07-28"`) ||
			strings.Contains(discoverW.Body.String(), `"listChanged":true`) {
			t.Fatalf("server/discover = %d %s", discoverW.Code, discoverW.Body.String())
		}

		// A 2026-07-28 subscriptions/listen request returns immediately instead of hanging
		// because pact_chief does not advertise listChanged or resource subscriptions.
		listenReq := httptest.NewRequest(http.MethodPost, "/harness/pact_chief", strings.NewReader(`{"jsonrpc":"2.0","id":5,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},`+meta2026+`}}`))
		listenReq.Header.Set("Content-Type", "application/json")
		listenReq.Header.Set("Accept", "application/json, text/event-stream")
		listenReq.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		listenReq.Header.Set("Mcp-Method", "subscriptions/listen")
		listenW := httptest.NewRecorder()
		h.ServeHTTP(listenW, listenReq)
		if listenW.Code != http.StatusOK {
			t.Fatalf("subscriptions/listen = %d %s", listenW.Code, listenW.Body.String())
		}

		// Loopback TCP bridge requests with Host: host.docker.internal:<port> (macOS Docker Desktop)
		// must be accepted rather than rejected by DNS rebinding localhost protection.
		srv := httptest.NewServer(h)
		defer srv.Close()
		hostReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/harness/pact_chief", strings.NewReader(`{"jsonrpc":"2.0","id":6,"method":"ping"}`))
		if err != nil {
			t.Fatal(err)
		}
		hostReq.Host = "host.docker.internal:12345"
		hostReq.Header.Set("Content-Type", "application/json")
		hostReq.Header.Set("Accept", "application/json, text/event-stream")
		hostResp, err := srv.Client().Do(hostReq)
		if err != nil {
			t.Fatal(err)
		}
		hostBody, _ := io.ReadAll(hostResp.Body)
		_ = hostResp.Body.Close()
		if hostResp.StatusCode != http.StatusOK {
			t.Fatalf("Host: host.docker.internal status = %d, want 200: %s", hostResp.StatusCode, hostBody)
		}

		// Both legacy (pre-2026-07-28, including Pi) and 2026-07-28 tool calls
		// propagate HTTP request cancellation into the tool callback and let
		// ServeHTTP return promptly.
		for _, tc := range []struct {
			name            string
			protocolVersion string
			body            string
			extraHeaders    map[string]string
		}{
			{
				name: "legacy default (2025-03-26)",
				body: `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"list_staff","arguments":{}}}`,
			},
			{
				name:            "2025-06-18",
				protocolVersion: "2025-06-18",
				body:            `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"list_staff","arguments":{}}}`,
			},
			{
				name:            "2026-07-28",
				protocolVersion: "2026-07-28",
				body:            `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"list_staff","arguments":{},` + meta2026 + `}}`,
				extraHeaders: map[string]string{
					"Mcp-Method": "tools/call",
					"Mcp-Name":   "list_staff",
				},
			},
		} {
			entered := make(chan struct{})
			canceled := make(chan error, 1)
			hCancel := NewHandler(Actions{
				ListStaff: func(ctx context.Context) ([]StaffMember, error) {
					close(entered)
					<-ctx.Done()
					canceled <- ctx.Err()
					return nil, ctx.Err()
				},
			})
			reqCtx, cancelReq := context.WithCancel(t.Context())
			cancelHTTPReq := httptest.NewRequest(http.MethodPost, "/harness/pact_chief", strings.NewReader(tc.body)).WithContext(reqCtx)
			cancelHTTPReq.Header.Set("Content-Type", "application/json")
			cancelHTTPReq.Header.Set("Accept", "application/json, text/event-stream")
			if tc.protocolVersion != "" {
				cancelHTTPReq.Header.Set("Mcp-Protocol-Version", tc.protocolVersion)
			}
			for k, v := range tc.extraHeaders {
				cancelHTTPReq.Header.Set(k, v)
			}
			serveDone := make(chan struct{})
			go func() {
				defer close(serveDone)
				hCancel.ServeHTTP(httptest.NewRecorder(), cancelHTTPReq)
			}()
			<-entered
			cancelReq()
			select {
			case err := <-canceled:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("%s: propagated cancel err = %v, want context.Canceled", tc.name, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: request cancellation did not propagate to tool callback", tc.name)
			}
			select {
			case <-serveDone:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: ServeHTTP did not return after request cancellation", tc.name)
			}
			hCancel.Close()
		}
	})

	t.Run("dispatch validation caps retry and single commit", func(t *testing.T) {
		var calls int
		var got DispatchRequest
		h := NewHandler(Actions{
			Staff:                   []string{"bob"},
			MaxDispatchesPerTurn:    2,
			MaxHumanMessagesPerTurn: 1,
			Dispatch: func(_ context.Context, req DispatchRequest) ([]CreatedItem, error) {
				calls++
				if calls == 1 {
					return nil, errors.New("temporary dispatch failure")
				}
				got = req
				return []CreatedItem{
					{ID: 42, Target: "bob"},
					{ID: 43, Target: "human", Kind: HumanMessageKindNote},
				}, nil
			},
			Dismiss: func(_ context.Context, _ DismissRequest) error {
				t.Error("dismiss should not be called after dispatch")
				return nil
			},
		})

		for _, args := range []string{
			`{"tasks":[]}`,
			`{"tasks":[{"staff":"bob","brief":"a"},{"staff":"bob","brief":"b"},{"staff":"bob","brief":"c"}]}`,
			`{"tasks":[{"staff":"bob","brief":"a"}],"humanMessages":[{"kind":"note","text":"1"},{"kind":"question","text":"2"}]}`,
			`{"tasks":[{"staff":"bob","brief":"a","extra":true}]}`,
			`{"tasks":[{"brief":"Fix CI"}]}`,
			`{"tasks":[{"staff":"chief","brief":"Recurse"}]}`,
			`{"tasks":[{"staff":"unknown","brief":"Fix CI"}]}`,
			`{"tasks":[{"staff":"","brief":"Fix CI"}]}`,
			`{"tasks":[{"staff":"bob","harness":"codex","brief":"Fix CI"}]}`,
			`{"tasks":[{"staff":"bob","brief":"  "}]}`,
			`{"tasks":[{"staff":"bob","brief":"a"}],"humanMessages":[{"kind":"alert","text":"hi"}]}`,
			`{"tasks":[{"staff":"bob","brief":"a"}],"humanMessages":[{"kind":"note","text":"   "}]}`,
		} {
			resp := decodeToolResponse(t, postMCP(t, h, fmt.Sprintf(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"dispatch","arguments":%s}}`, args)))
			if !resp.Result.IsError || h.Decided() || calls != 0 {
				t.Fatalf("invalid dispatch %s = %+v decided=%v calls=%d", args, resp, h.Decided(), calls)
			}
		}

		resp := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"dispatch","arguments":{"tasks":[{"staff":"bob","harness":"pi","brief":"Fix CI"}]}}}`))
		if !resp.Result.IsError || h.Decided() || calls != 1 {
			t.Fatalf("failed dispatch = %+v decided=%v calls=%d", resp, h.Decided(), calls)
		}

		resp = decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"dispatch","arguments":{"tasks":[{"staff":"bob","harness":"agy","model":"gpt-6.2-sol","effort":"medium","brief":"Draft PR for issue 10"}],"humanMessages":[{"text":"Dispatched issue 10."}],"summary":"routed issue 10"}}}`))
		want := DispatchRequest{
			Tasks:         []DispatchTask{{Staff: "bob", Harness: "agy", Model: "gpt-6.2-sol", Effort: "medium", Brief: "Draft PR for issue 10"}},
			HumanMessages: []HumanMessage{{Kind: HumanMessageKindNote, Text: "Dispatched issue 10."}},
			Summary:       "routed issue 10",
		}
		if resp.Result.IsError || !h.Decided() || calls != 2 || !reflect.DeepEqual(got, want) {
			t.Fatalf("valid dispatch = %+v decided=%v calls=%d got=%+v want=%+v", resp, h.Decided(), calls, got, want)
		}
		if len(resp.Result.Content) != 1 ||
			!strings.Contains(resp.Result.Content[0].Text, `#42 -> staff "bob"`) ||
			!strings.Contains(resp.Result.Content[0].Text, "#43 -> human (note)") {
			t.Fatalf("unexpected dispatch reply: %+v", resp.Result.Content)
		}

		resp = decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"dismiss","arguments":{"reason":"changed mind"}}}`))
		if !resp.Result.IsError || calls != 2 {
			t.Fatalf("second decision = %+v calls=%d", resp, calls)
		}
	})

	t.Run("complete, dismiss, and needs_human_input", func(t *testing.T) {
		var completed CompleteRequest
		var readCalls int
		h0 := NewHandler(Actions{
			Complete: func(_ context.Context, req CompleteRequest) (int64, error) {
				completed = req
				return 0, nil
			},
			Dismiss: func(_ context.Context, _ DismissRequest) error {
				t.Error("dismiss should not be called after complete")
				return nil
			},
			ListInbox: func(_ context.Context, _ state.InboxFilter) ([]state.InboxItem, error) {
				readCalls++
				return []state.InboxItem{{ID: 1, Target: state.InboxTargetChief, Source: state.InboxSourceManual, Status: state.InboxStatusCompleted, Detail: completed.Summary}}, nil
			},
		})
		oversizedSummary, _ := json.Marshal(map[string]string{"summary": strings.Repeat("a", maxSummaryBytes+1)})
		for _, args := range []string{`{"summary":"  "}`, `{"summary":"done","extra":true}`, string(oversizedSummary)} {
			resp := decodeToolResponse(t, postMCP(t, h0, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"complete","arguments":%s}}`, args)))
			if !resp.Result.IsError || h0.Decided() || completed.Summary != "" {
				t.Fatalf("invalid complete %s = %+v decided=%v summary=%q", args, resp, h0.Decided(), completed.Summary)
			}
		}
		resp := decodeToolResponse(t, postMCP(t, h0, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"complete","arguments":{"summary":"  Created issue #42  "}}}`))
		if resp.Result.IsError || !h0.Decided() || completed.Summary != "Created issue #42" {
			t.Fatalf("complete = %+v decided=%v summary=%q", resp, h0.Decided(), completed.Summary)
		}
		resp = decodeToolResponse(t, postMCP(t, h0, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"dismiss","arguments":{"reason":"changed mind"}}}`))
		if !resp.Result.IsError || len(resp.Result.Content) == 0 || !strings.Contains(resp.Result.Content[0].Text, "already been recorded") {
			t.Fatalf("second decision after complete = %+v", resp)
		}
		resp = decodeToolResponse(t, postMCP(t, h0, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"list_inbox","arguments":{}}}`))
		if resp.Result.IsError || readCalls != 1 {
			t.Fatalf("read-only tool after complete = %+v readCalls=%d", resp, readCalls)
		}

		var dismissed string
		h1 := NewHandler(Actions{
			Staff: []string{"bob"},
			Dismiss: func(_ context.Context, req DismissRequest) error {
				dismissed = req.Reason
				return nil
			},
			Complete: func(_ context.Context, _ CompleteRequest) (int64, error) {
				t.Error("complete must be rejected after dismiss")
				return 0, nil
			},
			Dispatch: func(_ context.Context, _ DispatchRequest) ([]CreatedItem, error) {
				t.Error("dispatch must be rejected after dismiss")
				return nil, nil
			},
		})
		resp = decodeToolResponse(t, postMCP(t, h1, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"dismiss","arguments":{"reason":"duplicate alert"}}}`))
		if resp.Result.IsError || !h1.Decided() || dismissed != "duplicate alert" {
			t.Fatalf("dismiss = %+v decided=%v reason=%q", resp, h1.Decided(), dismissed)
		}
		resp = decodeToolResponse(t, postMCP(t, h1, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"dispatch","arguments":{"tasks":[{"staff":"bob","brief":"late"}]}}}`))
		if !resp.Result.IsError {
			t.Fatalf("dispatch after dismiss = %+v, want error", resp)
		}
		resp = decodeToolResponse(t, postMCP(t, h1, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"complete","arguments":{"summary":""}}}`))
		if !resp.Result.IsError || len(resp.Result.Content) == 0 || !strings.Contains(resp.Result.Content[0].Text, "already been recorded") {
			t.Fatalf("complete after dismiss = %+v, want already-recorded error", resp)
		}

		var needed, gotSummary string
		h2 := NewHandler(Actions{
			NeedsHumanInput: func(_ context.Context, req NeedsHumanInputRequest) (int64, error) {
				needed = req.Reason
				gotSummary = req.Summary
				return 99, nil
			},
		})
		resp = decodeToolResponse(t, postMCP(t, h2, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"needs_human_input","arguments":{"reason":"which target branch?","summary":"asked target branch"}}}`))
		if resp.Result.IsError || !h2.Decided() || needed != "which target branch?" || gotSummary != "asked target branch" ||
			len(resp.Result.Content) != 1 || !strings.Contains(resp.Result.Content[0].Text, "item #99") {
			t.Fatalf("needs_human_input = %+v decided=%v reason=%q summary=%q", resp, h2.Decided(), needed, gotSummary)
		}
	})

	t.Run("read-only tools allowed before and after write commit and reject after close", func(t *testing.T) {
		var listStaffCalls, listInboxCalls, getItemCalls int
		var gotFilter state.InboxFilter
		h := NewHandler(Actions{
			Staff: []string{"bob", "lexy"},
			ListStaff: func(_ context.Context) ([]StaffMember, error) {
				listStaffCalls++
				return []StaffMember{
					{Name: "bob", Harness: "pi", Busy: true, ActiveSessionID: 4, ActiveBrief: "Working", QueuedCount: 1},
					{Name: "lexy", Harness: "agy", Busy: true, Unconfirmed: true, ActiveSessionID: 5, ActiveBrief: "unconfirmed previous stop"},
				}, nil
			},
			ListInbox: func(_ context.Context, filter state.InboxFilter) ([]state.InboxItem, error) {
				listInboxCalls++
				gotFilter = filter
				return []state.InboxItem{{ID: 8, ParentID: 7, Target: "bob", Source: "chief", Status: "queued", Text: "Task A"}}, nil
			},
			GetInboxItem: func(_ context.Context, id int64) (state.InboxItem, []state.InboxItem, error) {
				getItemCalls++
				event := &state.InboxEvent{Kind: "pr.opened", OccurredAt: 1, Payload: json.RawMessage(`{"id":9007199254740993,"size":1e400}`)}
				return state.InboxItem{ID: id, Target: "chief", Source: "event", Status: "completed", Text: "Parent", Detail: "Split", Event: event},
					[]state.InboxItem{{ID: 11, ParentID: id, Target: "bob", Source: "chief", Status: "queued", Text: "Child"}}, nil
			},
			Dispatch: func(_ context.Context, _ DispatchRequest) ([]CreatedItem, error) {
				return []CreatedItem{{ID: 11, Target: "bob"}}, nil
			},
		})

		resp := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_staff","arguments":{}}}`))
		if resp.Result.IsError || h.Decided() || !strings.Contains(resp.Result.Content[0].Text, `"status":"busy"`) ||
			!strings.Contains(resp.Result.Content[0].Text, `"status":"unconfirmed"`) {
			t.Fatalf("list_staff = %+v decided=%v", resp, h.Decided())
		}
		assertStructuredContentParity(t, resp)

		for _, call := range []string{
			`{"name":"list_staff","arguments":{"extra":1}}`,
			`{"name":"list_inbox","arguments":{"limit":0}}`,
			`{"name":"list_inbox","arguments":{"limit":51}}`,
			`{"name":"list_inbox","arguments":{"parentId":0}}`,
			`{"name":"list_inbox","arguments":{"status":"bogus"}}`,
			`{"name":"list_inbox","arguments":{"status":" QUEUED "}}`,
			`{"name":"list_inbox","arguments":{"extra":true}}`,
			`{"name":"get_inbox_item","arguments":{"id":0}}`,
			`{"name":"get_inbox_item","arguments":{}}`,
			`{"name":"get_inbox_item","arguments":{"id":1,"extra":true}}`,
		} {
			bad := decodeToolResponse(t, postMCP(t, h, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":%s}`, call)))
			if !bad.Result.IsError {
				t.Fatalf("invalid read call %s succeeded: %+v", call, bad)
			}
		}

		resp = decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_inbox","arguments":{"target":"bob","status":"queued","parentId":7,"limit":10}}}`))
		wantFilter := state.InboxFilter{Target: "bob", Statuses: []state.InboxStatus{state.InboxStatusQueued}, ParentID: 7, Limit: 10}
		if resp.Result.IsError || h.Decided() || !reflect.DeepEqual(gotFilter, wantFilter) {
			t.Fatalf("list_inbox = %+v filter=%+v decided=%v", resp, gotFilter, h.Decided())
		}
		assertStructuredContentParity(t, resp)

		resp = decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"dispatch","arguments":{"tasks":[{"staff":"bob","brief":"Do work"}]}}}`))
		if resp.Result.IsError || !h.Decided() {
			t.Fatalf("dispatch = %+v decided=%v", resp, h.Decided())
		}

		resp = decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"get_inbox_item","arguments":{"id":7}}}`))
		if resp.Result.IsError || !strings.Contains(resp.Result.Content[0].Text, `"children":[`) ||
			!strings.Contains(resp.Result.Content[0].Text, `"payloadJson":"{\"id\":9007199254740993,\"size\":1e400}"`) {
			t.Fatalf("get_inbox_item after commit = %+v", resp)
		}
		assertStructuredContentParity(t, resp)
		if listStaffCalls != 1 || listInboxCalls != 1 || getItemCalls != 1 {
			t.Fatalf("read call counts = (%d, %d, %d), want (1, 1, 1)", listStaffCalls, listInboxCalls, getItemCalls)
		}

		h.Close()
		resp = decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"list_staff","arguments":{}}}`))
		if !resp.Result.IsError || !strings.Contains(resp.Result.Content[0].Text, "ended") {
			t.Fatalf("list_staff after Close = %+v", resp)
		}
	})

	t.Run("concurrent write calls commit at most once", func(t *testing.T) {
		var calls atomic.Int32
		entered := make(chan struct{})
		release := make(chan struct{})
		h := NewHandler(Actions{
			Dismiss: func(_ context.Context, _ DismissRequest) error {
				if calls.Add(1) == 1 {
					close(entered)
					<-release
				}
				return nil
			},
		})

		var wg sync.WaitGroup
		results := make([]rpcToolResponse, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			results[0] = decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"dismiss","arguments":{"reason":"first"}}}`))
		}()
		<-entered
		go func() {
			defer wg.Done()
			results[1] = decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"dismiss","arguments":{"reason":"second"}}}`))
		}()
		close(release)
		wg.Wait()

		if calls.Load() != 1 || results[0].Result.IsError || !results[1].Result.IsError {
			t.Fatalf("concurrent calls = %d, results = %+v", calls.Load(), results)
		}
	})

	t.Run("close drains in-flight decision and rejects later calls", func(t *testing.T) {
		var dismissCalls atomic.Int32
		entered := make(chan struct{})
		release := make(chan struct{})
		h := NewHandler(Actions{
			Staff: []string{"bob"},
			Dispatch: func(_ context.Context, _ DispatchRequest) ([]CreatedItem, error) {
				close(entered)
				<-release
				return []CreatedItem{{ID: 99, Target: "bob"}}, nil
			},
			Dismiss: func(_ context.Context, _ DismissRequest) error {
				dismissCalls.Add(1)
				return nil
			},
		})

		dispatchDone := make(chan rpcToolResponse, 1)
		go func() {
			dispatchDone <- decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"dispatch","arguments":{"tasks":[{"staff":"bob","brief":"Investigate"}]}}}`))
		}()
		<-entered

		closeDone := make(chan struct{})
		go func() {
			h.Close()
			close(closeDone)
		}()

		deadline := time.After(2 * time.Second)
		for {
			resp := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"dismiss","arguments":{"reason":"late"}}}`))
			if len(resp.Result.Content) > 0 && strings.Contains(resp.Result.Content[0].Text, "ended") {
				break
			}
			select {
			case <-deadline:
				t.Fatalf("Close did not reject post-close call: %+v", resp)
			case <-time.After(time.Millisecond):
			}
		}

		select {
		case <-closeDone:
			t.Fatal("Close returned while dispatch callback was still in flight")
		default:
		}

		close(release)
		select {
		case <-closeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Close did not return after in-flight decision finished")
		}

		resp := <-dispatchDone
		if resp.Result.IsError || !h.Decided() || dismissCalls.Load() != 0 {
			t.Fatalf("dispatch=%+v decided=%v dismissCalls=%d", resp, h.Decided(), dismissCalls.Load())
		}
	})

	t.Run("read tool runs concurrently with in-flight write and close drains in-flight read", func(t *testing.T) {
		var listInboxCalls atomic.Int32
		dispatchEntered := make(chan struct{})
		dispatchRelease := make(chan struct{})
		readEntered := make(chan struct{})
		readRelease := make(chan struct{})
		h := NewHandler(Actions{
			Staff: []string{"bob"},
			Dispatch: func(_ context.Context, _ DispatchRequest) ([]CreatedItem, error) {
				close(dispatchEntered)
				<-dispatchRelease
				return []CreatedItem{{ID: 77, Target: "bob"}}, nil
			},
			Dismiss: func(_ context.Context, _ DismissRequest) error {
				t.Error("dismiss should not be called")
				return nil
			},
			ListInbox: func(_ context.Context, _ state.InboxFilter) ([]state.InboxItem, error) {
				listInboxCalls.Add(1)
				return []state.InboxItem{{ID: 1, Target: "chief", Source: "manual", Status: "running", Text: "Active"}}, nil
			},
			ListStaff: func(_ context.Context) ([]StaffMember, error) {
				close(readEntered)
				<-readRelease
				return []StaffMember{{Name: "bob", Harness: "pi"}}, nil
			},
		})

		dispatchDone := make(chan rpcToolResponse, 1)
		go func() {
			dispatchDone <- decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"dispatch","arguments":{"tasks":[{"staff":"bob","brief":"Investigate"}]}}}`))
		}()
		<-dispatchEntered

		// Read-only tool must run and complete while dispatch is in decisionInProgress.
		concurrentRead := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_inbox","arguments":{}}}`))
		if concurrentRead.Result.IsError || h.Decided() || listInboxCalls.Load() != 1 {
			t.Fatalf("list_inbox during decisionInProgress = %+v decided=%v calls=%d", concurrentRead, h.Decided(), listInboxCalls.Load())
		}

		close(dispatchRelease)
		dispatchResp := <-dispatchDone
		if dispatchResp.Result.IsError || !h.Decided() {
			t.Fatalf("dispatch = %+v decided=%v", dispatchResp, h.Decided())
		}

		// Start an in-flight read tool after commit, then verify Close waits for it while rejecting new calls.
		readDone := make(chan rpcToolResponse, 1)
		go func() {
			readDone <- decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_staff","arguments":{}}}`))
		}()
		<-readEntered

		closeDone := make(chan struct{})
		go func() {
			h.Close()
			close(closeDone)
		}()

		deadline := time.After(2 * time.Second)
		for {
			resp := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"dismiss","arguments":{"reason":"probe"}}}`))
			if len(resp.Result.Content) > 0 && strings.Contains(resp.Result.Content[0].Text, "ended") {
				break
			}
			select {
			case <-deadline:
				t.Fatalf("Close did not reject post-close call: %+v", resp)
			case <-time.After(time.Millisecond):
			}
		}

		rejectedRead := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"list_inbox","arguments":{}}}`))
		if !rejectedRead.Result.IsError || len(rejectedRead.Result.Content) == 0 || !strings.Contains(rejectedRead.Result.Content[0].Text, "ended") || listInboxCalls.Load() != 1 {
			t.Fatalf("list_inbox while closing = %+v calls=%d", rejectedRead, listInboxCalls.Load())
		}

		select {
		case <-closeDone:
			t.Fatal("Close returned while read callback was still in flight")
		default:
		}

		close(readRelease)
		select {
		case <-closeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Close did not return after in-flight read finished")
		}

		readResp := <-readDone
		if readResp.Result.IsError || len(readResp.Result.Content) == 0 || !strings.Contains(readResp.Result.Content[0].Text, `"name":"bob"`) {
			t.Fatalf("in-flight list_staff = %+v", readResp)
		}
	})

	t.Run("dispatch schema, multi-dispatch, and no-staff or interactive modes", func(t *testing.T) {
		var calls int
		var got DispatchRequest
		actions := Actions{
			Staff: []string{"lexy", "bob"},
			Dispatch: func(_ context.Context, req DispatchRequest) ([]CreatedItem, error) {
				calls++
				got = req
				return []CreatedItem{
					{ID: 42, Target: "bob"},
					{ID: 43, Target: "lexy"},
				}, nil
			},
		}
		h := NewHandler(actions)

		listW := postMCP(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		if listW.Code != http.StatusOK {
			t.Fatalf("tools/list status = %d: %s", listW.Code, listW.Body.String())
		}
		var listed struct {
			Result struct {
				Tools []struct {
					Name        string `json:"name"`
					InputSchema struct {
						Required   []string `json:"required"`
						Properties map[string]struct {
							MaxItems int `json:"maxItems"`
							Items    struct {
								Required   []string `json:"required"`
								Properties map[string]struct {
									Enum []string `json:"enum"`
								} `json:"properties"`
							} `json:"items"`
						} `json:"properties"`
					} `json:"inputSchema"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal(listW.Body.Bytes(), &listed); err != nil {
			t.Fatal(err)
		}
		dispatchIdx := -1
		for i, tool := range listed.Result.Tools {
			if tool.Name == "dispatch" {
				dispatchIdx = i
				break
			}
		}
		if dispatchIdx < 0 {
			t.Fatalf("tools/list missing dispatch: %+v", listed)
		}
		tasksSchema := listed.Result.Tools[dispatchIdx].InputSchema.Properties["tasks"]
		if tasksSchema.MaxItems != 3 ||
			strings.Join(tasksSchema.Items.Required, ",") != "staff,brief" ||
			strings.Join(tasksSchema.Items.Properties["staff"].Enum, ",") != "bob,lexy" ||
			strings.Join(tasksSchema.Items.Properties["harness"].Enum, ",") != "pi,agy,claude" {
			t.Fatalf("dispatch tasks schema = %+v", tasksSchema)
		}
		humanSchema := listed.Result.Tools[dispatchIdx].InputSchema.Properties["humanMessages"]
		if strings.Join(humanSchema.Items.Properties["kind"].Enum, ",") != "note,question" {
			t.Fatalf("dispatch humanMessages schema = %+v", humanSchema)
		}

		resp := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"dispatch","arguments":{"tasks":[{"staff":"bob","brief":"Fix Foo"},{"staff":"lexy","brief":"Test Foo"}]}}}`))
		if resp.Result.IsError || !h.Decided() || calls != 1 || len(got.Tasks) != 2 || got.Tasks[0].Staff != "bob" || got.Tasks[1].Staff != "lexy" {
			t.Fatalf("valid staff dispatch = %+v decided=%v calls=%d got=%+v", resp, h.Decided(), calls, got)
		}
		if len(resp.Result.Content) != 1 ||
			!strings.Contains(resp.Result.Content[0].Text, `#42 -> staff "bob"`) ||
			!strings.Contains(resp.Result.Content[0].Text, `#43 -> staff "lexy"`) {
			t.Fatalf("unexpected staff dispatch reply: %+v", resp.Result.Content)
		}

		// Triage mode without configured staff omits dispatch from tools/list.
		actions.Staff = nil
		actions.MaxDispatchesPerTurn = 2
		noStaffList := postMCP(t, NewHandler(actions), `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`)
		if noStaffList.Code != http.StatusOK {
			t.Fatalf("no-staff tools/list status = %d: %s", noStaffList.Code, noStaffList.Body.String())
		}
		listed.Result.Tools = nil
		if err := json.Unmarshal(noStaffList.Body.Bytes(), &listed); err != nil {
			t.Fatal(err)
		}
		for _, tool := range listed.Result.Tools {
			if tool.Name == "dispatch" {
				t.Fatalf("triage tools/list without staff unexpectedly advertised dispatch: %+v", listed)
			}
		}

		// Interactive mode always exposes dispatch with staff required and open enum
		// so live-reloaded staff names are accepted.
		actions.Interactive = true
		interactiveHandler := NewHandler(actions)
		interactiveList := postMCP(t, interactiveHandler, `{"jsonrpc":"2.0","id":5,"method":"tools/list"}`)
		if interactiveList.Code != http.StatusOK {
			t.Fatalf("interactive tools/list status = %d: %s", interactiveList.Code, interactiveList.Body.String())
		}
		listed.Result.Tools = nil
		if err := json.Unmarshal(interactiveList.Body.Bytes(), &listed); err != nil {
			t.Fatal(err)
		}
		interactiveIdx := -1
		for i, tool := range listed.Result.Tools {
			if tool.Name == "dispatch" {
				interactiveIdx = i
				break
			}
		}
		if interactiveIdx < 0 {
			t.Fatalf("interactive tools/list missing dispatch: %+v", listed)
		}
		interactiveTasks := listed.Result.Tools[interactiveIdx].InputSchema.Properties["tasks"]
		if strings.Join(interactiveTasks.Items.Required, ",") != "staff,brief" ||
			len(interactiveTasks.Items.Properties["staff"].Enum) != 0 {
			t.Fatalf("interactive dispatch tasks schema = %+v", interactiveTasks)
		}
		if bad := decodeToolResponse(t, postMCP(t, interactiveHandler, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"dispatch","arguments":{"tasks":[{"staff":"  ","brief":"Fix bug"}]}}}`)); !bad.Result.IsError || calls != 1 {
			t.Fatalf("interactive blank staff = %+v calls=%d", bad, calls)
		}
	})

	t.Run("prompts cover parallel staff vs FIFO and roster formatting", func(t *testing.T) {
		sys := SystemPrompt("Prefer small PRs.", harness.Pi, true, 3, 1)
		for _, want := range []string{
			"Direct handling vs. dispatch",
			"`complete`",
			"distinct staff members run in parallel",
			"same staff member serialize FIFO",
			"`list_staff`", "`list_inbox`", "`get_inbox_item`",
			"`1` to `3` tasks", "up to `1` optional operator message",
		} {
			if !strings.Contains(sys, want) {
				t.Fatalf("SystemPrompt missing %q:\n%s", want, sys)
			}
		}

		prompt := UserPrompt(
			Signal{ID: 9, Source: state.InboxSourceManual, Text: "Add Foo tests"},
			[]StaffMember{
				{
					Name:            "bob",
					Description:     "Owns Foo\n  backend",
					Harness:         harness.Pi,
					Model:           "gpt-5",
					Effort:          "high",
					Busy:            true,
					ActiveSessionID: 12,
					ActiveBrief:     "Fix Foo auth bug",
					QueuedCount:     2,
				},
				{
					Name:        "lexy",
					Description: "Owns QA and tests",
					Harness:     harness.Agy,
				},
			},
			[]state.InboxItem{
				{ID: 8, Target: "bob", Status: state.InboxStatusQueued, Text: "Refactor Foo config"},
			},
		)
		for _, want := range []string{
			"Staff roster:",
			`- bob: Owns Foo backend (defaults: harness=pi, model=gpt-5, effort=high) — busy (session 12: "Fix Foo auth bug", 2 queued)`,
			`- lexy: Owns QA and tests (defaults: harness=agy) — idle`,
			"- #8 [bob/queued]: Refactor Foo config",
			"`complete`, `dispatch`, `needs_human_input`, or `dismiss`",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("UserPrompt missing %q:\n%s", want, prompt)
			}
		}

		noStaffSys := SystemPrompt("", harness.Pi, false, 3, 1)
		if !strings.Contains(noStaffSys, "`dispatch` is unavailable") || strings.Contains(noStaffSys, "`worker` target") {
			t.Fatalf("no-staff SystemPrompt unexpected:\n%s", noStaffSys)
		}
		noStaffPrompt := UserPrompt(Signal{ID: 10, Source: state.InboxSourceManual, Text: "Check status"}, nil, nil)
		if strings.Contains(noStaffPrompt, "`dispatch`") {
			t.Fatalf("no-staff UserPrompt unexpectedly mentions dispatch:\n%s", noStaffPrompt)
		}
	})

	t.Run("enriched list_staff JSON and prompt roster formatting with bounds", func(t *testing.T) {
		longBrief := strings.Repeat("a", 300) + "\nsecond line"
		longDetail := strings.Repeat("d", 300)
		ts := time.Date(2026, 12, 7, 14, 20, 0, 0, time.UTC).UnixMilli()
		members := []StaffMember{
			{
				Name:             "bram",
				Description:      "Generalist",
				Harness:          harness.Pi,
				Busy:             true,
				ActiveKind:       StaffActiveResumed,
				ActiveItemID:     58,
				ActiveItemStatus: state.InboxStatusCompleted,
				ActiveSessionID:  77,
				ActiveBrief:      longBrief,
				QueuedCount:      7,
				Queued: []StaffQueuedItem{
					{ID: 61, Brief: "First\n  queued"},
					{ID: 62, Brief: "Second queued"},
					{ID: 63, Brief: "Third queued"},
					{ID: 64, Brief: "Fourth queued"},
					{ID: 65, Brief: "Fifth queued"},
					{ID: 66, Brief: "Sixth queued (dropped)"},
				},
				LastItem: &StaffLastItem{
					ID:        58,
					Status:    state.InboxStatusCompleted,
					SessionID: 77,
					Timestamp: ts,
					Brief:     "Work on #220\nOAuth renewal",
					Detail:    longDetail,
				},
			},
			{
				Name:            "lexy",
				Harness:         harness.Agy,
				Busy:            true,
				ActiveKind:      StaffActiveManual,
				ActiveSessionID: 80,
				ActiveBrief:     "Untitled session",
			},
			{
				Name:             "sam",
				Harness:          harness.Pi,
				Busy:             true,
				Unconfirmed:      true,
				ActiveKind:       StaffActiveUnconfirmed,
				ActiveItemID:     59,
				ActiveItemStatus: state.InboxStatusRunning,
				ActiveSessionID:  81,
				ActiveBrief:      "Finish release check",
			},
		}

		h := NewHandler(Actions{
			Staff: []string{"bram", "lexy", "sam"},
			ListStaff: func(_ context.Context) ([]StaffMember, error) {
				return members, nil
			},
		})
		resp := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_staff","arguments":{}}}`))
		if resp.Result.IsError || len(resp.Result.Content) != 1 {
			t.Fatalf("list_staff = %+v", resp)
		}

		var payload struct {
			Staff []staffView `json:"staff"`
		}
		if err := json.Unmarshal([]byte(resp.Result.Content[0].Text), &payload); err != nil {
			t.Fatalf("decode list_staff payload: %v (%s)", err, resp.Result.Content[0].Text)
		}
		if len(payload.Staff) != 3 {
			t.Fatalf("staff len = %d, want 3", len(payload.Staff))
		}
		bram := payload.Staff[0]
		if bram.Status != StaffStatusBusy || bram.ActiveKind != StaffActiveResumed || bram.ActiveItemID != 58 ||
			bram.ActiveItemStatus != state.InboxStatusCompleted || bram.ActiveSessionID != 77 ||
			len([]rune(bram.ActiveBrief)) != readPreviewRunes || !strings.HasSuffix(bram.ActiveBrief, "…") ||
			bram.QueuedCount != 7 || len(bram.Queued) != MaxStaffQueuedPreview ||
			bram.Queued[0].Brief != "First queued" ||
			bram.LastItem == nil || bram.LastItem.ID != 58 || bram.LastItem.Timestamp != "2026-12-07T14:20:00Z" ||
			bram.LastItem.Brief != "Work on #220 OAuth renewal" || len([]rune(bram.LastItem.Detail)) != readPreviewRunes {
			t.Fatalf("bram view = %+v", bram)
		}
		if payload.Staff[1].ActiveKind != StaffActiveManual ||
			payload.Staff[2].Status != StaffStatusUnconfirmed ||
			payload.Staff[2].ActiveKind != StaffActiveUnconfirmed ||
			payload.Staff[2].ActiveItemID != 59 || payload.Staff[2].ActiveItemStatus != state.InboxStatusRunning {
			t.Fatalf("lexy/sam views = %+v", payload.Staff[1:])
		}

		prompt := UserPrompt(Signal{ID: 10, Source: state.InboxSourceManual, Text: "Route next work"}, members, nil)
		for _, want := range []string{
			`- bram: Generalist (defaults: harness=pi) — busy (resumed session 77, inbox #58 completed: "`,
			`  queued: #61 "First queued"; #62 "Second queued"; #63 "Third queued" (+4 more)`,
			`  last: #58 [completed] (session 77, 2026-12-07T14:20:00Z): "Work on #220 OAuth renewal" — detail: "`,
			`- lexy (defaults: harness=agy) — busy (manual session 80: "Untitled session")`,
			`- sam (defaults: harness=pi) — unconfirmed (session 81, inbox #59 running: "Finish release check")`,
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("UserPrompt missing %q:\n%s", want, prompt)
			}
		}
		if strings.Contains(prompt, "Fourth queued") {
			t.Fatalf("UserPrompt did not cap queued items:\n%s", prompt)
		}
	})
}

// Exercise real pinned Pi calling the Chief MCP server over HTTP and receiving
// the appended Chief system prompt without external credentials or Docker.
func TestPiCallsChiefMCPHandler(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	var dispatched DispatchRequest
	var dispatchCalls atomic.Int32
	var listStaffCalls atomic.Int32
	chiefHandler := NewHandler(Actions{
		Staff: []string{"bob"},
		ListStaff: func(_ context.Context) ([]StaffMember, error) {
			listStaffCalls.Add(1)
			return []StaffMember{{Name: "bob", Harness: harness.Pi}}, nil
		},
		Dispatch: func(_ context.Context, req DispatchRequest) ([]CreatedItem, error) {
			dispatchCalls.Add(1)
			dispatched = req
			return []CreatedItem{{ID: 77, Target: "bob"}}, nil
		},
	})
	mcpServer := httptest.NewServer(chiefHandler)
	defer mcpServer.Close()

	requests := make(chan []byte, 4)
	var turn atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		if turn.Add(1) == 1 {
			arguments, _ := json.Marshal(map[string]string{
				"code": `await tools.mcp__pact_chief__list_staff({}); text(await tools.mcp__pact_chief__dispatch({tasks: [{staff: "bob", harness: "agy", model: "gpt-6.2-sol", effort: "high", brief: "Prepare a draft PR"}], summary: "routed flaky test"}));`,
			})
			chunk := map[string]any{
				"id": "chief-turn-1",
				"choices": []any{map[string]any{
					"index": 0,
					"delta": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"index": 0, "id": "call-dispatch", "type": "function",
							"function": map[string]string{"name": "codemode", "arguments": string(arguments)},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			}
			data, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
			return
		}
		fmt.Fprint(w, "data: {\"id\":\"chief-turn-2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Dispatched.\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"chief-turn-2\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer provider.Close()

	binding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer binding.Close()

	home, workspace := t.TempDir(), t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", home)
	t.Setenv("NO_PROXY", "127.0.0.1")
	models := fmt.Sprintf(`{"providers":{"local-llama":{"baseUrl":%q,"api":"openai-completions","apiKey":"local","compat":{"supportsDeveloperRole":false,"supportsReasoningEffort":false,"supportsUsageInStreaming":false,"maxTokensField":"max_tokens"},"models":[{"id":"gpt-oss-20b","name":"Local model","reasoning":true,"input":["text"],"contextWindow":49152,"maxTokens":8192,"hideThinkingBlock":true,"samplingParams":{"temperature":1,"top_p":1},"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0}}]}}}`, provider.URL+"/v1")
	if err := os.WriteFile(filepath.Join(home, "models.json"), []byte(models), 0o600); err != nil {
		t.Fatal(err)
	}

	systemPrompt := SystemPrompt("Prefer draft PRs for bugs.", "agy", true, 3, 1)
	userPrompt := UserPrompt(Signal{ID: 1, Source: "manual", Text: "Fix flaky test", CreatedAt: time.Now().UnixMilli()}, nil, nil)
	options := harness.Options{
		Model:        "local-llama/gpt-oss-20b",
		Effort:       "low",
		Prompt:       userPrompt,
		SystemPrompt: systemPrompt,
		MCP:          map[string]string{MCPServerName: mcpServer.URL},
	}
	extPath, stopPermissions, err := pi.PrepareExtension(t.TempDir(), options, binding.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stopPermissions)

	cmd := exec.CommandContext(ctx, "pi",
		"--mode", "rpc",
		"--model", options.Model,
		"--thinking", options.Effort,
		"--tools", "+codemode",
		"--extension", extPath,
		"--append-system-prompt", options.SystemPrompt,
	)
	cmd.Dir = workspace
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(nil, 1<<20)
	settled := false
	for scanner.Scan() {
		var event struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &event); err == nil && event.Type == "agent_settled" {
			settled = true
			break
		}
	}
	if !settled {
		t.Fatalf("Pi did not settle: %v\n%s", scanner.Err(), stderr.String())
	}

	if listStaffCalls.Load() != 1 || dispatchCalls.Load() != 1 || !chiefHandler.Decided() {
		t.Fatalf("listStaffCalls = %d, dispatchCalls = %d, decided = %v", listStaffCalls.Load(), dispatchCalls.Load(), chiefHandler.Decided())
	}
	want := DispatchRequest{
		Tasks:   []DispatchTask{{Staff: "bob", Harness: "agy", Model: "gpt-6.2-sol", Effort: "high", Brief: "Prepare a draft PR"}},
		Summary: "routed flaky test",
	}
	if !reflect.DeepEqual(dispatched, want) {
		t.Fatalf("dispatched = %+v, want %+v", dispatched, want)
	}

	firstReq := <-requests
	if !bytes.Contains(firstReq, []byte("Prefer draft PRs for bugs.")) || !bytes.Contains(firstReq, []byte("Fix flaky test")) {
		t.Fatalf("model request missing chief system prompt or signal: %s", firstReq)
	}
	secondReq := <-requests
	if !bytes.Contains(secondReq, []byte(`#77 -> staff \\\"bob\\\"`)) {
		t.Fatalf("second model turn did not receive host dispatch reply: %s", secondReq)
	}
}

func TestHandlerWakeupToolsAndPrompts(t *testing.T) {
	var attempts int
	h := NewHandler(Actions{
		Complete: func(_ context.Context, req CompleteRequest) (int64, error) {
			attempts++
			if len(req.Wakeups.CancelIDs) > 0 {
				return 0, errors.New("wakeup #99 not found")
			}
			return 0, nil
		},
	})

	// Per-turn staging limits: invalid call does not consume slot; 2nd schedule and duplicate cancel are rejected.
	if resp := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"schedule_wakeup","arguments":{"delay":"4m","note":"too soon"}}}`)); !resp.Result.IsError {
		t.Fatalf("expected error for 4m delay: %+v", resp)
	}
	if resp := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"schedule_wakeup","arguments":{"delay":"15m","note":"check PR"}}}`)); resp.Result.IsError {
		t.Fatalf("schedule_wakeup failed: %+v", resp)
	}
	if resp := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"schedule_wakeup","arguments":{"delay":"10m","note":"second"}}}`)); !resp.Result.IsError {
		t.Fatalf("expected per-turn wakeup limit error: %+v", resp)
	}
	if resp := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"cancel_wakeup","arguments":{"id":99}}}`)); resp.Result.IsError {
		t.Fatalf("cancel_wakeup failed: %+v", resp)
	}
	if resp := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"cancel_wakeup","arguments":{"id":99}}}`)); !resp.Result.IsError {
		t.Fatalf("expected duplicate cancel_wakeup error: %+v", resp)
	}

	// Failed commit clears staged wakeup changes so the turn is not wedged and can retry.
	failed := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"complete","arguments":{"summary":"done"}}}`))
	if !failed.Result.IsError || h.Decided() || !strings.Contains(failed.Result.Content[0].Text, "cleared") {
		t.Fatalf("expected failed commit to clear staged wakeups: %+v decided=%v", failed, h.Decided())
	}
	retry := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"complete","arguments":{"summary":"done"}}}`))
	if retry.Result.IsError || !h.Decided() || attempts != 2 {
		t.Fatalf("retry complete after cleared wakeup = %+v decided=%v attempts=%d", retry, h.Decided(), attempts)
	}

	// Post-commit write tools (including schedule_wakeup and cancel_wakeup) are rejected.
	for _, call := range []string{
		`{"name":"schedule_wakeup","arguments":{"delay":"10m","note":"late"}}`,
		`{"name":"cancel_wakeup","arguments":{"id":8}}`,
	} {
		resp := decodeToolResponse(t, postMCP(t, h, fmt.Sprintf(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":%s}`, call)))
		if !resp.Result.IsError || !strings.Contains(resp.Result.Content[0].Text, "already been recorded") {
			t.Fatalf("post-commit %s = %+v, want already-recorded error", call, resp)
		}
	}

	// UserPrompt does not flag a wakeup claimed within the 1m threshold as late.
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	onTime := UserPrompt(Signal{
		ID:        9,
		Source:    state.InboxSourceWakeup,
		Text:      "verify deploy",
		CreatedAt: now.UnixMilli(),
		ClaimedAt: now.Add(time.Minute).UnixMilli(),
		Wakeup:    &state.ChiefWakeup{ID: 7, Kind: state.WakeupKindTime, WakeAt: now.UnixMilli(), Hop: 1},
	}, nil, nil)
	if strings.Contains(onTime, "late wakeup") {
		t.Fatalf("UserPrompt unexpectedly flagged 1m wakeup as late:\n%s", onTime)
	}
}
