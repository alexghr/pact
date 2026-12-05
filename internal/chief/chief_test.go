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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexghr/pact/internal/harness"
	"github.com/alexghr/pact/internal/pi"
)

func postMCP(t *testing.T, handler http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/harness/pact_chief", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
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
		IsError bool `json:"isError"`
	} `json:"result"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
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
		if gw.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET status = %d, want 405", gw.Code)
		}

		del := httptest.NewRequest(http.MethodDelete, "/harness/pact_chief", nil)
		dw := httptest.NewRecorder()
		h.ServeHTTP(dw, del)
		if dw.Code != http.StatusNoContent {
			t.Fatalf("DELETE status = %d, want 204", dw.Code)
		}

		initW := postMCP(t, h, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
		if initW.Code != http.StatusOK || !strings.Contains(initW.Body.String(), `"2025-06-18"`) {
			t.Fatalf("initialize = %d %s", initW.Code, initW.Body.String())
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
		if listW.Code != http.StatusOK ||
			!strings.Contains(listW.Body.String(), `"dispatch"`) ||
			!strings.Contains(listW.Body.String(), `"dismiss"`) ||
			!strings.Contains(listW.Body.String(), `"needs_human_input"`) {
			t.Fatalf("tools/list = %d %s", listW.Code, listW.Body.String())
		}

		dupW := postMCP(t, h, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"dismiss","arguments":{"reason":"a","reason":"b"}}}`)
		if dupW.Code != http.StatusBadRequest {
			t.Fatalf("duplicate JSON member status = %d, want 400", dupW.Code)
		}
	})

	t.Run("dispatch validation retry and single decision", func(t *testing.T) {
		var calls int
		var got DispatchRequest
		h := NewHandler(Actions{
			Dispatch: func(_ context.Context, req DispatchRequest) (int64, error) {
				calls++
				if req.Harness == "codex" {
					return 0, errors.New("unsupported harness \"codex\"")
				}
				got = req
				return 42, nil
			},
			Dismiss: func(_ context.Context, _ string) error {
				t.Error("dismiss should not be called after dispatch")
				return nil
			},
		})

		// Anonymous mode rejects staff (nonempty or empty string) without committing.
		for _, args := range []string{`{"staff":"bob","brief":"Fix CI"}`, `{"staff":"","brief":"Fix CI"}`} {
			resp := decodeToolResponse(t, postMCP(t, h, fmt.Sprintf(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"dispatch","arguments":%s}}`, args)))
			if !resp.Result.IsError || h.Decided() || calls != 0 {
				t.Fatalf("anonymous staff arg %s = %+v decided=%v calls=%d", args, resp, h.Decided(), calls)
			}
		}

		// Empty brief fails without committing.
		resp := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"dispatch","arguments":{"brief":"  "}}}`))
		if !resp.Result.IsError || h.Decided() || calls != 0 {
			t.Fatalf("empty brief = %+v decided=%v calls=%d", resp, h.Decided(), calls)
		}

		// Callback validation error rolls back pending state so the model can retry.
		resp = decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"dispatch","arguments":{"harness":"codex","brief":"Fix CI"}}}`))
		if !resp.Result.IsError || h.Decided() || calls != 1 {
			t.Fatalf("failed dispatch = %+v decided=%v calls=%d", resp, h.Decided(), calls)
		}

		// Valid retry succeeds and commits.
		resp = decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"dispatch","arguments":{"harness":"agy","model":"gpt-6.2-sol","effort":"medium","brief":"Draft PR for issue 10"}}}`))
		if resp.Result.IsError || !h.Decided() || calls != 2 || got != (DispatchRequest{
			Harness: "agy", Model: "gpt-6.2-sol", Effort: "medium", Brief: "Draft PR for issue 10",
		}) {
			t.Fatalf("valid dispatch = %+v decided=%v calls=%d got=%+v", resp, h.Decided(), calls, got)
		}
		if len(resp.Result.Content) != 1 || !strings.Contains(resp.Result.Content[0].Text, "item #42") {
			t.Fatalf("unexpected dispatch reply: %+v", resp.Result.Content)
		}

		// Second decision is rejected without invoking callbacks.
		resp = decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"dismiss","arguments":{"reason":"changed mind"}}}`))
		if !resp.Result.IsError || calls != 2 {
			t.Fatalf("second decision = %+v calls=%d", resp, calls)
		}
	})

	t.Run("dismiss and needs_human_input", func(t *testing.T) {
		var dismissed string
		h1 := NewHandler(Actions{
			Dismiss: func(_ context.Context, reason string) error {
				dismissed = reason
				return nil
			},
		})
		resp := decodeToolResponse(t, postMCP(t, h1, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"dismiss","arguments":{"reason":"duplicate alert"}}}`))
		if resp.Result.IsError || !h1.Decided() || dismissed != "duplicate alert" {
			t.Fatalf("dismiss = %+v decided=%v reason=%q", resp, h1.Decided(), dismissed)
		}

		var needed string
		h2 := NewHandler(Actions{
			NeedsHumanInput: func(_ context.Context, reason string) (int64, error) {
				needed = reason
				return 99, nil
			},
		})
		resp = decodeToolResponse(t, postMCP(t, h2, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"needs_human_input","arguments":{"reason":"which target branch?"}}}`))
		if resp.Result.IsError || !h2.Decided() || needed != "which target branch?" ||
			len(resp.Result.Content) != 1 || !strings.Contains(resp.Result.Content[0].Text, "item #99") {
			t.Fatalf("needs_human_input = %+v decided=%v reason=%q", resp, h2.Decided(), needed)
		}
	})

	t.Run("concurrent calls commit at most once", func(t *testing.T) {
		var calls atomic.Int32
		entered := make(chan struct{})
		release := make(chan struct{})
		h := NewHandler(Actions{
			Dismiss: func(_ context.Context, _ string) error {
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
			Dispatch: func(_ context.Context, _ DispatchRequest) (int64, error) {
				close(entered)
				<-release
				return 99, nil
			},
			Dismiss: func(_ context.Context, _ string) error {
				dismissCalls.Add(1)
				return nil
			},
		})

		dispatchDone := make(chan rpcToolResponse, 1)
		go func() {
			dispatchDone <- decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"dispatch","arguments":{"brief":"Investigate"}}}`))
		}()
		<-entered

		closeDone := make(chan struct{})
		go func() {
			h.Close()
			close(closeDone)
		}()

		// Wait until Close marks the handler closed before verifying it still waits on dispatch.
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

	t.Run("staff mode schema validation and dispatch", func(t *testing.T) {
		var calls int
		var got DispatchRequest
		h := NewHandler(Actions{
			Staff: []string{"lexy", "bob"},
			Dispatch: func(_ context.Context, req DispatchRequest) (int64, error) {
				calls++
				got = req
				return 42, nil
			},
		})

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
							Enum []string `json:"enum"`
						} `json:"properties"`
					} `json:"inputSchema"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal(listW.Body.Bytes(), &listed); err != nil {
			t.Fatal(err)
		}
		if len(listed.Result.Tools) == 0 || listed.Result.Tools[0].Name != "dispatch" {
			t.Fatalf("unexpected tools/list: %+v", listed)
		}
		schema := listed.Result.Tools[0].InputSchema
		if strings.Join(schema.Required, ",") != "staff,brief" || strings.Join(schema.Properties["staff"].Enum, ",") != "bob,lexy" {
			t.Fatalf("dispatch schema = %+v", schema)
		}

		// Missing or unknown staff fails without committing so the model can retry.
		for _, args := range []string{`{"brief":"Fix bug"}`, `{"staff":"  ","brief":"Fix bug"}`, `{"staff":"charlie","brief":"Fix bug"}`} {
			resp := decodeToolResponse(t, postMCP(t, h, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"dispatch","arguments":%s}}`, args)))
			if !resp.Result.IsError || h.Decided() || calls != 0 {
				t.Fatalf("invalid staff %s = %+v decided=%v calls=%d", args, resp, h.Decided(), calls)
			}
		}

		// Valid staff dispatch commits and reports queued inbox item + staff name.
		resp := decodeToolResponse(t, postMCP(t, h, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"dispatch","arguments":{"staff":"bob","brief":"Fix Foo"}}}`))
		if resp.Result.IsError || !h.Decided() || calls != 1 || got.Staff != "bob" || got.Brief != "Fix Foo" {
			t.Fatalf("valid staff dispatch = %+v decided=%v calls=%d got=%+v", resp, h.Decided(), calls, got)
		}
		if len(resp.Result.Content) != 1 || !strings.Contains(resp.Result.Content[0].Text, `Queued inbox item #42 for staff "bob".`) {
			t.Fatalf("unexpected staff dispatch reply: %+v", resp.Result.Content)
		}
	})

	t.Run("staff roster prompt formatting", func(t *testing.T) {
		prompt := UserPrompt(
			Signal{ID: 9, Source: "manual", Text: "Add Foo tests"},
			[]StaffMember{
				{
					Name:            "bob",
					Description:     "Owns Foo\n  backend",
					Harness:         "pi",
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
					Harness:     "agy",
				},
			},
			[]RecentItem{
				{ID: 8, Target: "bob", Status: "queued", Text: "Refactor Foo config"},
			},
		)
		for _, want := range []string{
			"Staff roster:",
			`- bob: Owns Foo backend (defaults: harness=pi, model=gpt-5, effort=high) — busy (session 12: "Fix Foo auth bug", 2 queued)`,
			`- lexy: Owns QA and tests (defaults: harness=agy) — idle`,
			"- #8 [bob/queued]: Refactor Foo config",
		} {
			if !strings.Contains(prompt, want) {
				t.Fatalf("UserPrompt missing %q:\n%s", want, prompt)
			}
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
	chiefHandler := NewHandler(Actions{
		Dispatch: func(_ context.Context, req DispatchRequest) (int64, error) {
			dispatchCalls.Add(1)
			dispatched = req
			return 77, nil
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
				"code": `text(await tools.mcp__pact_chief__dispatch({harness: "agy", model: "gpt-6.2-sol", effort: "high", brief: "Prepare a draft PR"}));`,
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

	systemPrompt := SystemPrompt("Prefer draft PRs for bugs.", "agy", false)
	userPrompt := UserPrompt(Signal{ID: 1, Source: "manual", Text: "Fix flaky test", CreatedAt: time.Now().UnixMilli()}, nil, nil)
	options := harness.Options{
		Model:        "local-llama/gpt-oss-20b",
		Effort:       "low",
		Prompt:       userPrompt,
		SystemPrompt: systemPrompt,
		MCP:          map[string]string{MCPServerName: mcpServer.URL},
	}
	extPath, err := pi.WriteExtension(t.TempDir(), options, binding.URL, "")
	if err != nil {
		t.Fatal(err)
	}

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

	if dispatchCalls.Load() != 1 || !chiefHandler.Decided() {
		t.Fatalf("dispatchCalls = %d, decided = %v", dispatchCalls.Load(), chiefHandler.Decided())
	}
	want := DispatchRequest{Harness: "agy", Model: "gpt-6.2-sol", Effort: "high", Brief: "Prepare a draft PR"}
	if dispatched != want {
		t.Fatalf("dispatched = %+v, want %+v", dispatched, want)
	}

	firstReq := <-requests
	if !bytes.Contains(firstReq, []byte("Prefer draft PRs for bugs.")) || !bytes.Contains(firstReq, []byte("Fix flaky test")) {
		t.Fatalf("model request missing chief system prompt or signal: %s", firstReq)
	}
	secondReq := <-requests
	if !bytes.Contains(secondReq, []byte("Queued worker inbox item #77")) {
		t.Fatalf("second model turn did not receive host dispatch reply: %s", secondReq)
	}
}
