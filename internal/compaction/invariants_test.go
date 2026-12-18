package compaction

import (
	"context"
	"fmt"

	"reflect"
	"strings"
	"testing"

	"github.com/hadagaga/FinalHalo/internal/llm"
)

func assertValidToolPairs(t *testing.T, msgs []llm.Message) {
	t.Helper()
	pending := map[string]bool{}
	for i, m := range msgs {
		switch m.Role {
		case llm.RoleAssistant:
			if len(pending) > 0 {
				t.Fatalf("idx=%d 出现新 assistant 前仍有未配对 tool_calls: %v", i, pending)
			}
			for _, tc := range m.ToolCalls {
				pending[tc.ID] = true
			}
		case llm.RoleTool:
			if !pending[m.ToolCallID] {
				t.Fatalf("idx=%d 出现孤儿 tool 结果 (id=%q)", i, m.ToolCallID)
			}
			delete(pending, m.ToolCallID)
		default:
			if len(pending) > 0 {
				t.Fatalf("idx=%d (%s) 前仍有未配对 tool_calls: %v", i, m.Role, pending)
			}
		}
	}
	if len(pending) > 0 {
		t.Fatalf("序列末尾存在悬空 assistant(tool_calls): %v", pending)
	}
}

func mkToolPair(id, name, out string) []llm.Message {
	return []llm.Message{
		{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{{
				ID: id, Type: "function",
				Function: llm.Function{Name: name, Arguments: "{}"},
			}},
		},
		{Role: llm.RoleTool, ToolCallID: id, Name: name, Content: out},
	}
}

func assignIDs(msgs []llm.Message) []llm.Message {
	out := append([]llm.Message(nil), msgs...)
	for i := range out {
		out[i].ID = int64(i + 1)
	}
	return out
}

func TestInvariant2_ViewRecovery(t *testing.T) {
	ctx := context.Background()

	// 1. 单次 AutoCompact：内存视图 == APIView(DB + Added)
	var hist []llm.Message
	for i := 0; i < 6; i++ {
		hist = append(hist, mkUser(fmt.Sprintf("q%d", i)))
		hist = append(hist, mkToolPair(fmt.Sprintf("id%d", i), "bash", strings.Repeat("D", 3000))...)
	}
	hist = assignIDs(hist)
	c := New(Config{
		ContextWindow: 10000, MaxOutputTokens: 1000, KeepRecent: 4,
	})
	pr := c.Pre(ctx, hist, 0, 0)
	if !pr.Fired || len(pr.Added) != 1 {
		t.Fatalf("应触发 AutoCompact, got %+v", pr)
	}
	assertValidToolPairs(t, pr.Msgs)

	dbHist := append(append([]llm.Message(nil), hist...), pr.Added...)
	extra := []llm.Message{mkUser("turn2"), mkAsst("reply2")}
	gotReload := APIView(append(append([]llm.Message(nil), dbHist...), extra...))
	wantMem := append(append([]llm.Message(nil), pr.Msgs...), extra...)
	if !reflect.DeepEqual(gotReload, wantMem) {
		t.Fatalf("不变量2失败（单次压缩恢复不等价）:\ngot =%+v\nwant=%+v", gotReload, wantMem)
	}

	// 2. 链式二次 AutoCompact：在第一轮视图续写后再次压缩，DB 恢复仍等价
	mem2 := append([]llm.Message(nil), pr.Msgs...)
	var addedMid []llm.Message
	nextID := int64(len(dbHist) + 1)
	for i := 6; i < 12; i++ {
		pair := mkToolPair(fmt.Sprintf("id%d", i), "bash", strings.Repeat("E", 3000))
		pair[0].ID = nextID
		pair[1].ID = nextID + 1
		nextID += 2
		mem2 = append(mem2, pair...)
		addedMid = append(addedMid, pair...)
	}
	pr2 := c.Pre(ctx, mem2, 0, 0)
	if !pr2.Fired {
		t.Fatalf("第二轮应再次触发 AutoCompact")
	}
	assertValidToolPairs(t, pr2.Msgs)

	dbHist2 := append(append(append([]llm.Message(nil), dbHist...), addedMid...), pr2.Added...)
	gotReload2 := APIView(dbHist2)
	if !reflect.DeepEqual(gotReload2, pr2.Msgs) {
		t.Fatalf("不变量2失败（链式压缩恢复不等价）:\ngot =%+v\nwant=%+v", gotReload2, pr2.Msgs)
	}

	// 3. 仅 MicroCompact（非持久化）：从原始 DB 重载后重新执行 Pre 可重建等价视图
	var mHist []llm.Message
	for i := 0; i < 8; i++ {
		mHist = append(mHist, mkToolPair(fmt.Sprintf("m%d", i), "bash", strings.Repeat("M", 60000))...)
	}
	mHist = assignIDs(mHist)
	cMicroOnly := New(Config{ContextWindow: 256000, MaxOutputTokens: 8000, KeepRecent: 2})
	prM := cMicroOnly.Pre(ctx, mHist, 0, 0)
	if prM.MicroCleared == 0 || prM.Fired {
		t.Fatalf("应仅触发 MicroCompact, got cleared=%d fired=%v", prM.MicroCleared, prM.Fired)
	}
	rebuilt := cMicroOnly.Pre(ctx, APIView(mHist), 0, 0)
	if !reflect.DeepEqual(rebuilt.Msgs, prM.Msgs) {
		t.Fatalf("MicroCompact 重建逻辑视图不等价:\ngot =%+v\nwant=%+v", rebuilt.Msgs, prM.Msgs)
	}

	// 4. DB 历史在 AutoCompact 之前夹杂悬空 assistant(tool_calls)
	dangling := llm.Message{
		Role: llm.RoleAssistant,
		ToolCalls: []llm.ToolCall{{
			ID: "dead", Type: "function", Function: llm.Function{Name: "bash", Arguments: "{}"},
		}},
	}
	dirtyDB := assignIDs([]llm.Message{mkUser("old"), dangling, mkUser("tail"), mkAsst("final"), boundary(2)})
	cleaned := APIView(dirtyDB)
	assertValidToolPairs(t, cleaned)
	if len(cleaned) != 4 || cleaned[0].Content != "old" || cleaned[3].Content != "final" {
		t.Fatal(cleaned)
	}
}

func TestInvariant3_StatConsistency(t *testing.T) {
	ctx := context.Background()

	// 1. 高密度真实 inputTokens 处于紧急区（240000 > autoThreshold=235000）但静态字节较短：
	//    MicroCompact 仅清理 1 条旧输出后，估算绝不能蒸发，必须仍然触发 AutoCompact。
	var shortMsgs []llm.Message
	for i := 0; i < 6; i++ {
		shortMsgs = append(shortMsgs, mkToolPair(fmt.Sprintf("s%d", i), "bash", strings.Repeat("K", 2000))...)
	}
	shortMsgs = assignIDs(shortMsgs)
	c := New(Config{
		ContextWindow: 256000, MaxOutputTokens: 8000, KeepRecent: 2,
	})
	pr := c.Pre(ctx, shortMsgs, 240000, 0)
	if !pr.Fired {
		t.Fatalf("不变量3违例：紧急区微小 MicroCompact 后真实高负载丢失，未触发 AutoCompact: %+v", pr)
	}

	// 2. fixedOverhead（system + tools）必须计入压缩判断
	cMicro := New(Config{ContextWindow: 256000, MaxOutputTokens: 8000, KeepRecent: 2})
	var boundaryMsgs []llm.Message
	for i := 0; i < 8; i++ {
		boundaryMsgs = append(boundaryMsgs, mkToolPair(fmt.Sprintf("f%d", i), "bash", strings.Repeat("F", 19000))...)
	}
	boundaryMsgs = assignIDs(boundaryMsgs)
	if prNo := cMicro.Pre(ctx, boundaryMsgs, 0, 0); prNo.MicroCleared != 0 {
		t.Fatalf("不计 overhead 时应在 60K 门槛以下, got cleared=%d", prNo.MicroCleared)
	}
	if prWith := cMicro.Pre(ctx, boundaryMsgs, 0, 15000); prWith.MicroCleared == 0 {
		t.Fatalf("计入 overhead=15000 后应跨过 60K 门槛触发 MicroCompact")
	}
}

func TestInvariant4_MessageIntegrity(t *testing.T) {
	ctx := context.Background()

	var msgs []llm.Message
	msgs = append(msgs, mkUser("start "+strings.Repeat("U", 4000)))
	msgs = append(msgs, mkAsst("plan "+strings.Repeat("P", 4000)))
	msgs = append(msgs, mkToolPair("old1", "bash", strings.Repeat("A", 3000))...)
	msgs = append(msgs, mkToolPair("old_short", "read_file", "flag{keep_me_500b}")...)
	msgs = append(msgs, mkToolPair("old2", "python3", strings.Repeat("B", 3000))...)

	for i := 0; i < 4; i++ {
		msgs = append(msgs, mkToolPair("extra", "bash", "ok")...)
	}
	var calls []llm.ToolCall
	for i := 0; i < 10; i++ {
		calls = append(calls, llm.ToolCall{
			ID: fmt.Sprintf("batch-%d", i), Type: "function",
			Function: llm.Function{Name: "bash", Arguments: "{}"},
		})
	}
	msgs = append(msgs, llm.Message{Role: llm.RoleAssistant, ToolCalls: calls})
	for i := 0; i < 10; i++ {
		body := fmt.Sprintf("short-%d", i)
		if i < 5 {
			body = strings.Repeat("C", 1200)
		}
		msgs = append(msgs, llm.Message{Role: llm.RoleTool, ToolCallID: fmt.Sprintf("batch-%d", i), Name: "bash", Content: body})
	}
	msgs = assignIDs(msgs)

	// 1. MicroCompact 不破坏配对、不清除 <=500B 短输出
	cMicro := New(Config{ContextWindow: 100000, MaxOutputTokens: 1000, KeepRecent: 8})
	mcOut, cleared, _ := cMicro.applyMicroCompact(ctx, msgs, localTokens(msgs), true)
	if cleared == 0 {
		t.Fatal("应清理早期的非短工具结果")
	}
	assertValidToolPairs(t, mcOut)
	foundShort := false
	for _, m := range mcOut {
		if m.ToolCallID == "old_short" && m.Content == "flag{keep_me_500b}" {
			foundShort = true
		}
	}
	if !foundShort {
		t.Fatal("<=500B 短工具输出被误清")
	}

	// 2. AutoCompact：完整保留 10-call 尾部原子组
	c := New(Config{
		ContextWindow: 15000, MaxOutputTokens: 500, KeepRecent: 8,
	})
	pr := c.Pre(ctx, msgs, 0, 0)
	if !pr.Fired {
		t.Fatal("应触发 AutoCompact")
	}
	assertValidToolPairs(t, pr.Msgs)
	if len(pr.Msgs) != 13 {
		t.Fatalf("10-call 原子尾部应完整保留 (len=13), got %d", len(pr.Msgs))
	}

	// 3. Reactive 不破坏配对
	prR := c.Reactive(ctx, msgs, 0)
	assertValidToolPairs(t, prR.Msgs)
}
