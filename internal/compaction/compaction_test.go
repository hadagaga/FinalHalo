package compaction

import (
	"errors"
	"strings"
	"testing"

	"github.com/hadagaga/FinalHalo/internal/llm"
)

func mkUser(s string) llm.Message { return llm.Message{Role: llm.RoleUser, Content: s} }
func mkAsst(s string) llm.Message { return llm.Message{Role: llm.RoleAssistant, Content: s} }

func TestThresholds(t *testing.T) {
	c := New(Config{ContextWindow: 1000, MaxOutputTokens: 100, KeepRecent: 2})
	if got := c.effectiveWindow(); got != 900 {
		t.Errorf("effectiveWindow = %d, want 900", got)
	}
	c.predictiveOver(0)

	// 默认配置（256K 软上限，抑制长对话注意力分散）
	cDef := New(Config{})
	if got := cDef.effectiveWindow(); got != 248000 {
		t.Errorf("default effectiveWindow = %d, want 248000", got)
	}
	if got := cDef.autoThreshold(); got != 235000 {
		t.Errorf("default autoThreshold = %d, want 235000", got)
	}
	if got := cDef.microThreshold(); got != 60000 {
		t.Errorf("default microThreshold = %d, want 60000", got)
	}
	if got := cDef.microMinSavings(); got != 15000 {
		t.Errorf("default microMinSavings = %d, want 15000", got)
	}

	// 1M 主力模型窗口下：AutoCompact 留白充足，MicroCompact 封顶 60K（滞回 15K）防账单膨胀
	c1M := New(Config{ContextWindow: 1000000, MaxOutputTokens: 8000})
	if got := c1M.effectiveWindow(); got != 992000 {
		t.Errorf("1M effectiveWindow = %d, want 992000", got)
	}
	if got := c1M.autoThreshold(); got != 942000 {
		t.Errorf("1M autoThreshold = %d, want 942000", got)
	}
	if got := c1M.microThreshold(); got != 60000 {
		t.Errorf("1M microThreshold = %d, want 60000", got)
	}
	if got := c1M.microMinSavings(); got != 15000 {
		t.Errorf("1M microMinSavings = %d, want 15000", got)
	}
}

func TestEstimateTokens(t *testing.T) {
	msgs := []llm.Message{mkUser(strings.Repeat("x", 40))}
	if got := EstimateTokens(msgs); got != 10 {
		t.Errorf("EstimateTokens = %d, want 10", got)
	}
}

func TestWorkingBoundsSafeCut(t *testing.T) {
	c := New(Config{ContextWindow: 100000, MaxOutputTokens: 1000, KeepRecent: 4})
	var msgs []llm.Message
	// 纯单轮连续工具循环（无中间 user 或纯文本 assistant）
	for i := 0; i < 6; i++ {
		id := string(rune('a' + i))
		msgs = append(msgs, llm.Message{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{{ID: id, Type: "function",
				Function: llm.Function{Name: "bash", Arguments: "{}"}}},
		})
		msgs = append(msgs, llm.Message{Role: llm.RoleTool, ToolCallID: id, Content: "res"})
	}
	start, tailStart := c.workingBounds(msgs)
	if start != 0 {
		t.Errorf("start = %d, want 0", start)
	}
	if got := len(msgs) - tailStart; got != 4 {
		t.Fatalf("纯工具循环尾部应保留 4 条消息而非归零, got %d (tailStart=%d)", got, tailStart)
	}
	if msgs[tailStart].Role != llm.RoleAssistant {
		t.Errorf("切点应落在带 ToolCalls 的 assistant 上, got role=%s", msgs[tailStart].Role)
	}
}

func TestSafeCutMultiToolCallPreservesAtomicTail(t *testing.T) {
	c := New(Config{ContextWindow: 100000, MaxOutputTokens: 1000, KeepRecent: 8})

	var msgs []llm.Message
	msgs = append(msgs, mkUser("u0"))
	msgs = append(msgs, llm.Message{
		Role:      llm.RoleAssistant,
		ToolCalls: []llm.ToolCall{{ID: "id0", Type: "function", Function: llm.Function{Name: "bash", Arguments: "{}"}}},
	})
	msgs = append(msgs, llm.Message{Role: llm.RoleTool, ToolCallID: "id0", Content: "ok0"})

	var calls10 []llm.ToolCall
	for i := 1; i <= 10; i++ {
		calls10 = append(calls10, llm.ToolCall{
			ID:       string(rune('a' + i)),
			Type:     "function",
			Function: llm.Function{Name: "bash", Arguments: "{}"},
		})
	}
	msgs = append(msgs, llm.Message{Role: llm.RoleAssistant, ToolCalls: calls10})
	for i := 1; i <= 10; i++ {
		msgs = append(msgs, llm.Message{Role: llm.RoleTool, ToolCallID: string(rune('a' + i)), Content: "res"})
	}

	start, tailStart := c.workingBounds(msgs)
	if start != 0 || tailStart != 3 {
		t.Fatalf("多工具调用应向前回退到 a1(idx=3) 保留全部 11 条原子组, got start=%d tailStart=%d", start, tailStart)
	}

	onlyOneGroup := msgs[3:]
	start2, tail2 := c.workingBounds(onlyOneGroup)
	if start2 != 0 || tail2 != len(onlyOneGroup) {
		t.Fatalf("无安全切点时应兜底返回 n=%d, got start=%d tail=%d", len(onlyOneGroup), start2, tail2)
	}
}

func TestAPIView(t *testing.T) {
	history := assignIDs([]llm.Message{mkUser("u1"), mkAsst("a1"), boundary(3), mkUser("u2"), mkAsst("a2"), mkUser("u3"), mkAsst("a3"), boundary(6), mkUser("u4")})
	v := APIView(history)
	if len(v) != 6 || v[0].Content != "u1" || v[1].Content != "u2" || v[2].TailStart() != 6 || v[3].Content != "u3" || v[4].Content != "a3" || v[5].Content != "u4" {
		t.Fatal(v)
	}
	if len(APIView([]llm.Message{{Role: llm.RoleTool, ToolCallID: "x"}})) != 0 {
		t.Fatal("orphan")
	}

	dangling := []llm.Message{
		mkUser("q1"),
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "lost", Type: "function", Function: llm.Function{Name: "bash", Arguments: "{}"}}}},
		mkUser("q2"),
	}
	if v := APIView(dangling); len(v) != 2 || v[0].Content != "q1" || v[1].Content != "q2" {
		t.Errorf("悬空 tool_calls 应被清洗避免 400, got %+v", v)
	}
}

func TestIsOverflow(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("request too long"), true},
		{errors.New("maximum context length exceeded"), true},
		{errors.New("status 413"), true},
		{errors.New("connection refused"), false},
	}
	for _, tc := range cases {
		if got := IsOverflow(tc.err); got != tc.want {
			t.Errorf("IsOverflow(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
