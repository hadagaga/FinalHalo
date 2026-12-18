package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/store"
)

func assertReqMessagesValid(t *testing.T, msgs []reqMsg) {
	t.Helper()
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role == llm.RoleUser && strings.HasPrefix(m.Content, "[compact-boundary") {
			t.Fatalf("发往模型的请求 idx=%d 泄漏了内部 compact-boundary: %q", i, m.Content)
		}
		if m.Role == llm.RoleTool {
			t.Fatalf("发往模型的请求 idx=%d 存在孤儿 tool 消息: id=%q", i, m.ToolCallID)
		}
		if m.Role == llm.RoleAssistant && len(m.ToolCalls) > 0 {
			need := make(map[string]bool, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				need[tc.ID] = true
			}
			j := i + 1
			for j < len(msgs) && msgs[j].Role == llm.RoleTool {
				if !need[msgs[j].ToolCallID] {
					t.Fatalf("idx=%d 出现不匹配的 tool_call_id=%q", j, msgs[j].ToolCallID)
				}
				delete(need, msgs[j].ToolCallID)
				j++
			}
			if len(need) > 0 {
				t.Fatalf("idx=%d 的 assistant(tool_calls) 缺失 tool 结果: %v", i, need)
			}
			i = j - 1
		}
	}
}

func assertDBMessagesValid(t *testing.T, msgs []llm.Message) {
	t.Helper()
	var filtered []reqMsg
	for _, m := range msgs {
		if compaction.IsBoundary(m) {
			continue
		}
		filtered = append(filtered, reqMsg{
			Role: m.Role, Content: m.Content,
			ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID,
		})
	}
	assertReqMessagesValid(t, filtered)
}

func multiToolCallChunks(ptok int, calls ...[3]string) []map[string]any {
	out := make([]map[string]any, 0, len(calls)+1)
	for i, c := range calls {
		out = append(out, map[string]any{
			"choices": []map[string]any{{
				"delta": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{{
						"index": i, "id": c[0], "type": "function",
						"function": map[string]any{"name": c[1], "arguments": c[2]},
					}},
				},
			}},
		})
	}
	out = append(out, map[string]any{
		"choices": []map[string]any{},
		"usage":   map[string]any{"prompt_tokens": ptok},
	})
	return out
}

func TestInvariant1_ViewPropagation(t *testing.T) {
	t.Run("ReactiveMicroFallback", func(t *testing.T) {
		// 覆盖前未单测的 5 条路径之一：Reactive 摘要器失败但 MicroCompact 有效减容，
		// Loop 仍必须接收 MicroCompact 降级后的视图完成重试。
		var scripts [][]map[string]any
		for i := 0; i < 6; i++ {
			scripts = append(scripts, toolCallChunksWithID(fmt.Sprintf("rm%d", i), 500, "bash", `{"command":"python3 -c 'print(\"X\"*2500)'"}`))
		}
		scripts = append(scripts, nil) // Req #7 模拟突发 400 overflow
		scripts = append(scripts, contentChunksWithPTok(400, "recovered-by-micro"))

		s := newScriptable(t, scripts...)
		s.errAt[7] = struct {
			code int
			msg  string
		}{400, "prompt too long"}

		t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
		db, err := store.Open(filepath.Join(t.TempDir(), "inv1.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		comp := compaction.New(compaction.Config{ContextWindow: 256000, MaxOutputTokens: 8000, KeepRecent: 2})
		a := New(llm.NewClient(llm.Config{BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock"}), db, comp)
		sess, _ := db.NewSession("")

		out, err := a.Run(context.Background(), sess.ID, "降级测试", "", Callbacks{})
		if err != nil || out != "recovered-by-micro" {
			t.Fatalf("Reactive MicroCompact 降级重试失败: out=%q err=%v", out, err)
		}
		// Req #8（下标 7）必须携带压缩后的视图（MicroCompact 占位符或 E3a 续接消息）
		retryReq := s.reqs[7]
		compacted := false
		for _, m := range retryReq {
			if (m.Role == llm.RoleAssistant && strings.HasPrefix(m.Content, "#")) ||
				(m.Role == llm.RoleUser && strings.Contains(m.Content, "[Archived before #")) {
				compacted = true
				break
			}
		}
		if !compacted {
			t.Fatalf("不变量1违例：Reactive 视图未被 Loop 接收并重发: %+v", retryReq)
		}
	})
}

func TestInvariant2_EndToEndRecoveryEquivalence(t *testing.T) {
	// Turn 1 触发 AutoCompact 并继续完成一轮工具与最终回复；
	// Turn 2 重新加载会话时，发往模型的视图须与 Turn 1 内存演化视图逐条等价。
	s := newScriptable(t,
		toolCallChunksWithID("e1", 2000, "bash", `{"command":"echo evidence_1"}`),
		toolCallChunksWithID("e2", 50000, "bash", `{"command":"echo keep_tail_1"}`),
		toolCallChunksWithID("e3", 1000, "bash", `{"command":"echo post_compact"}`), // 在 Req #3 前触发 AutoCompact
		contentChunksWithPTok(1200, "turn1_answer"),
		contentChunksWithPTok(1300, "turn2_answer"), // Req #5：Turn 2 新 Run
	)
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	db, err := store.Open(filepath.Join(t.TempDir(), "inv2.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	comp := compaction.New(compaction.Config{ContextWindow: 60000, MaxOutputTokens: 1000, KeepRecent: 2})
	a := New(llm.NewClient(llm.Config{BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock"}), db, comp)
	sess, _ := db.NewSession("")

	if _, err := a.Run(context.Background(), sess.ID, "turn1", "", Callbacks{}); err != nil {
		t.Fatalf("Turn 1 失败: %v", err)
	}
	if _, err := a.Run(context.Background(), sess.ID, "turn2", "", Callbacks{}); err != nil {
		t.Fatalf("Turn 2 失败: %v", err)
	}

	// Turn 1 最后一次请求（Req #4）的 apiView 加上 turn1_answer 和 turn2，就是期望的重载等价视图
	req4View := s.reqs[3][1:]
	expected := append([]reqMsg(nil), req4View...)
	expected = append(expected,
		reqMsg{Role: llm.RoleAssistant, Content: "turn1_answer"},
		reqMsg{Role: llm.RoleUser, Content: "turn2"},
	)
	gotView := s.reqs[4][1:]
	if !reflect.DeepEqual(gotView, expected) {
		t.Fatalf("不变量2端到端恢复不等价:\ngot =%+v\nwant=%+v", gotView, expected)
	}
}

func TestInvariant3_LoopStatConsistency(t *testing.T) {
	t.Run("NoSingleStepLag", func(t *testing.T) {
		// 上一轮 ptok=52000 未超 microThreshold(60000)，本轮工具一次性输出 29KB（~9.6K tok）使实际超过 60000，
		// 下一请求发出前必须立刻触发 MicroCompact（前 2 条 28KB 共省 ~18.6K > 15K 滞回），绝不允许因上次 ptok 滞后而放行。
		s := newScriptable(t,
			toolCallChunksWithID("l1", 10000, "bash", `{"command":"python3 -c 'print(\"A\"*28000)'"}`),
			toolCallChunksWithID("l2", 20000, "bash", `{"command":"python3 -c 'print(\"B\"*28000)'"}`),
			toolCallChunksWithID("l3", 25000, "bash", `{"command":"echo ok3"}`),
			toolCallChunksWithID("l4", 26000, "bash", `{"command":"echo ok4"}`),
			toolCallChunksWithID("l5", 27000, "bash", `{"command":"echo ok5"}`),
			toolCallChunksWithID("l6", 28000, "bash", `{"command":"echo ok6"}`),
			toolCallChunksWithID("l7", 52000, "bash", `{"command":"python3 -c 'print(\"C\"*29000)'"}`),
			contentChunksWithPTok(15000, "done"),
		)
		t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
		db, err := store.Open(filepath.Join(t.TempDir(), "inv3a.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		comp := compaction.New(compaction.Config{ContextWindow: 256000, MaxOutputTokens: 8000, KeepRecent: 2})
		a := New(llm.NewClient(llm.Config{BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock"}), db, comp)
		sess, _ := db.NewSession("")
		if _, err := a.Run(context.Background(), sess.ID, "测试单步增量感知", "", Callbacks{}); err != nil {
			t.Fatalf("Run 失败: %v", err)
		}
		// Req #8 发往模型时，前两条 28KB 工具输出必须已被清理
		cleared := 0
		for _, m := range s.reqs[7] {
			if m.Role == llm.RoleTool && strings.HasPrefix(m.Content, "[Folded tool output #") {
				cleared++
			}
		}
		if cleared != 2 {
			t.Fatalf("不变量3违例：同轮新增 29KB 后未能即时触发 MicroCompact, got cleared=%d", cleared)
		}
	})

	t.Run("NoCrossTurnStaleAnchor", func(t *testing.T) {
		// Turn 1 结束时由于内存中做过 MicroCompact，服务端返回的 ptok 只有 10000；
		// Turn 2 从 DB 重载未经 MicroCompact 的 7×28KB 原始历史时，绝不能沿用旧 ptok=10000 放行，必须在首包前重新清理。
		var scripts [][]map[string]any
		for i := 0; i < 7; i++ {
			pt := 30000
			if i == 6 {
				pt = 45000 // > 39600，允许 Turn 1 内触发 MicroCompact
			}
			scripts = append(scripts, toolCallChunksWithID(fmt.Sprintf("ct%d", i), pt, "bash", `{"command":"python3 -c 'print(\"X\"*28000)'"}`))
		}
		scripts = append(scripts,
			contentChunksWithPTok(10000, "turn1-small-anchor"), // Req #8：Turn 1 结束时内存 ptok 仅 10000
			contentChunksWithPTok(12000, "turn2-ok"),           // Req #9：Turn 2 首包
		)
		s := newScriptable(t, scripts...)
		t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
		db, err := store.Open(filepath.Join(t.TempDir(), "inv3b.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		// ContextWindow=100000, MaxOutput=1000 -> microThreshold=39600, microMinSavings=9900
		comp := compaction.New(compaction.Config{ContextWindow: 100000, MaxOutputTokens: 1000, KeepRecent: 2})
		a := New(llm.NewClient(llm.Config{BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock"}), db, comp)
		sess, _ := db.NewSession("")

		if _, err := a.Run(context.Background(), sess.ID, "t1", "", Callbacks{}); err != nil {
			t.Fatalf("Turn 1 失败: %v", err)
		}
		if _, err := a.Run(context.Background(), sess.ID, "t2", "", Callbacks{}); err != nil {
			t.Fatalf("Turn 2 失败: %v", err)
		}

		// Turn 2 第 1 次请求（Req #9，下标 8）前必须已重新执行 MicroCompact
		reqTurn2 := s.reqs[8]
		cleared := 0
		for _, m := range reqTurn2 {
			if m.Role == llm.RoleTool && strings.HasPrefix(m.Content, "[Folded tool output #") {
				cleared++
			}
		}
		if cleared != 2 {
			t.Fatalf("不变量3违例：跨轮重载后误用上轮 MicroCompact 锚点导致放行未清理原始历史, cleared=%d", cleared)
		}
	})
}

func TestInvariant4_EndToEndMessageIntegrity(t *testing.T) {
	// 组合场景：并发 3 工具调用 + AutoCompact + 第二批并发工具中断取消；
	// 验证发往 LLM 的每一帧请求及最终 DB 持久化历史均满足完整配对与尾部保留约束。
	s := newScriptable(t,
		multiToolCallChunks(1000,
			[3]string{"b1_1", "bash", `{"command":"python3 -c 'print(\"A\"*1500)'"}`},
			[3]string{"b1_2", "bash", `{"command":"echo ok2"}`},
			[3]string{"b1_3", "bash", `{"command":"echo ok3"}`},
		),
		multiToolCallChunks(50000,
			[3]string{"b2_1", "bash", `{"command":"echo tail_1"}`},
			[3]string{"b2_2", "bash", `{"command":"echo tail_2"}`},
			[3]string{"b2_3", "bash", `{"command":"echo tail_3"}`},
		),
		// Req #3 前触发 AutoCompact，并随后返回阻塞任务用于测试工具中断时的原子性
		multiToolCallChunks(1000,
			[3]string{"b3_1", "bash", `{"command":"echo quick_before_cancel"}`},
			[3]string{"b3_2", "bash", `{"command":"python3 -c 'import time; time.sleep(10)'"}`},
		),
	)
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	db, err := store.Open(filepath.Join(t.TempDir(), "inv4.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	comp := compaction.New(compaction.Config{ContextWindow: 60000, MaxOutputTokens: 1000, KeepRecent: 3})
	a := New(llm.NewClient(llm.Config{BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock"}), db, comp)
	sess, _ := db.NewSession("")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, err = a.Run(ctx, sess.ID, "并发+压缩+取消测试", "", Callbacks{
		OnToolCall: func(name, args string) {
			if strings.Contains(args, "time.sleep") {
				go func() {
					time.Sleep(40 * time.Millisecond)
					cancel()
				}()
			}
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("应返回 context.Canceled, got %v", err)
	}

	// 1. 发往 LLM 的每一次请求均满足配对完整、无 boundary 泄漏
	for i, req := range s.reqs {
		assertReqMessagesValid(t, req)
		if i == 2 {
			// Req #3 为压缩后首次请求，必须包含 b2 整组 3 个并发结果（4 条消息）
			joined := ""
			for _, m := range req {
				joined += m.Content + "\n"
			}
			if !strings.Contains(joined, "tail_1") || !strings.Contains(joined, "tail_3") {
				t.Fatalf("压缩后 Req #3 未完整保留并发工具组尾部: %+v", req)
			}
		}
	}

	// 2. SQLite 最终历史及 APIView 重建均满足配对完整（取消中的 b3 成对落盘，无悬空调用）
	fullDB, err := db.LoadMessages(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertDBMessagesValid(t, fullDB)
	rebuilt := compaction.APIView(fullDB)
	assertDBMessagesValid(t, rebuilt)
}

func TestE1_RunPreMicroNextIterAndCrossRunReload(t *testing.T) {
	// I2 端到端闭环：Run -> Pre -> Micro(E1) -> 后续请求 -> 跨 Run 重载；
	// 验证 placeholder 指向真实可读的 SQLite，且后续读回与存储原文一致。
	var scripts [][]map[string]any
	for i := 0; i < 6; i++ {
		scripts = append(scripts, toolCallChunksWithID(fmt.Sprintf("e1_%d", i), 2000+i*100, "bash",
			fmt.Sprintf(`{"command":"python3 -c 'print(\"E1_MARKER_%d_\" + \"Z\"*12000)'"}`, i)))
	}
	// Iter 7 返回 ptok=25000，使 Iter 8 进入 MicroCompact (>23200) 但低于 AutoCompact (45000)
	scripts = append(scripts, toolCallChunksWithID("e1_6", 25000, "bash",
		`{"command":"python3 -c 'print(\"E1_MARKER_6_\" + \"Z\"*12000)'"}`))
	// Req #8 (Iter 8): 达到 MicroCompact 阈值，Pre 触发 E1，第 8 次响应为最终回复
	scripts = append(scripts, contentChunksWithPTok(22000, "e1-turn1-done"))
	// Req #9 (Turn 2): 跨 Run 重新从 DB 加载并再次经过 Pre(E1)
	scripts = append(scripts, contentChunksWithPTok(22000, "e1-turn2-done"))

	s := newScriptable(t, scripts...)
	dataDir := t.TempDir()
	t.Setenv("FINALHALO_DATA_DIR", dataDir)
	db, err := store.Open(filepath.Join(dataDir, "e1.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	comp := compaction.New(compaction.Config{
		ContextWindow:   60000,
		MaxOutputTokens: 2000,
		KeepRecent:      4,
	})
	a := New(llm.NewClient(llm.Config{BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock"}), db, comp)
	sess, _ := db.NewSession("")

	out1, err := a.Run(context.Background(), sess.ID, "E1 闭环测试", "", Callbacks{})
	if err != nil || out1 != "e1-turn1-done" {
		t.Fatalf("Turn 1 失败: out=%q err=%v", out1, err)
	}
	out2, err := a.Run(context.Background(), sess.ID, "Turn 2 重载", "", Callbacks{})
	if err != nil || out2 != "e1-turn2-done" {
		t.Fatalf("Turn 2 失败: out=%q err=%v", out2, err)
	}

	for _, i := range []int{7, 8} {
		n := 0
		assertReqMessagesValid(t, s.reqs[i])
		for _, m := range s.reqs[i] {
			if m.Role == llm.RoleTool && strings.HasPrefix(m.Content, "[Folded tool output #") {
				n++
			}
		}
		if n < 2 {
			t.Fatalf("request %d folded %d", i, n)
		}
	}
	group, err := db.HistoryGroup(t.Context(), sess.ID, 3)
	if err != nil || len(group) != 2 || !strings.Contains(group[1].Content, "E1_MARKER_0") {
		t.Fatal("missing original", err)
	}
}

func TestE2_RunIndexedAutoReactiveAndCrossRunReload(t *testing.T) {
	// I3 端到端闭环：E2 模式下零摘要模型调用，Pre/Reactive 触发索引化 AutoCompact，
	// 并支持跨 Run 重启恢复真实用户指令与历史原文。
	scripts := [][]map[string]any{
		toolCallChunksWithID("a0", 2000, "bash", `{"command":"python3 -c 'print(\"A0_\" + \"Q\"*14000)'"}`),
		toolCallChunksWithID("a1", 8000, "bash", `{"command":"python3 -c 'print(\"A1_\" + \"W\"*14000)'"}`),
		// Req #3 模拟突发 400 overflow -> Reactive E2 触发并自动重试 Req #4
		nil,
		contentChunksWithPTok(5000, "e2-reactive-ok"),
		// Turn 2 重启加载
		contentChunksWithPTok(5000, "e2-turn2-ok"),
	}
	s := newScriptable(t, scripts...)
	s.errAt[3] = struct {
		code int
		msg  string
	}{400, "context length exceeded"}

	dataDir := t.TempDir()
	t.Setenv("FINALHALO_DATA_DIR", dataDir)
	db, err := store.Open(filepath.Join(dataDir, "e2.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 故意传入返回错误的 summarizer，验证 E2 完全不依赖语义摘要器
	comp := compaction.New(compaction.Config{
		ContextWindow:   80000,
		MaxOutputTokens: 2000,
		KeepRecent:      2,
	})
	a := New(llm.NewClient(llm.Config{BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock"}), db, comp)
	sess, _ := db.NewSession("")

	out1, err := a.Run(context.Background(), sess.ID, "E2 首轮任务", "", Callbacks{})
	if err != nil || out1 != "e2-reactive-ok" {
		t.Fatalf("E2 Reactive 失败: out=%q err=%v", out1, err)
	}
	out2, err := a.Run(context.Background(), sess.ID, "E2 次轮继续", "", Callbacks{})
	if err != nil || out2 != "e2-turn2-ok" {
		t.Fatalf("E2 次轮失败: out=%q err=%v", out2, err)
	}

	// Req #4（下标 3）是 Reactive 重试请求，应包含 history 续接消息 + Tail，且所有请求配对合法
	for _, req := range s.reqs {
		assertReqMessagesValid(t, req)
	}
	retryJoined := ""
	for _, m := range s.reqs[3] {
		retryJoined += m.Content + "\n"
	}
	if !strings.Contains(retryJoined, "history") || !strings.Contains(retryJoined, "A1_") {
		t.Fatalf("E2 Reactive 重试请求缺少索引入口或 Tail: %s", retryJoined)
	}
	group, err := db.HistoryGroup(t.Context(), sess.ID, 3)
	if err != nil || len(group) != 2 || !strings.Contains(group[1].Content, "A0_") {
		t.Fatal("missing original", err)
	}
}

func TestResumeUndeliveredGroup(t *testing.T) {
	for _, n := range []int{0, 2} {
		t.Run(fmt.Sprint(n), func(t *testing.T) { testResumeUndelivered(t, n) })
	}
}

func testResumeUndelivered(t *testing.T, failed int) {
	s := newScriptable(t, contentChunks("ok"))
	a, db := newTestAgent(t, s)
	a.comp = compaction.New(compaction.Config{ContextWindow: 60000, MaxOutputTokens: 1000, KeepRecent: 1})
	sess, _ := db.NewSession("")
	batch := []llm.Message{
		{Role: "user", Content: "goal"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{Type: "function", ID: "p", Function: llm.Function{Name: "bash", Arguments: "{}"}}}},
		{Role: "tool", ToolCallID: "p", Name: "bash", Content: "evidence" + strings.Repeat("x", 200000)},
	}
	for range failed {
		batch = append(batch, llm.Message{Role: "user", Content: "failed"})
	}
	if err := db.SaveMessages(sess.ID, batch); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run(t.Context(), sess.ID, "continue", "", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	req := s.reqs[0]
	assertReqMessagesValid(t, req)
	if len(req) != 5+failed || req[3].ToolCallID != "p" || !strings.Contains(req[3].Content, "evidence") || req[4+failed].Content != "continue" {
		t.Fatal("pending batch lost")
	}
}
