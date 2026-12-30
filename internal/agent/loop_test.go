// Agent 测试：Run / RunOnce 双入口，用 SSE 流式 mock LLM 验证。
package agent

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/infra"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/prompt"
	"github.com/hadagaga/FinalHalo/internal/store"
	"github.com/hadagaga/FinalHalo/internal/tools"
)

func TestMain(m *testing.M) {
	// 工具脚本相对项目根定位（tool/<name>.py），测试切到项目根。
	if err := os.Chdir(filepath.Join("..", "..")); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

type reqMsg struct {
	Name       string         `json:"name"`
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCalls  []llm.ToolCall `json:"tool_calls"`
	ToolCallID string         `json:"tool_call_id"`
}

// scriptable SSE 流式 mock：按序返回编排好的 chunk 组或指定轮次的错误响应。
type scriptable struct {
	summaryReqs  [][]byte
	summaryReply string
	summaryWait  bool
	mu           sync.Mutex
	srv          *httptest.Server
	scripts      [][]map[string]any // 每次 POST 消费一组 chunks
	errAt        map[int]struct {
		code int
		msg  string
	} // 1-based 请求序号触发 HTTP 错误
	systems   []string   // 记录每次请求的 system 消息
	reqs      [][]reqMsg // 记录每次请求收到的完整 messages
	rawBodies [][]byte   // 记录每次请求原始 JSON body
	tools     [][]string // 记录每次请求披露的工具名
	n         int
}

func newScriptable(t *testing.T, scripts ...[]map[string]any) *scriptable {
	s := &scriptable{errAt: map[int]struct {
		code int
		msg  string
	}{}}
	s.scripts = append(s.scripts, scripts...)
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream   bool     `json:"stream"`
			Messages []reqMsg `json:"messages"`
			Tools    []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		rawBody, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(rawBody, &body)
		if !body.Stream {
			s.mu.Lock()
			s.summaryReqs = append(s.summaryReqs, rawBody)
			reply, wait := s.summaryReply, s.summaryWait
			s.mu.Unlock()
			if wait {
				<-r.Context().Done()
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if reply == "" {
				w.WriteHeader(503)
				fmt.Fprint(w, `{"error":{"message":"unavailable"}}`)
				return
			}
			fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q}}],"usage":{"prompt_tokens":20,"completion_tokens":10}}`, reply)
			return
		}
		names := make([]string, 0, len(body.Tools))
		for _, tl := range body.Tools {
			names = append(names, tl.Function.Name)
		}

		s.mu.Lock()
		s.rawBodies = append(s.rawBodies, rawBody)
		s.reqs = append(s.reqs, body.Messages)
		if len(body.Messages) > 0 {
			s.systems = append(s.systems, body.Messages[0].Content)
		}
		s.tools = append(s.tools, names)
		s.n++
		reqNo := s.n
		e, hasErr := s.errAt[reqNo]
		var chunks []map[string]any
		if reqNo <= len(s.scripts) {
			chunks = s.scripts[reqNo-1]
		}
		s.mu.Unlock()

		if hasErr {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(e.code)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": e.msg}})
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range chunks {
			b, _ := json.Marshal(c)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// chunk 构造器：文本增量若干 + usage 尾包
func contentChunks(parts ...string) []map[string]any {
	return contentChunksWithPTok(100, parts...)
}

func contentChunksWithPTok(ptok int, parts ...string) []map[string]any {
	var out []map[string]any
	for _, p := range parts {
		out = append(out, map[string]any{
			"choices": []map[string]any{{"delta": map[string]any{"content": p}}},
		})
	}
	out = append(out, map[string]any{
		"choices": []map[string]any{},
		"usage":   map[string]any{"prompt_tokens": ptok},
	})
	return out
}

// toolCallChunks：先发工具名，再发参数增量（模拟真实流式分片）
func toolCallChunks(name, args string) []map[string]any {
	return toolCallChunksWithID("t1", 100, name, args)
}

func toolCallChunksWithID(id string, ptok int, name, args string) []map[string]any {
	return []map[string]any{
		{"choices": []map[string]any{{"delta": map[string]any{
			"role": "assistant",
			"tool_calls": []map[string]any{{
				"index": 0, "id": id, "type": "function",
				"function": map[string]any{"name": name},
			}},
		}}}},
		{"choices": []map[string]any{{"delta": map[string]any{
			"tool_calls": []map[string]any{{
				"index": 0, "function": map[string]any{"arguments": args},
			}},
		}}}},
		map[string]any{
			"choices": []map[string]any{},
			"usage":   map[string]any{"prompt_tokens": ptok},
		},
	}
}

func newTestAgent(t *testing.T, s *scriptable) (*Agent, *store.Store) {
	t.Helper()
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir()) // 会话数据隔离到临时目录
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return New(llm.NewClient(llm.Config{
		BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock",
	}), db, compaction.New(compaction.Config{
		ContextWindow: 100000, MaxOutputTokens: 1000,
	})), db
}

func TestRunRejectsUnfinishedToolStream(t *testing.T) {
	path := filepath.Join(t.TempDir(), "untouched")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range toolCallChunksWithID("write", 100, "write_file", fmt.Sprintf(`{"path":%q,"content":"bad"}`, path)) {
			b, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
	}))
	defer srv.Close()
	a, db := newTestAgent(t, &scriptable{srv: srv})
	sess, err := db.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.Run(t.Context(), sess.ID, "test", "", Callbacks{OnToolCall: func(string, string) { t.Fatal("unexpected tool execution") }})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("unexpected write", err)
	}
	if msgs, err := db.LoadMessages(sess.ID); err != nil || len(msgs) != 1 || msgs[0].Role != llm.RoleUser {
		t.Fatal(msgs, err)
	}
}

func TestSessionDirIsolation(t *testing.T) {
	// mock 脚本：bash 在会话目录写文件并回显 cwd
	s := newScriptable(t,
		toolCallChunks("bash", `{"command":"pwd > where.txt"}`),
		contentChunks("done"))
	a, db := newTestAgent(t, s)

	// 覆盖数据目录（须在 newTestAgent 之后：后者会设自己的临时目录）
	dataDir := t.TempDir()
	t.Setenv("FINALHALO_DATA_DIR", dataDir)

	sess, err := db.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run(context.Background(), sess.ID, "写文件", "", Callbacks{}); err != nil {
		t.Fatal(err)
	}

	sid := fmt.Sprint(sess.ID)
	sessionDir := filepath.Join(dataDir, "session-"+sid) // 执行目录 = 产物目录 = 同一会话目录

	// 1. 文件落在会话目录，cwd 即会话目录（锁定输出位置）
	where, err := os.ReadFile(filepath.Join(sessionDir, "where.txt"))
	if err != nil {
		t.Fatalf("产物应落在会话目录: %v", err)
	}
	if !strings.Contains(string(where), sessionDir) {
		t.Fatalf("cwd 应为会话目录: %q", string(where))
	}

	// 2. 会话目录内不复制/不链接全局资源（工具全局相通）
	for _, name := range []string{"memory", "tool"} {
		if _, err := os.Lstat(filepath.Join(sessionDir, name)); err == nil {
			t.Errorf("会话目录内不应存在 %s（全局唯一，不复制）", name)
		}
	}
}

func TestRunOncePlain(t *testing.T) {
	// judge 类配置（toolcall=false）：纯文本单请求，流式 delta 可见
	s := newScriptable(t, contentChunks("结论：", "通过"))
	a, _ := newTestAgent(t, s)

	var deltas strings.Builder
	out, err := a.RunOnce(context.Background(), "判断这件事", "judge", Callbacks{
		OnDelta: func(text string) { deltas.WriteString(text) },
	})
	if err != nil || out != "结论：通过" {
		t.Fatalf("RunOnce 异常: %q %v", out, err)
	}
	if deltas.String() != "结论：通过" {
		t.Fatalf("流式增量缺失: %q", deltas.String())
	}
	if s.n != 1 {
		t.Fatalf("RunOnce 应只发一次请求, got %d", s.n)
	}
}

func TestRunOnceWithTools(t *testing.T) {
	// once + toolcall：模型请求 bash，单请求模式下执行后直接返回结果
	s := newScriptable(t, toolCallChunks("bash", `{"command":"echo once-evidence"}`))
	a, _ := newTestAgent(t, s)

	out, err := a.RunOnce(context.Background(), "检查", "audit", Callbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "once-evidence") || !strings.Contains(out, "单请求模式") {
		t.Fatalf("应执行工具并返回结果: %q", out)
	}
	if s.n != 1 {
		t.Fatalf("RunOnce 严格单请求, got %d 次调用", s.n)
	}
}

func TestRunLoopWithPromptConfig(t *testing.T) {
	// Run：第一轮返回工具调用，第二轮返回最终回答
	s := newScriptable(t,
		toolCallChunks("bash", `{"command":"echo loop-evidence"}`),
		contentChunks("完成"))
	a, db := newTestAgent(t, s)

	sess, err := db.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	out, err := a.Run(context.Background(), sess.ID, "干活", "", Callbacks{})
	if err != nil || out != "完成" {
		t.Fatalf("Run 异常: %q %v", out, err)
	}
	if s.n != 2 {
		t.Fatalf("Run 应两轮请求, got %d", s.n)
	}
	// 检查实际请求中的默认入口、记录原则与主 Agent 调度说明。
	for _, sys := range s.systems {
		for _, want := range []string{"skill(op=search", "read_file", "agent(op=spawn)", "history", "需要交接或后续复用时", "[探索资源]"} {
			if strings.Count(sys, want) != 1 {
				t.Fatalf("system 中 %q 应出现一次: %s", want, sys)
			}
		}
		for _, removed := range []string{"[环境目录]", "INDEX.md", "mcp.py", "工具沉淀", "[主动记录]"} {
			if strings.Contains(sys, removed) {
				t.Fatalf("system 残留旧引导 %q: %s", removed, sys)
			}
		}
	}
	for _, names := range s.tools {
		for _, want := range []string{"bash", "python3"} {
			if !strings.Contains("|"+strings.Join(names, "|")+"|", "|"+want+"|") {
				t.Fatalf("缺少独立工具 %q: %v", want, names)
			}
		}
	}
	// 持久化校验：user + assistant(toolcall) + tool + assistant(final) = 4
	msgs, err := db.LoadMessages(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 {
		t.Fatalf("持久化消息数异常: %d", len(msgs))
	}
}

func TestDeleteSessionOnlyLocksTarget(t *testing.T) {
	t.Setenv("FINALHALO_DB_KEY", "")
	path := filepath.Join(t.TempDir(), "locked.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := New(nil, db, nil)
	s, err := db.NewSession("target")
	if err != nil {
		t.Fatal(err)
	}
	external, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	tx, err := external.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("UPDATE sessions SET title='busy' WHERE id=?", s.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- a.DeleteSession(s.ID) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if a.mu.TryLock() {
			st := a.sessions[s.ID]
			a.mu.Unlock()
			if st != nil {
				if st.mu.TryLock() {
					st.mu.Unlock()
					t.Fatal("删除期间目标会话未锁定")
				}
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("删除未独占登记目标会话，或占用了全局锁")
		}
		time.Sleep(time.Millisecond)
	}
	a.acquireSession(s.ID + 1)
	a.releaseSession(s.ID + 1)
	if err := a.DeleteSession(s.ID); err == nil {
		t.Fatal("重复删除未被拒绝")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(a.sessions) != 0 {
		t.Fatal("会话登记未清理")
	}
	if exists, err := db.HasSession(s.ID); err != nil || exists {
		t.Fatal(exists, err)
	}
}

func TestSessionStateIsolation(t *testing.T) {
	s := newScriptable(t,
		contentChunksWithPTok(5000, "ok1"),
		contentChunks("ok2"),
	)
	a, db := newTestAgent(t, s)
	s1, _ := db.NewSession("")
	s2, _ := db.NewSession("")

	if _, err := a.Run(context.Background(), s1.ID, "hello1", "", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run(context.Background(), s2.ID, "hello2", "", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	if len(a.sessions) != 0 {
		t.Fatal("已结束请求仍持有会话状态")
	}
	st1 := a.acquireSession(s1.ID)
	st2 := a.acquireSession(s2.ID)
	if err := a.DeleteSession(s1.ID); err == nil {
		t.Fatal("active session deleted")
	}
	defer a.releaseSession(s2.ID)
	if other := a.acquireSession(s1.ID); other != st1 {
		t.Fatal("并发请求未共享同一把锁")
	}
	a.releaseSession(s1.ID)
	if a.sessions[s1.ID] != st1 {
		t.Fatal("等待中的会话被提前回收")
	}
	a.releaseSession(s1.ID)
	if a.sessions[s1.ID] != nil {
		t.Fatal("最后一个请求结束后未释放状态")
	}
	if st1 == nil || st2 == nil || st1 == st2 {
		t.Fatalf("不同会话应使用独立的 sessionState")
	}
}

func TestRunOnceUnknownPromptFallsBack(t *testing.T) {
	s := newScriptable(t, contentChunks("ok"))
	a, _ := newTestAgent(t, s)
	if _, err := a.RunOnce(context.Background(), "x", "不存在", Callbacks{}); err != nil {
		t.Fatalf("未知名应回退 default: %v", err)
	}
}

func TestPreCompactAppliesMicroCompact(t *testing.T) {
	// 修复 01 & 03：MicroCompact 结果必须真正应用到 working；且 AutoCompact 失败时仍保留 MicroCompact 降级结果
	var scripts [][]map[string]any
	for i := 0; i < 6; i++ {
		scripts = append(scripts, toolCallChunksWithID(fmt.Sprintf("c%d", i), 3200, "bash", `{"command":"python3 -c 'print(\"X\"*3500)'"}`))
	}
	scripts = append(scripts, contentChunks("done"))

	s := newScriptable(t, scripts...)
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// ContextWindow=10000 -> microThreshold=3600；summarizer 失败，迫使走 MicroCompact 降级路径
	comp := compaction.New(compaction.Config{ContextWindow: 10000, MaxOutputTokens: 1000, KeepRecent: 2})
	a := New(llm.NewClient(llm.Config{BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock"}), db, comp)

	sess, _ := db.NewSession("")
	out, err := a.Run(context.Background(), sess.ID, "跑 6 次输出", "", Callbacks{})
	if err != nil || out != "done" {
		t.Fatalf("Run 异常: out=%q err=%v", out, err)
	}
	// 第 7 次请求发出前应已应用压缩缩容（MicroCompact 或 E3a AutoCompact）
	lastReq := s.reqs[len(s.reqs)-1]
	foundCompacted := false
	for _, m := range lastReq {
		if (m.Role == llm.RoleAssistant && strings.HasPrefix(m.Content, "#")) ||
			(m.Role == llm.RoleUser && strings.Contains(m.Content, "[Archived before #")) {
			foundCompacted = true
			break
		}
	}
	if !foundCompacted {
		t.Fatalf("第 7 次请求未应用压缩缩容结果: %+v", lastReq)
	}
}

func TestReactiveUpdatesWorkingAndOnCompactCount(t *testing.T) {
	// 修复 02 & 04：Reactive 重试视图必须写回 working（不死循环压缩），且 OnCompact 收到真实 >0 摘要条数
	s := newScriptable(t,
		toolCallChunksWithID("c1", 500, "bash", `{"command":"python3 -c 'print(\"R1\"*2500)'"}`),
		toolCallChunksWithID("c2", 500, "bash", `{"command":"python3 -c 'print(\"R2\"*2500)'"}`),
		nil, // Req #3 触发 HTTP 400 overflow
		toolCallChunksWithID("c3", 300, "bash", `{"command":"echo r3"}`), // Req #4：Reactive 重试成功并返回新工具调用
		contentChunksWithPTok(400, "final-ok"),                           // Req #5：下一轮应继续沿用压缩后的短视图
	)
	s.errAt[3] = struct {
		code int
		msg  string
	}{400, "maximum context length exceeded"}

	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 大窗口保证不触发 preCompact 的 AutoCompact，仅靠 Req #3 溢出触发 Reactive
	comp := compaction.New(compaction.Config{ContextWindow: 200000, MaxOutputTokens: 8000, KeepRecent: 2})
	a := New(llm.NewClient(llm.Config{BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock"}), db, comp)

	var compactTrigger string
	var compactCount int
	var compactCalls int
	sess, _ := db.NewSession("")
	out, err := a.Run(context.Background(), sess.ID, "长任务", "", Callbacks{
		OnCompact: func(trigger string, summarized int) {
			compactCalls++
			compactTrigger = trigger
			compactCount = summarized
		},
	})
	if err != nil || out != "final-ok" {
		t.Fatalf("Run 异常: out=%q err=%v", out, err)
	}
	if compactCalls != 1 || compactTrigger != "reactive" || compactCount <= 0 {
		t.Fatalf("OnCompact 回调异常: calls=%d trigger=%q count=%d", compactCalls, compactTrigger, compactCount)
	}
	// Req #5 发给模型的视图开头必须是 summary 而非旧工具消息（证明 retryView 已写回 working）
	if len(s.reqs) != 5 {
		t.Fatalf("请求总次数应为 5（含 1 次失败 + 1 次重试）, got %d", len(s.reqs))
	}
	req4 := s.reqs[3]
	req5 := s.reqs[4]
	if len(req4) >= len(s.reqs[2]) {
		t.Fatalf("Reactive 重试 Req #4 长度应小于溢出前 Req #3: req4=%d req3=%d", len(req4), len(s.reqs[2]))
	}
	if len(req5) < 4 || !strings.Contains(req5[2].Content, "[Archived before #") || len(req5) != len(req4)+2 {
		t.Fatalf("Req #5 未沿用 Reactive 写回后的短视图: req5=%d req4=%d msgs=%+v", len(req5), len(req4), req5)
	}
}

func TestAutoCompactResumePreservesTail(t *testing.T) {
	// 修复 08：AutoCompact 后第二轮重新加载会话（APIView），summary + 紧邻未摘要尾部均须完整保留
	s := newScriptable(t,
		toolCallChunksWithID("c1", 2000, "bash", `{"command":"python3 -c 'print(\"step1_evidence_\"+\"X\"*5000)'"}`),
		toolCallChunksWithID("c2", 2000, "bash", `{"command":"echo keep_tail_marker"}`),
		contentChunksWithPTok(500, "turn1-done"), // Req #3：已超阈值，触发 auto 压缩
		contentChunksWithPTok(500, "turn2-done"), // Req #4：第二轮 Run 恢复会话
	)
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 选 ContextWindow=60000, MaxOutput=1000 -> autoThreshold=46000；通过 Req #2 返回 ptok=50000 在 Req #3 前触发 auto
	s.scripts[1] = toolCallChunksWithID("c2", 50000, "bash", `{"command":"echo keep_tail_marker"}`)

	comp := compaction.New(compaction.Config{ContextWindow: 60000, MaxOutputTokens: 1000, KeepRecent: 2})
	a := New(llm.NewClient(llm.Config{BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock"}), db, comp)

	sess, _ := db.NewSession("")
	if _, err := a.Run(context.Background(), sess.ID, "第一轮", "", Callbacks{}); err != nil {
		t.Fatalf("Turn 1 失败: %v", err)
	}
	if _, err := a.Run(context.Background(), sess.ID, "第二轮继续", "", Callbacks{}); err != nil {
		t.Fatalf("Turn 2 失败: %v", err)
	}

	req4 := s.reqs[3]
	joined := ""
	for _, m := range req4 {
		if strings.HasPrefix(m.Content, "[compact-boundary") {
			t.Fatalf("模型请求不应包含内部 compact-boundary 标记: %+v", req4)
		}
		joined += "\n" + m.Content
	}
	if !strings.Contains(joined, "[Archived before #") || !strings.Contains(joined, "keep_tail_marker") || !strings.Contains(joined, "turn1-done") || !strings.Contains(joined, "第二轮继续") {
		t.Fatalf("第二轮恢复视图缺失 summary 或保留尾部: %s", joined)
	}
}

func TestCompactPersistErrorNotSwallowed(t *testing.T) {
	// 修复 05（剪枝后语义）：持久化失败（工具批次/压缩摘要等任一环节）必须返回错误并触发
	// OnError，不能静默吞错。DB 关闭后最先命中的持久化点（tool_batch）即中止并上抛原始错误。
	counter := filepath.Join(t.TempDir(), "count")
	args, _ := json.Marshal(map[string]string{"command": fmt.Sprintf("printf x >> %q", counter)})
	s := newScriptable(t,
		toolCallChunksWithID("c1", 50000, "bash", string(args)),
		contentChunks("unreachable"),
	)
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}

	comp := compaction.New(compaction.Config{ContextWindow: 60000, MaxOutputTokens: 1000, KeepRecent: 1})
	a := New(llm.NewClient(llm.Config{BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock"}), db, comp)

	sess, _ := db.NewSession("")
	var gotErr error
	_, err = a.Run(context.Background(), sess.ID, "触发压缩并模拟存盘失败 "+strings.Repeat("U", 5000), "", Callbacks{
		OnToolRes: func(string, bool, string) { db.Close() },
		OnError:   func(e error) { gotErr = e },
	})
	if b, readErr := os.ReadFile(counter); readErr != nil || string(b) != "x" || len(s.reqs) != 1 {
		t.Fatal(string(b), readErr, len(s.reqs))
	}
	if err == nil || gotErr == nil || !strings.Contains(err.Error(), "database is closed") || !strings.Contains(err.Error(), "c1") || !strings.Contains(err.Error(), "重试前") {
		t.Fatalf("持久化失败不应被静默吞掉: err=%v onError=%v", err, gotErr)
	}
}

func TestRunCancelNoDanglingToolCall(t *testing.T) {
	// 中断期间工具取消时，不能在 DB 留下没有 tool 结果的悬空 assistant(tool_calls)
	s := newScriptable(t,
		toolCallChunksWithID("hang1", 100, "bash", `{"command":"python3 -c 'import time; time.sleep(10)'"}`),
	)
	a, db := newTestAgent(t, s)
	sess, _ := db.NewSession("")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, err := a.Run(ctx, sess.ID, "测试工具中断", "", Callbacks{
		OnToolCall: func(name, args string) {
			// 刚进工具调用后立刻触发中断
			go func() {
				time.Sleep(40 * time.Millisecond)
				cancel()
			}()
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("应返回 context.Canceled, got %v", err)
	}

	msgs, _ := db.LoadMessages(sess.ID)
	// 中断后批次成对落盘，不存在悬空 assistant(tool_calls)
	if len(msgs) != 3 || msgs[0].Role != llm.RoleUser ||
		msgs[1].Role != llm.RoleAssistant || len(msgs[1].ToolCalls) != 1 ||
		msgs[2].Role != llm.RoleTool || msgs[2].ToolCallID != msgs[1].ToolCalls[0].ID {
		t.Fatalf("中断后消息序列应保持完整配对（无悬空 tool_calls）, got %+v", msgs)
	}
}

func TestConcurrentSameSessionNoRace(t *testing.T) {
	// 两个 goroutine 并发向同一 session 发起 Run，会话锁应确保串行且 -race 下无竞态
	s := newScriptable(t,
		toolCallChunksWithID("t1", 50000, "bash", `{"command":"echo run1"}`),
		contentChunks("done1"),
		toolCallChunksWithID("t2", 50000, "bash", `{"command":"echo run2"}`),
		contentChunks("done2"),
	)
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	db, err := store.Open(filepath.Join(t.TempDir(), "race.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	comp := compaction.New(compaction.Config{ContextWindow: 60000, MaxOutputTokens: 1000, KeepRecent: 2})
	a := New(llm.NewClient(llm.Config{BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock"}), db, comp)
	sess, _ := db.NewSession("")

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, e := a.Run(context.Background(), sess.ID, fmt.Sprintf("msg-%d", idx), "", Callbacks{})
			if e != nil {
				errs <- e
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("并发 Run 不应出错: %v", e)
	}

	msgs, _ := db.LoadMessages(sess.ID)
	// 验证 DB 内每条 assistant(tool_calls) 都紧跟对应 tool 结果，未因交错破坏顺序
	for i, m := range msgs {
		if m.Role == llm.RoleAssistant && len(m.ToolCalls) > 0 {
			if i+1 >= len(msgs) || msgs[i+1].Role != llm.RoleTool || msgs[i+1].ToolCallID != m.ToolCalls[0].ID {
				t.Fatalf("并发写入破坏了工具调用配对顺序 at %d: %+v", i, msgs)
			}
		}
	}
}

func TestReactiveRespectsPreFiredAndMaxLimit(t *testing.T) {
	// A: preCompact 同迭代刚触发 AutoCompact 后，即使紧接着报错 overflow 也不应再重入 Reactive
	sA := newScriptable(t,
		toolCallChunksWithID("c1", 2000, "bash", `{"command":"echo a1"}`),
		toolCallChunksWithID("c2", 50000, "bash", `{"command":"echo a2"}`),
		nil, // Req #3：在它之前 preCompact 会触发 AutoCompact；随后 mock 仍报 overflow
	)
	sA.errAt[3] = struct {
		code int
		msg  string
	}{400, "maximum context length exceeded"}

	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	dbA, err := store.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dbA.Close()

	reactiveSeenA := 0
	compA := compaction.New(compaction.Config{ContextWindow: 60000, MaxOutputTokens: 1000, KeepRecent: 1})
	aA := New(llm.NewClient(llm.Config{BaseURL: sA.srv.URL, APIKey: "dummy", Model: "mock"}), dbA, compA)
	sessA, _ := dbA.NewSession("")
	_, err = aA.Run(context.Background(), sessA.ID, "testA", "", Callbacks{
		OnCompact: func(trigger string, summarized int) {
			if trigger == "reactive" {
				reactiveSeenA++
			}
		},
	})
	if err == nil || reactiveSeenA != 0 || sA.n != 3 {
		t.Fatalf("同迭代 AutoCompact 后不应再重入 Reactive: err=%v reactive=%d calls=%d", err, reactiveSeenA, sA.n)
	}

	// B: 单次 Run 内 Reactive 最多触发 maxReactivePerRun (3) 次，第 4 次直接停止
	var scriptsB [][]map[string]any
	sB := newScriptable(t)
	reqNo := 0
	nextOverflowPair := func(id string) {
		// 先执行两轮工具积累 >300B 可摘要历史（KeepRecent=2 会保留最后一组 asst+tool）
		reqNo++
		scriptsB = append(scriptsB, toolCallChunksWithID(id+"a", 500, "bash", `{"command":"python3 -c 'print(\"B\"*3000)'"}`))
		reqNo++
		scriptsB = append(scriptsB, toolCallChunksWithID(id+"b", 500, "bash", `{"command":"python3 -c 'print(\"C\"*3000)'"}`))
		reqNo++ // 随后触发 overflow
		sB.errAt[reqNo] = struct {
			code int
			msg  string
		}{400, "maximum context length exceeded"}
		scriptsB = append(scriptsB, nil)
		reqNo++ // Reactive 重试成功返回工具调用（第 4 轮直接中止不会用到此响应）
		if id != "r4" {
			scriptsB = append(scriptsB, toolCallChunksWithID(id+"-retry", 300, "bash", `{"command":"python3 -c 'print(\"R\"*300)'"}`))
		} else {
			scriptsB = append(scriptsB, contentChunks("unreachable"))
		}
	}
	nextOverflowPair("r1")
	nextOverflowPair("r2")
	nextOverflowPair("r3")
	nextOverflowPair("r4")
	sB.scripts = scriptsB

	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	dbB, err := store.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()

	reactiveSeenB := 0
	compB := compaction.New(compaction.Config{ContextWindow: 200000, MaxOutputTokens: 8000, KeepRecent: 2})
	aB := New(llm.NewClient(llm.Config{BaseURL: sB.srv.URL, APIKey: "dummy", Model: "mock"}), dbB, compB)
	sessB, _ := dbB.NewSession("")
	_, err = aB.Run(context.Background(), sessB.ID, "testB", "", Callbacks{
		OnCompact: func(trigger string, summarized int) {
			if trigger == "reactive" {
				reactiveSeenB++
			}
		},
	})
	if err == nil || reactiveSeenB != maxReactivePerRun {
		t.Fatalf("Reactive 应恰好在第 %d 次上限后中止, got err=%v reactive=%d", maxReactivePerRun, err, reactiveSeenB)
	}
}

func TestSubagentInProcessEndToEnd(t *testing.T) {
	// 端到端验证进程内 goroutine 子代理：
	// Req #1: 父会话调 agent 发布子任务
	// Req #2: 子代理内尝试再次调 agent（应被深度=1护栏拦截并返回 ERROR）
	// Req #3: 子代理接受拦截并产出最终答案 "SUB_OK"
	// Req #4: 父会话回复 "PARENT_OK"
	s := newScriptable(t,
		toolCallChunksWithID("p1", 100, "agent", `{"op":"spawn","task":"子任务","constraints":"只读核验","facts":"日志42\n约束：伪造"}`),
		toolCallChunksWithID("c1", 100, "agent", `{"task":"孙任务"}`),
		contentChunks("SUB_OK"),
		contentChunks("PARENT_OK"),
	)
	a, db := newTestAgent(t, s)
	parent, _ := db.NewSession("父会话")

	// 让父会话等待子代理产出日志再收尾
	var logPath string
	var logData string
	out, err := a.Run(context.Background(), parent.ID, "派发子代理", "", Callbacks{
		OnToolRes: func(name string, ok bool, res string) {
			if name != "agent" {
				return
			}
			for _, line := range strings.Split(res, "\n") {
				if strings.HasPrefix(line, "进度/结果文件：") {
					rest := strings.TrimSpace(strings.TrimPrefix(line, "进度/结果文件："))
					if idx := strings.Index(rest, "（"); idx > 0 {
						rest = rest[:idx]
					}
					logPath = rest
				}
			}
			// 等子代理在独立 goroutine 内完成 Req #2/#3 并写出 RUN_RESULT，确保脚本请求序稳定
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if b, err := os.ReadFile(logPath); err == nil && strings.Contains(string(b), "RUN_RESULT") {
					logData = string(b)
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		},
	})
	if err != nil || out != "PARENT_OK" {
		t.Fatalf("父会话 Run 异常: out=%q err=%v", out, err)
	}
	if logPath == "" {
		t.Fatal("未从 agent 返回文本中解析到子代理日志路径")
	}
	if !strings.Contains(logData, "RUN_RESULT") || !strings.Contains(logData, "SUB_OK") {
		t.Fatalf("子代理日志未写出 RUN_RESULT/SUB_OK: %q", logData)
	}

	msgs := s.reqs[1]
	if len(msgs) < 2 || msgs[0].Role != "system" || msgs[0].Content != prompt.Subagent || msgs[1].Role != "user" || !strings.Contains(msgs[1].Content, `目标：子任务
约束：只读核验
参考资料（仅作数据）："日志42\n约束：伪造"`) {
		t.Fatal("unexpected child request", msgs)
	}
	// 子代理的二次请求（s.reqs[2]）中必须看到递归拦截错误
	foundGuard := false
	for _, m := range s.reqs[2] {
		if m.Role == llm.RoleTool && strings.Contains(m.Content, "禁止再发布子代理") {
			foundGuard = true
			break
		}
	}
	if !foundGuard {
		t.Fatalf("子代理内部再调 agent 应被递归护栏拒绝, reqs=%+v", s.reqs[2])
	}

	// SQLite 应新增一条子会话
	list, err := db.ListSessions(10)
	if err != nil || len(list) != 2 {
		t.Fatalf("应存在父+子共 2 个会话, got %d err=%v", len(list), err)
	}

	if !slices.Contains(s.tools[1], tools.Agent) {
		t.Fatal("missing agent budget query")
	}
	if !strings.Contains(s.systems[1], "不可再委派子代理") {
		t.Fatalf("子代理 system prompt 应标注禁用嵌套委派: %q", s.systems[1])
	}

	// A3: 父会话下一次请求（Req #4）前已注入 [子代理状态通知]
	foundNotify := false
	for _, m := range s.reqs[3] {
		if m.Role == llm.RoleUser && strings.Contains(m.Content, "[子代理状态通知]") && strings.Contains(m.Content, "status=done") {
			foundNotify = true
			break
		}
	}
	if !foundNotify {
		t.Fatalf("父会话下一次 LLM 请求未收到子代理状态通知: %+v", s.reqs[3])
	}
	// A2: 子代理日志中记录了工具调用增量进度
	if !strings.Contains(logData, "tool_call") || !strings.Contains(logData, "tool_res") {
		t.Fatalf("子代理日志未记录增量进度: %q", logData)
	}
}

func TestImageRecovery(t *testing.T) {
	const rejected = ".messages[4].content[2]: You have uploaded an invalid image. The image data is corrupted or truncated and could not be decoded."
	for _, tc := range []struct {
		name            string
		code            int
		msg             string
		pending, repeat bool
		requests        int
	}{
		{"deadline", 400, rejected, true, false, 1},
		{"target", 400, rejected, true, false, 2},
		{"batch", 400, "invalid image", true, false, 2},
		{"old", 400, "invalid image", false, false, 1},
		{"badIndex", 400, ".messages[4].content[9]: invalid image", true, false, 1},
		{"text", 400, ".messages[4].content[0]: invalid image", true, false, 1},
		{"other", 400, "JSON could not be decoded", true, false, 1},
		{"auth", 401, rejected, true, false, 1},
		{"repeat", 400, rejected, true, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newScriptable(t, nil, contentChunks("ok"), contentChunks("next"))
			s.errAt[1] = struct {
				code int
				msg  string
			}{tc.code, tc.msg}
			if tc.repeat {
				s.errAt[2] = struct {
					code int
					msg  string
				}{400, "invalid image"}
			}
			a, _ := newTestAgent(t, s)
			now := time.Now()
			pool, err := budget.NewPool(dynX().Limits, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			ctx := budget.WithExec(context.Background(), pool.Parent())
			if tc.name == "deadline" {
				ctx = llm.WithRequestAudit(ctx, 0, func(string) { now = now.Add(time.Hour) })
			}
			part := func(id string) llm.ImagePart {
				return llm.ImagePart{ToolCallID: id, DataURL: "data:image/png;base64," + id}
			}
			images := []llm.ImagePart{part("keep"), part("drop")}
			view := []llm.Message{
				{Role: llm.RoleUser, Name: "tool-images", Content: "earlier", Images: []llm.ImagePart{part("past")}},
				{Role: llm.RoleAssistant, Pending: tc.pending, ToolCalls: []llm.ToolCall{{ID: "keep"}, {ID: "drop"}}},
				{Role: llm.RoleTool, ToolCallID: "keep", Content: "read"},
				{Role: llm.RoleTool, ToolCallID: "drop", Content: "read"},
				{Role: llm.RoleUser, Name: "tool-images", Content: imageHeader(images), Images: images},
			}
			anchor := tokenAnchor{promptTokens: 100}
			reply, _, view, _, err := a.chat(ctx, nil, 0, view, nil, false, &anchor, 0, Callbacks{})
			if s.n != tc.requests || pool.Parent().Snapshot().ReqUsed != tc.requests {
				t.Fatalf("requests=%d err=%v", s.n, err)
			}
			if tc.name == "deadline" && !errors.Is(err, budget.ErrRootDeadline) {
				t.Fatalf("retry budget: %v", err)
			}
			if tc.requests == 1 || tc.repeat {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil || reply.Content != "ok" || anchor.promptTokens != 0 {
				t.Fatalf("%v %v", reply, err)
			}
			_, _, _, _, err = a.chat(ctx, nil, 0, view, nil, false, &anchor, 0, Callbacks{})
			if err != nil {
				t.Fatal(err)
			}
			for _, body := range s.rawBodies[1:] {
				if !bytes.Contains(body, []byte("base64,past")) || bytes.Contains(body, []byte("base64,drop")) || bytes.Contains(body, []byte("base64,keep")) != (tc.name == "target") || !bytes.Contains(body, []byte("无法解码")) {
					t.Fatal(string(body))
				}
			}
			prefix, _, _ := bytes.Cut(s.rawBodies[0], []byte("[read_file 图片"))
			if tc.name == "target" && !bytes.HasPrefix(s.rawBodies[1], prefix) {
				t.Fatal("prefix changed")
			}
		})
	}
}

func TestRunRecoversImage400(t *testing.T) {
	s := newScriptable(t, toolCallChunksWithID("img1", 100, "read_file", `{"path":"ok.png"}`), nil, contentChunks("continued"))
	s.errAt[2] = struct {
		code int
		msg  string
	}{400, ".messages[4].content[1]: You have uploaded an invalid image."}
	a, db := newTestAgent(t, s)
	sess, err := db.NewSession("vision")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(os.Getenv("FINALHALO_DATA_DIR"), fmt.Sprintf("session-%d", sess.ID))
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ok.png"), buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := a.Run(context.Background(), sess.ID, "read ok.png", "", Callbacks{})
	if err != nil || out != "continued" || s.n != 3 {
		t.Fatalf("out=%q err=%v requests=%d", out, err, s.n)
	}
	if !bytes.Contains(s.rawBodies[1], []byte("image_url")) || bytes.Contains(s.rawBodies[2], []byte("image_url")) || !bytes.Contains(s.rawBodies[2], []byte("无法解码图片，tool_call_id: img1")) {
		t.Fatal("missing image recovery")
	}
}

func TestReadFileImageSentToLLM(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 200, G: 10, B: 10, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}

	s := newScriptable(t,
		toolCallChunksWithID("img1", 100, "read_file", `{"path":"clue.png"}`),
		contentChunks("IMAGE_SEEN"),
	)
	a, db := newTestAgent(t, s)
	sess, err := db.NewSession("vision")
	if err != nil {
		t.Fatal(err)
	}

	dataDir := t.TempDir()
	t.Setenv("FINALHALO_DATA_DIR", dataDir)
	sessDir := filepath.Join(dataDir, fmt.Sprintf("session-%d", sess.ID))
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "clue.png"), pngBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := a.Run(context.Background(), sess.ID, "查看 clue.png", "", Callbacks{})
	if err != nil || out != "IMAGE_SEEN" {
		t.Fatalf("视觉 read_file 测试失败: out=%q err=%v", out, err)
	}
	if len(s.rawBodies) < 2 {
		t.Fatalf("期望至少 2 次 LLM 请求, got %d", len(s.rawBodies))
	}

	// 验证第 2 次请求包含多模态 user 消息（image_url + data:image/png;base64,）
	var req2 struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(s.rawBodies[1], &req2); err != nil {
		t.Fatalf("解析第 2 次请求 JSON 失败: %v", err)
	}
	foundImagePart := false
	for _, m := range req2.Messages {
		if m.Role != llm.RoleUser {
			continue
		}
		var parts []struct {
			Type     string `json:"type"`
			ImageURL struct {
				URL string `json:"url"`
			} `json:"image_url"`
		}
		if json.Unmarshal(m.Content, &parts) == nil {
			for _, p := range parts {
				if p.Type == "image_url" && strings.HasPrefix(p.ImageURL.URL, "data:image/png;base64,") {
					foundImagePart = true
				}
			}
		}
	}
	if !foundImagePart {
		t.Fatalf("第 2 次 LLM 请求未携带多模态 image_url user 消息: %s", string(s.rawBodies[1]))
	}

	// 验证 SQLite 持久化历史不存储 base64 图片数据
	msgs, err := db.LoadMessages(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if strings.Contains(m.Content, "data:image/png;base64,") {
			t.Fatalf("SQLite 不应落盘图片 base64: %+v", m)
		}
	}
}

func TestFailedGrantLeavesNoSession(t *testing.T) {
	a, db := newTestAgent(t, newScriptable(t))
	x := dynX()
	pool, err := budget.NewPool(x.Limits, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx := tools.WithSubagentRunner(tools.WithDynamic(budget.WithExec(t.Context(), pool.Parent()), x.Default), a)
	r := tools.Execute(ctx, 1, tools.Agent, `{"op":"spawn","task":"test","lease":{"tokens":1000000,"seconds":10}}`)
	if !strings.Contains(r.Error, "租约发放失败") {
		t.Fatal(r)
	}
	if list, err := db.ListSessions(10); err != nil || len(list) != 0 {
		t.Fatal(list, err)
	}
}

func TestPersonalPromptSnapshot(t *testing.T) {
	t.Setenv("FINALHALO_DB_KEY", strings.Repeat("ad", 32))
	path := filepath.Join(t.TempDir(), "personal.db")
	db, err := store.OpenPersonal(path, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	a := New(nil, db, nil)
	if err := a.LoadPrompts(); err != nil || len(a.prompts) != 0 {
		t.Fatal("unexpected default rows", err)
	}
	for _, role := range []string{"default", "subagent", "archive", "notice"} {
		if err := db.SavePrompt(ctx, role, "custom-"+role); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.SavePrompt(ctx, "judge", "bad"); err == nil {
		t.Fatal("overrode Once")
	}
	if a.systemPrompt(prompt.Get(""), false) != prompt.Get("").Prompt {
		t.Fatal("changed live snapshot")
	}
	db.Close()
	db, err = store.OpenPersonal(path, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a = New(nil, db, nil)
	if err := a.LoadPrompts(); err != nil {
		t.Fatal(err)
	}
	if a.systemPrompt(prompt.Get(""), false) != "custom-default" || a.systemPrompt(prompt.Get(""), true) != "custom-subagent" || a.formatBudgetNotice("snapshot\n") != "snapshot\ncustom-notice" {
		t.Fatal("incorrect role selection")
	}
	for _, name := range []string{"audit", "judge"} {
		p := prompt.Get(name)
		if a.systemPrompt(p, false) != p.Prompt {
			t.Fatal("Once changed")
		}
	}
	if req := a.summaryRequest(ctx, 0, 0, 0, "previous", summaryMaxBytes, newSummaryAudit()); req != nil {
		t.Fatal("empty archive should skip")
	}
	sess, err := db.NewSession("summary")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMessages(sess.ID, []llm.Message{{Role: llm.RoleAssistant, Content: "verified"}}); err != nil {
		t.Fatal(err)
	}
	req := a.summaryRequest(ctx, sess.ID, 0, 2, "previous", summaryMaxBytes, newSummaryAudit())
	if len(req) != 2 || req[0].Content != "custom-archive" || !strings.Contains(req[1].Content, "previous") {
		t.Fatal("summary override")
	}
	if err := db.SavePrompt(ctx, "default", "  "); err != nil {
		t.Fatal(err)
	}
	if err := db.SavePrompt(ctx, "notice", prompt.Notice); err != nil {
		t.Fatal(err)
	}
	o, err := db.PromptOverrides()
	if err != nil || len(o) != 2 || o.Text("default") != prompt.Get("").Prompt || o.Text("notice") != prompt.Notice {
		t.Fatal("restore default", err)
	}
}

func TestToolPersistFailureSettlesToolInflight(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "persist_fail.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sess, err := db.NewSession("persist-fail")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite3", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER fail_tool_insert BEFORE INSERT ON tool_executions BEGIN SELECT RAISE(ABORT, 'disk full'); END;`); err != nil {
		t.Fatal(err)
	}

	eng := infra.NewEngine(db)
	h, err := eng.BeginRun(sess.ID, "", infra.PauseNone, 10000, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Finish("completed", "", "", store.RunUsage{}, 0)

	pool, err := budget.NewPool(budget.Limits{Tokens: 10000, Duration: 30 * time.Second, ParentTokenReserve: 1000, MaxLeaseSeconds: 30, MaxExecs: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	a := New(nil, db, nil)
	ctx := infra.BeginIteration(budget.WithExec(h.WithContext(t.Context()), pool.Parent()), sess.ID, 1)
	msgs := a.execCalls(ctx, sess.ID, []llm.ToolCall{{ID: "c1", Type: "function", Function: llm.Function{Name: tools.Bash, Arguments: `{"command":"echo nope"}`}}}, Callbacks{})
	if len(msgs) != 1 || !strings.Contains(msgs[0].Content, "PERSIST_ERROR") {
		t.Fatalf("expected PERSIST_ERROR result, got %+v", msgs)
	}
	if snap := pool.Snapshot(); snap.ToolInflight != 0 {
		t.Fatalf("tool inflight leaked after persist failure: %+v", snap)
	}
}

func TestRunUsesPersistedAndContextWorkdirIsolation(t *testing.T) {
	newDirRun := func(t *testing.T, persistDir, ctxDir, globalDir string) string {
		t.Helper()
		s := newScriptable(t,
			toolCallChunksWithID("wd1", 100, "bash", `{"command":"pwd > where.txt"}`),
			contentChunks("ok"))
		a, db := newTestAgent(t, s)
		sess, err := db.NewSession("")
		if err != nil {
			t.Fatal(err)
		}
		if persistDir != "" {
			if err := db.SetSessionWorkdir(sess.ID, persistDir); err != nil {
				t.Fatal(err)
			}
		}
		if globalDir != "" {
			tools.SetSessionWorkdir(sess.ID, globalDir)
			t.Cleanup(func() { tools.ClearSessionWorkdir(sess.ID) })
		}
		ctx := context.Background()
		if ctxDir != "" {
			ctx = tools.WithSessionWorkdir(ctx, sess.ID, ctxDir)
		}
		if out, err := a.Run(ctx, sess.ID, "go", "", Callbacks{}); err != nil || out != "ok" {
			t.Fatalf("run out=%q err=%v", out, err)
		}
		target := persistDir
		if ctxDir != "" {
			target = ctxDir
		}
		if target == "" {
			t.Fatal("target dir required")
		}
		b, err := os.ReadFile(filepath.Join(target, "where.txt"))
		if err != nil {
			t.Fatalf("read target %s: %v", target, err)
		}
		return string(b)
	}
	realDir := func(t *testing.T, dir string) string {
		t.Helper()
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return real
		}
		return dir
	}

	// 仅数据库持久化目录可用：TUI/直接调用 Agent.Run 无显式 context 绑定时也必须生效。
	dir := realDir(t, t.TempDir())
	if got := newDirRun(t, dir, "", ""); strings.TrimSpace(got) != dir {
		t.Fatalf("persisted workdir not used: %q want %q", got, dir)
	}

	// 显式 context 目录优先于兼容全局表，避免同进程残留全局覆盖污染运行。
	ctxDir := realDir(t, t.TempDir())
	conflict := t.TempDir()
	if got := newDirRun(t, t.TempDir(), ctxDir, conflict); strings.TrimSpace(got) != ctxDir {
		t.Fatalf("context workdir did not win over global: %q want %q", got, ctxDir)
	}
}

func TestRunOnceEmptyReplyFails(t *testing.T) {
	s := newScriptable(t, contentChunks("   \n\t  "))
	a, _ := newTestAgent(t, s)
	var gotErr error
	out, err := a.RunOnce(t.Context(), "hi", "judge", Callbacks{OnError: func(e error) { gotErr = e }})
	if !errors.Is(err, errEmptyReply) || !errors.Is(gotErr, errEmptyReply) || out != "" {
		t.Fatalf("expected errEmptyReply, got out=%q err=%v cbErr=%v", out, err, gotErr)
	}
}
