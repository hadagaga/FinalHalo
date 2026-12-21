// Package budget 实现动态探索预算：任务级（根 Run 级）确定性账本。
//
// 只对「总 Token 消耗量」与「墙钟时间」施加硬限制；LLM 请求数与工具执行数仅作观测统计，不设硬上限。
// Token 账本维护 B + overshoot = U + L + F（非负），所有状态迁移在同一把锁内原子完成。
// 本包无业务依赖（不 import agent/tools/llm），经 context 传递。
package budget

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

// 拒绝原因（可 errors.Is 判定）。
var (
	ErrDenied       = errors.New("BUDGET_DENIED: Token 预算已耗尽")
	ErrNeedWait     = errors.New("BUDGET_WAIT: 租约到期/撤回/Token 耗尽，需要进入 budget_wait")
	ErrRootDeadline = errors.New("ROOT_DEADLINE: 根任务墙钟硬截止")
	ErrCanceled     = errors.New("CANCELED: 执行已取消或终止")
	ErrStaleVersion = errors.New("STALE_VERSION: lease_version 不匹配（命令已过期）")
	ErrNotOwner     = errors.New("NOT_FOUND: 未找到所属执行")
	ErrBadState     = errors.New("BAD_STATE: 当前状态不允许该操作")
	ErrInvalid      = errors.New("INVALID: 非法参数")
)

// 执行状态。
const (
	StateRunning    = "running"
	StateDraining   = "draining"
	StateBudgetWait = "budget_wait"
	StateDone       = "done"
	StateFailed     = "failed"
	StateCanceled   = "canceled"
)

// Limits 根预算配置：仅限制总 Token 与根墙钟时间。
type Limits struct {
	Tokens             int64         // 根总 Token 硬上限（prompt + completion）
	Duration           time.Duration // 根墙钟硬截止
	ParentTokenReserve int64         // 父专属 Token 预留（子不得占用）
	MaxLeaseSeconds    int           // 单次租约秒数上限
	MaxExecs           int           // 每根最多创建的子执行数
}

// Validate 校验配置：正数、有限、预留不超总额。
func (l Limits) Validate() error {
	if l.Tokens <= 0 || l.Duration <= 0 {
		return fmt.Errorf("%w: tokens/duration 必须为正数", ErrInvalid)
	}
	if l.Tokens > 1<<60 {
		return fmt.Errorf("%w: tokens 过大", ErrInvalid)
	}
	if l.ParentTokenReserve < 0 || l.ParentTokenReserve > l.Tokens {
		return fmt.Errorf("%w: 父预留超出总额度", ErrInvalid)
	}
	if l.MaxLeaseSeconds <= 0 || l.MaxExecs <= 0 {
		return fmt.Errorf("%w: MaxLeaseSeconds/MaxExecs 必须为正数", ErrInvalid)
	}
	return nil
}

// Lease 一次授权/续期的资源量（仅 Token 与时间）。
type Lease struct {
	Tokens  int64
	Seconds int
}

func (l Lease) validate(maxSec int, allowZero bool) error {
	if l.Tokens < 0 || l.Seconds < 0 {
		return fmt.Errorf("%w: 负数", ErrInvalid)
	}
	if l.Tokens > 1<<60 || l.Seconds > 1<<30 {
		return fmt.Errorf("%w: 溢出", ErrInvalid)
	}
	if !allowZero && (l.Tokens == 0 || l.Seconds == 0) {
		return fmt.Errorf("%w: tokens/seconds 必须为正数", ErrInvalid)
	}
	if l.Tokens == 0 && l.Seconds == 0 {
		return fmt.Errorf("%w: 空授权", ErrInvalid)
	}
	if l.Seconds > maxSec {
		return fmt.Errorf("%w: seconds 超过上限 %d", ErrInvalid, maxSec)
	}
	return nil
}

// Usage 一次 LLM 请求的真实用量；Known=false 表示提供方未返回完整字段。
type Usage struct {
	Known            bool
	PromptKnown      bool
	CompletionKnown  bool
	CachedKnown      bool
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int
}

func (u Usage) hasTokens() bool {
	return u.Known || u.PromptKnown || u.CompletionKnown
}

func (u Usage) total() int64 {
	if !u.hasTokens() {
		return 0
	}
	var t int64
	if u.Known || u.PromptKnown {
		t += int64(u.PromptTokens)
	}
	if u.Known || u.CompletionKnown {
		t += int64(u.CompletionTokens)
	}
	if t < 0 {
		return 0
	}
	return t
}

// Pool 根任务级账本。
type Pool struct {
	mu       sync.Mutex
	RootID   string
	lim      Limits
	now      func() time.Time
	deadline time.Time
	closed   bool

	// Token 账本：B = lim.Tokens，tokU = 累计真实消耗，tokF = 未分配余额，overshoot = 在途请求超出余额的溢出量。
	tokU      int64
	tokF      int64
	overshoot int64

	// 请求数与工具数仅作观测计数（无硬上限）。
	reqU, reqI   int
	toolU, toolI int

	parent   *Exec
	execs    map[string]*Exec
	order    []string
	seq      int
	unknownU int
	usage    Usage
	done     chan struct{}
}

// Exec 一个受计量执行者（父或子）。
type Exec struct {
	pool *Pool
	ID   string
	Kind string // "parent" | "child"

	// 以下字段由 pool.mu 保护。
	lastPrompt, window  int
	state               string
	version             int
	tokL                int64 // 剩余已授权 Token（父为专属预留）
	tokLeaseTotal       int64 // 当前租约累计获授 Token；续租时重置
	tokU                int64 // 累计已消耗 Token
	tokLowThreshold     int64 // 低水位阈值（最近授权或追加后剩余额度的 20%）
	reqI, toolI         int
	reqU, toolU         int
	leaseUntil          time.Time
	leaseDur            time.Duration
	withdrawn           bool
	graceful, finalUsed bool
	usage               Usage
	unknown             int
	wake                chan struct{}
	cancel              context.CancelFunc
	onPark              func(snap Snapshot, reason string)

	lowNotified               int
	lowPending                bool
	onLow                     func()
	ParentSession, SubSession int64
}

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// NewPool 创建根账本与父执行者。now 为 nil 时用 time.Now。
func NewPool(lim Limits, now func() time.Time) (*Pool, error) {
	if err := lim.Validate(); err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	p := &Pool{
		RootID:   "root-" + newID(),
		lim:      lim,
		now:      now,
		deadline: now().Add(lim.Duration),
		tokF:     lim.Tokens - lim.ParentTokenReserve,
		execs:    map[string]*Exec{},
		done:     make(chan struct{}),
	}
	p.parent = &Exec{
		pool: p, ID: "parent", Kind: "parent", state: StateRunning, version: 1,
		tokL: lim.ParentTokenReserve, wake: make(chan struct{}),
	}
	return p, nil
}

// Deadline 根硬截止时刻。
func (p *Pool) Deadline() time.Time { return p.deadline }

// Parent 父执行者。
func (p *Pool) Parent() *Exec { return p.parent }

// Done 在 Close 后关闭。
func (p *Pool) Done() <-chan struct{} { return p.done }

func (p *Pool) pastDeadlineLocked() bool { return !p.now().Before(p.deadline) }

func (e *Exec) broadcastLocked() {
	close(e.wake)
	e.wake = make(chan struct{})
}

func (e *Exec) terminalLocked() bool {
	return e.state == StateDone || e.state == StateFailed || e.state == StateCanceled
}

// 在途请求仍需从原租约扣费，最后一次结算后才返还余量。
func (e *Exec) refundLocked() {
	if e.reqI == 0 {
		e.pool.tokF += e.tokL
		e.tokL = 0
	}
}

// IsParked 不触发状态转换或回调，供槽位锁内核验旧通知。
func (e *Exec) IsParked(version int) bool {
	e.pool.mu.Lock()
	defer e.pool.mu.Unlock()
	return e.state == StateBudgetWait && e.version == version
}

func (e *Exec) wakeDrainedLocked() {
	if e.state == StateDraining && e.reqI == 0 && e.toolI == 0 {
		e.broadcastLocked()
	}
}

func (e *Exec) normalizeLocked() bool {
	if e.Kind != "child" || e.state != StateRunning {
		return false
	}
	if e.withdrawn || !e.pool.now().Before(e.leaseUntil) {
		e.refundLocked()
		if e.reqI > 0 || e.toolI > 0 {
			e.state = StateDraining
			e.broadcastLocked()
			return false
		}
		e.state = StateBudgetWait
		e.broadcastLocked()
		return true
	}
	return false
}

// --- 授权 ---

// Grant 为新子执行者发放初始 Token 与时间租约（F → L_child）。
func (p *Pool) Grant(l Lease, parentSession, subSession int64) (*Exec, error) {
	if err := l.validate(p.lim.MaxLeaseSeconds, false); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, ErrCanceled
	}
	if p.pastDeadlineLocked() {
		return nil, ErrRootDeadline
	}
	if p.seq >= p.lim.MaxExecs {
		return nil, fmt.Errorf("%w: 本根子执行数已达上限 %d", ErrDenied, p.lim.MaxExecs)
	}
	if l.Tokens > p.tokF {
		return nil, fmt.Errorf("%w: 可授权 Token 余额=%d", ErrDenied, p.tokF)
	}
	p.seq++
	p.tokF -= l.Tokens
	e := &Exec{
		pool: p, ID: fmt.Sprintf("child-%d", p.seq), Kind: "child", state: StateRunning, version: 1,
		tokL: l.Tokens, tokLeaseTotal: l.Tokens, tokLowThreshold: l.Tokens / 5, wake: make(chan struct{}),
		ParentSession: parentSession, SubSession: subSession,
	}
	e.leaseDur = time.Duration(l.Seconds) * time.Second
	e.leaseUntil = p.capUntilLocked(p.now().Add(e.leaseDur))
	p.execs[e.ID] = e
	p.order = append(p.order, e.ID)
	return e, nil
}

func (p *Pool) capUntilLocked(t time.Time) time.Time {
	if t.After(p.deadline) {
		return p.deadline
	}
	return t
}

// List 返回按创建顺序的子执行者。
func (p *Pool) List() []*Exec {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*Exec, 0, len(p.order))
	for _, id := range p.order {
		if e := p.execs[id]; e != nil {
			out = append(out, e)
		}
	}
	return out
}

// SetHooks 注册挂起回调与取消句柄。
func (e *Exec) SetHooks(cancel context.CancelFunc, onPark func(snap Snapshot, reason string)) {
	e.pool.mu.Lock()
	e.cancel, e.onPark = cancel, onPark
	e.pool.mu.Unlock()
}

// SetLowHook 注册低水位回调（每个授权版本至多触发一次）。
func (e *Exec) SetLowHook(fn func()) {
	e.pool.mu.Lock()
	e.onLow = fn
	e.pool.mu.Unlock()
}

// Extend 运行中追加 Token/期限（F → L），不重启 Run。要求 lease_version 匹配。
func (e *Exec) Extend(ver int, d Lease) (Snapshot, error) {
	p := e.pool
	if err := d.validate(p.lim.MaxLeaseSeconds, true); err != nil {
		return Snapshot{}, err
	}
	p.mu.Lock()
	parked := e.normalizeLocked()
	snap, err := e.extendLocked(ver, d)
	parkSnap := e.snapshotLocked()
	hook := e.onPark
	p.mu.Unlock()
	if parked && hook != nil {
		hook(parkSnap, "lease_expired")
	}
	return snap, err
}

func (e *Exec) extendLocked(ver int, d Lease) (Snapshot, error) {
	p := e.pool
	if p.closed {
		return Snapshot{}, ErrCanceled
	}
	if e.graceful || e.terminalLocked() {
		return Snapshot{}, ErrBadState
	}
	if e.version != ver {
		return Snapshot{}, ErrStaleVersion
	}
	if e.state != StateRunning {
		return Snapshot{}, fmt.Errorf("%w: 执行处于 %s，请使用 resume", ErrBadState, e.state)
	}
	if p.pastDeadlineLocked() {
		return Snapshot{}, ErrRootDeadline
	}
	if d.Tokens > p.tokF {
		return Snapshot{}, fmt.Errorf("%w: 可授权 Token 余额=%d", ErrDenied, p.tokF)
	}
	p.tokF -= d.Tokens
	e.tokL += d.Tokens
	e.tokLeaseTotal += d.Tokens
	e.tokLowThreshold = e.tokL / 5
	if d.Seconds > 0 {
		add := time.Duration(d.Seconds) * time.Second
		e.leaseDur += add
		e.leaseUntil = p.capUntilLocked(e.leaseUntil.Add(add))
	}
	e.version++
	return e.snapshotLocked(), nil
}

// Withdraw 撤回未用 Token（L → F）并使执行在下一个安全边界进入 budget_wait。
func (e *Exec) Withdraw(ver int) (Snapshot, error) {
	p := e.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if e.graceful || e.terminalLocked() || p.closed {
		return Snapshot{}, ErrBadState
	}
	if e.version != ver {
		return Snapshot{}, ErrStaleVersion
	}
	e.refundLocked()
	e.withdrawn = true
	e.version++
	e.broadcastLocked()
	return e.snapshotLocked(), nil
}

// Resume 仅对 budget_wait（或已撤回/已到期）的执行发放新租约并唤醒原 Run。
func (e *Exec) Resume(ver int, l Lease) (Snapshot, error) {
	p := e.pool
	if err := l.validate(p.lim.MaxLeaseSeconds, false); err != nil {
		return Snapshot{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return Snapshot{}, ErrCanceled
	}
	e.normalizeLocked()
	if e.graceful || e.terminalLocked() {
		return Snapshot{}, ErrBadState
	}
	if e.version != ver {
		return Snapshot{}, ErrStaleVersion
	}
	if e.state != StateBudgetWait {
		return Snapshot{}, fmt.Errorf("%w: 执行处于 %s，仅 budget_wait 可 resume", ErrBadState, e.state)
	}
	if p.pastDeadlineLocked() {
		return Snapshot{}, ErrRootDeadline
	}
	if l.Tokens > p.tokF {
		return Snapshot{}, fmt.Errorf("%w: 可授权 Token 余额=%d", ErrDenied, p.tokF)
	}
	p.tokF -= l.Tokens
	e.tokL += l.Tokens
	e.tokLeaseTotal = l.Tokens
	e.tokLowThreshold = e.tokL / 5
	e.leaseDur = time.Duration(l.Seconds) * time.Second
	e.leaseUntil = p.capUntilLocked(p.now().Add(e.leaseDur))
	e.withdrawn = false
	e.version++
	e.state = StateRunning
	e.broadcastLocked()
	return e.snapshotLocked(), nil
}

// RequestGraceful stops new work at admission. Existing work settles normally.
// Force cancellation remains available with the returned lease version.
func (e *Exec) RequestGraceful(ver int) (Snapshot, error) {
	p := e.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if ver != e.version {
		return Snapshot{}, ErrStaleVersion
	}
	if e.Kind != "child" || e.graceful || e.withdrawn || e.state != StateRunning || p.closed || e.tokL <= 0 || !p.now().Before(e.leaseUntil) {
		return Snapshot{}, ErrBadState
	}
	e.graceful = true
	e.version++
	e.broadcastLocked()
	return e.snapshotLocked(), nil
}

type handoffKey struct{}

// WithHandoff marks the one final, tool-free child completion.
func WithHandoff(ctx context.Context) context.Context {
	return context.WithValue(ctx, handoffKey{}, true)
}

// Cancel 终止执行（不可续接）。未用 Token 返还。
func (e *Exec) Cancel(ver int) (Snapshot, error) {
	p := e.pool
	p.mu.Lock()
	if e.terminalLocked() {
		p.mu.Unlock()
		return Snapshot{}, ErrBadState
	}
	if ver != 0 && e.version != ver {
		p.mu.Unlock()
		return Snapshot{}, ErrStaleVersion
	}
	cancel := e.cancel
	e.terminateLocked(StateCanceled)
	snap := e.snapshotLocked()
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return snap, nil
}

func (e *Exec) terminateLocked(state string) {
	e.refundLocked()
	e.state = state
	e.version++
	e.broadcastLocked()
}

// Finish 正常/失败终态（幂等），返回最终快照。
func (e *Exec) Finish(state string) Snapshot {
	p := e.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if !e.terminalLocked() {
		e.terminateLocked(state)
	}
	return e.snapshotLocked()
}

// --- 准入与结算 ---

func (e *Exec) admitCheckLocked() error {
	p := e.pool
	if p.closed || e.terminalLocked() {
		return ErrCanceled
	}
	if p.pastDeadlineLocked() {
		return ErrRootDeadline
	}
	if e.Kind == "child" {
		e.normalizeLocked()
		if e.state != StateRunning {
			return ErrNeedWait
		}
	}
	return nil
}

// Ticket 一次已准入 LLM 请求的结算凭据（至多结算一次）。
type Ticket struct {
	e       *Exec
	settled bool
	mu      sync.Mutex
}

// AdmitRequest serializes admission with lease updates and graceful cancellation.
func (e *Exec) AdmitRequest(ctx context.Context) (*Ticket, error) {
	p := e.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := e.admitCheckLocked(); err != nil {
		return nil, err
	}
	if e.Kind == "parent" {
		if p.tokF <= 0 && p.parent.tokL <= 0 {
			return nil, ErrDenied
		}
	} else {
		if e.tokL <= 0 {
			return nil, ErrNeedWait
		}
	}
	if e.graceful {
		if ctx.Value(handoffKey{}) != true || e.finalUsed {
			return nil, ErrNeedWait
		}
		e.finalUsed = true
	}
	e.reqI++
	p.reqI++
	return &Ticket{e: e}, nil
}

// AdmitTools 工具调用不设硬次数上限，但仍检查根取消、根截止与子租约/撤回状态，并记录在途计数。
func (e *Exec) AdmitTools(n int) (int, error) {
	if n <= 0 {
		return 0, nil
	}
	p := e.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := e.admitCheckLocked(); err != nil {
		return 0, err
	}
	if e.graceful {
		return 0, ErrCanceled
	}
	e.toolI += n
	p.toolI += n
	return n, nil
}

// SettleTools 结算 k 个已启动的工具（仅观测计数）。
func (e *Exec) SettleTools(k int) {
	if k <= 0 {
		return
	}
	p := e.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	k = min(k, e.toolI)
	e.toolI -= k
	p.toolI -= k
	e.toolU += k
	p.toolU += k
	e.wakeDrainedLocked()
}

// Settle 结算一个 LLM 请求的真实 Token 消耗（至多一次）。
func (t *Ticket) Settle(u Usage) {
	t.mu.Lock()
	if t.settled {
		t.mu.Unlock()
		return
	}
	t.settled = true
	t.mu.Unlock()

	e, p := t.e, t.e.pool
	p.mu.Lock()
	e.reqI--
	p.reqI--
	e.reqU++
	p.reqU++
	if u.hasTokens() {
		cost := u.total()
		if u.Known || u.PromptKnown {
			e.usage.PromptTokens += u.PromptTokens
			p.usage.PromptTokens += u.PromptTokens
		}
		if u.Known || u.CompletionKnown {
			e.usage.CompletionTokens += u.CompletionTokens
			p.usage.CompletionTokens += u.CompletionTokens
		}
		if u.Known || u.CachedKnown {
			e.usage.CachedTokens += u.CachedTokens
			p.usage.CachedTokens += u.CachedTokens
		}
		e.tokU += cost
		p.tokU += cost

		// 从剩余额度扣减；若单次在途请求超出剩余额度，记录 overshoot 并将余额归零。
		rem := cost
		if e.Kind == "parent" {
			// 父执行优先使用未分配额度，再使用自身预留。
			used := min(rem, p.tokF)
			p.tokF -= used
			rem -= used
		}
		used := min(rem, e.tokL)
		e.tokL -= used
		p.overshoot += rem - used
		if e.Kind == "child" && e.onLow != nil && e.lowNotified != e.version && e.tokL <= e.tokLowThreshold {
			e.lowNotified = e.version
			e.lowPending = true
		}
	}
	if e.Kind == "child" && (e.withdrawn || e.terminalLocked() || e.state == StateDraining || !p.now().Before(e.leaseUntil)) {
		e.refundLocked()
		e.lowPending = false
	}
	e.wakeDrainedLocked()
	if !u.Known {
		e.unknown++
		p.unknownU++
	}
	h := e.onLow
	fire := e.lowPending
	e.lowPending = false
	p.mu.Unlock()
	if fire && h != nil {
		h()
	}
}

// --- 边界等待 ---

// Gate 在每次 LLM 请求前的安全边界调用：
// 可运行 → nil；子执行者 Token 耗尽或租约到期 → 进入 budget_wait 并阻塞到被 resume/取消；
// 父执行者无 Token 余额/根截止/取消 → 返回对应控制错误。
func (e *Exec) Gate(ctx context.Context) error {
	for {
		p := e.pool
		p.mu.Lock()
		if p.closed || e.terminalLocked() {
			p.mu.Unlock()
			return ErrCanceled
		}
		if p.pastDeadlineLocked() {
			p.mu.Unlock()
			return ErrRootDeadline
		}
		if e.Kind == "parent" {
			ok := p.tokF > 0 || p.parent.tokL > 0
			p.mu.Unlock()
			if !ok {
				return ErrDenied
			}
			return nil
		}
		if e.graceful {
			p.mu.Unlock()
			return nil // never park a requested handoff
		}
		e.normalizeLocked()
		draining := e.state == StateDraining && (e.reqI > 0 || e.toolI > 0)
		needWait := draining || e.state == StateBudgetWait
		if !draining && (e.state == StateDraining || (e.state == StateRunning && e.tokL <= 0)) {
			e.refundLocked()
			e.state = StateBudgetWait
			e.broadcastLocked()
			needWait = true
		}
		if !needWait {
			p.mu.Unlock()
			return nil
		}
		ch := e.wake
		snap := e.snapshotLocked()
		hook := e.onPark
		reason := "lease_expired_or_exhausted"
		p.mu.Unlock()
		if !draining && hook != nil {
			hook(snap, reason)
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		case <-p.done:
			return ErrCanceled
		}
	}
}

// --- 快照与关闭 ---

// Snapshot 状态快照（对外返回真实数值）。
// RecordWorkContext excludes summary requests and clears stale data on missing usage.
func (e *Exec) RecordWorkContext(tokens, window int) {
	e.pool.mu.Lock()
	defer e.pool.mu.Unlock()
	e.lastPrompt, e.window = tokens, window
}

type Snapshot struct {
	LastPrompt, Window int
	ExecutionID        string
	Graceful           bool
	State              string
	Version            int
	TokenRemaining     int64
	TokenUsed          int64
	ReqInflight        int
	ToolInflight       int
	ReqUsed            int
	ToolUsed           int
	LeaseUntil         time.Time
	Usage              Usage
	UnknownReqs        int
}

func (e *Exec) snapshotLocked() Snapshot {
	available := e.tokL
	if e.withdrawn || e.terminalLocked() || e.state == StateDraining {
		available = 0
	}
	return Snapshot{
		LastPrompt: e.lastPrompt, Window: e.window, ExecutionID: e.ID, State: e.state, Version: e.version, Graceful: e.graceful,
		TokenRemaining: available, TokenUsed: e.tokU,
		ReqInflight: e.reqI, ToolInflight: e.toolI,
		ReqUsed: e.reqU, ToolUsed: e.toolU,
		LeaseUntil: e.leaseUntil, Usage: e.usage, UnknownReqs: e.unknown,
	}
}

// Observe 原子返回当前快照及下次状态变化的通知 channel。
func (e *Exec) Observe() (Snapshot, <-chan struct{}) {
	p := e.pool
	p.mu.Lock()
	parked := e.normalizeLocked()
	s := e.snapshotLocked()
	ch := e.wake
	hook := e.onPark
	p.mu.Unlock()
	if parked && hook != nil {
		hook(s, "lease_expired")
	}
	return s, ch
}

// Snapshot 返回当前快照（先做到期归一）。
func (e *Exec) Snapshot() Snapshot {
	s, _ := e.Observe()
	return s
}

// PoolSnapshot 根级快照。
type PoolSnapshot struct {
	RootID          string
	TokenTotal      int64
	TokenUsed       int64
	TokenUnassigned int64
	TokenOvershoot  int64
	ReqUsed         int
	ReqInflight     int
	ToolUsed        int
	ToolInflight    int
	Usage           Usage
	UnknownReqs     int
	Deadline        time.Time
}

// Snapshot 根级快照。
func (p *Pool) Snapshot() PoolSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return PoolSnapshot{
		RootID:          p.RootID,
		TokenTotal:      p.lim.Tokens,
		TokenUsed:       p.tokU,
		TokenUnassigned: p.tokF,
		TokenOvershoot:  p.overshoot,
		ReqUsed:         p.reqU,
		ReqInflight:     p.reqI,
		ToolUsed:        p.toolU,
		ToolInflight:    p.toolI,
		Usage:           p.usage,
		UnknownReqs:     p.unknownU,
		Deadline:        p.deadline,
	}
}

// Invariant 校验 Token 守恒与非负：B + overshoot == U + L + F。
func (p *Pool) Invariant() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	all := make([]*Exec, 0, 1+len(p.order))
	all = append(all, p.parent)
	for _, id := range p.order {
		all = append(all, p.execs[id])
	}
	var tokL int64
	var reqI, toolI, reqU, toolU int
	for _, e := range all {
		if e == nil {
			continue
		}
		if e.tokL < 0 || e.tokU < 0 || e.reqI < 0 || e.toolI < 0 {
			return fmt.Errorf("negative exec %s", e.ID)
		}
		tokL += e.tokL
		reqI += e.reqI
		toolI += e.toolI
		reqU += e.reqU
		toolU += e.toolU
	}
	if p.lim.Tokens+p.overshoot != p.tokU+tokL+p.tokF {
		return fmt.Errorf("token conservation: B=%d overshoot=%d U=%d L=%d F=%d",
			p.lim.Tokens, p.overshoot, p.tokU, tokL, p.tokF)
	}
	if reqI != p.reqI || toolI != p.toolI || reqU != p.reqU || toolU != p.toolU || p.tokF < 0 || p.tokU < 0 || p.overshoot < 0 {
		return errors.New("inconsistent pool counters")
	}
	return nil
}

// Close 终止根：禁止新增准入，取消全部子执行并唤醒等待者。幂等。
func (p *Pool) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	close(p.done)
	var cancels []context.CancelFunc
	for _, e := range p.execs {
		if !e.terminalLocked() {
			if e.cancel != nil {
				cancels = append(cancels, e.cancel)
			}
			e.terminateLocked(StateCanceled)
		}
	}
	p.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

// --- context ---

type ctxKey int

const execKey ctxKey = 1

// WithExec 将执行者注入 context。
func WithExec(ctx context.Context, e *Exec) context.Context {
	return context.WithValue(ctx, execKey, e)
}

// FromContext 取当前执行者（无预算作用域返回 nil）。
func FromContext(ctx context.Context) *Exec {
	if ctx == nil {
		return nil
	}
	e, _ := ctx.Value(execKey).(*Exec)
	return e
}

// Pool 返回所属账本。
func (e *Exec) Pool() *Pool { return e.pool }

// RemainingRatio 返回当前执行者剩余额度比例（Token 占比与墙钟占比取较小值，范围 [0, 1]）。
// 父、子执行者统一计算，不改变状态；无预算时返回 1。
func (e *Exec) RemainingRatio() float64 {
	if e == nil || e.pool == nil {
		return 1
	}
	p := e.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	ratio := 1.0
	if e.Kind == "parent" {
		if p.lim.Tokens > 0 {
			ratio = min(ratio, max(0, float64(p.tokF+p.parent.tokL)/float64(p.lim.Tokens)))
		}
		if p.lim.Duration > 0 {
			ratio = min(ratio, float64(max(p.deadline.Sub(now), 0))/float64(p.lim.Duration))
		}
		return ratio
	}
	if e.tokLeaseTotal > 0 {
		ratio = min(ratio, max(0, float64(e.tokL)/float64(e.tokLeaseTotal)))
	}
	if e.leaseDur > 0 {
		until := e.leaseUntil
		if p.deadline.Before(until) {
			until = p.deadline
		}
		ratio = min(ratio, float64(max(until.Sub(now), 0))/float64(e.leaseDur))
	}
	return ratio
}

// PromptSnapshot 在同一账本锁内采样时间、根余额和执行者租约，供 agent(op=budget) 按需查询。
// 不改变执行状态；等待和续租仍由 Gate/Resume 管理。
func (e *Exec) PromptSnapshot() string {
	p := e.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	seconds := func(until time.Time) int64 { return int64(max(until.Sub(now), 0) / time.Second) }
	until := func(c *Exec) time.Time {
		if p.deadline.Before(c.leaseUntil) {
			return p.deadline
		}
		return c.leaseUntil
	}
	status := func(c *Exec) string {
		if c.state == StateBudgetWait || ((c.state == StateRunning || c.state == StateDraining) && (c.withdrawn || !now.Before(until(c)) || c.tokL <= 0)) {
			return "等待续租"
		}
		return c.state
	}
	text := fmt.Sprintf("[预算快照] %s\n", now.Format(time.RFC3339Nano))
	if e.Kind == "parent" {
		text += fmt.Sprintf("剩余预算：%d+%d/%d Token（可授权+主Agent保留/总额）\n", p.tokF, p.parent.tokL, p.lim.Tokens)
		if len(p.order) > 0 {
			text += "子Agent剩余预算（Token/Time）：\n"
			for _, id := range p.order {
				c := p.execs[id]
				text += fmt.Sprintf("%s：%d/%d Token %ds %s\n", c.ID, c.tokL, c.tokLeaseTotal, seconds(until(c)), status(c))
			}
		}
		text += fmt.Sprintf("剩余墙钟：%ds\n", seconds(p.deadline))
		text += fmt.Sprintf("累计子执行：%d/%d（已创建/上限）\n单次租约上限：%ds（含单次追加）\n", p.seq, p.lim.MaxExecs, p.lim.MaxLeaseSeconds)
	} else {
		text += fmt.Sprintf("剩余预算：%d/%d Token\n剩余墙钟：%ds\n状态：%s\n", e.tokL, e.tokLeaseTotal, seconds(until(e)), status(e))
	}
	return text
}
