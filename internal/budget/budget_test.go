package budget

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestPool(t *testing.T, mod func(*Limits)) (*Pool, *fakeClock) {
	t.Helper()
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	lim := Limits{
		Tokens:             100_000,
		Duration:           10 * time.Minute,
		ParentTokenReserve: 10_000,
		MaxLeaseSeconds:    300,
		MaxExecs:           8,
	}
	if mod != nil {
		mod(&lim)
	}
	p, err := NewPool(lim, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	return p, clk
}

func inv(t *testing.T, p *Pool) {
	t.Helper()
	if err := p.Invariant(); err != nil {
		t.Fatal(err)
	}
}

func TestCreateAndValidate(t *testing.T) {
	p, _ := newTestPool(t, nil)
	s := p.Snapshot()
	if s.TokenUnassigned != 90_000 {
		t.Fatalf("unassigned=%+v", s)
	}
	inv(t, p)
	bad := []Limits{
		{},
		{Tokens: 100, Duration: time.Second, ParentTokenReserve: 200, MaxLeaseSeconds: 1, MaxExecs: 1},
		{Tokens: 1 << 61, Duration: time.Second, MaxLeaseSeconds: 1, MaxExecs: 1},
	}
	for i, l := range bad {
		if _, err := NewPool(l, nil); err == nil {
			t.Fatalf("case %d accepted", i)
		}
	}
	for _, l := range []Lease{{0, 10}, {-1, 10}, {100, 0}, {100, 301}} {
		before := p.Snapshot()
		if _, err := p.Grant(l, 1, 2); err == nil {
			t.Fatalf("lease %+v accepted", l)
		}
		if p.Snapshot() != before {
			t.Fatal("partial update")
		}
	}
	if _, err := p.Grant(Lease{90_001, 10}, 1, 2); !errors.Is(err, ErrDenied) {
		t.Fatalf("over balance: %v", err)
	}
	inv(t, p)
}

func TestConcurrentGrantExact(t *testing.T) {
	p, _ := newTestPool(t, func(l *Limits) { l.MaxExecs = 100; l.ParentTokenReserve = 0; l.Tokens = 10_000 })
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := p.Grant(Lease{1000, 30}, 1, 2); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 10 {
		t.Fatalf("granted %d", ok.Load())
	}
	inv(t, p)
}

func TestParentReserveAndUnlimitedToolsAndRequests(t *testing.T) {
	p, _ := newTestPool(t, nil)
	if _, err := p.Grant(Lease{90_001, 60}, 1, 2); !errors.Is(err, ErrDenied) {
		t.Fatal("child took parent reserve")
	}
	c, err := p.Grant(Lease{90_000, 60}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	par := p.Parent()
	// 工具不设次数硬上限
	n, err := par.AdmitTools(100)
	if err != nil || n != 100 {
		t.Fatalf("tools=%d err=%v", n, err)
	}
	par.SettleTools(100)
	// 请求数不设次数硬上限，只受 Token 限制
	for i := 0; i < 10; i++ {
		tk, err := par.AdmitRequest(context.Background())
		if err != nil {
			t.Fatalf("req %d: %v", i, err)
		}
		tk.Settle(Usage{Known: true, PromptTokens: 1000})
	}
	if _, err := par.AdmitRequest(context.Background()); !errors.Is(err, ErrDenied) {
		t.Fatalf("parent token budget should be exhausted: %v", err)
	}
	_ = c
	inv(t, p)
	s := p.Snapshot()
	if s.TokenUsed != 10_000 || s.ReqUsed != 10 || s.ToolUsed != 100 {
		t.Fatalf("%+v", s)
	}
}

func TestSettleOnceAndOvershoot(t *testing.T) {
	p, _ := newTestPool(t, nil)
	e, _ := p.Grant(Lease{1000, 60}, 1, 2)
	tk, _ := e.AdmitRequest(context.Background())
	tk.Settle(Usage{Known: true, PromptTokens: 1200, CompletionTokens: 300})
	tk.Settle(Usage{Known: true, PromptTokens: 999}) // 幂等
	s := e.Snapshot()
	if s.TokenRemaining != 0 || s.TokenUsed != 1500 || s.ReqUsed != 1 {
		t.Fatalf("%+v", s)
	}
	ps := p.Snapshot()
	if ps.TokenOvershoot != 500 {
		t.Fatalf("overshoot=%+v", ps)
	}
	inv(t, p)
}

func TestExtendWithdrawResume(t *testing.T) {
	p, clk := newTestPool(t, nil)
	e, _ := p.Grant(Lease{4000, 60}, 1, 2)
	snap, err := e.Extend(1, Lease{2000, 30})
	if err != nil || snap.Version != 2 || snap.TokenRemaining != 6000 {
		t.Fatalf("%+v %v", snap, err)
	}
	if _, err := e.Extend(1, Lease{100, 0}); !errors.Is(err, ErrStaleVersion) {
		t.Fatalf("stale: %v", err)
	}
	tk, _ := e.AdmitRequest(context.Background())
	ws, err := e.Withdraw(2)
	if err != nil || ws.TokenRemaining != 0 || ws.ReqInflight != 1 {
		t.Fatalf("%+v %v", ws, err)
	}
	if got := p.Snapshot().TokenUnassigned; got != 84_000 {
		t.Fatalf("unassigned=%d", got)
	}
	tk.Settle(Usage{Known: true, PromptTokens: 500})
	if s := p.Snapshot(); s.TokenUnassigned != 89500 || s.TokenOvershoot != 0 {
		t.Fatal(s)
	}
	inv(t, p)
	if _, err := e.AdmitRequest(context.Background()); !errors.Is(err, ErrNeedWait) {
		t.Fatalf("after withdraw: %v", err)
	}
	rs, err := e.Resume(ws.Version, Lease{2000, 20})
	if err != nil || rs.State != StateRunning || rs.TokenRemaining != 2000 {
		t.Fatalf("%+v %v", rs, err)
	}
	clk.Add(21 * time.Second)
	if _, err := e.Extend(rs.Version, Lease{100, 5}); !errors.Is(err, ErrBadState) {
		t.Fatalf("extend after expiry: %v", err)
	}
	if _, err := e.AdmitRequest(context.Background()); !errors.Is(err, ErrNeedWait) {
		t.Fatal("admit after lease expiry")
	}
	inv(t, p)
}

func TestRootDeadline(t *testing.T) {
	p, clk := newTestPool(t, nil)
	e, _ := p.Grant(Lease{4000, 300}, 1, 2)
	if e.Snapshot().LeaseUntil.After(p.Deadline()) {
		t.Fatal("lease beyond deadline")
	}
	clk.Add(10 * time.Minute)
	if _, err := e.AdmitRequest(context.Background()); !errors.Is(err, ErrRootDeadline) {
		t.Fatalf("%v", err)
	}
	if _, err := p.Parent().AdmitRequest(context.Background()); !errors.Is(err, ErrRootDeadline) {
		t.Fatalf("parent %v", err)
	}
	if _, err := p.Grant(Lease{100, 1}, 1, 3); !errors.Is(err, ErrRootDeadline) {
		t.Fatal("grant after deadline")
	}
}

func TestTerminalNoRevive(t *testing.T) {
	p, _ := newTestPool(t, nil)
	e, _ := p.Grant(Lease{4000, 60}, 1, 2)
	snap, err := e.Cancel(0)
	if err != nil || snap.State != StateCanceled || snap.TokenRemaining != 0 {
		t.Fatalf("%+v %v", snap, err)
	}
	if _, err := e.Resume(snap.Version, Lease{100, 5}); !errors.Is(err, ErrBadState) {
		t.Fatal("revive")
	}
	e.Finish(StateDone)
	if e.Snapshot().State != StateCanceled {
		t.Fatal("terminal overwritten")
	}
	inv(t, p)
}

func TestGate_ParkAndResume(t *testing.T) {
	p, _ := newTestPool(t, nil)
	e, _ := p.Grant(Lease{1000, 60}, 1, 2)
	var parked atomic.Int32
	e.SetHooks(nil, func(Snapshot, string) { parked.Add(1) })
	tk, _ := e.AdmitRequest(context.Background())
	tk.Settle(Usage{Known: true, PromptTokens: 1000})
	done := make(chan error, 1)
	go func() { done <- e.Gate(context.Background()) }()
	deadline := time.After(2 * time.Second)
	for parked.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("never parked")
		case err := <-done:
			t.Fatalf("gate returned early: %v", err)
		default:
			time.Sleep(time.Millisecond)
		}
	}
	if e.Snapshot().State != StateBudgetWait {
		t.Fatal("not in budget_wait")
	}
	if _, err := e.Resume(e.Snapshot().Version, Lease{2000, 30}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("gate after resume: %v", err)
	}
	inv(t, p)
}

func TestGate_CloseReleasesWaiters(t *testing.T) {
	p, _ := newTestPool(t, nil)
	e, _ := p.Grant(Lease{1000, 60}, 1, 2)
	tk, _ := e.AdmitRequest(context.Background())
	tk.Settle(Usage{Known: true, PromptTokens: 1000})
	done := make(chan error, 1)
	go func() { done <- e.Gate(context.Background()) }()
	time.Sleep(20 * time.Millisecond)
	p.Close()
	select {
	case err := <-done:
		if !errors.Is(err, ErrCanceled) {
			t.Fatalf("%v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter leaked")
	}
	inv(t, p)
}

func TestLowWaterOncePerVersion(t *testing.T) {
	p, _ := newTestPool(t, nil)
	e, _ := p.Grant(Lease{1000, 60}, 1, 2)
	n := 0
	e.SetLowHook(func() { n++ })
	for i := 0; i < 3; i++ {
		tk, _ := e.AdmitRequest(context.Background())
		tk.Settle(Usage{Known: true, PromptTokens: 400})
	}
	if n != 1 {
		t.Fatalf("n=%d", n)
	}
}

func TestConcurrentStressConservation(t *testing.T) {
	p, _ := newTestPool(t, func(l *Limits) { l.Tokens = 1_000_000; l.MaxExecs = 64 })
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		e, err := p.Grant(Lease{10_000, 100}, 1, int64(i))
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func(e *Exec) {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				if tk, err := e.AdmitRequest(context.Background()); err == nil {
					tk.Settle(Usage{Known: true, PromptTokens: 200})
				}
				if n, _ := e.AdmitTools(2); n > 0 {
					e.SettleTools(n)
				}
				s := e.Snapshot()
				_, _ = e.Extend(s.Version, Lease{500, 1})
				if j%7 == 0 {
					if w, err := e.Withdraw(e.Snapshot().Version); err == nil {
						_, _ = e.Resume(w.Version, Lease{1000, 10})
					}
				}
				if err := p.Invariant(); err != nil {
					t.Error(err)
					return
				}
			}
		}(e)
	}
	wg.Wait()
	inv(t, p)
}

func TestExtendLowWaterUsesRemainingBalance(t *testing.T) {
	p, _ := newTestPool(t, nil)
	e, err := p.Grant(Lease{1000, 60}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	notices := 0
	e.SetLowHook(func() { notices++ })
	spend := func(n int) {
		t.Helper()
		tk, err := e.AdmitRequest(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		tk.Settle(Usage{Known: true, PromptTokens: n})
		inv(t, p)
	}
	spend(600)
	if _, err := e.Extend(1, Lease{100, 0}); err != nil {
		t.Fatal(err)
	}
	spend(399)
	if notices != 0 {
		t.Fatal("剩余 101 不应触发阈值 100")
	}
	spend(1)
	if notices != 1 {
		t.Fatal("达到追加后余额的 20% 应触发一次")
	}
}

func TestToolSettlementBounds(t *testing.T) {
	p, _ := newTestPool(t, nil)
	e := p.Parent()
	if _, err := e.AdmitTools(2); err != nil {
		t.Fatal(err)
	}
	e.SettleTools(-1)
	if s := p.Snapshot(); s.ToolInflight != 2 || s.ToolUsed != 0 {
		t.Fatal(s)
	}
	e.SettleTools(3)
	e.SettleTools(1)
	if s := p.Snapshot(); s.ToolInflight != 0 || s.ToolUsed != 2 {
		t.Fatal(s)
	}
	inv(t, p)
}

func TestPromptSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	pool, err := NewPool(Limits{Tokens: 1000, ParentTokenReserve: 200, Duration: time.Minute, MaxLeaseSeconds: 120, MaxExecs: 2}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	child, err := pool.Grant(Lease{Tokens: 300, Seconds: 120}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	check := func(text string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Fatalf("missing %q in %s", want, text)
			}
		}
	}
	check(pool.Parent().PromptSnapshot(), "剩余预算：500+200/1000 Token", "剩余墙钟：60s", "2026-12-14T10:00:00Z", "child-1：300/300 Token 60s")
	ticket, err := child.AdmitRequest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ticket.Settle(Usage{Known: true, PromptTokens: 300})
	waitCtx, cancel := context.WithCancel(context.Background())
	child.SetHooks(nil, func(Snapshot, string) { cancel() })
	_ = child.Gate(waitCtx)
	check(pool.Parent().PromptSnapshot(), "等待续租", "剩余预算：500+200/1000 Token")
	own := child.PromptSnapshot()
	check(own, "剩余预算：0/300 Token", "等待续租")
	if strings.Contains(own, "子Agent剩余预算") || strings.Contains(own, "可授权") {
		t.Fatal("child exposed root funds as own")
	}
	if _, err := child.Resume(child.Snapshot().Version, Lease{Tokens: 100, Seconds: 20}); err != nil {
		t.Fatal(err)
	}
	if _, err := child.Extend(child.Snapshot().Version, Lease{Tokens: 50}); err != nil {
		t.Fatal(err)
	}
	own = child.PromptSnapshot()
	check(own, "剩余预算：150/150 Token", "剩余墙钟：20s", "状态：running")
	if strings.Contains(own, "等待续租") || strings.Contains(own, "子Agent剩余预算") {
		t.Fatalf("unexpected child snapshot: %s", own)
	}
	now = now.Add(2 * time.Minute)
	check(pool.Parent().PromptSnapshot(), "剩余墙钟：0s")
}

func TestRemainingRatio(t *testing.T) {
	var nilExec *Exec
	if r := nilExec.RemainingRatio(); r != 1 {
		t.Fatalf("nil exec ratio = %v, want 1", r)
	}
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	pool, err := NewPool(Limits{Tokens: 1000, ParentTokenReserve: 200, Duration: 100 * time.Second, MaxLeaseSeconds: 100, MaxExecs: 2}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	parent := pool.Parent()
	if r := parent.RemainingRatio(); r != 1 {
		t.Fatalf("initial parent ratio = %v, want 1", r)
	}
	now = now.Add(30 * time.Second)
	if r := parent.RemainingRatio(); r < 0.69 || r > 0.71 {
		t.Fatalf("parent time ratio = %v, want ~0.70", r)
	}
	child, err := pool.Grant(Lease{Tokens: 400, Seconds: 40}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if r := child.RemainingRatio(); r != 1 {
		t.Fatalf("initial child ratio = %v, want 1", r)
	}
	tk, err := child.AdmitRequest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tk.Settle(Usage{Known: true, PromptTokens: 300})
	// Token ratio = 100/400 = 0.25, time ratio = 1.0 -> min = 0.25
	if r := child.RemainingRatio(); r < 0.24 || r > 0.26 {
		t.Fatalf("child token-bound ratio = %v, want ~0.25", r)
	}
	now = now.Add(35 * time.Second)
	// Time ratio = 5/40 = 0.125 < token ratio 0.25 -> min = 0.125
	if r := child.RemainingRatio(); r < 0.12 || r > 0.13 {
		t.Fatalf("child time-bound ratio = %v, want ~0.125", r)
	}
}

func TestInflightRefund(t *testing.T) {
	for _, op := range []string{"expiry", "withdraw", "cancel", "finish"} {
		t.Run(op, func(t *testing.T) {
			p, clock := newTestPool(t, nil)
			defer p.Close()
			e, err := p.Grant(Lease{100, 1}, 1, 2)
			if err != nil {
				t.Fatal(err)
			}
			tk, err := e.AdmitRequest(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			switch op {
			case "expiry":
				clock.Add(2 * time.Second)
				e.Snapshot()
			case "withdraw":
				_, err = e.Withdraw(1)
			case "cancel":
				_, err = e.Cancel(1)
			case "finish":
				e.Finish(StateFailed)
			}
			if err != nil || p.Snapshot().TokenUnassigned != 89900 {
				t.Fatal(err, p.Snapshot())
			}
			tk.Settle(Usage{Known: true, PromptTokens: 80})
			if s := p.Snapshot(); s.TokenUnassigned != 89920 || s.TokenUsed != 80 || s.TokenOvershoot != 0 {
				t.Fatal(s)
			}
			inv(t, p)
		})
	}
}
