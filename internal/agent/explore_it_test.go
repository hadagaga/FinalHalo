package agent

// 动态探索预算集成测试使用模拟 HTTP/SSE 服务和临时 SQLite。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/store"
	"github.com/hadagaga/FinalHalo/internal/tools"
)

// roleMock 按请求角色（父/子）分派脚本函数；n 为该角色第几次请求（1-based）。
type roleMock struct {
	mu        sync.Mutex
	srv       *httptest.Server
	parentFn  func(n int, lastTool string) []map[string]any
	childFn   func(n int, lastTool string) []map[string]any
	parentN   int
	childN    int
	parentReq [][]reqMsg
	childReq  [][]reqMsg
	childRaw  [][]byte
	systems   []string
	toolNames [][]string
}

func newRoleMock(t *testing.T, parent, child func(int, string) []map[string]any) *roleMock {
	m := &roleMock{parentFn: parent, childFn: child}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, readErr := io.ReadAll(r.Body)
		var body struct {
			Messages []reqMsg `json:"messages"`
			Tools    []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if readErr != nil || json.Unmarshal(raw, &body) != nil || len(body.Messages) == 0 {
			http.Error(w, "invalid messages", http.StatusBadRequest)
			return
		}
		last := ""
		for i := len(body.Messages) - 1; i >= 0; i-- {
			if body.Messages[i].Role == "tool" {
				last = body.Messages[i].Content
				break
			}
		}
		isChild := len(body.Messages) > 0 && strings.Contains(body.Messages[0].Content, "你是子代理")
		var names []string
		for _, tl := range body.Tools {
			names = append(names, tl.Function.Name)
		}
		m.mu.Lock()
		m.toolNames = append(m.toolNames, names)
		m.systems = append(m.systems, body.Messages[0].Content)
		var n int
		var fn func(int, string) []map[string]any
		if isChild {
			m.childN++
			n = m.childN
			m.childReq = append(m.childReq, body.Messages)
			m.childRaw = append(m.childRaw, raw)
			fn = m.childFn
		} else {
			m.parentN++
			n = m.parentN
			m.parentReq = append(m.parentReq, body.Messages)
			fn = m.parentFn
		}
		m.mu.Unlock()
		var chunks []map[string]any
		if fn != nil {
			chunks = fn(n, last)
		}
		if chunks == nil {
			chunks = contentChunks("END")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range chunks {
			b, _ := json.Marshal(c)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *roleMock) counts() (parent, child int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.parentN, m.childN
}

func exploreAgent(t *testing.T, m *roleMock, x Exploration) (*Agent, *store.Store, **budget.Pool) {
	t.Helper()
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	db, err := store.Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	a := New(llm.NewClient(llm.Config{BaseURL: m.srv.URL, APIKey: "dummy", Model: "mock"}), db,
		compaction.New(compaction.Config{ContextWindow: 100000, MaxOutputTokens: 1000}))
	if err := a.SetExploration(x); err != nil {
		t.Fatal(err)
	}
	var pool *budget.Pool
	a.rootHook = func(p *budget.Pool) { pool = p }
	return a, db, &pool
}

func dynX() Exploration {
	return Exploration{
		Limits: budget.Limits{Tokens: 40_000, Duration: 60 * time.Second,
			ParentTokenReserve: 5000, MaxLeaseSeconds: 120, MaxExecs: 8},
		Default: tools.DynamicDefaults{Tokens: 3000, Seconds: 30},
	}
}

var reSession = regexp.MustCompile(`session=#(\d+)`)

func sessionOf(s string) string {
	if m := reSession.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return "0"
}

func argJSON(v map[string]any) string { b, _ := json.Marshal(v); return b2s(b) }
func b2s(b []byte) string             { return string(b) }

func tc(id, name string, args map[string]any) []map[string]any {
	return toolCallChunksWithID(id, 100, name, argJSON(args))
}

// IT01 + IT03：spawn → 子耗尽进入 budget_wait（无额外请求/无活跃槽）→ resume 同一上下文续接 → 完成。
func TestIT03_BudgetWaitResumeSameRun(t *testing.T) {
	var sess string
	m := newRoleMock(t,
		func(n int, last string) []map[string]any {
			switch n {
			case 1:
				return tc("p1", "agent", map[string]any{"op": "spawn", "task": "探索方向A",
					"lease": map[string]any{"tokens": 100, "seconds": 60}})
			case 2:
				sess = sessionOf(last)
				return tc("p2", "agent", map[string]any{"op": "wait", "session": atoi(sess), "wait_sec": 10})
			case 3:
				return tc("p3", "agent", map[string]any{"op": "status"})
			case 4:
				return tc("p4", "agent", map[string]any{"op": "resume", "session": atoi(sess), "execution_id": "child-1",
					"lease_version": 1, "lease": map[string]any{"tokens": 500, "seconds": 60}})
			case 5:
				return tc("p5", "agent", map[string]any{"op": "wait", "session": atoi(sess), "wait_sec": 10})
			default:
				return contentChunks("PARENT_DONE")
			}
		},
		func(n int, last string) []map[string]any {
			if n == 1 {
				return tc("c1", "bash", map[string]any{"command": "echo FINDING_A"})
			}
			return contentChunks("CHILD_RESULT")
		})
	a, db, pool := exploreAgent(t, m, dynX())
	parent, _ := db.NewSession("p")
	out, err := a.Run(context.Background(), parent.ID, "探索", "", Callbacks{})
	if err != nil || out != "PARENT_DONE" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	pn, cn := m.counts()
	if pn != 6 || cn != 2 {
		t.Fatalf("parent=%d child=%d requests", pn, cn)
	}
	// 子第 2 次请求：同一上下文续接——system,user(task),assistant(tc),tool；不新增 user 消息。
	m.mu.Lock()
	req2 := m.childReq[1]
	m.mu.Unlock()
	users := 0
	for _, x := range req2 {
		if x.Role == "user" {
			users++
		}
	}
	if len(req2) != 4 || users != 1 || req2[0].Role != "system" || strings.Contains(req2[0].Content, "[预算快照]") {
		t.Fatalf("child req2 not same-context continuation: len=%d users=%d sys=%+v", len(req2), users, req2[0])
	}
	p := *pool
	if err := p.Invariant(); err != nil {
		t.Fatal(err)
	}
	s := p.Snapshot()
	if s.ReqUsed != 8 || s.ReqInflight != 0 || s.ToolInflight != 0 {
		t.Fatalf("root settle: %+v", s)
	}
	if s.Usage.PromptTokens != 8*100 {
		t.Fatalf("usage prompt=%d want 800", s.Usage.PromptTokens)
	}
	if n := tools.ActiveSubagentSlots(); n != 0 {
		t.Fatalf("slot leak: %d", n)
	}
	// status 在 budget_wait 时必须报告状态与版本（父第 4 次请求能看到 budget_wait）。
	m.mu.Lock()
	defer m.mu.Unlock()
	foundWait := false
	for _, x := range m.parentReq[3] {
		if x.Role == "tool" && strings.Contains(x.Content, "state=budget_wait") && strings.Contains(x.Content, "lease_version=1") {
			foundWait = true
		}
	}
	if !foundWait {
		t.Fatal("status did not report budget_wait")
	}
	// 检查 SDK 发出的实际消息。历史通知随前缀重放，同一版本的事件只追加一次。
	for _, status := range []string{"lease_low", "budget_wait"} {
		want := "session=#" + sess + " execution_id=child-1 lease_version=1 status=" + status
		count := 0
		for _, msg := range m.parentReq[len(m.parentReq)-1] {
			if msg.Role == "user" && msg.Name == "subagent-event" && strings.HasPrefix(msg.Content, "[子代理状态通知]") {
				count += strings.Count(msg.Content, want)
			}
		}
		if count != 1 {
			t.Fatalf("expected one %q in parent request, got %d", want, count)
		}
	}
	// 控制事件不得作为真实 user 消息落盘。
	msgs, _ := db.LoadMessages(parent.ID)
	for _, x := range msgs {
		if x.Role == llm.RoleUser && strings.Contains(x.Content, "子代理状态通知") {
			t.Fatal("control event persisted as user message")
		}
	}
}

func atoi(s string) int64 {
	var n int64
	fmt.Sscan(s, &n)
	return n
}

// IT04：工具调用次数不设硬上限，3 个并行工具全部执行且配对完整。
func TestIT04_ParallelBatchUnlimitedTools(t *testing.T) {
	m := newRoleMock(t, func(n int, last string) []map[string]any {
		if n == 1 {
			chunks := []map[string]any{}
			for i := 0; i < 3; i++ {
				chunks = append(chunks, map[string]any{"choices": []map[string]any{{"delta": map[string]any{
					"tool_calls": []map[string]any{{"index": i, "id": fmt.Sprintf("b%d", i), "type": "function",
						"function": map[string]any{"name": "bash", "arguments": fmt.Sprintf(`{"command":"echo RAN%d"}`, i)}}}}}}})
			}
			chunks = append(chunks, map[string]any{"choices": []map[string]any{}, "usage": map[string]any{"prompt_tokens": 50}})
			return chunks
		}
		return contentChunks("fin")
	}, nil)
	x := dynX()
	a, db, pool := exploreAgent(t, m, x)
	parent, _ := db.NewSession("p")
	if _, err := a.Run(context.Background(), parent.ID, "go", "", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	msgs, _ := db.LoadMessages(parent.ID)
	var toolMsgs []llm.Message
	for _, mm := range msgs {
		if mm.Role == llm.RoleTool {
			toolMsgs = append(toolMsgs, mm)
		}
	}
	if len(toolMsgs) != 3 {
		t.Fatalf("tool msgs=%d", len(toolMsgs))
	}
	ran := 0
	for i, tm := range toolMsgs {
		if tm.ToolCallID != fmt.Sprintf("b%d", i) {
			t.Fatalf("pairing broken: %s", tm.ToolCallID)
		}
		if strings.Contains(tm.Content, "RAN") {
			ran++
		}
	}
	if ran != 3 {
		t.Fatalf("ran=%d want 3", ran)
	}
	if s := (*pool).Snapshot(); s.ToolUsed != 3 {
		t.Fatalf("tool used=%d", s.ToolUsed)
	}
}

// IT09：根 Token 硬上限：消耗满后不再发送新请求，返回明确的预算终止原因。
func TestIT09_RootTokenHardCap(t *testing.T) {
	m := newRoleMock(t, func(n int, last string) []map[string]any {
		return tc(fmt.Sprintf("t%d", n), "bash", map[string]any{"command": "echo x"})
	}, nil)
	x := dynX()
	x.Limits.Tokens = 300 // 每次请求 prompt_tokens=100 → 恰好 3 次后耗尽
	x.Limits.ParentTokenReserve = 0
	a, db, pool := exploreAgent(t, m, x)
	parent, _ := db.NewSession("p")
	_, err := a.Run(context.Background(), parent.ID, "go", "", Callbacks{})
	if !errors.Is(err, budget.ErrDenied) {
		t.Fatalf("expected token exhaustion, got %v", err)
	}
	if pn, _ := m.counts(); pn != 3 {
		t.Fatalf("server saw %d requests, want 3 (300 tokens)", pn)
	}
	if err := (*pool).Invariant(); err != nil {
		t.Fatal(err)
	}
	if _, e := (*pool).Parent().AdmitRequest(context.Background()); e == nil {
		t.Fatal("admission after root end")
	}
}

// IT08 + U20：父直接最终答复时，仍在运行的子执行被取消并有界清理；槽位回收；账本守恒。
func TestIT08_ParentFinishCancelsChildren(t *testing.T) {
	m := newRoleMock(t,
		func(n int, last string) []map[string]any {
			if n == 1 {
				return tc("p1", "agent", map[string]any{"op": "spawn", "task": "长任务"})
			}
			return contentChunks("PARENT_FINAL")
		},
		func(n int, last string) []map[string]any {
			return tc("c1", "bash", map[string]any{"command": "sleep 30"})
		})
	a, db, pool := exploreAgent(t, m, dynX())
	parent, _ := db.NewSession("p")
	t0 := time.Now()
	out, err := a.Run(context.Background(), parent.ID, "go", "", Callbacks{})
	if err != nil || out != "PARENT_FINAL" {
		t.Fatalf("%q %v", out, err)
	}
	if time.Since(t0) > 15*time.Second {
		t.Fatalf("cleanup not bounded: %v", time.Since(t0))
	}
	p := *pool
	if left := tools.WaitRootChildren(p.RootID, 0); left != 0 {
		t.Fatalf("children leaked: %d", left)
	}
	if n := tools.ActiveSubagentSlots(); n != 0 {
		t.Fatalf("slot leak %d", n)
	}
	if err := p.Invariant(); err != nil {
		t.Fatal(err)
	}
	for _, e := range p.List() {
		if st := e.Snapshot().State; st != budget.StateCanceled && st != budget.StateDone && st != budget.StateFailed {
			t.Fatalf("exec not terminal: %s", st)
		}
	}
}

// U13：跨根/未知控制被拒绝，且不改变状态、不泄漏信息。
func TestU13_CrossRootControlRejected(t *testing.T) {
	var sess string
	m := newRoleMock(t,
		func(n int, last string) []map[string]any {
			switch n {
			case 1:
				return tc("p1", "agent", map[string]any{"op": "spawn", "task": "t"})
			default:
				return contentChunks("ok")
			}
		},
		func(n int, last string) []map[string]any { return contentChunks("CHILD") })
	a, db, _ := exploreAgent(t, m, dynX())
	p1, _ := db.NewSession("p1")
	var spawnOut string
	_, err := a.Run(context.Background(), p1.ID, "go", "", Callbacks{OnToolRes: func(name string, ok bool, out string) {
		if spawnOut == "" {
			spawnOut = out
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	sess = sessionOf(spawnOut)

	// 第二个根（同一 session 的新根 Run）尝试控制旧根的子执行。
	var results []string
	m.parentFn = func(n int, last string) []map[string]any {
		switch n {
		case 1:
			return tc("q1", "agent", map[string]any{"op": "cancel", "session": atoi(sess), "execution_id": "child-1", "lease_version": 1})
		case 2:
			return tc("q2", "agent", map[string]any{"op": "status", "session": atoi(sess)})
		case 3:
			return tc("q3", "agent", map[string]any{"op": "status", "session": 99999})
		}
		return contentChunks("done")
	}
	m.mu.Lock()
	m.parentN = 0
	m.mu.Unlock()
	_, err = a.Run(context.Background(), p1.ID, "again", "", Callbacks{OnToolRes: func(name string, ok bool, out string) {
		results = append(results, out)
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 3 {
		t.Fatalf("results=%d", len(results))
	}
	for i, r := range results {
		if !strings.Contains(r, "NOT_FOUND") || strings.Contains(r, "execution_id=child-1 state") {
			t.Fatalf("result %d leaks or accepts: %q", i, r)
		}
	}
}

func TestDefaultPromptSingleRequest(t *testing.T) {
	m := newRoleMock(t, func(n int, last string) []map[string]any { return contentChunks("simple") }, nil)
	a, db, pool := exploreAgent(t, m, dynX())
	parent, _ := db.NewSession("p")
	out, err := a.Run(context.Background(), parent.ID, "简单问题", "", Callbacks{})
	if err != nil || out != "simple" {
		t.Fatalf("%q %v", out, err)
	}
	if pn, _ := m.counts(); pn != 1 {
		t.Fatalf("extra LLM calls: %d", pn)
	}
	m.mu.Lock()
	sys := m.systems[0]
	names := m.toolNames[0]
	m.mu.Unlock()
	if !strings.Contains(sys, "[探索资源]") || strings.Contains(sys, "[主动记录]") || strings.Count(sys, "需要交接或后续复用时") != 1 {
		t.Fatalf("prompt flags wrong")
	}
	if len(names) != 6 || names[5] != "history" {
		t.Fatalf("tool surface changed: %v", names)
	}
	if *pool == nil {
		t.Fatalf("pool must always be created")
	}
}

func TestBudgetPullOnly(t *testing.T) {
	m := newRoleMock(t, func(n int, last string) []map[string]any {
		if n < 3 {
			return tc(fmt.Sprintf("b%d", n), "agent", map[string]any{"op": "budget"})
		}
		return contentChunks("done")
	}, nil)
	a, db, pool := exploreAgent(t, m, dynX())
	sess, _ := db.NewSession("")
	if _, err := a.Run(t.Context(), sess.ID, "test", "", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	reqs := m.parentReq
	if len(reqs) != 3 || len(reqs[0]) != 2 || len(reqs[1]) != 4 || len(reqs[2]) != 6 {
		t.Fatal("unexpected sequence")
	}
	for _, r := range reqs {
		assertReqMessagesValid(t, r)
		if r[0].Content != reqs[0][0].Content || strings.Contains(r[0].Content, "[预算快照]") {
			t.Fatal("system changed")
		}
	}
	if reqs[1][3].Content != reqs[2][3].Content || !strings.Contains(reqs[1][3].Content, "[预算快照]") || reqs[2][5].Content == reqs[2][3].Content {
		t.Fatal("snapshot history")
	}
	if s := (*pool).Snapshot(); s.ToolUsed != 2 || s.ToolInflight != 0 || len((*pool).List()) != 0 {
		t.Fatal(s)
	}
}

func TestIterationLimitOnlyWithoutBudget(t *testing.T) {
	script := func(n int, _ string) []map[string]any {
		if n <= 256 {
			return tc(fmt.Sprintf("query%d", n), "agent", map[string]any{"op": "budget"})
		}
		return contentChunks("DONE")
	}
	for _, role := range []string{"parent", "child", "unbudgeted"} {
		t.Run(role, func(t *testing.T) {
			m := newRoleMock(t, script, script)
			x := dynX()
			a, db, _ := exploreAgent(t, m, x)
			sess, err := db.NewSession("long")
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if role != "parent" {
				ctx = tools.WithSubagent(ctx)
			}
			if role == "child" {
				pool, err := budget.NewPool(x.Limits, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer pool.Close()
				child, err := pool.Grant(budget.Lease{Tokens: 32000, Seconds: 60}, 0, sess.ID)
				if err != nil {
					t.Fatal(err)
				}
				ctx = budget.WithExec(ctx, child)
			}
			out, err := a.Run(ctx, sess.ID, "long", "", Callbacks{})
			p, c := m.counts()
			if role == "unbudgeted" {
				if err == nil || !strings.Contains(err.Error(), "无预算工具循环") || c != 256 {
					t.Fatalf("requests=%d err=%v", c, err)
				}
				return
			}
			if err != nil || out != "DONE" || p+c != 257 {
				t.Fatalf("parent=%d child=%d out=%q err=%v", p, c, out, err)
			}
		})
	}
}

// Multipart image messages share the same envelope as plain text.
func (m *reqMsg) UnmarshalJSON(data []byte) error {
	type plain reqMsg
	var v struct {
		*plain
		Content json.RawMessage `json:"content"`
	}
	v.plain = (*plain)(m)
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	if len(v.Content) == 0 {
		return nil
	}
	if v.Content[0] != '[' {
		return json.Unmarshal(v.Content, &m.Content)
	}
	var parts []struct{ Text string }
	if err := json.Unmarshal(v.Content, &parts); err != nil {
		return err
	}
	for _, part := range parts {
		m.Content += part.Text
	}
	return nil
}
func TestRoleMockBadInput(t *testing.T) {
	m := newRoleMock(t, nil, nil)
	for _, raw := range []string{"{", "{}", `{"messages":[]}`, `{"messages":[{"role":"user","content":"ok"}]}`} {
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Post(m.srv.URL, "application/json", strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if (resp.StatusCode == 200) != strings.Contains(raw, "ok") {
			t.Fatal(resp.Status)
		}
	}
}
