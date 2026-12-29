// Package infra 为 FinalHalo 提供外部调度所需的基础设施：
// 运行生命周期、安全边界暂停/恢复、请求与上下文快照、事件、工具执行意图记录。
//
// 所有挂钩均通过 context 注入；未注入时（TUI、单元测试、直接调用 Agent）不产生任何行为变化。
package infra

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/logging"
	"github.com/hadagaga/FinalHalo/internal/store"
)

// 暂停策略。
const (
	PauseNone          = "none"
	PauseEachTurn      = "each_turn"      // 每轮开始前（上一轮完成事件后）自动暂停，需 resume
	PauseBeforeRequest = "before_request" // 每次模型请求前（含 Auto 完成后）自动暂停，需 resume
)

// 错误。
var (
	ErrSessionBusy = errors.New("session busy")
	ErrRunFinished = errors.New("run finished")
	ErrNoActiveRun = errors.New("no active run")
	ErrConflict    = errors.New("target conflict")
	ErrBadState    = errors.New("bad state")
)

// PauseTarget 指定控制指令的目标暂停点与可选纠偏输入。
type PauseTarget struct {
	RunID      int64
	PauseID    string
	Correction string
}

// ControlResult 定向控制操作的结果。
type ControlResult struct {
	RunID              int64  `json:"run_id"`
	PauseID            string `json:"pause_id,omitempty"`
	State              string `json:"state"`
	Paused             bool   `json:"paused"`
	Replayed           bool   `json:"replayed,omitempty"`
	Action             string `json:"action,omitempty"`
	CorrectionAccepted bool   `json:"correction_accepted,omitempty"`
}

// DegradedStatus 持久化异常可观测摘要。
type DegradedStatus struct {
	Degraded          bool     `json:"degraded"`
	PersistErrorCount int64    `json:"persist_error_count"`
	LastPersistError  string   `json:"last_persist_error,omitempty"`
	Errors            []string `json:"errors,omitempty"`
}

const maxPersistErrHistory = 20
const maxRunDiagHistory = 256

type runDiagnostic struct {
	persistErrCount  int64
	lastPersistErr   string
	persistErrs      []string
	resolvedPauses   map[string]ControlResult
	subagentsSpawned int64
}

// ValidPausePolicy 校验暂停策略。
func ValidPausePolicy(p string) bool {
	return p == PauseNone || p == PauseEachTurn || p == PauseBeforeRequest
}

// Engine 基础设施运行时：管理活跃运行并持久化事件/请求/工具记录。
type Engine struct {
	store *store.Store

	mu                    sync.Mutex
	active                map[int64]*RunHandle
	globalPersistErrCount int64
	globalLastPersistErr  string
	globalPersistErrs     []string
	runDiag               map[int64]*runDiagnostic
	runDiagOrder          []int64
}

// NewEngine 创建引擎。
func NewEngine(st *store.Store) *Engine {
	return &Engine{store: st, active: map[int64]*RunHandle{}, runDiag: map[int64]*runDiagnostic{}}
}

func appendBounded(list []string, entry string, limit int) []string {
	if len(list) >= limit {
		copy(list, list[1:])
		list[len(list)-1] = entry
		return list
	}
	return append(list, entry)
}

// RecordPersistError 记录不隶属特定运行句柄的服务级持久化异常。
func (e *Engine) RecordPersistError(phase string, err error) {
	e.recordGlobalPersistError(phase, err)
}

func (e *Engine) recordGlobalPersistError(phase string, err error) {
	if err == nil {
		return
	}
	msg := fmt.Sprintf("%s: %v", phase, err)
	e.mu.Lock()
	e.globalPersistErrCount++
	e.globalLastPersistErr = msg
	e.globalPersistErrs = appendBounded(e.globalPersistErrs, msg, maxPersistErrHistory)
	e.mu.Unlock()
}

// Degraded 返回服务级持久化异常状态。
func (e *Engine) Degraded() DegradedStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	var errs []string
	if len(e.globalPersistErrs) > 0 {
		errs = append([]string(nil), e.globalPersistErrs...)
	}
	return DegradedStatus{
		Degraded:          e.globalPersistErrCount > 0,
		PersistErrorCount: e.globalPersistErrCount,
		LastPersistError:  e.globalLastPersistErr,
		Errors:            errs,
	}
}

// RunDegraded 返回指定运行的持久化异常状态（覆盖活跃与近期已结束运行）。
func (e *Engine) RunDegraded(runID int64) DegradedStatus {
	e.mu.Lock()
	for _, h := range e.active {
		if h.RunID == runID {
			e.mu.Unlock()
			return h.Degraded()
		}
	}
	d := e.runDiag[runID]
	if d == nil {
		e.mu.Unlock()
		return DegradedStatus{}
	}
	var errs []string
	if len(d.persistErrs) > 0 {
		errs = append([]string(nil), d.persistErrs...)
	}
	out := DegradedStatus{
		Degraded:          d.persistErrCount > 0,
		PersistErrorCount: d.persistErrCount,
		LastPersistError:  d.lastPersistErr,
		Errors:            errs,
	}
	e.mu.Unlock()
	return out
}

// LookupResolvedPause 查询已完成运行中是否已有指定 pause_id 的处理回执。
func (e *Engine) LookupResolvedPause(runID int64, pauseID string) (ControlResult, bool) {
	if runID <= 0 || pauseID == "" {
		return ControlResult{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	d := e.runDiag[runID]
	if d == nil || d.resolvedPauses == nil {
		return ControlResult{}, false
	}
	res, ok := d.resolvedPauses[pauseID]
	return res, ok
}

func (e *Engine) saveRunDiag(runID int64, d *runDiagnostic) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, exists := e.runDiag[runID]; !exists {
		e.runDiagOrder = append(e.runDiagOrder, runID)
	}
	e.runDiag[runID] = d
	for len(e.runDiagOrder) > maxRunDiagHistory {
		old := e.runDiagOrder[0]
		e.runDiagOrder = e.runDiagOrder[1:]
		delete(e.runDiag, old)
	}
}

// RunUsage 将同一份结算快照用于 CLI、HTTP 和数据库记录。
func RunUsage(snap budget.PoolSnapshot) store.RunUsage {
	return store.RunUsage{
		PromptTokens:     int64(snap.Usage.PromptTokens),
		CachedTokens:     int64(snap.Usage.CachedTokens),
		CompletionTokens: int64(snap.Usage.CompletionTokens),
		TotalTokens:      snap.TokenUsed,
		Requests:         snap.ReqUsed,
		ToolCalls:        snap.ToolUsed,
		UnknownReqs:      snap.UnknownReqs,
	}
}

// RecoverOnStartup 恢复上次进程异常退出遗留的运行/请求/工具状态。
func (e *Engine) RecoverOnStartup() (runs, tools, requests int64, err error) {
	return e.store.RecoverInterruptedRuns()
}

// RunHandle 一次运行的句柄。
type RunHandle struct {
	eng        *Engine
	RunID      int64
	SessionID  int64
	PromptName string
	Policy     string
	ClientOpID string

	mu                sync.Mutex
	cancel            context.CancelFunc
	canceled          bool
	finished          bool
	finalStatus       string
	pauseRequested    bool
	paused            bool
	pauseSeq          int64
	pauseID           string
	pausePoint        string
	pauseIter         int
	pendingCorrection string
	resolvedPauses    map[string]ControlResult
	pauseCh           chan struct{}
	done              chan struct{}
	notify            chan struct{}
	lastRequestID     int64
	toolStarts        map[int64]time.Time
	configMeta        map[string]any
	subagentsSpawned  int64
	tokenOvershoot    int64
	persistErrCount   int64
	lastPersistErr    string
	persistErrs       []string
}

// BeginRun 为会话创建运行记录与句柄。同一会话已有活跃运行时返回 ErrSessionBusy。
func (e *Engine) BeginRun(sessionID int64, promptName, policy string, budgetTokens int64, budgetSeconds int) (*RunHandle, error) {
	h, _, err := e.BeginRunOp(sessionID, promptName, policy, budgetTokens, budgetSeconds, "")
	return h, err
}

// BeginRunOp 按可选 client_op_id 幂等创建运行记录与句柄。若命中已有运行则句柄为 nil 且返回已有 runID。
func (e *Engine) BeginRunOp(sessionID int64, promptName, policy string, budgetTokens int64, budgetSeconds int, clientOpID string) (*RunHandle, int64, error) {
	if sessionID <= 0 {
		return nil, 0, fmt.Errorf("无效会话 ID")
	}
	if policy == "" {
		policy = PauseNone
	}
	if !ValidPausePolicy(policy) {
		return nil, 0, fmt.Errorf("无效 pause_policy: %s", policy)
	}
	clientOpID = strings.TrimSpace(clientOpID)
	e.mu.Lock()
	defer e.mu.Unlock()
	if clientOpID != "" {
		if existing, err := e.store.RunByClientOpID(clientOpID); err == nil {
			return nil, existing.ID, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, 0, err
		}
	}
	if _, ok := e.active[sessionID]; ok {
		return nil, 0, fmt.Errorf("%w: 会话 #%d 正在运行", ErrSessionBusy, sessionID)
	}
	runID, replayed, err := e.store.CreateRunOp(sessionID, promptName, policy, budgetTokens, budgetSeconds, clientOpID)
	if err != nil {
		return nil, 0, err
	}
	if replayed {
		return nil, runID, nil
	}
	h := &RunHandle{
		eng: e, RunID: runID, SessionID: sessionID, PromptName: promptName, Policy: policy, ClientOpID: clientOpID,
		pauseCh: make(chan struct{}), done: make(chan struct{}), notify: make(chan struct{}),
		resolvedPauses: map[string]ControlResult{}, toolStarts: map[int64]time.Time{}, configMeta: map[string]any{},
	}
	e.active[sessionID] = h
	return h, 0, nil
}

// ActiveRun 返回会话当前活跃运行句柄（无则 nil）。
func (e *Engine) ActiveRun(sessionID int64) *RunHandle {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.active[sessionID]
}

// SetConfigMeta 设置写入运行配置快照的额外字段（上下文窗口等）。
func (h *RunHandle) SetConfigMeta(meta map[string]any) {
	h.mu.Lock()
	for k, v := range meta {
		h.configMeta[k] = v
	}
	h.mu.Unlock()
}

// SetCancel 绑定运行上下文的取消函数。
func (h *RunHandle) SetCancel(cancel context.CancelFunc) {
	h.mu.Lock()
	h.cancel = cancel
	h.mu.Unlock()
}

// WithContext 将运行句柄与模型请求观察钩子注入 context。
func (h *RunHandle) WithContext(parent context.Context) context.Context {
	ctx := context.WithValue(parent, handleKey{}, h)
	return llm.WithRequestHook(ctx, &requestHook{h: h})
}

func (h *RunHandle) recordPersistError(phase string, err error) {
	if err == nil {
		return
	}
	msg := fmt.Sprintf("%s: %v", phase, err)
	h.mu.Lock()
	h.persistErrCount++
	h.lastPersistErr = msg
	h.persistErrs = appendBounded(h.persistErrs, msg, maxPersistErrHistory)
	h.mu.Unlock()
	h.eng.recordGlobalPersistError(fmt.Sprintf("run#%d.%s", h.RunID, phase), err)
}

// Degraded 返回当前运行的持久化异常状态。
func (h *RunHandle) Degraded() DegradedStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	var errs []string
	if len(h.persistErrs) > 0 {
		errs = append([]string(nil), h.persistErrs...)
	}
	return DegradedStatus{
		Degraded:          h.persistErrCount > 0,
		PersistErrorCount: h.persistErrCount,
		LastPersistError:  h.lastPersistErr,
		Errors:            errs,
	}
}

// SubagentsSpawned 返回本运行成功创建的子代理次数。
func (h *RunHandle) SubagentsSpawned() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.subagentsSpawned
}

// SetTokenOvershoot 记录结算时超出预算的 Token 量。
func (h *RunHandle) SetTokenOvershoot(v int64) {
	h.mu.Lock()
	h.tokenOvershoot = v
	h.mu.Unlock()
}

// PauseInfo 返回当前暂停点元信息（未暂停时为空）。
func (h *RunHandle) PauseInfo() (pauseID, pausePoint string, pauseIter int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.paused {
		return "", "", 0
	}
	return h.pauseID, h.pausePoint, h.pauseIter
}

// MarkRunning 标记运行进入 running 并发出 run.started 事件。
func (h *RunHandle) MarkRunning() {
	if err := h.eng.store.SetRunStarted(h.RunID); err != nil {
		h.recordPersistError("set_run_started", err)
		logging.L("infra").Warn("标记运行启动失败", "event", "infra.run_error", "run", h.RunID, "err", err)
	}
	h.eng.emitForRun(h, h.SessionID, h.RunID, "run.started", map[string]any{
		"run_id": h.RunID, "session_id": h.SessionID, "prompt_name": h.PromptName,
		"pause_policy": h.Policy, "client_op_id": h.ClientOpID,
	})
}

// Done 在运行结束（终态落盘后）关闭。
func (h *RunHandle) Done() <-chan struct{} { return h.done }

// Cancel 取消运行上下文。
func (h *RunHandle) Cancel() {
	_, _ = h.CancelWithTarget(PauseTarget{})
}

// CancelWithTarget 按可选 run_id + pause_id 校验后取消运行。重放已处理的 pause_id 返回既有结果且不影响当前运行。
func (h *RunHandle) CancelWithTarget(target PauseTarget) (ControlResult, error) {
	h.mu.Lock()
	if target.RunID > 0 && target.RunID != h.RunID {
		h.mu.Unlock()
		return ControlResult{}, fmt.Errorf("%w: run_id=%d 不匹配当前运行 #%d", ErrConflict, target.RunID, h.RunID)
	}
	if target.PauseID != "" {
		if prev, ok := h.resolvedPauses[target.PauseID]; ok {
			st, paused, _ := h.statusLocked()
			prev.Replayed = true
			prev.State = st
			prev.Paused = paused
			h.mu.Unlock()
			return prev, nil
		}
		if !h.paused || h.pauseID != target.PauseID {
			h.mu.Unlock()
			return ControlResult{}, fmt.Errorf("%w: pause_id=%q 不匹配当前暂停点 %q", ErrConflict, target.PauseID, h.pauseID)
		}
	}
	if h.finished {
		st, _, _ := h.statusLocked()
		h.mu.Unlock()
		return ControlResult{RunID: h.RunID, State: st, Paused: false, Action: "cancel"}, ErrRunFinished
	}
	h.canceled = true
	h.pauseRequested = false
	h.pendingCorrection = ""
	pid := h.pauseID
	cancel := h.cancel
	res := ControlResult{RunID: h.RunID, PauseID: pid, State: "canceling", Paused: h.paused, Action: "cancel"}
	if pid != "" {
		h.resolvedPauses[pid] = res
	}
	h.broadcastLocked()
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return res, nil
}

// Canceled 是否收到外部取消请求。
func (h *RunHandle) Canceled() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.canceled
}

// Pause 请求在下一个安全边界暂停。
func (h *RunHandle) Pause() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.finished {
		return ErrRunFinished
	}
	if h.canceled {
		return context.Canceled
	}
	h.pauseRequested = true
	return nil
}

// Resume 恢复被暂停的运行（并清除尚未生效的暂停请求）。
func (h *RunHandle) Resume() error {
	_, err := h.ResumeWithTarget(PauseTarget{})
	return err
}

// ResumeWithTarget 按可选 run_id + pause_id 校验后恢复运行；可选 correction 仅在下一次求解请求前注入一次。
func (h *RunHandle) ResumeWithTarget(target PauseTarget) (ControlResult, error) {
	corr := strings.TrimSpace(target.Correction)
	h.mu.Lock()
	if target.RunID > 0 && target.RunID != h.RunID {
		h.mu.Unlock()
		return ControlResult{}, fmt.Errorf("%w: run_id=%d 不匹配当前运行 #%d", ErrConflict, target.RunID, h.RunID)
	}
	if target.PauseID != "" {
		if prev, ok := h.resolvedPauses[target.PauseID]; ok {
			st, paused, _ := h.statusLocked()
			prev.Replayed = true
			prev.State = st
			prev.Paused = paused
			h.mu.Unlock()
			return prev, nil
		}
		if !h.paused || h.pauseID != target.PauseID {
			h.mu.Unlock()
			return ControlResult{}, fmt.Errorf("%w: pause_id=%q 不匹配当前暂停点 %q", ErrConflict, target.PauseID, h.pauseID)
		}
	}
	if h.finished {
		h.mu.Unlock()
		return ControlResult{}, ErrRunFinished
	}
	if corr != "" && !h.paused {
		h.mu.Unlock()
		return ControlResult{}, fmt.Errorf("%w: 当前未暂停，无法在安全边界注入纠偏指令", ErrBadState)
	}
	h.pauseRequested = false
	wasPaused := h.paused
	point, iter, pid := h.pausePoint, h.pauseIter, h.pauseID
	res := ControlResult{
		RunID: h.RunID, PauseID: pid, State: "running", Paused: false,
		Action: "resume", CorrectionAccepted: corr != "",
	}
	if wasPaused {
		h.paused = false
		h.pauseID = ""
		if corr != "" {
			h.pendingCorrection = corr
		}
		if pid != "" {
			h.resolvedPauses[pid] = res
		}
		close(h.pauseCh)
		h.pauseCh = make(chan struct{})
		h.broadcastLocked()
	}
	h.mu.Unlock()
	if wasPaused {
		if err := h.eng.store.SetRunStatus(h.RunID, "running"); err != nil {
			h.recordPersistError("set_run_status_running", err)
			logging.L("infra").Warn("更新运行状态失败", "event", "infra.run_error", "run", h.RunID, "status", "running", "err", err)
		}
		h.eng.emitForRun(h, h.SessionID, h.RunID, "run.resumed", map[string]any{
			"run_id": h.RunID, "session_id": h.SessionID, "iteration": iter,
			"point": point, "pause_id": pid, "has_correction": corr != "",
			"correction_bytes": len(corr),
		})
	}
	return res, nil
}

func (h *RunHandle) broadcastLocked() {
	if h.notify != nil {
		close(h.notify)
	}
	h.notify = make(chan struct{})
}

func (h *RunHandle) statusLocked() (status string, paused bool, canceled bool) {
	if h.finished {
		if h.finalStatus != "" {
			return h.finalStatus, false, h.canceled
		}
		return "completed", false, h.canceled
	}
	if h.canceled {
		return "canceling", h.paused, true
	}
	if h.paused {
		return "paused", true, false
	}
	return "running", false, false
}

// Status 返回当前运行状态描述（供状态查询）。
func (h *RunHandle) Status() (status string, paused bool, canceled bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.statusLocked()
}

// WaitState 等待运行状态满足条件（或运行结束/ctx 取消）。
func (h *RunHandle) WaitState(ctx context.Context, ok func(status string, paused, canceled bool) bool) (string, bool, error) {
	for {
		h.mu.Lock()
		st, paused, canceled := h.statusLocked()
		if h.finished || ok(st, paused, canceled) {
			h.mu.Unlock()
			return st, paused, nil
		}
		ch := h.notify
		h.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return "", false, ctx.Err()
		}
	}
}

// Finish 写入运行终态、清理活跃表并发出 run.finished 事件；幂等。
func (h *RunHandle) Finish(status, errStr, answer string, usage store.RunUsage, durationMS int64) {
	h.mu.Lock()
	if h.finished {
		h.mu.Unlock()
		return
	}
	h.finished = true
	h.finalStatus = status
	overshoot := h.tokenOvershoot
	spawned := h.subagentsSpawned
	h.broadcastLocked()
	h.mu.Unlock()

	if err := h.eng.store.FinishRun(h.RunID, status, errStr, answer, usage, durationMS); err != nil {
		h.recordPersistError("finish_run", err)
		logging.L("infra").Warn("写入运行终态失败", "event", "infra.run_error", "run", h.RunID, "status", status, "err", err)
	}
	if err := h.eng.store.SetRunExtras(h.RunID, overshoot, spawned); err != nil {
		h.recordPersistError("set_run_extras", err)
		logging.L("infra").Warn("写入运行附加统计失败", "event", "infra.run_error", "run", h.RunID, "err", err)
	}
	h.eng.emitForRun(h, h.SessionID, h.RunID, "run.finished", map[string]any{
		"run_id": h.RunID, "session_id": h.SessionID, "status": status, "error": errStr,
		"duration_ms": durationMS, "usage": usage, "token_overshoot": overshoot,
		"subagents_spawned": spawned, "degraded": h.Degraded().Degraded,
	})
	h.mu.Lock()
	diag := &runDiagnostic{
		persistErrCount:  h.persistErrCount,
		lastPersistErr:   h.lastPersistErr,
		persistErrs:      append([]string(nil), h.persistErrs...),
		subagentsSpawned: h.subagentsSpawned,
	}
	if len(h.resolvedPauses) > 0 {
		diag.resolvedPauses = make(map[string]ControlResult, len(h.resolvedPauses))
		for k, v := range h.resolvedPauses {
			diag.resolvedPauses[k] = v
		}
	}
	h.mu.Unlock()
	h.eng.saveRunDiag(h.RunID, diag)
	h.eng.mu.Lock()
	if h.eng.active[h.SessionID] == h {
		delete(h.eng.active, h.SessionID)
	}
	h.eng.mu.Unlock()
	close(h.done)
}

func (h *RunHandle) emitToolFinished(id int64, status, result, errStr string) {
	h.mu.Lock()
	start, ok := h.toolStarts[id]
	if ok {
		delete(h.toolStarts, id)
	}
	h.mu.Unlock()
	dur := int64(0)
	if ok {
		dur = time.Since(start).Milliseconds()
	}
	if err := h.eng.store.FinishToolExecution(id, status, result, errStr, dur); err != nil {
		h.recordPersistError("finish_tool_execution", err)
		logging.L("infra").Warn("写入工具执行结果失败", "event", "infra.tool_error", "tool_exec", id, "status", status, "err", err)
	}
}

func (e *Engine) emit(sessionID, runID int64, typ string, data map[string]any) {
	e.emitForRun(nil, sessionID, runID, typ, data)
}

func (e *Engine) emitForRun(h *RunHandle, sessionID, runID int64, typ string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	b, err := json.Marshal(data)
	if err != nil {
		b = []byte("{}")
	}
	if _, err := e.store.InsertEvent(sessionID, runID, typ, string(b)); err != nil {
		if h != nil {
			h.recordPersistError("event_"+typ, err)
		} else {
			e.recordGlobalPersistError("event_"+typ, err)
		}
		logging.L("infra").Warn("事件落盘失败", "event", "infra.event_error", "type", typ, "session", sessionID, "err", err)
	}
}

// --- context 挂钩 ---

type (
	handleKey struct{}
	turnKey   struct{}
	reqKey    struct{}
)

type turnInfo struct {
	handle    *RunHandle
	turnID    int64
	iteration int
	started   time.Time
}

func handleFrom(ctx context.Context) *RunHandle {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(handleKey{}).(*RunHandle)
	return h
}

func turnFrom(ctx context.Context) *turnInfo {
	if ctx == nil {
		return nil
	}
	ti, _ := ctx.Value(turnKey{}).(turnInfo)
	if ti.handle == nil {
		return nil
	}
	return &ti
}

// BeginIteration 为一轮迭代创建 turn 记录并返回携带轮次信息的 context。
// 非根会话（子代理）返回屏蔽轮次信息的 context，避免干扰父运行。
func BeginIteration(ctx context.Context, sessionID int64, iteration int) context.Context {
	h := handleFrom(ctx)
	if h == nil {
		return ctx
	}
	if sessionID != h.SessionID {
		return context.WithValue(ctx, turnKey{}, turnInfo{})
	}
	turnID, err := h.eng.store.CreateTurn(h.RunID, sessionID, iteration)
	if err != nil {
		h.recordPersistError("create_turn", err)
		logging.L("infra").Warn("创建轮次记录失败", "event", "infra.turn_error", "run", h.RunID, "err", err)
		return context.WithValue(ctx, turnKey{}, turnInfo{})
	}
	return context.WithValue(ctx, turnKey{}, turnInfo{handle: h, turnID: turnID, iteration: iteration, started: time.Now()})
}

// Gate 在安全执行边界检查暂停策略与外部暂停请求；需要暂停时阻塞到 resume 或取消。
// point: "turn"（每轮开始前）或 "pre_request"（每次模型请求前，Auto 完成后）。
func Gate(ctx context.Context, point string) error {
	_, _, err := GateCorrection(ctx, point)
	return err
}

// GateCorrection 在安全边界检查暂停；返回恢复时携带的单次纠偏文本与对应 pause_id。
func GateCorrection(ctx context.Context, point string) (correction, pauseID string, err error) {
	ti := turnFrom(ctx)
	if ti == nil {
		return "", "", nil
	}
	h := ti.handle
	h.mu.Lock()
	if h.finished {
		h.mu.Unlock()
		return "", "", context.Canceled
	}
	if err := ctx.Err(); err != nil {
		h.mu.Unlock()
		return "", "", err
	}
	auto := (h.Policy == PauseEachTurn && point == "turn" && ti.iteration > 1) ||
		(h.Policy == PauseBeforeRequest && point == "pre_request")
	manual := h.pauseRequested
	if !auto && !manual {
		h.mu.Unlock()
		return "", "", nil
	}
	if h.paused { // 同一边界不应重复进入；防御性等待
		ch := h.pauseCh
		pid := h.pauseID
		h.mu.Unlock()
		select {
		case <-ch:
			h.mu.Lock()
			corr := h.pendingCorrection
			h.pendingCorrection = ""
			h.mu.Unlock()
			return corr, pid, ctx.Err()
		case <-ctx.Done():
			return "", pid, ctx.Err()
		}
	}
	h.pauseSeq++
	pid := fmt.Sprintf("r%d-p%d", h.RunID, h.pauseSeq)
	h.paused = true
	h.pauseRequested = false
	h.pauseID = pid
	h.pausePoint = point
	h.pauseIter = ti.iteration
	reason := "manual"
	if auto && !manual {
		reason = "auto"
	}
	ch := h.pauseCh
	h.broadcastLocked()
	h.mu.Unlock()

	if err := h.eng.store.SetRunStatus(h.RunID, "paused"); err != nil {
		h.recordPersistError("set_run_status_paused", err)
		logging.L("infra").Warn("更新运行暂停状态失败", "event", "infra.run_error", "run", h.RunID, "status", "paused", "err", err)
	}
	h.eng.emitForRun(h, h.SessionID, h.RunID, "run.paused", map[string]any{
		"run_id": h.RunID, "session_id": h.SessionID, "turn_id": ti.turnID,
		"iteration": ti.iteration, "point": point, "reason": reason, "pause_id": pid,
	})
	select {
	case <-ch:
		h.mu.Lock()
		corr := h.pendingCorrection
		h.pendingCorrection = ""
		h.mu.Unlock()
		return corr, pid, ctx.Err()
	case <-ctx.Done():
		h.mu.Lock()
		if h.paused {
			h.paused = false
			h.pauseID = ""
			h.pendingCorrection = ""
			h.pauseCh = make(chan struct{})
			h.broadcastLocked()
		}
		h.mu.Unlock()
		return "", pid, ctx.Err()
	}
}

// RecordCorrectionInjected 记录恢复时携带的纠偏消息已持久化。
func RecordCorrectionInjected(ctx context.Context, sessionID, messageID int64, point, pauseID string) {
	ti := turnFrom(ctx)
	if ti == nil || sessionID != ti.handle.SessionID {
		return
	}
	h := ti.handle
	h.eng.emitForRun(h, sessionID, h.RunID, "correction.injected", map[string]any{
		"run_id": h.RunID, "session_id": sessionID, "turn_id": ti.turnID,
		"pause_id": pauseID, "point": point, "message_id": messageID,
	})
}

// RecordSubagentSpawn 记录本运行成功派生一次子代理。
func RecordSubagentSpawn(ctx context.Context) {
	h := handleFrom(ctx)
	if h == nil {
		return
	}
	h.mu.Lock()
	h.subagentsSpawned++
	h.mu.Unlock()
}

// RecordTurnDone 在助手回复（含工具批次）落盘后更新轮次、消息映射并发出 turn.completed 事件。
func RecordTurnDone(ctx context.Context, sessionID int64, final bool, assistantMessageID int64, toolMessageIDs []int64) {
	ti := turnFrom(ctx)
	if ti == nil || sessionID != ti.handle.SessionID {
		return
	}
	h := ti.handle
	h.mu.Lock()
	reqID := h.lastRequestID
	h.mu.Unlock()
	if err := h.eng.store.FinishTurn(ti.turnID, reqID, assistantMessageID, len(toolMessageIDs), final, time.Since(ti.started).Milliseconds()); err != nil {
		h.recordPersistError("finish_turn", err)
		logging.L("infra").Warn("更新轮次结果失败", "event", "infra.turn_error", "turn", ti.turnID, "run", h.RunID, "err", err)
	}
	if assistantMessageID > 0 {
		if err := h.eng.store.MapMessageTurn(assistantMessageID, sessionID, ti.turnID, reqID); err != nil {
			h.recordPersistError("map_message_turn", err)
			logging.L("infra").Warn("记录消息轮次映射失败", "event", "infra.turn_error", "message", assistantMessageID, "turn", ti.turnID, "err", err)
		}
	}
	for _, id := range toolMessageIDs {
		if id > 0 {
			if err := h.eng.store.MapMessageTurn(id, sessionID, ti.turnID, reqID); err != nil {
				h.recordPersistError("map_message_turn", err)
				logging.L("infra").Warn("记录消息轮次映射失败", "event", "infra.turn_error", "message", id, "turn", ti.turnID, "err", err)
			}
		}
	}
	h.eng.emitForRun(h, sessionID, h.RunID, "turn.completed", map[string]any{
		"run_id": h.RunID, "session_id": sessionID, "turn_id": ti.turnID, "iteration": ti.iteration,
		"final": final, "assistant_message_id": assistantMessageID, "tool_message_ids": toolMessageIDs,
	})
}

// ToolStarted 记录工具执行意图（落盘 started）；无追踪时返回 (0, nil)，写入失败时返回 error 以阻止未记录的副作用执行。
func ToolStarted(ctx context.Context, sessionID int64, name, callID, args string) (int64, error) {
	ti := turnFrom(ctx)
	if ti == nil || sessionID != ti.handle.SessionID {
		return 0, nil
	}
	h := ti.handle
	h.mu.Lock()
	reqID := h.lastRequestID
	h.mu.Unlock()
	id, err := h.eng.store.CreateToolExecution(sessionID, h.RunID, ti.turnID, reqID, callID, name, args)
	if err != nil {
		h.recordPersistError("create_tool_execution", err)
		logging.L("infra").Warn("记录工具执行意图失败", "event", "infra.tool_error", "tool", name, "run", h.RunID, "err", err)
		return 0, err
	}
	h.mu.Lock()
	h.toolStarts[id] = time.Now()
	h.mu.Unlock()
	return id, nil
}

// ToolFinished 记录工具执行结果状态（done / failed）。
func ToolFinished(ctx context.Context, sessionID int64, id int64, output, errStr string) {
	ti := turnFrom(ctx)
	if ti == nil || sessionID != ti.handle.SessionID || id == 0 {
		return
	}
	status := "done"
	if errStr != "" {
		status = "failed"
	}
	ti.handle.emitToolFinished(id, status, output, errStr)
}

// ToolDenied 记录未获准入/被取消/越权而未执行的工具调用（denied）。
func ToolDenied(ctx context.Context, sessionID int64, name, callID, args, reason string) {
	ti := turnFrom(ctx)
	if ti == nil || sessionID != ti.handle.SessionID {
		return
	}
	h := ti.handle
	h.mu.Lock()
	reqID := h.lastRequestID
	h.mu.Unlock()
	id, err := h.eng.store.CreateToolExecution(sessionID, h.RunID, ti.turnID, reqID, callID, name, args)
	if err != nil {
		h.recordPersistError("create_tool_execution_denied", err)
		logging.L("infra").Warn("记录工具拒绝记录失败", "event", "infra.tool_error", "tool", name, "run", h.RunID, "err", err)
		return
	}
	h.emitToolFinished(id, "denied", "", reason)
}

// CompactionInfo Auto/Reactive 归档事件信息。
type CompactionInfo struct {
	Trigger          string
	RangeStart       int64
	RangeEnd         int64
	TailStartID      int64
	Summarized       int
	SummaryGenerated bool
	SummaryAdopted   bool
	Reason           string
	Saved            bool
}

// CompactionStarted 发出 auto.started 事件。
func CompactionStarted(ctx context.Context, sessionID int64, trigger string, rangeStart, rangeEnd int64) {
	h := handleFrom(ctx)
	if h == nil {
		return
	}
	h.eng.emitForRun(h, sessionID, h.RunID, "auto.started", map[string]any{
		"run_id": h.RunID, "session_id": sessionID, "trigger": trigger,
		"range_start": rangeStart, "range_end": rangeEnd, "tail_start_id": rangeEnd,
	})
}

// CompactionDone 记录归档结果并发出 auto.completed 事件。
func CompactionDone(ctx context.Context, sessionID int64, info CompactionInfo) {
	h := handleFrom(ctx)
	if h == nil {
		return
	}
	ev := store.CompactionEvent{
		SessionID: sessionID, RunID: h.RunID, Trigger: info.Trigger,
		RangeStart: info.RangeStart, RangeEnd: info.RangeEnd, TailStartID: info.TailStartID,
		Summarized: info.Summarized, SummaryGenerated: info.SummaryGenerated, SummaryAdopted: info.SummaryAdopted,
		Reason: info.Reason, Saved: info.Saved,
	}
	id, err := h.eng.store.InsertCompactionEvent(ev)
	if err != nil {
		h.recordPersistError("insert_compaction_event", err)
		logging.L("infra").Warn("归档记录失败", "event", "infra.compaction_error", "session", sessionID, "err", err)
	}
	h.eng.emitForRun(h, sessionID, h.RunID, "auto.completed", map[string]any{
		"compaction_id": id, "run_id": h.RunID, "session_id": sessionID, "trigger": info.Trigger,
		"range_start": info.RangeStart, "range_end": info.RangeEnd, "tail_start_id": info.TailStartID,
		"summarized": info.Summarized, "summary_generated": info.SummaryGenerated,
		"summary_adopted": info.SummaryAdopted, "reason": info.Reason, "saved": info.Saved,
	})
}

// --- 模型请求观察 ---

// SnapshotEntry 请求视图中的一条消息条目。
// ID>0 且未折叠时仅存 ID 引用，重建时从 messages 表取原文；
// 折叠消息、系统提示、临时注入消息（ID=0）保存实际生效的 Content（及图片）。
type SnapshotEntry struct {
	ID               int64           `json:"id"`
	Role             string          `json:"role"`
	Name             string          `json:"name,omitempty"`
	Folded           bool            `json:"folded,omitempty"`
	Content          *string         `json:"content,omitempty"`
	ToolCalls        []llm.ToolCall  `json:"tool_calls,omitempty"`
	ToolCallID       string          `json:"tool_call_id,omitempty"`
	ReasoningContent *string         `json:"reasoning_content,omitempty"`
	Images           []llm.ImagePart `json:"images,omitempty"`
	Truncated        bool            `json:"truncated,omitempty"`
}

func buildSnapshot(msgs []llm.Message) []SnapshotEntry {
	out := make([]SnapshotEntry, 0, len(msgs))
	for _, m := range msgs {
		e := SnapshotEntry{ID: m.ID, Role: m.Role, Name: m.Name, Folded: m.MicroCleared, ToolCallID: m.ToolCallID, Truncated: m.Truncated}
		switch {
		case m.MicroCleared:
			c := m.Content
			e.Content = &c
			if len(m.ToolCalls) > 0 {
				e.ToolCalls = m.ToolCalls
			}
			if m.ReasoningContent != "" {
				r := m.ReasoningContent
				e.ReasoningContent = &r
			}
		case m.ID == 0:
			c := m.Content
			e.Content = &c
			if len(m.ToolCalls) > 0 {
				e.ToolCalls = m.ToolCalls
			}
			if m.ReasoningContent != "" {
				r := m.ReasoningContent
				e.ReasoningContent = &r
			}
			if len(m.Images) > 0 {
				e.Images = m.Images
			}
		}
		out = append(out, e)
	}
	return out
}

func toolsFingerprint(tools []llm.Tool) string {
	b, err := json.Marshal(tools)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type requestHook struct{ h *RunHandle }

func (rh *requestHook) RequestStarted(ctx context.Context, info llm.RequestInfo) context.Context {
	h := rh.h
	sid := logging.SessionID(ctx)
	if sid <= 0 {
		sid = h.SessionID
	}
	var turnID int64
	iteration := 0
	if ti := turnFrom(ctx); ti != nil && ti.handle == h && sid == h.SessionID {
		turnID, iteration = ti.turnID, ti.iteration
	}
	hash := toolsFingerprint(info.Tools)
	reqID, err := h.eng.store.CreateRequest(h.RunID, sid, turnID, iteration, info.Kind, info.Model, info.Thinking, hash)
	if err != nil {
		h.recordPersistError("create_request", err)
		logging.L("infra").Warn("请求记录失败", "event", "infra.request_error", "run", h.RunID, "err", err)
		return ctx
	}
	if sid == h.SessionID {
		h.mu.Lock()
		if info.Kind == "stream" {
			h.lastRequestID = reqID
		}
		h.mu.Unlock()
	}
	if info.Kind == "stream" {
		entries := buildSnapshot(info.Messages)
		if b, err := json.Marshal(entries); err == nil {
			if err := h.eng.store.SaveContextSnapshot(reqID, sid, h.RunID, turnID, string(b)); err != nil {
				h.recordPersistError("save_context_snapshot", err)
				logging.L("infra").Warn("上下文快照保存失败", "event", "infra.snapshot_error", "request", reqID, "err", err)
			}
		}
	}
	if sid == h.SessionID && info.Kind == "stream" {
		h.captureConfig(info, hash)
	}
	return context.WithValue(ctx, reqKey{}, reqID)
}

func (h *RunHandle) captureConfig(info llm.RequestInfo, toolsSHA string) {
	systemPrompt := ""
	for _, m := range info.Messages {
		if m.Role == llm.RoleSystem {
			systemPrompt = m.Content
			break
		}
	}
	h.mu.Lock()
	cfg := map[string]any{
		"model":            info.Model,
		"base_url":         info.BaseURL,
		"thinking":         info.Thinking,
		"prompt_name":      h.PromptName,
		"system_prompt":    systemPrompt,
		"tool_defs":        info.Tools,
		"tool_defs_sha256": toolsSHA,
	}
	for k, v := range h.configMeta {
		cfg[k] = v
	}
	h.mu.Unlock()
	if b, err := json.Marshal(cfg); err == nil {
		if err := h.eng.store.SetRunModelConfig(h.RunID, string(b)); err != nil {
			h.recordPersistError("set_run_model_config", err)
			logging.L("infra").Warn("写入模型配置快照失败", "event", "infra.config_error", "run", h.RunID, "err", err)
		}
	}
}

func (rh *requestHook) RequestFinished(ctx context.Context, info llm.RequestInfo, res llm.RequestResult) {
	reqID, _ := ctx.Value(reqKey{}).(int64)
	if reqID == 0 {
		return
	}
	h := rh.h
	status, errStr := "done", ""
	if res.Err != nil {
		status, errStr = "error", res.Err.Error()
	}
	response := ""
	if res.Response.Role != "" || res.Response.Content != "" || len(res.Response.ToolCalls) > 0 || res.Response.ReasoningContent != "" {
		if b, err := json.Marshal(res.Response); err == nil {
			response = string(b)
		}
	}
	u := res.Usage
	total := u.PromptTokens + u.CompletionTokens
	if err := h.eng.store.FinishRequest(reqID, status, errStr, res.Duration.Milliseconds(),
		u.PromptTokens, u.CachedTokens, u.CompletionTokens, total,
		u.Known, u.PromptKnown, u.CachedKnown, u.CompletionKnown, response); err != nil {
		h.recordPersistError("finish_request", err)
		logging.L("infra").Warn("更新请求记录失败", "event", "infra.request_error", "request", reqID, "run", h.RunID, "err", err)
	}
}

// 兼容 compile 期使用。
var _ = strings.TrimSpace
