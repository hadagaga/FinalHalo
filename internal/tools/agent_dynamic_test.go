package tools

import (
	"context"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hadagaga/FinalHalo/internal/budget"
)

type nopRunner struct{}

func (nopRunner) PrepareSubagent(int64) (int64, error) { return 99, nil }
func (nopRunner) RunSubagent(ctx context.Context, _ int64, _ string) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

func dynCtx(t *testing.T) (context.Context, *budget.Pool) {
	t.Helper()
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	pool, err := budget.NewPool(budget.Limits{Tokens: 10_000, Duration: time.Minute,
		ParentTokenReserve: 1000, MaxLeaseSeconds: 60, MaxExecs: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		WaitRootChildren(pool.RootID, 2*time.Second)
		ReleaseRoot(pool.RootID)
	})
	ctx := budget.WithExec(context.Background(), pool.Parent())
	ctx = WithDynamic(ctx, DynamicDefaults{Tokens: 2000, Seconds: 30})
	ctx = WithSubagentRunner(ctx, nopRunner{})
	return ctx, pool
}

func TestU14_SubagentCannotControl(t *testing.T) {
	ctx, pool := dynCtx(t)
	const query = `{"op":"budget"}`
	if r := Execute(t.Context(), 1, Agent, query); !strings.Contains(r.Error, "未启用") {
		t.Fatal(r)
	}
	if r := Execute(ctx, 1, Agent, query); !strings.Contains(r.Output, "9000+1000/10000") {
		t.Fatal(r)
	}
	if r := Execute(WithSubagent(ctx), 1, Agent, query); r.Error == "" {
		t.Fatal("parent exec exposed")
	}
	child, err := pool.Grant(budget.Lease{Tokens: 300, Seconds: 30}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	ctx = budget.WithExec(ctx, child)
	if r := Execute(ctx, 2, Agent, query); r.Error == "" {
		t.Fatal("mismatched role")
	}
	ctx = WithSubagent(ctx)
	r := Execute(ctx, 2, Agent, query)
	if r.Error != "" || !strings.Contains(r.Output, "300/300 Token") || strings.Contains(r.Output, "可授权") {
		t.Fatal(r)
	}
	for _, args := range []string{`{"task":"nested"}`, `{"op":"spawn","task":"x"}`, `{"op":"status"}`, `{"op":"wait"}`, `{"op":"extend"}`, `{"op":"resume"}`, `{"op":"withdraw"}`, `{"op":"cancel"}`, `{"op":"budget","session":1}`, `{"op":"budget","execution_id":"parent"}`} {
		if r := Execute(ctx, 2, Agent, args); r.Error == "" || len(pool.List()) != 1 {
			t.Fatal(args, r)
		}
	}
	for _, d := range DefinitionsFor(true) {
		if d.Function.Name != Agent {
			continue
		}
		params := d.Function.Parameters
		props := params["properties"].(map[string]any)
		ops := props["op"].(map[string]any)["enum"].([]string)
		if len(props) != 1 || len(ops) != 1 || ops[0] != "budget" || params["additionalProperties"] != false {
			t.Fatal(params)
		}
		return
	}
	t.Fatal("missing agent")
}

// U02/U30：非法/恶意入参被校验拒绝，账本无部分更新。
func TestDynamicSpawnValidation(t *testing.T) {
	if required := agentTool(false).Function.Parameters["required"]; !reflect.DeepEqual(required, []string{"op"}) {
		t.Fatal(required)
	}
	ctx, pool := dynCtx(t)
	before := pool.Snapshot()
	bad := []string{
		`{"task":"x"}`, `{"session":5,"wait_sec":1}`,
		`{"op":"spawn"}`,
		`{"op":"spawn","task":"x","lease":{"tokens":-1,"seconds":10}}`,
		`{"op":"spawn","task":"x","lease":{"tokens":0,"seconds":10}}`,
		`{"op":"spawn","task":"x","lease":{"tokens":100,"seconds":99999}}`,
		`{"op":"spawn","task":"x","lease":{"tokens":99999,"seconds":10}}`,
		`{"op":"spawn","task":"x","session":5}`,
		`{"op":"bogus"}`,
		`{"task":"x","session":5}`, // 旧式带新 task 的续接
		`{"op":"extend","session":1}`,
		`{"op":"resume","session":1,"execution_id":"child-1","lease_version":1}`,
	}
	for _, a := range bad {
		if r := Execute(ctx, 1, Agent, a); r.Error == "" {
			t.Fatalf("accepted %s: %+v", a, r)
		}
	}
	if pool.Snapshot().TokenUnassigned != before.TokenUnassigned || len(pool.List()) != 0 {
		t.Fatal("rejected input mutated ledger")
	}
	if ActiveSubagentSlots() != 0 {
		t.Fatal("slot leaked by rejected spawn")
	}
}

// U12/U15：spawn → 取消 → 槽位回收；无效控制不泄漏其他任务信息。
func TestDynamicSpawnCancelReleasesSlot(t *testing.T) {
	ctx, pool := dynCtx(t)
	r := Execute(ctx, 1, Agent, `{"op":"spawn","task":"x"}`)
	if r.Error != "" || !strings.Contains(r.Output, "execution_id=child-1") {
		t.Fatalf("%+v", r)
	}
	if ActiveSubagentSlots() != 1 {
		t.Fatalf("slots=%d", ActiveSubagentSlots())
	}
	// 另一父会话（同根）不可控制。
	if r := Execute(ctx, 2, Agent, `{"op":"cancel","session":99,"execution_id":"child-1"}`); !strings.Contains(r.Error, "NOT_FOUND") {
		t.Fatalf("foreign parent controlled child: %+v", r)
	}
	if r := Execute(ctx, 1, Agent, `{"op":"cancel","session":99,"execution_id":"child-1"}`); !strings.Contains(r.Error, "需要 lease_version") {
		t.Fatalf("unversioned cancel was accepted: %+v", r)
	}
	if r := Execute(ctx, 1, Agent, `{"op":"cancel","session":99,"execution_id":"child-1","lease_version":1}`); r.Error != "" {
		t.Fatalf("%+v", r)
	}
	pool.Close()
	if left := WaitRootChildren(pool.RootID, 2*time.Second); left != 0 {
		t.Fatalf("child goroutine leaked: %d", left)
	}
	if ActiveSubagentSlots() != 0 {
		t.Fatalf("slot leak: %d", ActiveSubagentSlots())
	}
	if err := pool.Invariant(); err != nil {
		t.Fatal(err)
	}
}

type failPrepRunner struct{ nopRunner }

func (failPrepRunner) PrepareSubagent(int64) (int64, error) { return 0, context.DeadlineExceeded }

type panicRunner struct{ nopRunner }

func (panicRunner) RunSubagent(context.Context, int64, string) (string, error) { panic("boom") }

// U19：准备失败不占槽/不发租约；子 panic 走统一终态：failed、槽位回收、事件可达、不泄漏凭据。
func TestU19_StartFailureAndPanic(t *testing.T) {
	ctx, pool := dynCtx(t)
	ctxFail := WithSubagentRunner(ctx, failPrepRunner{})
	if r := Execute(ctxFail, 1, Agent, `{"op":"spawn","task":"x"}`); r.Error == "" {
		t.Fatal("prepare failure accepted")
	}
	if ActiveSubagentSlots() != 0 || len(pool.List()) != 0 || pool.Snapshot().TokenUnassigned != 9000 {
		t.Fatalf("leak after prepare failure: slots=%d", ActiveSubagentSlots())
	}
	ctxPanic := WithSubagentRunner(ctx, panicRunner{})
	if r := Execute(ctxPanic, 1, Agent, `{"op":"spawn","task":"x"}`); r.Error != "" {
		t.Fatalf("%+v", r)
	}
	if left := WaitRootChildren(pool.RootID, 3*time.Second); left != 0 {
		t.Fatal("panic child did not exit")
	}
	e := pool.List()[0]
	if st := e.Snapshot().State; st != budget.StateFailed {
		t.Fatalf("state=%s", st)
	}
	evs := DrainRootEvents(1, pool.RootID)
	found := false
	for _, ev := range evs {
		if ev.Status == "panic" {
			found = true
		}
	}
	if !found || ActiveSubagentSlots() != 0 {
		t.Fatalf("panic event=%v slots=%d", found, ActiveSubagentSlots())
	}
	if err := pool.Invariant(); err != nil {
		t.Fatal(err)
	}
}

// U21：「重启」后新根不接受旧 execution_id/version，不自动激活旧租约。
func TestU21_NewRootRejectsOldIDs(t *testing.T) {
	ctx1, pool1 := dynCtx(t)
	if r := Execute(ctx1, 1, Agent, `{"op":"spawn","task":"x"}`); r.Error != "" {
		t.Fatal(r.Error)
	}
	ctx2, pool2 := dynCtx(t)
	for _, a := range []string{
		`{"op":"extend","session":99,"execution_id":"child-1","lease_version":1,"delta":{"tokens":100}}`,
		`{"op":"resume","session":99,"execution_id":"child-1","lease_version":1,"lease":{"tokens":100,"seconds":5}}`,
		`{"op":"status","session":99}`,
	} {
		if r := Execute(ctx2, 1, Agent, a); !strings.Contains(r.Error, "NOT_FOUND") {
			t.Fatalf("old id accepted: %s => %+v", a, r)
		}
	}
	if pool2.Snapshot().TokenUnassigned != 9000 || pool1.List()[0].Snapshot().State != budget.StateRunning {
		t.Fatal("state changed by foreign root")
	}
	pool1.Close()
	WaitRootChildren(pool1.RootID, 2*time.Second)
}

// U22：低水位每授权版本至多一次；事件幂等且按根过滤；迟到/他根事件不串。
func TestU22_LowWaterAndEventFilter(t *testing.T) {
	ctx, pool := dynCtx(t) // 默认租约 tokens=2000
	if r := Execute(ctx, 1, Agent, `{"op":"spawn","task":"x"}`); r.Error != "" {
		t.Fatal(r.Error)
	}
	e := pool.List()[0]
	for i := 0; i < 2; i++ {
		tk, err := e.AdmitRequest(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		tk.Settle(budget.Usage{Known: true, PromptTokens: 900})
	}
	low := 0
	for _, ev := range DrainRootEvents(1, pool.RootID) {
		if ev.Status == "lease_low" {
			low++
		}
	}
	if low != 1 {
		t.Fatalf("lease_low=%d want 1", low)
	}
	otherRoot := "other-" + pool.RootID
	otherEvID := otherRoot + "/1"
	other := newSubagentRecord(1, 100, "")
	defer ReleaseRoot(otherRoot)
	other.pushEvent(SubagentEvent{ParentSession: 1, RootID: otherRoot, EventID: otherEvID, Status: "done"})
	other.pushEvent(SubagentEvent{ParentSession: 1, RootID: otherRoot, EventID: otherEvID, Status: "done"}) // 重复
	if got := DrainRootEvents(1, pool.RootID); len(got) != 0 {
		t.Fatalf("foreign event leaked: %v", got)
	}
	if got := DrainRootEvents(1, otherRoot); len(got) != 1 {
		t.Fatalf("dedupe failed: %d", len(got))
	}
	pool.Close()
	WaitRootChildren(pool.RootID, 2*time.Second)
}

// IT10：status 返回真实用量与有界、脱敏的日志末尾；非所属不可读。
func TestIT10_StatusBoundedRedactedTail(t *testing.T) {
	ctx, pool := dynCtx(t)
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	r := Execute(ctx, 1, Agent, `{"op":"spawn","task":"x"}`)
	if r.Error != "" {
		t.Fatal(r.Error)
	}
	rec := ownedRecords(pool, 1)[0]
	rec.appendLog("padding " + strings.Repeat("a", 6000) + " key=sk-abcdefghijklmnopqrstuvwxyz0123456789 END\n")
	out := Execute(ctx, 1, Agent, `{"op":"status","session":99,"tail_bytes":999999}`)
	if out.Error != "" || !strings.Contains(out.Output, "state=running") || !strings.Contains(out.Output, "END") {
		t.Fatalf("%+v", out)
	}
	if strings.Contains(out.Output, "sk-abcdefghijklmnopqrstuvwxyz0123456789") {
		t.Fatal("secret leaked in tail")
	}
	if len(out.Output) > 4000+2000 {
		t.Fatalf("tail unbounded: %d", len(out.Output))
	}
	if o := Execute(ctx, 2, Agent, `{"op":"status","session":99,"tail_bytes":100}`); !strings.Contains(o.Error, "NOT_FOUND") {
		t.Fatal("foreign parent can read status")
	}
	pool.Close()
	WaitRootChildren(pool.RootID, 2*time.Second)
}

type heldResultRunner struct {
	nopRunner
	started chan struct{}
	release <-chan struct{}
	result  string
}

func (r heldResultRunner) RunSubagent(ctx context.Context, _ int64, _ string) (string, error) {
	ticket, err := budget.FromContext(ctx).AdmitRequest(context.Background())
	if err != nil {
		return "", err
	}
	close(r.started)
	<-r.release
	ticket.Settle(budget.Usage{})
	return r.result, nil
}

func TestWithdrawThenCancelKeepsSlotAndRedactsLateResult(t *testing.T) {
	ctx, pool := dynCtx(t)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	t.Cleanup(finish)
	secret := "sk-" + strings.Repeat("x", 24)
	ctx = WithSubagentRunner(ctx, heldResultRunner{started: started, release: release, result: "partial " + secret})
	if res := Execute(ctx, 1, Agent, `{"op":"spawn","task":"读取合成资料"}`); res.Error != "" {
		t.Fatal(res.Error)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("mock child did not begin")
	}
	if res := Execute(ctx, 1, Agent, `{"op":"withdraw","session":99,"execution_id":"child-1","lease_version":1}`); res.Error != "" {
		t.Fatal(res.Error)
	}
	rec, err := ownedRecord(pool, 1, 99, "child-1")
	if err != nil {
		t.Fatal(err)
	}
	if s := rec.exec.Snapshot(); s.State != budget.StateDraining || s.ReqInflight != 1 || ActiveSubagentSlots() != 1 {
		t.Fatalf("released in-flight slot: %+v", s)
	}
	if res := Execute(ctx, 1, Agent, `{"op":"cancel","session":99,"execution_id":"child-1","lease_version":1}`); !strings.Contains(res.Error, "STALE_VERSION") {
		t.Fatalf("stale cancel was accepted: %+v", res)
	}
	if res := Execute(ctx, 1, Agent, `{"op":"cancel","session":99,"execution_id":"child-1","lease_version":2}`); res.Error != "" {
		t.Fatal(res.Error)
	}
	if ActiveSubagentSlots() != 1 {
		t.Fatal("cancel released the slot before the child exited")
	}
	finish()
	if left := WaitRootChildren(pool.RootID, time.Second); left != 0 || ActiveSubagentSlots() != 0 {
		t.Fatalf("cleanup incomplete: remaining=%d", left)
	}
	event := rec.snapshot()
	log, err := os.ReadFile(event.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if event.Status != "canceled" || strings.Contains(string(log), "RUN_RESULT") ||
		strings.Contains(string(log), secret) || !strings.Contains(string(log), "[REDACTED:api_key]") {
		t.Fatal("late result was misclassified or retained a synthetic sensitive value")
	}
}

func TestWaitRootChildrenCountsAllUnfinishedAfterDeadline(t *testing.T) {
	const rootID = "multiple-open-records"
	subagentMu.Lock()
	first, second := newSubagentRecord(0, -100, ""), newSubagentRecord(0, -101, "")
	first.rootID, second.rootID = rootID, rootID
	subagentByID[-100], subagentByID[-101] = first, second
	subagentMu.Unlock()
	t.Cleanup(func() {
		first.finish("done", "")
		second.finish("done", "")
		subagentMu.Lock()
		delete(subagentByID, -100)
		delete(subagentByID, -101)
		subagentMu.Unlock()
	})
	got := make(chan int, 1)
	go func() { got <- WaitRootChildren(rootID, 0) }()
	select {
	case n := <-got:
		if n != 2 {
			t.Fatalf("unfinished=%d", n)
		}
	case <-time.After(time.Second):
		t.Fatal("cleanup deadline did not reach both waiters")
	}
}

func TestReleaseRootLateFinish(t *testing.T) {
	const id int64 = 888
	r := newSubagentRecord(55, id, "")
	r.rootID = "late"
	if !registerSubagent(id, r) {
		t.Fatal("register")
	}
	ev := SubagentEvent{ParentSession: 55, RootID: r.rootID, EventID: "event"}
	r.pushEvent(ev)
	ReleaseRoot(r.rootID)
	if registerSubagent(id, r) {
		t.Fatal("未结束记录必须继续占用会话")
	}
	r.pushEvent(ev)
	r.finish("done", "")
	subagentMu.Lock()
	defer subagentMu.Unlock()
	if subagentByID[id] != nil || eventsByRoot[r.rootID] != nil {
		t.Fatal("迟到事件或记录未释放")
	}
}

func (nopRunner) DiscardEmptySession(int64) error { return nil }

func TestLateParkKeepsResumedSlot(t *testing.T) {
	_, pool := dynCtx(t)
	e, err := pool.Grant(budget.Lease{Tokens: 100, Seconds: 10}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	r := newSubagentRecord(1, 2, "")
	r.exec = e
	r.rootID = pool.RootID
	_, _, r.slotHeld = acquireSubagentSlot()
	if !r.slotHeld || !registerSubagent(2, r) {
		t.Fatal("register")
	}
	defer r.finish("done", "")
	if _, err = e.Withdraw(1); err != nil {
		t.Fatal(err)
	}
	old := e.Snapshot()
	if old.State != budget.StateBudgetWait {
		t.Fatal(old)
	}
	res := dynControl(pool, 1, "resume", dynIn{Session: 2, ExecutionID: e.ID, LeaseVersion: old.Version, Lease: &leaseIn{Tokens: 100, Seconds: 10}})
	if res.Error != "" {
		t.Fatal(res)
	}
	r.parkSlot(old, "expired")
	if ActiveSubagentSlots() != 1 || len(DrainRootEvents(1, pool.RootID)) != 0 {
		t.Fatal("late park changed resumed execution")
	}
}

func TestTailUTF8Boundary(t *testing.T) {
	f := t.TempDir() + "/tail"
	if err := os.WriteFile(f, []byte(strings.Repeat("中", 10000)+"end"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := tailOf(f, 5); got != "end" {
		t.Fatal(got)
	}
	if len(tailBytes(f, 100000)) > maxStatusTail {
		t.Fatal("unbounded")
	}
}

func TestBudgetCapacitySnapshot(t *testing.T) {
	ctx, pool := dynCtx(t)
	t.Setenv("FINALHALO_MAX_SUBAGENTS", "7")
	const query = `{"op":"budget"}`
	before := agentTool(false)
	if _, _, ok := acquireSubagentSlot(); !ok {
		t.Fatal("slot unavailable")
	}
	defer releaseSubagentSlot()
	child, err := pool.Grant(budget.Lease{Tokens: 300, Seconds: 30}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	r := Execute(ctx, 1, Agent, query)
	for _, want := range []string{"子代理槽位：1/7", "累计子执行：1/2", "单次租约上限：60s"} {
		if !strings.Contains(r.Output, want) {
			t.Fatalf("missing %s in %+v", want, r)
		}
	}
	r = Execute(WithSubagent(budget.WithExec(ctx, child)), 2, Agent, query)
	if r.Error != "" || !strings.Contains(r.Output, "300/300 Token") {
		t.Fatal(r)
	}
	for _, field := range []string{"子代理槽位", "累计子执行", "单次租约上限", "child-"} {
		if strings.Contains(r.Output, field) {
			t.Fatalf("child received %s in %s", field, r.Output)
		}
	}
	t.Setenv("FINALHALO_MAX_SUBAGENTS", "3")
	if !reflect.DeepEqual(before, agentTool(false)) {
		t.Fatal("dynamic capacity changed tool schema")
	}
}

func TestLastWorkContext(t *testing.T) {
	_, p := dynCtx(t)
	e, err := p.Grant(budget.Lease{Tokens: 300, Seconds: 30}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	r := newSubagentRecord(1, 2, "")
	r.exec = e
	r.started = time.Now().Add(-10 * time.Second)
	r.finished = r.started.Add(4 * time.Second)
	for _, n := range []int{0, 123, 0} {
		e.RecordWorkContext(n, 500)
		got := fmtRec(r)
		want := "NA"
		if n > 0 {
			want = "123/500"
		}
		if !strings.Contains(got, "elapsed_s=4 last_work_context="+want) {
			t.Fatal(got)
		}
	}
}

func TestSpawnSectionsValidation(t *testing.T) {
	ctx, _ := dynCtx(t)
	for _, args := range []string{`{"op":"status","facts":"x"}`, `{"op":"wait","constraints":"x"}`, `{"op":"spawn","facts":"x"}`, `{"op":"spawn","task":"x","facts":"` + strings.Repeat("a", maxTaskBytes) + `"}`} {
		if r := runAgent(ctx, 1, args); r.Error == "" || strings.Contains(r.Error, "未注入") {
			t.Fatal(r)
		}
	}
}
