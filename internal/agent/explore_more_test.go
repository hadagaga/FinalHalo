package agent

// S4 补充集成测试：IT05/IT07/IT14（零真实模型 API）。

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/tools"
)

// IT05：子在 budget_wait 前读取了图片，resume 后同一 working 视图仍携带该图片（不依赖 SQLite 重载）。
func TestIT05_ImageSurvivesBudgetWait(t *testing.T) {
	var sess string
	m := newRoleMock(t,
		func(n int, last string) []map[string]any {
			switch n {
			case 1:
				return tc("p1", "agent", map[string]any{"op": "spawn", "task": "看图",
					"lease": map[string]any{"tokens": 100, "seconds": 60}})
			case 2:
				sess = sessionOf(last)
				return tc("p2", "agent", map[string]any{"op": "wait", "session": atoi(sess), "wait_sec": 10})
			case 3:
				return tc("p3", "agent", map[string]any{"op": "resume", "session": atoi(sess), "execution_id": "child-1",
					"lease_version": 1, "lease": map[string]any{"tokens": 500, "seconds": 60}})
			case 4:
				return tc("p4", "agent", map[string]any{"op": "wait", "session": atoi(sess), "wait_sec": 10})
			}
			return contentChunks("P_DONE")
		},
		func(n int, last string) []map[string]any {
			if n == 1 {
				return tc("c1", "read_file", map[string]any{"path": "clue.png"})
			}
			return contentChunks("SAW_IMAGE")
		})
	a, db, _ := exploreAgent(t, m, dynX())
	parent, _ := db.NewSession("p")
	dir := filepath.Join(os.Getenv("FINALHALO_DATA_DIR"), "session-2")
	_ = os.MkdirAll(dir, 0o755)
	var buf bytes.Buffer
	_ = png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	_ = os.WriteFile(filepath.Join(dir, "clue.png"), buf.Bytes(), 0o644)
	out, err := a.Run(context.Background(), parent.ID, "go", "", Callbacks{})
	if err != nil || out != "P_DONE" {
		t.Fatalf("%q %v", out, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.childRaw) != 2 {
		t.Fatalf("child requests=%d", len(m.childRaw))
	}
	if !bytes.Contains(m.childRaw[1], []byte("image_url")) {
		t.Fatal("image lost across budget_wait")
	}
}

// IT07：取消时两个并行工具：长操作被中断、未启动项明确标记；完整 A/T 批次被保存；预算已消耗不退。
func TestIT07_CancelPersistsCompleteBatch(t *testing.T) {
	m := newRoleMock(t, func(n int, last string) []map[string]any {
		chunks := []map[string]any{}
		cmds := []string{"sleep 30", "echo SECOND"}
		for i, c := range cmds {
			chunks = append(chunks, map[string]any{"choices": []map[string]any{{"delta": map[string]any{
				"tool_calls": []map[string]any{{"index": i, "id": []string{"k0", "k1"}[i], "type": "function",
					"function": map[string]any{"name": "bash", "arguments": `{"command":"` + c + `"}`}}}}}}})
		}
		return append(chunks, map[string]any{"choices": []map[string]any{}, "usage": map[string]any{"prompt_tokens": 9}})
	}, nil)
	a, db, pool := exploreAgent(t, m, dynX())
	parent, _ := db.NewSession("p")
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	_, err := a.Run(ctx, parent.ID, "go", "", Callbacks{})
	if err == nil {
		t.Fatal("expected cancel error")
	}
	msgs, _ := db.LoadMessages(parent.ID)
	var ids []string
	for _, mm := range msgs {
		if mm.Role == llm.RoleTool {
			ids = append(ids, mm.ToolCallID)
		}
	}
	if len(ids) != 2 || ids[0] != "k0" || ids[1] != "k1" {
		t.Fatalf("batch not complete/paired: %v", ids)
	}
	last := msgs[len(msgs)-1]
	if !strings.Contains(last.Content, "CANCELED") {
		t.Fatalf("unstarted call not marked: %q", last.Content)
	}
	s := (*pool).Snapshot()
	if s.ToolUsed != 1 || s.ToolInflight != 0 || s.ReqUsed != 1 {
		t.Fatalf("%+v", s)
	}
	if err := (*pool).Invariant(); err != nil {
		t.Fatal(err)
	}
}

// IT14：HTTP 500 与数据库写失败都显式报错，账本结算、不泄漏。
func TestIT14_HTTPAndDBFailures(t *testing.T) {
	t.Run("http500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
		defer srv.Close()
		m := &roleMock{srv: srv}
		a, db, pool := exploreAgent(t, m, dynX())
		parent, _ := db.NewSession("p")
		if _, err := a.Run(context.Background(), parent.ID, "go", "", Callbacks{}); err == nil {
			t.Fatal("expected error")
		}
		s := (*pool).Snapshot()
		if s.ReqUsed != 1 || s.ReqInflight != 0 || s.UnknownReqs != 1 {
			t.Fatalf("%+v", s)
		}
		if err := (*pool).Invariant(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("db_write_fail", func(t *testing.T) {
		m := newRoleMock(t, func(n int, last string) []map[string]any {
			return tc("t1", "bash", map[string]any{"command": "echo hi"})
		}, nil)
		a, db, pool := exploreAgent(t, m, dynX())
		parent, _ := db.NewSession("p")
		_, err := a.Run(context.Background(), parent.ID, "go", "", Callbacks{
			OnToolRes: func(string, bool, string) { _ = db.Close() }, // 工具完成后、落盘前数据库不可用
		})
		if err == nil {
			t.Fatal("expected persistence error")
		}
		p := *pool
		if err := p.Invariant(); err != nil {
			t.Fatal(err)
		}
		if _, e := p.Parent().AdmitRequest(context.Background()); e == nil {
			t.Fatal("admission after root exit")
		}
		if tools.ActiveSubagentSlots() != 0 {
			t.Fatal("slot leak")
		}
		_ = budget.ErrDenied
	})
}

func TestWithdrawBetweenToolsKeepsDeniedPair(t *testing.T) {
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	pool, err := budget.NewPool(dynX().Limits, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	child, err := pool.Grant(budget.Lease{Tokens: 1000, Seconds: 30}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	ctx := budget.WithExec(context.Background(), child)
	calls := []llm.ToolCall{
		{ID: "first", Function: llm.Function{Name: "bash", Arguments: `{"command":"printf first"}`}},
		{ID: "second", Function: llm.Function{Name: "bash", Arguments: `{"command":"printf second"}`}},
	}
	got := (&Agent{}).execCalls(ctx, 2, calls, Callbacks{
		OnToolRes: func(string, bool, string) {
			if _, err := child.Withdraw(1); err != nil {
				t.Fatal(err)
			}
		},
	})
	if len(got) != 2 || got[0].ToolCallID != "first" || got[0].Content != "[exit_code=0]\n[stdout]\nfirst" ||
		got[1].ToolCallID != "second" || !strings.Contains(got[1].Content, "LEASE_EXPIRED") {
		t.Fatalf("batch pairing or withdrawal failed: %+v", got)
	}
	if snap := pool.Snapshot(); snap.ToolUsed != 1 || snap.ToolInflight != 0 {
		t.Fatalf("bad tool accounting: %+v", snap)
	}
}
func TestIT02_TwoChildrenDrainAtProductionBoundary(t *testing.T) {
	started, release := make(chan struct{}, 2), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	m := newRoleMock(t, nil, func(_ int, _ string) []map[string]any {
		started <- struct{}{}
		<-release
		return tc("read", "bash", map[string]any{"command": "printf local-fixture"})
	})
	x := dynX()
	a, db, _ := exploreAgent(t, m, x)
	t.Setenv("FINALHALO_MAX_SUBAGENTS", "2")
	parent, err := db.NewSession("parent")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	var elapsed atomic.Int64
	pool, err := budget.NewPool(x.Limits, func() time.Time {
		return start.Add(time.Duration(elapsed.Load()))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		unblock()
		pool.Close()
		if left := tools.WaitRootChildren(pool.RootID, 2*time.Second); left != 0 {
			t.Errorf("%d children not cleaned up", left)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	ctx = tools.WithDynamic(budget.WithExec(ctx, pool.Parent()), x.Default)
	ctx = tools.WithSubagentRunner(ctx, a)
	control := func(args map[string]any) string {
		t.Helper()
		result := tools.Execute(ctx, parent.ID, tools.Agent, argJSON(args))
		if result.Error != "" {
			t.Fatal(result.Error)
		}
		return result.Output
	}
	for _, route := range []string{"A", "B"} {
		control(map[string]any{"op": "spawn", "task": route,
			"lease": map[string]int{"tokens": 1000, "seconds": 2}})
	}
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("expected two real child model requests")
		}
	}
	children := pool.List()
	if len(children) != 2 {
		t.Fatalf("children=%d", len(children))
	}
	first, second := children[0], children[1]
	control(map[string]any{"op": "extend", "session": first.SubSession, "execution_id": first.ID,
		"lease_version": 1, "delta": map[string]int{"seconds": 1}})
	control(map[string]any{"op": "withdraw", "session": second.SubSession,
		"execution_id": second.ID, "lease_version": 1})
	elapsed.Store(int64(3 * time.Second))
	for _, child := range children {
		if snap := child.Snapshot(); snap.State != budget.StateDraining || snap.ReqInflight != 1 {
			t.Fatalf("in-flight lease was parked: %+v", snap)
		}
	}
	if slots := tools.ActiveSubagentSlots(); slots != 2 {
		t.Fatalf("slots released with real requests in flight: %d", slots)
	}
	unblock()
	for _, child := range children {
		for range 2 {
			control(map[string]any{"op": "wait", "session": child.SubSession, "wait_sec": 2})
			if child.Snapshot().State == budget.StateBudgetWait {
				break
			}
		}
		if snap := child.Snapshot(); snap.State != budget.StateBudgetWait ||
			snap.ReqUsed != 1 || snap.TokenRemaining != 0 {
			t.Fatalf("wait boundary not settled: %+v", snap)
		}
		msgs, err := db.LoadMessages(child.SubSession)
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 3 || msgs[2].ToolCallID != "read" || !strings.Contains(msgs[2].Content, "LEASE_EXPIRED") {
			t.Fatalf("ineligible tool not paired in session %d: %+v", child.SubSession, msgs)
		}
	}
	if slots := tools.ActiveSubagentSlots(); slots != 0 {
		t.Fatalf("waiting children still hold slots: %d", slots)
	}
	if snap := pool.Snapshot(); snap.ReqUsed != 2 || snap.ToolUsed != 0 {
		t.Fatalf("late responses were miscounted: %+v", snap)
	}
}

func TestIT13_RootDeadlineAfterLastToolAndRequest(t *testing.T) {
	m := newRoleMock(t, func(_ int, _ string) []map[string]any {
		var chunks []map[string]any
		for i, id := range []string{"first", "second"} {
			chunks = append(chunks, map[string]any{"choices": []map[string]any{{"delta": map[string]any{
				"tool_calls": []map[string]any{{"index": i, "id": id, "type": "function",
					"function": map[string]any{"name": "bash", "arguments": `{"command":"printf fixture"}`}}},
			}}}})
		}
		return chunks
	}, nil)
	a, db, _ := exploreAgent(t, m, dynX())
	parent, err := db.NewSession("parent")
	if err != nil {
		t.Fatal(err)
	}
	limits := budget.Limits{Tokens: 100, Duration: time.Second, MaxLeaseSeconds: 1, MaxExecs: 1}
	now := time.Now()
	pool, err := budget.NewPool(limits, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx := budget.WithExec(context.Background(), pool.Parent())
	_, err = a.Run(ctx, parent.ID, "核对本地模拟输入", "", Callbacks{
		OnToolRes: func(string, bool, string) { now = pool.Deadline() },
	})
	if err == nil || !strings.Contains(err.Error(), "ROOT_DEADLINE") {
		t.Fatalf("expected hard deadline, got %v", err)
	}
	if pn, _ := m.counts(); pn != 1 {
		t.Fatalf("requests=%d", pn)
	}
	msgs, err := db.LoadMessages(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 || msgs[2].Content != "[exit_code=0]\n[stdout]\nfixture" || msgs[3].ToolCallID != "second" ||
		!strings.Contains(msgs[3].Content, "ROOT_DEADLINE") {
		t.Fatalf("tool batch not correctly persisted: %+v", msgs)
	}
	if snap := pool.Snapshot(); snap.ReqUsed != 1 || snap.ToolUsed != 1 ||
		snap.ReqInflight != 0 || snap.ToolInflight != 0 {
		t.Fatalf("hard boundary accounting: %+v", snap)
	}
}
