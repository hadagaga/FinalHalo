package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/openai/openai-go"
)

func testPool(t *testing.T, tokens int64) (*budget.Pool, *budget.Exec) {
	t.Helper()
	p, err := budget.NewPool(budget.Limits{Tokens: tokens, Duration: time.Minute, MaxLeaseSeconds: 60, MaxExecs: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p, p.Parent()
}

func sse(w http.ResponseWriter, lines ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, l := range lines {
		fmt.Fprintf(w, "data: %s\n\n", l)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func TestStreamCompletionSignal(t *testing.T) {
	const text = `{"choices":[{"delta":{"content":"partial"}}],"usage":{"prompt_tokens":7}}`
	const call = `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"id","type":"function","function":{"name":"write_file","arguments":"{}"}}]}}]}`
	for _, tc := range []struct {
		name, delta, tail string
		incomplete        bool
	}{
		{"text EOF", text, "", true},
		{"tool EOF", call, "", true},
		{"usage only", call, `{"choices":[],"usage":{"prompt_tokens":7}}`, true},
		{"done", text, "[DONE]", false},
		{"stop", text, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`, false},
		{"tools", call, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: %s\r\n\r\n", tc.delta)
				if tc.tail != "" {
					fmt.Fprintf(w, "data: %s\r\n\r\n", tc.tail)
				}
			}))
			defer srv.Close()
			pool, ex := testPool(t, 1000)
			defer pool.Close()
			c := NewClient(Config{BaseURL: srv.URL, APIKey: "dummy", Model: "mock"})
			m, _, err := c.ChatStream(budget.WithExec(t.Context(), ex), []Message{{Role: RoleUser, Content: "test"}}, nil, nil)
			if tc.incomplete {
				if !errors.Is(err, io.ErrUnexpectedEOF) || m.Content != "" || len(m.ToolCalls) > 0 {
					t.Fatal(m, err)
				}
			} else if err != nil || (tc.delta == text && m.Content != "partial") || (tc.delta == call && len(m.ToolCalls) != 1) {
				t.Fatal(m, err)
			}
			if s := pool.Snapshot(); s.ReqUsed != 1 || s.ReqInflight != 0 || ((tc.delta == text || tc.name == "usage only") && s.Usage.PromptTokens != 7) {
				t.Fatal(s)
			}
		})
	}
}

// U23/U25：流式 usage 取最终累计值（不重复累加），cached 计入；请求恰好计 1 次。
func TestStreamUsageFinalNotAccumulated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w,
			`{"choices":[{"delta":{"content":"a"}}],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}`,
			`{"choices":[{"delta":{"content":"b"}}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`,
			`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13,"prompt_tokens_details":{"cached_tokens":4}}}`)
	}))
	defer srv.Close()
	pool, ex := testPool(t, 1000)
	c := NewClient(Config{BaseURL: srv.URL, APIKey: "k", Model: "m"})
	ctx := budget.WithExec(context.Background(), ex)
	msg, pt, err := c.ChatStream(ctx, []Message{{Role: RoleUser, Content: "hi"}}, nil, nil)
	if err != nil || msg.Content != "ab" || pt != 10 {
		t.Fatalf("%v %q %d", err, msg.Content, pt)
	}
	s := pool.Snapshot()
	if s.ReqUsed != 1 || s.Usage.PromptTokens != 10 || s.Usage.CompletionTokens != 3 || s.Usage.CachedTokens != 4 || s.UnknownReqs != 0 {
		t.Fatalf("%+v", s)
	}
	if err := pool.Invariant(); err != nil {
		t.Fatal(err)
	}
}

// U25：缺失 usage 记为未知（不是 0）。
func TestMissingUsageIsUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w, `{"choices":[{"delta":{"content":"x"}}]}`)
	}))
	defer srv.Close()
	pool, ex := testPool(t, 1000)
	c := NewClient(Config{BaseURL: srv.URL, APIKey: "k", Model: "m"})
	if _, _, err := c.ChatStream(budget.WithExec(context.Background(), ex), []Message{{Role: RoleUser, Content: "hi"}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	s := pool.Snapshot()
	if s.ReqUsed != 1 || s.UnknownReqs != 1 || s.Usage.PromptTokens != 0 {
		t.Fatalf("%+v", s)
	}
}

func TestPartialAndExplicitZeroUsageStayDistinct(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":0}}`)
			return
		}
		sse(w, `{"choices":[{"delta":{"content":"ok"}}],"usage":{"prompt_tokens":7,"prompt_cache_hit_tokens":0}}`,
			`{"choices":[],"usage":{"completion_tokens":2}}`)
	}))
	defer srv.Close()
	pool, ex := testPool(t, 1000)
	ctx := budget.WithExec(context.Background(), ex)
	msgs := []Message{{Role: RoleUser, Content: "check fixture"}}
	client := NewClient(Config{BaseURL: srv.URL, APIKey: "k", Model: "m"})
	// A direct sync response with partial usage retains its known prompt count.
	if _, _, err := client.ChatMax(ctx, msgs, nil, 0); err != nil {
		t.Fatal(err)
	}
	if snap := pool.Snapshot(); snap.UnknownReqs != 1 || snap.Usage.PromptTokens != 10 {
		t.Fatalf("partial sync usage: %+v", snap)
	}
	if _, _, err := client.ChatStream(ctx, msgs, nil, nil); err != nil {
		t.Fatal(err)
	}
	snap := pool.Snapshot()
	if snap.UnknownReqs != 1 || snap.Usage.PromptTokens != 17 || snap.Usage.CompletionTokens != 2 || snap.Usage.CachedTokens != 0 {
		t.Fatalf("streamed explicit-zero usage: %+v", snap)
	}
}

// U24：本地预算拒绝不发出 HTTP 请求；失败的 5xx 只发一次（SDK 自动重试已关闭）并计 1 次。
func TestAdmissionDenyAndNoSDKRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(500)
	}))
	defer srv.Close()
	pool, ex := testPool(t, 100)
	c := NewClient(Config{BaseURL: srv.URL, APIKey: "k", Model: "m"})
	ctx := budget.WithExec(context.Background(), ex)
	if _, _, err := c.ChatMax(ctx, []Message{{Role: RoleUser, Content: "x"}}, nil, 0); err == nil {
		t.Fatal("expected http error")
	}
	if hits.Load() != 1 {
		t.Fatalf("SDK retried: %d hits", hits.Load())
	}
	// 扣光 Token 后本地拒绝，不发 HTTP 请求
	tk, _ := ex.AdmitRequest(context.Background())
	tk.Settle(budget.Usage{Known: true, PromptTokens: 100})
	if _, _, err := c.ChatStream(ctx, []Message{{Role: RoleUser, Content: "x"}}, nil, nil); !errors.Is(err, budget.ErrDenied) {
		t.Fatalf("want denied, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatal("denied request reached the server")
	}
	if s := pool.Snapshot(); s.ReqUsed != 2 {
		t.Fatalf("%+v", s)
	}
}

// U26：流式取消仍结算（不退还已发生请求）。
func TestStreamCancelStillSettles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"a"}}],"usage":{"prompt_tokens":7}}`)
		fmt.Fprintln(w)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	pool, ex := testPool(t, 2)
	c := NewClient(Config{BaseURL: srv.URL, APIKey: "k", Model: "m"})
	ctx, cancel := context.WithTimeout(budget.WithExec(context.Background(), ex), 2*time.Second)
	defer cancel()
	if _, _, err := c.ChatStream(ctx, []Message{{Role: RoleUser, Content: "x"}}, nil, func(string) { cancel() }); err == nil {
		t.Fatal("expected cancel error")
	}
	s := pool.Snapshot()
	if s.ReqUsed != 1 || s.ReqInflight != 0 || s.UnknownReqs != 1 || s.Usage.PromptTokens != 7 {
		t.Fatalf("%+v", s)
	}
}

// 无预算作用域：行为不变（不计量、不拒绝）。
func TestNoScopeUnchanged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w, `{"choices":[{"delta":{"content":"ok"}}]}`, `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":1}}`)
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, APIKey: "k", Model: "m"})
	m, pt, err := c.ChatStream(context.Background(), []Message{{Role: RoleUser, Content: "x"}}, nil, nil)
	if err != nil || m.Content != "ok" || pt != 7 {
		t.Fatalf("%v %v %d", err, m, pt)
	}
}

func TestBudgetDoesNotChangeRequestPrefix(t *testing.T) {
	type request struct {
		Messages []json.RawMessage
		Tools    json.RawMessage
	}
	requests := make(chan request, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			request
			Stream bool
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, "bad", 400)
			return
		}
		requests <- body.request
		if body.Stream {
			sse(w, `{"choices":[{"delta":{"content":"ok"}}],"usage":{"prompt_tokens":100,"completion_tokens":1}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"summary"}}]}`)
	}))
	defer srv.Close()
	pool, ex := testPool(t, 10000)
	defer pool.Close()
	ctx := budget.WithExec(t.Context(), ex)
	c := NewClient(Config{BaseURL: srv.URL, Model: "mock", APIKey: "dummy"})
	msgs := []Message{{Role: RoleSystem, Content: "fixed"}, {Role: RoleUser, Content: "task"}}
	defs := []Tool{{Type: "function", Function: ToolFunction{Name: "f", Parameters: map[string]any{"type": "object"}}}}
	for i := 0; i < 2; i++ {
		if _, _, err := c.ChatStream(ctx, msgs, defs, nil); err != nil {
			t.Fatal(err)
		}
		msgs = append(msgs, Message{Role: RoleAssistant, Content: "ok"}, Message{Role: RoleUser, Content: "continue"})
	}
	if _, _, err := c.ChatMax(ctx, msgs[:2], nil, 600); err != nil {
		t.Fatal(err)
	}
	first, next, syncReq := <-requests, <-requests, <-requests
	if len(first.Messages) != 2 || len(next.Messages) != 4 || len(syncReq.Messages) != 2 || len(first.Tools) == 0 || string(first.Tools) != string(next.Tools) || pool.Snapshot().TokenUsed < 202 {
		t.Fatal("prefix or usage")
	}
	for i, m := range first.Messages {
		if string(m) != string(next.Messages[i]) || string(m) != string(syncReq.Messages[i]) || strings.Contains(string(m), "预算快照") {
			t.Fatal(string(m))
		}
	}
}

func TestReasoningContentCaptureAndReplay(t *testing.T) {
	var calls atomic.Int32
	var lastBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		lastBody.Store(string(body))
		if calls.Add(1) == 1 {
			sse(w,
				`{"choices":[{"delta":{"reasoning_content":"think-","content":""}}]}`,
				`{"choices":[{"delta":{"reasoning_content":"more","content":"","tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]}}]}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok","reasoning_content":"sync-think"}}]}`)
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, APIKey: "k", Model: "m"})
	tools := []Tool{{Type: "function", Function: ToolFunction{Name: "f", Parameters: map[string]any{"type": "object"}}}}

	msg, _, err := c.ChatStream(context.Background(), []Message{{Role: RoleUser, Content: "hi"}}, tools, nil)
	if err != nil || msg.ReasoningContent != "think-more" || len(msg.ToolCalls) != 1 {
		t.Fatalf("stream reasoning: %q %+v err=%v", msg.ReasoningContent, msg.ToolCalls, err)
	}
	out, _, err := c.ChatMax(context.Background(), []Message{{Role: RoleUser, Content: "hi"}}, nil, 0)
	if err != nil || out.ReasoningContent != "sync-think" {
		t.Fatalf("sync reasoning: %q err=%v", out.ReasoningContent, err)
	}
	c.cfg.BaseURL = "https://api.deepseek.com/v1"
	if _, _, err := c.ChatMax(context.Background(), []Message{
		{Role: RoleUser, Content: "hi"},
		msg,
		{Role: RoleTool, ToolCallID: "c1", Name: "f", Content: "res"},
		out,
	}, tools, 0); err != nil {
		t.Fatal(err)
	}
	var req struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal([]byte(lastBody.Load().(string)), &req); err != nil {
		t.Fatal(err)
	}
	if got, ok := req.Messages[1]["reasoning_content"].(string); !ok || got != "think-more" {
		t.Fatalf("replayed reasoning = %#v", req.Messages[1]["reasoning_content"])
	}
	if got, ok := req.Messages[3]["reasoning_content"]; !ok || got != "sync-think" {
		t.Fatalf("ordinary assistant message must replay its reasoning, got %#v", req.Messages[3]["reasoning_content"])
	}
}

func TestLegacyHistoryPreservesThinking(t *testing.T) {
	history := []Message{
		{Role: RoleUser, Content: "hello"},
		{Role: RoleAssistant, Content: "legacy reply"},
		{Role: RoleAssistant, ReasoningContent: "saved reasoning", ToolCalls: []ToolCall{
			{ID: "c1", Type: "function", Function: Function{Name: "f", Arguments: "{}"}},
		}},
		{Role: RoleTool, ToolCallID: "c1", Content: "result"},
	}
	tools := []Tool{{Type: "function", Function: ToolFunction{Name: "f"}}}
	for _, tc := range []struct {
		name, endpoint string
		tools          []Tool
		replay         bool
	}{
		{"legacy DeepSeek session", "https://api.deepseek.com/v1", tools, true},
		{"DeepSeek without tools", "https://api.deepseek.com", nil, false},
		{"another provider", "https://api.openai.com/v1", tools, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient(Config{BaseURL: tc.endpoint, APIKey: "test", Model: "test"})
			body, err := json.Marshal(client.newParamsWithLevel(history, tc.tools, 0, client.Thinking()))
			if err != nil {
				t.Fatal(err)
			}
			var request struct {
				Thinking map[string]string `json:"thinking"`
				Messages []map[string]any  `json:"messages"`
				Tools    []json.RawMessage `json:"tools"`
			}
			if err := json.Unmarshal(body, &request); err != nil {
				t.Fatal(err)
			}
			if request.Thinking != nil {
				t.Fatal("unexpected override")
			}
			for _, i := range []int{1, 2} {
				value, ok := request.Messages[i]["reasoning_content"]
				if ok != tc.replay || ok && value != history[i].ReasoningContent {
					t.Fatal("reasoning mismatch", i)
				}
			}
			if len(request.Tools) != len(tc.tools) || request.Messages[1]["content"] != "legacy reply" ||
				request.Messages[3]["tool_call_id"] != "c1" {
				t.Fatalf("conversation or tools changed: %s", body)
			}
		})
	}
}

func TestIncompleteOutput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"stream":true`) {
			sse(w, `{"choices":[{"delta":{"content":"partial"},"finish_reason":"length"}]}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"partial"},"finish_reason":"length"}]}`)
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, APIKey: "test", Model: "mock"})
	for _, stream := range []bool{false, true} {
		var err error
		if stream {
			_, _, err = c.ChatStream(t.Context(), nil, nil, nil)
		} else {
			_, _, err = c.ChatMax(t.Context(), nil, nil, 600)
		}
		if err == nil || !strings.Contains(err.Error(), "length") {
			t.Fatal(stream, err)
		}
	}
	call := ToolCall{ID: "i", Function: Function{Name: "f"}}
	if _, _, err := checkedReply(Message{ToolCalls: []ToolCall{call, call}}, "tool_calls", 0); err == nil {
		t.Fatal("duplicate ids")
	}
}

func TestHostNamesAndExplicitThinking(t *testing.T) {
	c := NewClient(Config{BaseURL: "https://api.deepseek.com", APIKey: "test"})
	msgs := []Message{{Role: RoleUser, Name: SummaryName, Content: "note"}, {Role: RoleAssistant, Content: "ok"}}
	for _, level := range []string{"on", "off"} {
		c.SetThinking(level)
		b, err := json.Marshal(c.newParamsWithLevel(msgs, []Tool{{Type: "function", Function: ToolFunction{Name: "f"}}}, 0, c.Thinking()))
		if err != nil || !strings.Contains(string(b), `"name":"compact-summary"`) || strings.Contains(string(b), `"reasoning_content":""`) != (level == "on") || strings.Contains(string(b), `"disabled"`) != (level == "off") {
			t.Fatal(string(b), err)
		}
	}
}

func TestMessageStats(t *testing.T) {
	n, count, size := messageStats([]Message{{Role: RoleUser, Content: "hi", Images: []ImagePart{{DataURL: "abc"}, {DataURL: "defg"}}}})
	if n != 13 || count != 2 || size != 7 {
		t.Fatal(n, count, size)
	}
}

func TestReasoningAudit(t *testing.T) {
	var got any = "NA"
	for _, tc := range []struct {
		raw  string
		want any
	}{
		{`{}`, "NA"}, {`{"completion_tokens_details":{"reasoning_tokens":0}}`, int64(0)},
		{`{"completion_tokens_details":{"reasoning_tokens":42}}`, int64(42)}, {`{"completion_tokens":99}`, int64(42)},
	} {
		var u openai.CompletionUsage
		if err := json.Unmarshal([]byte(tc.raw), &u); err != nil {
			t.Fatal(err)
		}
		updateReasoning(&got, u)
		if got != tc.want {
			t.Fatalf("got %v want %v", got, tc.want)
		}
	}
}

func TestThinkingOptionsMatchRequest(t *testing.T) {
	for _, tc := range []struct{ host, model, options string }{
		{"API.DeepSeek.com:443", "test", "auto,off,on"},
		{"proxy.example", "deepseek-flash", "auto,off,low,medium,high"},
		{"api.deepseek.com.example", "test", "auto,off,low,medium,high"},
		{"proxy.example", "gpt-5", "auto,low,medium,high"},
	} {
		c := NewClient(Config{BaseURL: "https://" + tc.host + "/v1", Model: tc.model, APIKey: "test"})
		if got := strings.Join(c.ThinkingOptions(), ","); got != tc.options {
			t.Fatal(tc.host, got)
		}
		if tc.options == "auto,off,on" {
			continue
		}
		for _, level := range c.ThinkingOptions() {
			c.SetThinking(level)
			body, err := json.Marshal(c.newParamsWithLevel([]Message{{Role: RoleAssistant, Content: "ok", ReasoningContent: "private"}}, []Tool{{Type: "function", Function: ToolFunction{Name: "f"}}}, 0, c.Thinking()))
			if err != nil {
				t.Fatal(err)
			}
			var req map[string]any
			if err = json.Unmarshal(body, &req); err != nil {
				t.Fatal(err)
			}
			var want any = level
			if level == "auto" {
				want = nil
			} else if level == "off" {
				want = "none"
			}
			if req["reasoning_effort"] != want || req["thinking"] != nil || strings.Contains(string(body), "reasoning_content") {
				t.Fatal(tc.host, level, string(body))
			}
		}
	}
}

type thinkingAudit struct{ start, end string }

func (a *thinkingAudit) RequestStarted(ctx context.Context, info RequestInfo) context.Context {
	a.start = info.Thinking
	return ctx
}
func (a *thinkingAudit) RequestFinished(_ context.Context, info RequestInfo, _ RequestResult) {
	a.end = info.Thinking
}

func TestRequestThinkingOverride(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream bool
			Effort string `json:"reasoning_effort"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Effort != "none" {
			t.Errorf("request %+v: %v", body, err)
		}
		if body.Stream {
			sse(w, `{"choices":[{"delta":{"content":"ok"}}]}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, APIKey: "k", Model: "m"})
	initial := c.Thinking()
	for _, stream := range []bool{false, true} {
		a := new(thinkingAudit)
		ctx := WithRequestHook(WithThinking(t.Context(), "off"), a)
		var err error
		if stream {
			_, _, err = c.ChatStream(ctx, nil, nil, nil)
		} else {
			_, _, err = c.ChatMax(ctx, nil, nil, 32)
		}
		if err != nil || a.start != "off" || a.end != "off" || c.Thinking() != initial {
			t.Errorf("stream=%v audit=%+v default=%s err=%v", stream, a, c.Thinking(), err)
		}
	}
}
