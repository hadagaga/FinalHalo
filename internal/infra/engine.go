// Package infra 为 FinalHalo 提供外部调度所需的基础设施：
// 运行生命周期、安全边界暂停/恢复、请求与上下文快照、事件、工具执行意图记录。
//
// 所有挂钩均通过 context 注入；未注入时（TUI、单元测试、直接调用 Agent）不产生任何行为变化。
package infra

import (
	"context"
	"crypto/sha256"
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
)

// ValidPausePolicy 校验暂停策略。
func ValidPausePolicy(p string) bool {
	return p == PauseNone || p == PauseEachTurn || p == PauseBeforeRequest
}

// Engine 基础设施运行时：管理活跃运行并持久化事件/请求/工具记录。
type Engine struct {
	store *store.Store

	mu     sync.Mutex
	active map[int64]*RunHandle
}

// NewEngine 创建引擎。
func NewEngine(st *store.Store) *Engine {
	return &Engine{store: st, active: map[int64]*RunHandle{}}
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

	mu             sync.Mutex
	cancel         context.CancelFunc
	canceled       bool
	finished       bool
	finalStatus    string
	pauseRequested bool
	paused         bool
	pausePoint     string
	pauseIter      int
	pauseCh        chan struct{}
	done           chan struct{}
	notify         chan struct{}
	lastRequestID  int64
	toolStarts     map[int64]time.Time
	configMeta     map[string]any
}

// BeginRun 为会话创建运行记录与句柄。同一会话已有活跃运行时返回 ErrSessionBusy。
func (e *Engine) BeginRun(sessionID int64, promptName, policy string, budgetTokens int64, budgetSeconds int) (*RunHandle, error) {
	if sessionID <= 0 {
		return nil, fmt.Errorf("无效会话 ID")
	}
	if policy == "" {
		policy = PauseNone
	}
	if !ValidPausePolicy(policy) {
		return nil, fmt.Errorf("无效 pause_policy: %s", policy)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.active[sessionID]; ok {
		return nil, fmt.Errorf("%w: 会话 #%d 正在运行", ErrSessionBusy, sessionID)
	}
	runID, err := e.store.CreateRun(sessionID, promptName, policy, budgetTokens, budgetSeconds)
	if err != nil {
		return nil, err
	}
	h := &RunHandle{
		eng: e, RunID: runID, SessionID: sessionID, PromptName: promptName, Policy: policy,
		pauseCh: make(chan struct{}), done: make(chan struct{}), notify: make(chan struct{}),
		toolStarts: map[int64]time.Time{}, configMeta: map[string]any{},
	}
	e.active[sessionID] = h
	return h, nil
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

// MarkRunning 标记运行进入 running 并发出 run.started 事件。
func (h *RunHandle) MarkRunning() {
	if err := h.eng.store.SetRunStarted(h.RunID); err != nil {
		logging.L("infra").Warn("标记运行启动失败", "event", "infra.run_error", "run", h.RunID, "err", err)
	}
	h.eng.emit(h.SessionID, h.RunID, "run.started", map[string]any{
		"run_id": h.RunID, "session_id": h.SessionID, "prompt_name": h.PromptName, "pause_policy": h.Policy,
	})
}

// Done 在运行结束（终态落盘后）关闭。
func (h *RunHandle) Done() <-chan struct{} { return h.done }

// Cancel 取消运行上下文。
func (h *RunHandle) Cancel() {
	h.mu.Lock()
	if h.finished {
		h.mu.Unlock()
		return
	}
	h.canceled = true
	h.pauseRequested = false
	cancel := h.cancel
	h.broadcastLocked()
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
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
	h.mu.Lock()
	if h.finished {
		h.mu.Unlock()
		return ErrRunFinished
	}
	h.pauseRequested = false
	wasPaused := h.paused
	point, iter := h.pausePoint, h.pauseIter
	if wasPaused {
		h.paused = false
		close(h.pauseCh)
		h.pauseCh = make(chan struct{})
		h.broadcastLocked()
	}
	h.mu.Unlock()
	if wasPaused {
		if err := h.eng.store.SetRunStatus(h.RunID, "running"); err != nil {
			logging.L("infra").Warn("更新运行状态失败", "event", "infra.run_error", "run", h.RunID, "status", "running", "err", err)
		}
		h.eng.emit(h.SessionID, h.RunID, "run.resumed", map[string]any{
			"run_id": h.RunID, "session_id": h.SessionID, "iteration": iter, "point": point,
		})
	}
	return nil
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
	h.broadcastLocked()
	h.mu.Unlock()

	if err := h.eng.store.FinishRun(h.RunID, status, errStr, answer, usage, durationMS); err != nil {
		logging.L("infra").Warn("写入运行终态失败", "event", "infra.run_error", "run", h.RunID, "status", status, "err", err)
	}
	h.eng.mu.Lock()
	if h.eng.active[h.SessionID] == h {
		delete(h.eng.active, h.SessionID)
	}
	h.eng.mu.Unlock()
	h.eng.emit(h.SessionID, h.RunID, "run.finished", map[string]any{
		"run_id": h.RunID, "session_id": h.SessionID, "status": status, "error": errStr,
		"duration_ms": durationMS, "usage": usage,
	})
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
		logging.L("infra").Warn("写入工具执行结果失败", "event", "infra.tool_error", "tool_exec", id, "status", status, "err", err)
	}
}

func (e *Engine) emit(sessionID, runID int64, typ string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	b, err := json.Marshal(data)
	if err != nil {
		b = []byte("{}")
	}
	if _, err := e.store.InsertEvent(sessionID, runID, typ, string(b)); err != nil {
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
		logging.L("infra").Warn("创建轮次记录失败", "event", "infra.turn_error", "run", h.RunID, "err", err)
		return context.WithValue(ctx, turnKey{}, turnInfo{})
	}
	return context.WithValue(ctx, turnKey{}, turnInfo{handle: h, turnID: turnID, iteration: iteration, started: time.Now()})
}

// Gate 在安全执行边界检查暂停策略与外部暂停请求；需要暂停时阻塞到 resume 或取消。
// point: "turn"（每轮开始前）或 "pre_request"（每次模型请求前，Auto 完成后）。
func Gate(ctx context.Context, point string) error {
	ti := turnFrom(ctx)
	if ti == nil {
		return nil
	}
	h := ti.handle
	h.mu.Lock()
	if h.finished {
		h.mu.Unlock()
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		h.mu.Unlock()
		return err
	}
	auto := (h.Policy == PauseEachTurn && point == "turn" && ti.iteration > 1) ||
		(h.Policy == PauseBeforeRequest && point == "pre_request")
	manual := h.pauseRequested
	if !auto && !manual {
		h.mu.Unlock()
		return nil
	}
	if h.paused { // 同一边界不应重复进入；防御性等待
		ch := h.pauseCh
		h.mu.Unlock()
		select {
		case <-ch:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	h.paused = true
	h.pauseRequested = false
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
		logging.L("infra").Warn("更新运行暂停状态失败", "event", "infra.run_error", "run", h.RunID, "status", "paused", "err", err)
	}
	h.eng.emit(h.SessionID, h.RunID, "run.paused", map[string]any{
		"run_id": h.RunID, "session_id": h.SessionID, "turn_id": ti.turnID,
		"iteration": ti.iteration, "point": point, "reason": reason,
	})
	select {
	case <-ch:
		return ctx.Err()
	case <-ctx.Done():
		h.mu.Lock()
		if h.paused {
			h.paused = false
			h.pauseCh = make(chan struct{})
			h.broadcastLocked()
		}
		h.mu.Unlock()
		return ctx.Err()
	}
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
		logging.L("infra").Warn("更新轮次结果失败", "event", "infra.turn_error", "turn", ti.turnID, "run", h.RunID, "err", err)
	}
	if assistantMessageID > 0 {
		if err := h.eng.store.MapMessageTurn(assistantMessageID, sessionID, ti.turnID, reqID); err != nil {
			logging.L("infra").Warn("记录消息轮次映射失败", "event", "infra.turn_error", "message", assistantMessageID, "turn", ti.turnID, "err", err)
		}
	}
	for _, id := range toolMessageIDs {
		if id > 0 {
			if err := h.eng.store.MapMessageTurn(id, sessionID, ti.turnID, reqID); err != nil {
				logging.L("infra").Warn("记录消息轮次映射失败", "event", "infra.turn_error", "message", id, "turn", ti.turnID, "err", err)
			}
		}
	}
	h.eng.emit(sessionID, h.RunID, "turn.completed", map[string]any{
		"run_id": h.RunID, "session_id": sessionID, "turn_id": ti.turnID, "iteration": ti.iteration,
		"final": final, "assistant_message_id": assistantMessageID, "tool_message_ids": toolMessageIDs,
	})
}

// ToolStarted 记录工具执行意图（落盘 started）；返回记录 ID（无追踪时返回 0）。
func ToolStarted(ctx context.Context, sessionID int64, name, callID, args string) int64 {
	ti := turnFrom(ctx)
	if ti == nil || sessionID != ti.handle.SessionID {
		return 0
	}
	h := ti.handle
	h.mu.Lock()
	reqID := h.lastRequestID
	h.mu.Unlock()
	id, err := h.eng.store.CreateToolExecution(sessionID, h.RunID, ti.turnID, reqID, callID, name, args)
	if err != nil {
		return 0
	}
	h.mu.Lock()
	h.toolStarts[id] = time.Now()
	h.mu.Unlock()
	return id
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

// ToolDenied 记录未获准入/被取消而未执行的工具调用（denied）。
func ToolDenied(ctx context.Context, sessionID int64, name, callID, args, reason string) {
	ti := turnFrom(ctx)
	if ti == nil || sessionID != ti.handle.SessionID {
		return
	}
	h := ti.handle
	h.mu.Lock()
	reqID := h.lastRequestID
	h.mu.Unlock()
	if id, err := h.eng.store.CreateToolExecution(sessionID, h.RunID, ti.turnID, reqID, callID, name, args); err == nil {
		h.emitToolFinished(id, "denied", "", reason)
	}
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
	h.eng.emit(sessionID, h.RunID, "auto.started", map[string]any{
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
		logging.L("infra").Warn("归档记录失败", "event", "infra.compaction_error", "session", sessionID, "err", err)
	}
	h.eng.emit(sessionID, h.RunID, "auto.completed", map[string]any{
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
		logging.L("infra").Warn("更新请求记录失败", "event", "infra.request_error", "request", reqID, "run", h.RunID, "err", err)
	}
}

// 兼容 compile 期使用。
var _ = strings.TrimSpace
