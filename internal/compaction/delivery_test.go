package compaction

import (
	"fmt"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"reflect"
	"strings"
	"testing"
)

func deliveryFixture(n, size int, unit string) []llm.Message {
	m := []llm.Message{mkUser("original goal")}
	for i := 0; i < n; i++ {
		m = append(m, mkToolPair(fmt.Sprint(i), "read_file", strings.Repeat(unit, size/len(unit)))...)
	}
	m[len(m)-2].Pending = true
	return assignIDs(m)
}

func TestCompactDelivery(t *testing.T) {
	c := New(Config{ContextWindow: 128000})
	m := deliveryFixture(6, 6000, "a")
	m[4].Content = strings.Repeat("x", 328000)
	// 等窗与超一 token，仅超窗时折叠旧组。
	oh := c.effectiveWindow() - localTokens(m)
	if oh < 0 {
		t.Fatal(oh)
	}
	at := c.Pre(t.Context(), m, 60000, oh)
	over := c.Pre(t.Context(), m, 60000, oh+1)
	if at.MicroChanged || !over.MicroChanged || over.Msgs[len(over.Msgs)-1].Content != m[12].Content || over.MicroCleared != 1 {
		t.Fatal("threshold")
	}
	m = deliveryFixture(6, 64000, "a")
	extra := mkToolPair("side", "read_file", strings.Repeat("s", 5100))
	m[11].ToolCalls = append(m[11].ToolCalls, extra[0].ToolCalls...)
	m = assignIDs(append(m, extra[1]))
	for _, a := range []PreResult{c.Pre(t.Context(), m, 75000, 500), c.Reactive(t.Context(), m, 500)} {
		assertValidToolPairs(t, a.Msgs)
		if a.Err != nil || a.Msgs[len(a.Msgs)-1].Content != m[13].Content || a.Msgs[len(a.Msgs)-2].Content != m[12].Content {
			t.Fatal("multi", a.Err)
		}
	}
	var pure []llm.Message
	for i := 0; i < 30; i++ {
		pure = append(pure, mkAsst(strings.Repeat("r", 16000)))
	}
	pure = assignIDs(pure)
	a := c.Pre(t.Context(), pure, 10000, 0)
	if !a.MicroChanged || !a.Msgs[0].MicroCleared || a.Msgs[len(a.Msgs)-1].MicroCleared {
		t.Fatal("assistant")
	}
}

func TestCompactMarkerPressure(t *testing.T) {
	m := deliveryFixture(3, 30000, "a")
	c := New(Config{ContextWindow: 128000})
	// 第一组恰好抵消溢出量，但还需为新边界释放空间。
	oh := c.effectiveWindow() - localTokens(m) + localTokens(m[1:3])
	a := c.Pre(t.Context(), m, 10000, oh)
	if a.Err != nil || len(a.Added) != 1 || a.Added[0].TailStart() != m[5].ID || a.Summarized != 4 || !reflect.DeepEqual(a.Msgs, project(m, m[5].ID, "")) || !c.Fits(a.Msgs, oh) {
		t.Fatal("unexpected archive", a.Err, a.Summarized, a.MicroCleared)
	}
	assertValidToolPairs(t, a.Msgs)
}

func TestCompactLowAnchor(t *testing.T) {
	c := New(Config{ContextWindow: 128000})
	for _, unit := range []string{"a", "中", "abc中文"} {
		m := deliveryFixture(5, 5000, unit)
		m[1].ReasoningContent = strings.Repeat(unit, 8000)
		m[3].ToolCalls[0].Function.Arguments = strings.Repeat(unit, 5000)
		oh := c.effectiveWindow() - localTokens(m)
		for _, delta := range []int{-1, 0, 1} {
			a := c.Pre(t.Context(), m, 10000, oh+delta)
			if a.Err != nil || a.Fired != (delta > 0) || !c.Fits(a.Msgs, oh+delta) || a.Msgs[len(a.Msgs)-1].Content != m[len(m)-1].Content {
				t.Fatal(unit, delta, a.Err, a.Fired)
			}
		}
	}
}

func BenchmarkCompactLowAnchor(b *testing.B) {
	c := New(Config{})
	m := deliveryFixture(24, 6000, "a")
	b.ReportAllocs()
	for b.Loop() {
		c.Pre(b.Context(), m, 36000, 1600)
	}
}

func TestCompactMarkerAcrossUser(t *testing.T) {
	// 旧组恰好抵消溢出。再跨过用户及几个极短回复，边界 ID 从一位增长到两位。
	m := deliveryFixture(2, 30000, "a")
	old := []llm.Message{mkUser("keep"), mkAsst("a"), mkAsst("b"), mkAsst("c"), mkAsst("d"), mkAsst(strings.Repeat("e", 60))}
	m = assignIDs(append(append(m[:3:3], old...), m[3:]...))
	c := New(Config{ContextWindow: 128000, KeepRecent: 12})
	oh := c.effectiveWindow() - localTokens(m) + localTokens(m[1:3])
	a := c.Pre(t.Context(), m, 10000, oh)
	if a.Err != nil || len(a.Added) != 1 || a.Added[0].TailStart() != 10 || !reflect.DeepEqual(a.Msgs, project(m, 10, "")) || !c.Fits(a.Msgs, oh) {
		t.Fatal("marker growth", a.Err, a.Summarized, a.MicroCleared)
	}
}

func TestCapacityOnly(t *testing.T) {
	m := deliveryFixture(8, 30000, "x")
	capacity := New(Config{ContextWindow: 128000})
	if got := capacity.Pre(t.Context(), m, 80000, 500); got.Err != nil || got.MicroChanged || got.Fired || !reflect.DeepEqual(got.Msgs, m) {
		t.Fatal("premature capacity fold")
	}
	for _, got := range []PreResult{
		capacity.Pre(t.Context(), m, 98000, 500),
		capacity.Pre(t.Context(), m, 110000, 500),
		capacity.Pre(t.Context(), m, 10000, capacity.effectiveWindow()-localTokens(m)+1),
		capacity.Reactive(t.Context(), m, 500),
	} {
		if got.Err != nil || !got.MicroChanged || got.Msgs[len(got.Msgs)-1].Content != m[len(m)-1].Content {
			t.Fatal("urgent delivery", got.Err)
		}
		assertValidToolPairs(t, got.Msgs)
	}
}

func TestLowYieldMicroFallback(t *testing.T) {
	m := deliveryFixture(7, 300, "x")
	m[2].Content = strings.Repeat("x", 9000)
	c := New(Config{})
	// Micro 足以暂时退回预测线以内，但回收量不足半轮。
	oh := c.effectiveWindow() - c.maxTurnGrowth() + 1 - localTokens(m)
	r := c.Pre(t.Context(), m, 0, oh)
	if r.Err != nil || !r.Fired || r.MicroChanged || len(r.Added) != 1 || r.Added[0].TailStart() != m[7].ID {
		t.Fatal("expected early Auto", r.Err, r.Fired, r.Added)
	}
	// 保留范围覆盖整个历史时没有可归档的组，应沿用 Micro。
	r = New(Config{KeepRecent: 20}).Pre(t.Context(), m, 0, oh)
	if r.Err != nil || r.Fired || !r.MicroChanged || !r.Msgs[2].MicroCleared || len(r.Added) != 0 {
		t.Fatal("expected Micro fallback", r.Err, r.Fired, r.MicroChanged)
	}
}
