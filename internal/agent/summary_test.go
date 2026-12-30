package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openai/openai-go"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/logging"
	"github.com/hadagaga/FinalHalo/internal/prompt"
)

func TestSummaryLifecycle(t *testing.T) {
	for _, reactive := range []bool{false, true} {
		t.Run(fmt.Sprint(reactive), func(t *testing.T) {
			logs := captureSummaryLogs(t)
			s := newScriptable(t, contentChunks("done"), contentChunks("again"), contentChunks("resume"))
			s.summaryReply = "new-note #4"
			a, db := newTestAgent(t, s)
			a.comp = compaction.New(compaction.Config{ContextWindow: 60000, MaxOutputTokens: 1000, KeepRecent: 1})
			sess, _ := db.NewSession("")
			size := 140000
			if reactive {
				size = 4000
				s.errAt[1] = struct {
					code int
					msg  string
				}{400, "maximum context length exceeded"}
			}
			seed := []llm.Message{
				{Role: "assistant", Content: "ancient"},
				{Role: "user", Name: llm.BoundaryName, Content: "[Archived before #4 | history]"},
				{Role: "user", Name: llm.SummaryName, Content: summaryHeader + "previous-note"},
				{Role: "assistant", Content: "fresh", ToolCalls: []llm.ToolCall{{Type: "function", ID: "c", Function: llm.Function{Name: "bash", Arguments: "{}"}}}},
				{Role: "tool", Name: "bash", ToolCallID: "c", Content: strings.Repeat("x", size)},
				{Role: "assistant", Content: "completed"},
			}
			if err := db.SaveMessages(sess.ID, seed); err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{"exclusive-tail", "next"} {
				if _, err := a.Run(t.Context(), sess.ID, q, "", Callbacks{}); err != nil {
					t.Fatal(err)
				}
			}
			if matchingEvents(t, logs, "compact.projection", map[string]any{"tail_start_id": float64(7), "summary_present": true}) == 0 {
				t.Fatal("missing SDK summary projection")
			}
			if len(s.summaryReqs) != 1 {
				t.Fatal(len(s.summaryReqs))
			}
			var r struct {
				Messages []reqMsg `json:"messages"`
				Max      int      `json:"max_completion_tokens"`
				Tools    []any    `json:"tools"`
			}
			if err := json.Unmarshal(s.summaryReqs[0], &r); err != nil || r.Max != summaryOutput {
				t.Fatal(string(s.summaryReqs[0]))
			}
			if reactive {
				if len(r.Messages) != 2 || len(r.Tools) != 0 {
					t.Fatal("reactive cold summary shape mismatch:", string(s.summaryReqs[0]))
				}
				in := r.Messages[1].Content
				if strings.Count(in, "previous-note") != 1 || strings.Contains(in, "ancient") || strings.Contains(in, "exclusive-tail") || !strings.Contains(in, "#4 [assistant] fresh") {
					t.Fatal(in)
				}
			} else {
				// 正常 Auto 应优先走 Pre-Auto 热缓存自交接（保留原前缀与工具定义）或窗口不足时降级冷摘要。
				if len(r.Messages) < 2 {
					t.Fatal("missing summary messages:", string(s.summaryReqs[0]))
				}
			}
			for _, req := range s.reqs[len(s.reqs)-2:] {
				n := 0
				for i, m := range req {
					if strings.Contains(m.Content, "[Auto Compact]") {
						t.Fatal("cold request metadata leaked into work request")
					}
					if strings.Contains(m.Content, "new-note") {
						n++
						if i == 0 || !strings.Contains(req[i-1].Content, "Archived before #7") {
							t.Fatal(req)
						}
					}
				}
				if n != 1 {
					t.Fatal(n)
				}
			}
		})
	}
}

func TestArchiveDynamicPrefix(t *testing.T) {
	a, db := newTestAgent(t, newScriptable(t, contentChunks("done")))
	sess, err := db.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMessages(sess.ID, []llm.Message{{Role: "user", Content: "one"}, {Role: "assistant", Content: "two"}}); err != nil {
		t.Fatal(err)
	}
	for _, system := range []string{prompt.Archive, "custom archive"} {
		if system != prompt.Archive {
			a.prompts = prompt.Overrides{"archive": system}
		}
		for _, end := range []int64{2, 3} {
			req := a.summaryRequest(t.Context(), sess.ID, 0, end, summaryHeader+"prior", summaryMaxBytes, newSummaryAudit())
			want := fmt.Sprintf("上一版摘要：\nprior\n[Auto Compact] 新增归档：裁剪前 %d 条，#%d 起保留在工作区。\n#1 ", end-1, end)
			if len(req) != 2 || req[0].Role != llm.RoleSystem || req[0].Content != system ||
				req[1].Role != llm.RoleUser || !strings.HasPrefix(req[1].Content, want) {
				t.Fatalf("unexpected archive prefix: %+v", req)
			}
		}
	}
}

func TestSummaryFailureAndLimits(t *testing.T) {
	s := newScriptable(t, contentChunks("done"))
	a, db := newTestAgent(t, s)
	sess, _ := db.NewSession("")
	var msgs []llm.Message
	for i := 0; i < 320; i++ {
		msgs = append(msgs, llm.Message{Role: "assistant", Content: strings.Repeat("文", 300)})
	}
	if err := db.SaveMessages(sess.ID, msgs); err != nil {
		t.Fatal(err)
	}
	audit := newSummaryAudit()
	// 超长归档不再静默跳过，而是按预算头尾截取预览并生成合法冷摘要请求。
	req := a.summaryRequest(t.Context(), sess.ID, 0, 321, "", summaryMaxBytes, audit)
	if req == nil || len(req[1].Content) > summaryMaxBytes || !strings.Contains(req[1].Content, "按预算省略中间") || !strings.Contains(req[1].Content, "–#") {
		t.Fatalf("expected budgeted head+tail preview with #ID range, got req=%v len=%d audit=%+v", req != nil, len(req[1].Content), audit)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	pr := a.comp.Reactive(t.Context(), msgs[:12], 0)
	if !pr.Fired {
		t.Fatal("missing boundary")
	}
	if err := a.saveCompaction(ctx, sess.ID, msgs[:12], &pr, 0, "reactive", Callbacks{}); err == nil {
		t.Fatal("ignored cancellation")
	}
	pool, err := budget.NewPool(a.Exploration().Limits, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := a.saveCompaction(budget.WithExec(t.Context(), pool.Parent()), sess.ID, msgs[:12], &pr, 0, "reactive", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	raw, err := db.LoadMessages(sess.ID)
	if err != nil || len(raw) != 321 || len(pr.Added) != 1 || len(s.summaryReqs) != 1 || !compaction.IsBoundary(raw[320]) {
		t.Fatal(len(raw), err)
	}
}

func TestPureAssistantExpand(t *testing.T) {
	s := newScriptable(t, toolCallChunks("history", `{"action":"expand","id":1,"offset":2,"limit":1}`), contentChunks("done"))
	a, db := newTestAgent(t, s)
	a.comp = compaction.New(compaction.Config{ContextWindow: 96000, KeepRecent: 1})
	sess, _ := db.NewSession("")
	body := strings.Repeat("文", 22000) + "\nMIDDLE_EVIDENCE\n" + strings.Repeat("文", 22000)
	if err := db.SaveMessage(sess.ID, llm.Message{Role: "assistant", Content: body}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run(t.Context(), sess.ID, "question", "", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	if len(s.summaryReqs) != 0 || len(s.reqs) != 2 || !strings.Contains(s.reqs[0][1].Content, "Folded assistant #1") || strings.Contains(s.reqs[0][1].Content, "MIDDLE_EVIDENCE") || s.reqs[1][1].Content != s.reqs[0][1].Content || !strings.Contains(s.reqs[1][len(s.reqs[1])-1].Content, "MIDDLE_EVIDENCE") {
		t.Fatal("unexpected history view")
	}
	saved, err := db.LoadMessages(sess.ID)
	if err != nil || saved[0].Content != body {
		t.Fatal("lost original", err)
	}
}

func TestSummaryBudgetAndPending(t *testing.T) {
	s := newScriptable(t)
	s.summaryReply = strings.Repeat("z", 600)
	a, db := newTestAgent(t, s)
	sess, _ := db.NewSession("")
	msgs := []llm.Message{{Role: "assistant", Content: strings.Repeat("x", 1200)}, {Role: "assistant", Content: "tail"}}
	if err := db.SaveMessages(sess.ID, msgs); err != nil {
		t.Fatal(err)
	}
	lim := a.Exploration().Limits
	lim.Tokens, lim.ParentTokenReserve = 100, 10
	low, err := budget.NewPool(lim, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer low.Close()
	audit := newSummaryAudit()
	if note := a.archiveSummary(budget.WithExec(t.Context(), low.Parent()), sess.ID, nil, 2, audit); note != "" || audit.reason != "budget_insufficient" || len(s.summaryReqs) != 0 {
		t.Fatal("low budget")
	}
	pool, err := budget.NewPool(a.Exploration().Limits, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx := budget.WithExec(t.Context(), pool.Parent())
	a.comp = compaction.New(compaction.Config{ContextWindow: 5000, MaxOutputTokens: 1000, KeepRecent: 1})
	msgs = append(msgs, llm.Message{ID: 3, Role: "assistant", Pending: true, ToolCalls: []llm.ToolCall{{ID: "r", Type: "function", Function: llm.Function{Name: "history", Arguments: "{}"}}}}, llm.Message{ID: 4, Role: "tool", Name: "history", ToolCallID: "r", Content: strings.Repeat("x", 11600)})
	pr := a.comp.Reactive(ctx, msgs, 0)
	if !pr.Fired || !a.comp.Fits(pr.Msgs, 0) {
		t.Fatal("invalid fixture")
	}
	if err = a.saveCompaction(ctx, sess.ID, msgs, &pr, 0, "reactive", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	if len(pr.Added) != 1 || !pr.Msgs[len(pr.Msgs)-2].Pending || pr.Msgs[len(pr.Msgs)-1].Content != msgs[3].Content || pool.Snapshot().TokenUsed != 30 || len(s.summaryReqs) != 1 {
		t.Fatal("summary displaced pending evidence or usage mismatch")
	}
}

// 使用短超时验证真实超时路径与跨缺失摘要不递归行为。
func TestSummaryTimeoutGap(t *testing.T) {
	oldTimeout := summaryTimeout
	t.Cleanup(func() { summaryTimeout = oldTimeout })
	logs := captureSummaryLogs(t)
	s := newScriptable(t, contentChunks("one"), contentChunks("two"), contentChunks("three"))
	a, db := newTestAgent(t, s)
	a.comp = compaction.New(compaction.Config{ContextWindow: 60000, MaxOutputTokens: 1000, KeepRecent: 1})
	sess, _ := db.NewSession("")
	for i := 1; i <= 3; i++ {
		// 只给故意阻塞的第二次请求设置短截止，正常轮次沿用生产配置。
		summaryTimeout = oldTimeout
		if i == 2 {
			summaryTimeout = 300 * time.Millisecond
		}
		s.mu.Lock()
		s.summaryWait = i == 2
		s.summaryReply = fmt.Sprintf("summary-%d", i)
		s.mu.Unlock()
		// 用不进入摘要预览的推理内容触发归档，避免长正文脱敏占用模拟请求的截止时间。
		seed := []llm.Message{
			{Role: "assistant", ReasoningContent: strings.Repeat("x", 140000), ToolCalls: []llm.ToolCall{{Type: "function", ID: "c", Function: llm.Function{Name: "bash", Arguments: "{}"}}}},
			{Role: "tool", Name: "bash", ToolCallID: "c", Content: fmt.Sprintf("result-%d", i)},
			{Role: "assistant", Content: "completed"},
		}
		if err := db.SaveMessages(sess.ID, seed); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Run(t.Context(), sess.ID, "continue", "", Callbacks{}); err != nil {
			t.Fatal(err)
		}
		raw, err := db.LoadContext(t.Context(), sess.ID)
		tail, note := compaction.Archive(compaction.APIView(raw))
		if i == 2 {
			if err != nil || tail == 0 || note != "" {
				t.Fatal(i, err, tail, note)
			}
		} else {
			if err != nil || tail == 0 || !strings.HasPrefix(note, summaryHeader) ||
				!strings.Contains(note, "[预算快照]") || !strings.HasSuffix(note, fmt.Sprintf("summary-%d", i)) {
				t.Fatal(i, err, tail, note)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if matchingEvents(t, logs, "compact.summary", map[string]any{"mode": "cold", "reason": "timeout"}) != 1 {
		t.Fatal("missing timeout audit")
	}
	// 第二轮请求超时，第三轮不能恢复第一轮摘要或第二轮的归档结果。
	if len(s.summaryReqs) != 3 {
		t.Fatalf("got %d sync requests, want 1+1+1", len(s.summaryReqs))
	}
	if !bytes.Contains(s.summaryReqs[1], []byte("summary-1")) {
		t.Fatal("missing previous summary in second round")
	}
	last := s.summaryReqs[2]
	if bytes.Contains(last, []byte("summary-1")) || bytes.Contains(last, []byte("result-2")) {
		t.Fatal("unexpected recursion across missing summary")
	}
}

func TestSummaryAuditEdges(t *testing.T) {
	s := newScriptable(t)
	s.summaryReply = " "
	a, db := newTestAgent(t, s)
	sess, _ := db.NewSession("")
	other, _ := db.NewSession("")
	for _, id := range []int64{sess.ID, other.ID, sess.ID} {
		if err := db.SaveMessage(id, llm.Message{Role: "assistant", Content: "中文", ReasoningContent: "omitted"}); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	before := []llm.Message{{Role: "user", Name: llm.BoundaryName, Content: "[Archived before #1 | history]"}, {Role: "user", Name: llm.SummaryName, Content: summaryHeader + "x"}}
	start, prev := compaction.Archive(before)
	req := a.summaryRequest(ctx, sess.ID, start, 4, prev, math.MaxInt, newSummaryAudit())
	body := req[1].Content
	if !strings.Contains(body, "#1 [assistant] 中文") || !strings.Contains(body, "#3 [assistant] 中文") || strings.Contains(body, "#2 ") || strings.Contains(body, "omitted") {
		t.Fatal(body)
	}
	base := compaction.EstimateTokens(req)
	// C04 严格字节预算：即使上一版摘要超过 summaryMaxBytes，也会先按预算裁剪而非突破上限。
	before[1].Content = prev + strings.Repeat("x", summaryMaxBytes+5000)
	capped := newSummaryAudit()
	a.archiveSummary(ctx, sess.ID, before, 4, capped)
	if capped.reason != "empty_body" || capped.preview > summaryMaxBytes {
		t.Fatalf("expected strictly capped preview <= %d, got %+v", summaryMaxBytes, capped)
	}
	before[1].Content = prev
	lim := a.Exploration().Limits
	lim.Tokens = int64(base*4/3 + 4*len(req) + summaryOutput)
	lim.ParentTokenReserve = 1
	pool, err := budget.NewPool(lim, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	equal := newSummaryAudit()
	a.archiveSummary(budget.WithExec(ctx, pool.Parent()), sess.ID, before, 4, equal)
	if equal.reason != "budget_insufficient" || equal.started {
		t.Fatal(equal)
	}
	a.comp = compaction.New(compaction.Config{ContextWindow: 5000, MaxOutputTokens: 1000})
	before[1].Content = prev + strings.Repeat("x", 30000)
	small := newSummaryAudit()
	a.archiveSummary(ctx, sess.ID, before, 4, small)
	if small.reason != "fits_failed" || small.started {
		t.Fatal(small)
	}
	r := newSummaryAudit()
	a.archiveSummary(ctx, sess.ID, nil, 0, r)
	if r.reason != "no_new" {
		t.Fatal(r)
	}
}

func matchingEvents(t *testing.T, logs *bytes.Buffer, event string, fields map[string]any) int {
	t.Helper()
	count := 0
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var row map[string]any
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatal(err)
		}
		if row["event"] != event {
			continue
		}
		matches := true
		for k, v := range fields {
			if row[k] != v {
				matches = false
				break
			}
		}
		if matches {
			count++
		}
	}
	return count
}

func TestSummaryAuditNoNew(t *testing.T) {
	logs := captureSummaryLogs(t)
	a, _ := newTestAgent(t, newScriptable(t))
	r := newSummaryAudit()
	a.archiveSummary(t.Context(), 1, nil, 0, r)
	r.log(t.Context(), 1, 0, "auto", 0, time.Now())
	if matchingEvents(t, logs, "compact.summary", map[string]any{
		"mode": "cold", "reason": "no_new",
		"request_started": false, "estimated_input": "NA", "generated": "NA", "adopted": "NA", "request_ms": "NA",
	}) != 1 {
		t.Fatal(logs.String())
	}
}

func captureSummaryLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	old := logging.L("")
	previous := slog.Default()
	t.Cleanup(func() { logging.SetLogger(old); slog.SetDefault(previous) })
	var buf bytes.Buffer
	logging.SetLogger(slog.New(slog.NewJSONHandler(&buf, nil)))
	return &buf
}

func TestSummaryTerminalAudit(t *testing.T) {
	buf := captureSummaryLogs(t)
	s := newScriptable(t)
	s.summaryReply = "private-note"
	a, db := newTestAgent(t, s)
	sess, _ := db.NewSession("")
	if err := db.SaveMessage(sess.ID, llm.Message{Role: "assistant", Content: "private-source"}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := a.saveCompaction(ctx, sess.ID, nil, &compaction.PreResult{}, 0, "micro", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		c := ctx
		if i == 1 {
			var cancel context.CancelFunc
			c, cancel = context.WithCancel(ctx)
			cancel()
		}
		if i == 2 {
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}
		pr := compaction.PreResult{Added: []llm.Message{{Role: "user", Name: llm.BoundaryName, Content: "[Archived before #2 | history]"}}}
		if err := a.saveCompaction(c, sess.ID, nil, &pr, 0, "auto", Callbacks{}); (err == nil) != (i == 0) {
			t.Fatal(i, err)
		}
	}
	seen := map[string]bool{}
	var request string
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			t.Fatal(err)
		}
		id, _ := m["summary_attempt"].(string)
		if m["event"] == "llm.request_start" {
			request = id
		}
		if m["event"] != "compact.summary" {
			continue
		}
		i := len(seen)
		if i >= 3 || id == "" || seen[id] || m["reason"] != []string{"success", "parent_canceled", "read_error"}[i] || m["save_result"] != []string{"saved", "not_attempted", "failed"}[i] || bytes.Contains(line, []byte("private-")) {
			t.Fatal(string(line))
		}
		if i == 0 && (request != id || m["adopted"] != false || m["reject_reason"] != "not_smaller") {
			t.Fatal(string(line))
		}
		seen[id] = true
	}
	if len(seen) != 3 {
		t.Fatal(buf.String())
	}
}

func TestSummaryResponseAudit(t *testing.T) {
	for _, tc := range []struct{ name, body, reason, reject string }{
		{"tools", `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"x","type":"function","function":{"name":"history","arguments":"{}"}}]}}]}`, "unexpected_tools", "NA"},
		{"failure", `{"choices":[]}`, "request_error", "NA"},
		{"capacity", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"note"}}]}`, "success", "capacity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSummaryLogs(t)
			a, db := newTestAgent(t, newScriptable(t))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			a.llm = llm.NewClient(llm.Config{BaseURL: srv.URL, APIKey: "dummy", Model: "mock"})
			sess, err := db.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			before := []llm.Message{{Role: "assistant", Content: strings.Repeat("x", 4000)}}
			if err := db.SaveMessages(sess.ID, before); err != nil {
				t.Fatal(err)
			}
			pr := compaction.PreResult{Added: []llm.Message{{Role: "user", Name: llm.BoundaryName, Content: "[Archived before #2 | history]"}}, Msgs: []llm.Message{{ID: 2, Role: "assistant", Content: "tail"}}}
			if err := a.saveCompaction(t.Context(), sess.ID, before, &pr, 100000, "reactive", Callbacks{}); err != nil {
				t.Fatal(err)
			}
			count := matchingEvents(t, logs, "compact.summary", map[string]any{
				"reason": tc.reason, "reject_reason": tc.reject, "save_result": "saved",
			})
			if count != 1 || matchingEvents(t, logs, "compact.summary", nil) != 1 || len(pr.Added) != 1 {
				t.Fatal(count, len(pr.Added))
			}
		})
	}
}

func TestSummaryStrictMaxBytes(t *testing.T) {
	a, db := newTestAgent(t, newScriptable(t))
	sess, _ := db.NewSession("")
	for i := 0; i < 120; i++ {
		if err := db.SaveMessage(sess.ID, llm.Message{Role: llm.RoleAssistant, Content: strings.Repeat("y", 300)}); err != nil {
			t.Fatal(err)
		}
	}
	audit := newSummaryAudit()
	hugePrev := summaryHeader + strings.Repeat("p", summaryMaxBytes+5000)
	req := a.summaryRequest(t.Context(), sess.ID, 0, 121, hugePrev, summaryMaxBytes, audit)
	if req == nil || len(req[1].Content) > summaryMaxBytes || strings.Count(req[1].Content, "[Auto Compact]") != 1 {
		t.Fatalf("expected strict preview <= %d bytes, got len=%d", summaryMaxBytes, len(req[1].Content))
	}
}

func TestSummaryToolHeadTailAndOmittedIDRange(t *testing.T) {
	a, db := newTestAgent(t, newScriptable(t))
	sess, _ := db.NewSession("")
	longTool := "HEAD_MARKER " + strings.Repeat("ping ", 180) + "TAIL_RECEIPT ok=true count=4"
	longArg := `{"command":"echo ` + strings.Repeat("a", 120) + ` END_ARG_MARKER"}`
	if err := db.SaveMessages(sess.ID, []llm.Message{
		{Role: llm.RoleAssistant, Content: "run", ToolCalls: []llm.ToolCall{{ID: "c1", Type: "function", Function: llm.Function{Name: "bash", Arguments: longArg}}}},
		{Role: llm.RoleTool, Name: "bash", ToolCallID: "c1", Content: longTool},
	}); err != nil {
		t.Fatal(err)
	}
	req := a.summaryRequest(t.Context(), sess.ID, 0, 3, "", summaryMaxBytes, newSummaryAudit())
	if req == nil {
		t.Fatal("nil summary request")
	}
	body := req[1].Content
	for _, want := range []string{"HEAD_MARKER", "TAIL_RECEIPT ok=true count=4", "END_ARG_MARKER", "..."} {
		if !strings.Contains(body, want) {
			t.Fatalf("summary preview missing %q:\n%s", want, body)
		}
	}
	// 短于 head+tail 的 tool 消息完整保留，不插 "..."
	short := summaryHeadTailPreview(strings.Repeat("x", summaryToolHeadRunes+summaryToolTailRunes), summaryToolHeadRunes, summaryToolTailRunes)
	if strings.Contains(short, "...") || len(short) != summaryToolHeadRunes+summaryToolTailRunes {
		t.Fatalf("short tool preview unexpectedly truncated: len=%d", len(short))
	}
	// 验证省略标记包含精确 #ID 区间
	sess2, _ := db.NewSession("")
	var many []llm.Message
	for i := 0; i < 12; i++ {
		many = append(many, llm.Message{Role: llm.RoleAssistant, Content: strings.Repeat("z", 280)})
	}
	if err := db.SaveMessages(sess2.ID, many); err != nil {
		t.Fatal(err)
	}
	req2 := a.summaryRequest(t.Context(), sess2.ID, 0, 13, "", 1600, newSummaryAudit())
	if req2 == nil || len(req2[1].Content) > 1600 {
		t.Fatalf("budget exceeded: %+v", req2)
	}
	if !strings.Contains(req2[1].Content, "按预算省略中间 ") || !strings.Contains(req2[1].Content, "（#") || !strings.Contains(req2[1].Content, "–#") {
		t.Fatalf("missing omitted #ID range in:\n%s", req2[1].Content)
	}
}

func TestBudgetMilestonePushAndCooldown(t *testing.T) {
	t.Run("push_at_milestones_without_persisting_or_changing_system", func(t *testing.T) {
		var reqs [][]reqMsg
		var mu sync.Mutex
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Messages []reqMsg `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			n++
			cur := n
			reqs = append(reqs, body.Messages)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			// Each request consumes 300 tokens out of 1000 -> remaining after req1=70% (<=75%), req2=40% (<=50%), req3=10% (<=25%).
			var chunks []map[string]any
			if cur <= 3 {
				chunks = []map[string]any{
					{"choices": []map[string]any{{"delta": map[string]any{"tool_calls": []map[string]any{{"index": 0, "id": fmt.Sprintf("c%d", cur), "type": "function", "function": map[string]any{"name": "bash", "arguments": `{"command":"echo ok"}`}}}}}}},
					{"choices": []map[string]any{{"delta": map[string]any{}, "finish_reason": "tool_calls"}}, "usage": map[string]any{"prompt_tokens": 300, "completion_tokens": 0}},
				}
			} else {
				chunks = []map[string]any{
					{"choices": []map[string]any{{"delta": map[string]any{"content": "all-done"}}}},
					{"choices": []map[string]any{{"delta": map[string]any{}, "finish_reason": "stop"}}, "usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 10}},
				}
			}
			for _, ch := range chunks {
				b, _ := json.Marshal(ch)
				fmt.Fprintf(w, "data: %s\n\n", b)
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		a, db := newTestAgent(t, newScriptable(t))
		a.llm = llm.NewClient(llm.Config{BaseURL: srv.URL, APIKey: "dummy", Model: "mock"})
		a.explore = Exploration{
			Limits: budget.Limits{Tokens: 1000, ParentTokenReserve: 200, Duration: time.Hour, MaxLeaseSeconds: 60, MaxExecs: 1},
		}
		sess, _ := db.NewSession("")
		out, err := a.Run(t.Context(), sess.ID, "start", "", Callbacks{})
		if err != nil || out != "all-done" {
			t.Fatalf("run failed: out=%q err=%v", out, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(reqs) != 4 {
			t.Fatalf("expected 4 requests, got %d", len(reqs))
		}
		// System prompt must stay immutable across all requests (KV cache safe).
		for idx, r := range reqs {
			assertReqMessagesValid(t, r)
			if r[0].Content != reqs[0][0].Content {
				t.Fatalf("req %d mutated system prompt", idx)
			}
		}
		countNotices := func(ms []reqMsg) int {
			c := 0
			for _, m := range ms {
				if m.Role == "user" && m.Name == "budget-notice" {
					c++
				}
			}
			return c
		}
		// req0: 0 notices; req1 (70%<=75%): 1; req2 (40%<=50%): 2; req3 (10%<=25%): 3.
		for idx, want := range []int{0, 1, 2, 3} {
			if got := countNotices(reqs[idx]); got != want {
				t.Fatalf("req %d notices = %d, want %d", idx, got, want)
			}
		}
		// Ephemeral budget-notice messages must NEVER be persisted to SQLite.
		saved, err := db.LoadMessages(sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range saved {
			if m.Name == "budget-notice" {
				t.Fatalf("budget-notice leaked into DB: %+v", m)
			}
		}
	})

	for _, tc := range []struct {
		name                   string
		tokens                 int64
		microOnly, wantSummary bool
	}{
		{"saved_summary", 40000, false, true},
		{"insufficient_summary_budget", 1000, false, false},
		{"reactive_micro_only", 40000, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reqs [][]reqMsg
			var mu sync.Mutex
			var overflow sync.Once
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Stream   bool     `json:"stream"`
					Messages []reqMsg `json:"messages"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				first := false
				if tc.microOnly && body.Stream {
					overflow.Do(func() { first = true })
				}
				if first {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":{"message":"maximum context length exceeded","type":"invalid_request_error","code":"context_length_exceeded"}}`)
					return
				}
				if !body.Stream {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"cold-summary"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
					return
				}
				mu.Lock()
				cur := len(reqs) + 1
				reqs = append(reqs, body.Messages)
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				var chunks []map[string]any
				if cur <= 2 {
					// 每次工作请求消耗 30%，随后两轮分别跨过 75% 和 50%。
					chunks = []map[string]any{
						{"choices": []map[string]any{{"delta": map[string]any{"tool_calls": []map[string]any{{"index": 0, "id": fmt.Sprintf("a%d", cur), "type": "function", "function": map[string]any{"name": "bash", "arguments": `{"command":"echo ok"}`}}}}}}},
						{"choices": []map[string]any{{"delta": map[string]any{}, "finish_reason": "tool_calls"}}, "usage": map[string]any{"prompt_tokens": tc.tokens * 3 / 10, "completion_tokens": 0}},
					}
				} else {
					chunks = []map[string]any{
						{"choices": []map[string]any{{"delta": map[string]any{"content": "finished"}}}},
						{"choices": []map[string]any{{"delta": map[string]any{}, "finish_reason": "stop"}}, "usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 10}},
					}
				}
				for _, ch := range chunks {
					b, _ := json.Marshal(ch)
					fmt.Fprintf(w, "data: %s\n\n", b)
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			a, db := newTestAgent(t, newScriptable(t))
			a.llm = llm.NewClient(llm.Config{BaseURL: srv.URL, APIKey: "dummy", Model: "mock"})
			a.comp = compaction.New(compaction.Config{ContextWindow: 60000, MaxOutputTokens: 4000, KeepRecent: 2})
			a.explore = Exploration{
				Limits: budget.Limits{Tokens: tc.tokens, ParentTokenReserve: 200, Duration: time.Hour, MaxLeaseSeconds: 60, MaxExecs: 1},
			}
			sess, _ := db.NewSession("")
			seed := []llm.Message{
				{Role: "assistant", ToolCalls: []llm.ToolCall{{Type: "function", ID: "s1", Function: llm.Function{Name: "bash", Arguments: "{}"}}}},
				{Role: "tool", Name: "bash", ToolCallID: "s1", Content: strings.Repeat("z", 140000)},
				{Role: "assistant", Content: "seeded"},
			}
			if tc.microOnly {
				a.comp = compaction.New(compaction.Config{ContextWindow: 256000, KeepRecent: 20})
				seed[1].Content = strings.Repeat("z", 3000)
				seed = seed[:2]
				for n := 1; n < 6; n++ {
					id := fmt.Sprint(n)
					seed = append(seed, llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{Type: "function", ID: id, Function: llm.Function{Name: "bash", Arguments: "{}"}}}}, llm.Message{Role: "tool", Name: "bash", ToolCallID: id, Content: "ok"})
				}
			}
			if err := db.SaveMessages(sess.ID, seed); err != nil {
				t.Fatal(err)
			}
			out, err := a.Run(t.Context(), sess.ID, "go", "", Callbacks{})
			if err != nil || out != "finished" {
				t.Fatalf("run failed: out=%q err=%v", out, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(reqs) != 3 {
				t.Fatal(len(reqs))
			}
			for idx, r := range reqs {
				notices, summary := 0, false
				for _, m := range r {
					if m.Name == "budget-notice" {
						notices++
					}
					if m.Name == llm.SummaryName {
						summary = true
					}
				}
				want := idx
				if tc.wantSummary {
					want = 0
				}
				if summary != tc.wantSummary || notices != want {
					t.Fatalf("request %d: summary=%v notices=%d, want %v/%d", idx, summary, notices, tc.wantSummary, want)
				}
			}
		})
	}

	t.Run("drop_rejected_image_skips_budget_notice", func(t *testing.T) {
		view := []llm.Message{
			{Role: llm.RoleSystem, Content: "sys"},
			{Role: llm.RoleAssistant, Pending: true, ToolCalls: []llm.ToolCall{{ID: "c1"}}},
			{Role: llm.RoleTool, ToolCallID: "c1", Content: "ok"},
			{Role: llm.RoleUser, Name: "tool-images", Images: []llm.ImagePart{{ToolCallID: "c1", DataURL: "data:image/png;base64,AA=="}}},
			{Role: llm.RoleUser, Name: "budget-notice", Content: "[预算快照]"},
		}
		err := &openai.Error{StatusCode: 400, Message: "invalid image data"}
		if !dropRejectedImage(view, err) {
			t.Fatal("expected dropRejectedImage to skip trailing budget-notice and drop tool-images")
		}
		if len(view[3].Images) != 0 {
			t.Fatalf("expected image cleared, got %+v", view[3].Images)
		}
	})
}

func TestSummaryNonToolHeadTail(t *testing.T) {
	a, db := newTestAgent(t, newScriptable(t))
	sess, _ := db.NewSession("")
	longMsg := "MSG_HEAD_MARKER " + strings.Repeat("中", 600) + " MSG_TAIL_MARKER"
	shortMsg := "SHORT_HEAD " + strings.Repeat("文", 350) + " SHORT_TAIL"
	if err := db.SaveMessages(sess.ID, []llm.Message{
		{Role: llm.RoleAssistant, Content: longMsg},
		{Role: llm.RoleUser, Content: shortMsg},
	}); err != nil {
		t.Fatal(err)
	}
	req := a.summaryRequest(t.Context(), sess.ID, 0, 3, "", summaryMaxBytes, newSummaryAudit())
	if req == nil {
		t.Fatal("nil summary request")
	}
	body := req[1].Content
	for _, want := range []string{"MSG_HEAD_MARKER", "MSG_TAIL_MARKER", "SHORT_HEAD", "SHORT_TAIL", "..."} {
		if !strings.Contains(body, want) {
			t.Fatalf("non-tool summary preview missing %q:\n%s", want, body)
		}
	}
	lines := strings.Split(strings.TrimSpace(body), "\n")
	last := lines[len(lines)-1]
	if strings.Contains(last, "...") {
		t.Fatalf("message <= %d runes should not be truncated: %s", summaryMsgHeadRunes+summaryMsgTailRunes, last)
	}
}
