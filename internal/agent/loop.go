// Package agent 实现核心循环：LLM 请求 → 工具执行 → 结果回灌，直到产出最终回答。
// 每次请求前经过 compaction 压缩器（MicroCompact/AutoCompact/Reactive），
// 保证会话不超出模型上下文窗口；完整历史始终保留在 SQLite。
//
// 两个运行入口：
//   - Run     — AgentLoop：完整工具循环 + 上下文管理 + 持久化（含进程内子代理）。
//   - RunOnce — 单请求：一次 LLM 调用，不管理上下文、不持久化。
package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/config"
	"github.com/hadagaga/FinalHalo/internal/infra"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/logging"
	"github.com/hadagaga/FinalHalo/internal/prompt"
	"github.com/hadagaga/FinalHalo/internal/store"
	"github.com/hadagaga/FinalHalo/internal/tools"
)

// maxUnbudgetedIterations 仅为无预算执行兜底，主子代理由预算和截止时间约束。
const maxUnbudgetedIterations = 256

// maxReactivePerRun 单次 Run 允许的溢出 Reactive 重试上限，防异常配置反复重压。
const maxReactivePerRun = 3

var errEmptyReply = errors.New("模型未返回有效内容或工具调用")

// Callbacks Agent 对外的事件回调。
// Metrics 实时运行指标快照（供 TUI 状态栏展示 Token 消耗、上下文占比与探索预算进度）。
type Metrics struct {
	PromptTokens       int
	CompletionTokens   int
	ContextWindow      int
	BudgetTokensUsed   int64
	BudgetTokensTotal  int64
	BudgetRemainingSec int64
	ReqUsed            int
	ToolUsed           int
}

type Callbacks struct {
	OnSettled   func(budget.PoolSnapshot)              // 根任务回收子执行后提供最终用量
	OnDelta     func(text string)                      // assistant 文本增量（流式）
	OnAssistant func(text string)                      // 最终回答（完整文本）
	OnToolCall  func(name, args string)                // 发起工具调用
	OnToolRes   func(name string, ok bool, out string) // 工具结果
	OnCompact   func(trigger string, summarized int)   // 上下文压缩发生
	OnMetrics   func(m Metrics)                        // Token / 上下文 / 预算实时指标
	OnError     func(err error)                        // 错误
}

func emitMetrics(cb Callbacks, pool *budget.Pool, latestPromptTokens, ctxWindow int) {
	if cb.OnMetrics == nil {
		return
	}
	m := Metrics{
		PromptTokens:  latestPromptTokens,
		ContextWindow: ctxWindow,
	}
	if pool != nil {
		snap := pool.Snapshot()
		m.BudgetTokensUsed = snap.TokenUsed
		m.BudgetTokensTotal = snap.TokenTotal
		m.BudgetRemainingSec = max(0, int64(time.Until(snap.Deadline).Seconds()))
		m.ReqUsed = snap.ReqUsed
		m.ToolUsed = snap.ToolUsed
		m.CompletionTokens = int(snap.Usage.CompletionTokens)
		if m.PromptTokens == 0 && snap.Usage.PromptTokens > 0 {
			m.PromptTokens = int(snap.Usage.PromptTokens)
		}
	}
	cb.OnMetrics(m)
}

// ThinkingOptions 返回当前模型可选思考强度档位。
func (a *Agent) ThinkingOptions() []string { return a.llm.ThinkingOptions() }

// Thinking 返回当前思考强度档位。
func (a *Agent) Thinking() string { return a.llm.Thinking() }

// SetThinking 动态设置思考强度档位。
func (a *Agent) SetThinking(level string) { a.llm.SetThinking(level) }

type tokenAnchor struct {
	promptTokens int
	msgCount     int
}

func (a tokenAnchor) estimate(delta []llm.Message) int {
	return a.promptTokens + compaction.EstimateRequestTokens(delta)
}

type sessionState struct {
	refs int // 持有锁或等待同一把锁的请求数，由 Agent.mu 保护
	mu   sync.Mutex
}

// Agent 一个绑定了 LLM 客户端、存储与压缩器的 Agent。
// 按 sessionID 串行加锁，避免同会话并发竞争。
type Agent struct {
	prompts prompt.Overrides
	llm     *llm.Client
	store   *store.Store
	comp    *compaction.Compactor

	mu       sync.Mutex
	sessions map[int64]*sessionState

	explore  Exploration        // 根 Run 启动时固定，运行期不热切换
	rootHook func(*budget.Pool) // 测试/观测：根账本创建后回调
}

// Exploration 动态探索预算配置。
// 动态预算与租约控制已固化为工具型根 Run 的默认路径。
type Exploration struct {
	Limits  budget.Limits         // 根预算（须为正数）
	Default tools.DynamicDefaults // 默认初始租约（须为正数）
}

func ExplorationFromConfig(x config.ExplorationConfig) Exploration {
	return Exploration{
		Limits: budget.Limits{
			Tokens:             x.RootTokens,
			Duration:           time.Duration(x.RootSeconds) * time.Second,
			ParentTokenReserve: x.ParentTokenReserve,
			MaxLeaseSeconds:    x.MaxLeaseSeconds,
			MaxExecs:           x.MaxExecs,
		},
		Default: tools.DynamicDefaults{Tokens: x.DefaultLeaseTokens, Seconds: x.DefaultLeaseSeconds},
	}
}

// SetExploration 设置探索配置。非法配置返回错误且保持原值。
func (a *Agent) SetExploration(x Exploration) error {
	if err := x.Limits.Validate(); err != nil {
		return err
	}
	if x.Default.Tokens <= 0 || x.Default.Seconds <= 0 {
		return fmt.Errorf("动态预算默认租约必须为正数")
	}
	a.mu.Lock()
	a.explore = x
	a.mu.Unlock()
	return nil
}

// Exploration 返回本次运行可复用的预算与租约配置快照。
func (a *Agent) Exploration() Exploration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.explore
}

// ContextSettings 返回运行记录的上下文配置快照（与 API 元数据保持一致）。
func (a *Agent) ContextSettings() (contextWindow, maxOutputTokens, keepRecent int) {
	cfg := a.comp.Config()
	return cfg.ContextWindow, cfg.MaxOutputTokens, cfg.KeepRecent
}

// NewConfigured 用应用启动配置初始化工具和压缩器。提示词和预算仍由入口按需设置。
func NewConfigured(cfg config.Config, db *store.Store) *Agent {
	tools.SetConfig(cfg)
	return New(cfg.Client(), db, compaction.New(compaction.Config{
		ContextWindow:   cfg.Context.ContextWindow,
		MaxOutputTokens: cfg.Context.MaxOutputTokens,
		KeepRecent:      cfg.Context.KeepRecent,
	}))
}

// New 创建 Agent。comp 为 nil 时不做上下文压缩。
func New(c *llm.Client, s *store.Store, comp *compaction.Compactor) *Agent {
	return &Agent{
		llm:      c,
		store:    s,
		comp:     comp,
		sessions: map[int64]*sessionState{},
		explore:  ExplorationFromConfig(config.ExplorationConfig{}.WithDefaults()),
	}
}

func (a *Agent) acquireSession(id int64) *sessionState {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.sessions[id]
	if st == nil {
		st = &sessionState{}
		a.sessions[id] = st
	}
	st.refs++
	return st
}

func (a *Agent) releaseSession(id int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.sessions[id]
	st.refs--
	if st.refs == 0 {
		delete(a.sessions, id)
	}
}

// DeleteSession 和 Run 共用会话登记，覆盖等待执行及已运行的父子任务。
func (a *Agent) DeleteSession(id int64) error {
	a.mu.Lock()
	if a.sessions[id] != nil {
		a.mu.Unlock()
		return errors.New("会话正在执行，无法删除")
	}
	// 先锁定新建的会话状态再发布，SQLite 等待期间只阻塞同一会话。
	st := &sessionState{refs: 1}
	st.mu.Lock()
	a.sessions[id] = st
	a.mu.Unlock()
	defer a.releaseSession(id)
	defer st.mu.Unlock()
	return a.store.DeleteSession(id)
}

func (a *Agent) DiscardEmptySession(id int64) error { return a.store.DeleteEmptySession(id) }

// PrepareSubagent 实现 tools.SubagentRunner：创建新子会话或校验并复用已有子会话。
func (a *Agent) PrepareSubagent(sessionID int64) (int64, error) {
	if sessionID > 0 {
		ok, err := a.store.HasSession(sessionID)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, fmt.Errorf("子代理会话 #%d 不存在", sessionID)
		}
		return sessionID, nil
	}
	sess, err := a.store.NewSession("")
	if err != nil {
		return 0, err
	}
	return sess.ID, nil
}

// RunSubagent 实现 tools.SubagentRunner：在当前进程独立 goroutine 内运行子代理任务。
func (a *Agent) RunSubagent(ctx context.Context, sessionID int64, task string) (string, error) {
	var cb Callbacks
	if fn := tools.SubagentProgress(ctx); fn != nil {
		cb = Callbacks{
			OnToolCall: func(name, args string) {
				fn(fmt.Sprintf("[%s] tool_call %s %s", time.Now().Format("15:04:05"), name, logging.Preview(args, 80)))
			},
			OnToolRes: func(name string, ok bool, out string) {
				fn(fmt.Sprintf("[%s] tool_res %s ok=%v %s", time.Now().Format("15:04:05"), name, ok, logging.Preview(out, 120)))
			},
			OnAssistant: func(text string) {
				fn(fmt.Sprintf("[%s] assistant %s", time.Now().Format("15:04:05"), logging.Preview(text, 200)))
			},
		}
	}
	out, err := a.Run(ctx, sessionID, task, "", cb)
	if err != nil && strings.TrimSpace(out) == "" {
		if m, lerr := a.store.LastResult(sessionID); lerr == nil && m.Content != "" {
			out = logging.Preview(m.Content, 500)
			if m.Role == llm.RoleTool {
				out = fmt.Sprintf("[%s] %s", m.Name, out)
			}
		}
	}
	return out, err
}

func toolDefs(enabled, isSubagent bool) []llm.Tool {
	return toolDefsWithOptions(enabled, isSubagent, true)
}

func toolDefsWithOptions(enabled, isSubagent, allowSubagents bool) []llm.Tool {
	if !enabled {
		return nil
	}
	return tools.DefinitionsWithOptions(isSubagent, allowSubagents)
}

type toolPolicy struct {
	allowTools     bool
	allowSubagents bool
	allowed        map[string]bool
}

func newToolPolicy(p prompt.Profile, isSub bool, defs []llm.Tool) toolPolicy {
	allowed := make(map[string]bool, len(defs))
	for _, d := range defs {
		allowed[d.Function.Name] = true
	}
	return toolPolicy{
		allowTools:     p.ToolCall,
		allowSubagents: !isSub && !p.DisableSubagents,
		allowed:        allowed,
	}
}

// LoadPrompts 仅在启动时调用，主子会话共用同一份只读快照。
func (a *Agent) LoadPrompts() error {
	o, err := a.store.PromptOverrides()
	if err == nil {
		a.prompts = o
	}
	return err
}

// MergePrompts 将外部覆盖合并到当前只读提示词快照（仅非空项生效，不写回数据库）。
func (a *Agent) MergePrompts(o prompt.Overrides) {
	if len(o) == 0 {
		return
	}
	merged := make(prompt.Overrides, len(a.prompts)+len(o))
	for k, v := range a.prompts {
		merged[k] = v
	}
	for k, v := range o {
		if text := strings.TrimSpace(v); text != "" {
			merged[k] = text
		}
	}
	a.prompts = merged
}

func (a *Agent) systemPrompt(p prompt.Profile, isSubagent bool) string {
	if isSubagent && p.ToolCall {
		return a.prompts.Text("subagent")
	}
	if p.Once {
		return p.Prompt
	}
	return a.prompts.Text(prompt.DefaultName)
}

func (a *Agent) systemPromptFor(promptName string, p prompt.Profile, isSubagent bool) string {
	if isSubagent && p.ToolCall {
		return a.prompts.Text("subagent")
	}
	if p.Once {
		return p.Prompt
	}
	name := strings.TrimSpace(promptName)
	if name == "" || name == prompt.DefaultName {
		return a.systemPrompt(p, isSubagent)
	}
	if text := strings.TrimSpace(a.prompts.Text(name)); text != "" {
		return text
	}
	return p.Prompt
}

// execCalls 以默认全工具策略执行一批工具调用（保留供内部测试调用）。
func (a *Agent) execCalls(ctx context.Context, sessionID int64, calls []llm.ToolCall, cb Callbacks) []llm.Message {
	defs := append(toolDefs(true, tools.IsSubagent(ctx)), historyTool(), skillTool())
	return a.execCallsWithPolicy(ctx, sessionID, calls, newToolPolicy(prompt.Get(prompt.DefaultName), tools.IsSubagent(ctx), defs), cb)
}

// execCallsWithPolicy 按给定权限策略执行一批工具调用，返回对应的 tool 结果消息。
// sessionID > 0 时启用会话隔离；RunOnce（sessionID=0）不隔离。持久化由调用方决定。
func (a *Agent) execCallsWithPolicy(ctx context.Context, sessionID int64, calls []llm.ToolCall, policy toolPolicy, cb Callbacks) []llm.Message {
	toolCtx := tools.WithSubagentRunner(ctx, a)
	expanded := make(map[int64]bool)
	out := make([]llm.Message, 0, len(calls))
	log := logging.FromContext(ctx, "agent")

	ex := budget.FromContext(ctx)
	pair := func(call llm.ToolCall, r tools.Result) llm.Message {
		return llm.Message{Role: llm.RoleTool, Content: r.Output, Images: r.Images, ToolCallID: call.ID, Name: call.Function.Name, Truncated: r.Truncated}
	}
	for _, call := range calls {
		if ctx.Err() != nil {
			infra.ToolDenied(ctx, sessionID, call.Function.Name, call.ID, call.Function.Arguments, "CANCELED: 任务已取消或超时，该工具未执行。")
			out = append(out, pair(call, tools.Failure(call.Function.Name, "CANCELED: 任务已取消或超时，该工具未执行。")))
			continue
		}
		if cb.OnToolCall != nil {
			cb.OnToolCall(call.Function.Name, call.Function.Arguments)
		}
		if !policy.allowTools || !policy.allowed[call.Function.Name] {
			reason := "PERMISSION_DENIED: 当前运行配置禁止调用该工具或派生子代理，未执行，无副作用。"
			if call.Function.Name == tools.Agent && !policy.allowSubagents {
				reason = "PERMISSION_DENIED: 当前运行配置禁止使用 agent / 派生子代理，未执行，无副作用。"
			}
			log.Warn("工具调用被权限策略拒绝", "event", "tool.permission_denied", "tool", call.Function.Name, "tool_call_id", call.ID)
			infra.ToolDenied(ctx, sessionID, call.Function.Name, call.ID, call.Function.Arguments, reason)
			res := tools.Failure(call.Function.Name, reason)
			if cb.OnToolRes != nil {
				cb.OnToolRes(call.Function.Name, false, res.Output)
			}
			out = append(out, pair(call, res))
			continue
		}
		if ex != nil {
			if ctx.Err() != nil {
				infra.ToolDenied(ctx, sessionID, call.Function.Name, call.ID, call.Function.Arguments, "CANCELED: 任务已取消或超时，该工具未执行。")
				out = append(out, pair(call, tools.Failure(call.Function.Name, "CANCELED: 任务已取消或超时，该工具未执行。")))
				continue
			}
			// Tool calls run serially. Admit each one at its own start boundary.
			if _, err := ex.AdmitTools(1); err != nil {
				reason := "BUDGET_DENIED"
				switch {
				case errors.Is(err, budget.ErrNeedWait):
					reason = "LEASE_EXPIRED"
				case errors.Is(err, budget.ErrRootDeadline):
					reason = "ROOT_DEADLINE"
				case errors.Is(err, budget.ErrCanceled):
					reason = "CANCELED"
				}
				log.Warn("工具调用未获预算准入", "event", "tool.budget_denied", "tool", call.Function.Name, "tool_call_id", call.ID, "reason", reason)
				infra.ToolDenied(ctx, sessionID, call.Function.Name, call.ID, call.Function.Arguments, reason+": 工具未执行（预算/租约不足），无副作用。")
				out = append(out, pair(call, tools.Failure(call.Function.Name, reason+": 工具未执行（预算/租约不足），无副作用。请基于该结果自行决定下一步。")))
				continue
			}
		}
		toolRec, startErr := infra.ToolStarted(ctx, sessionID, call.Function.Name, call.ID, call.Function.Arguments)
		if startErr != nil {
			if ex != nil {
				ex.SettleTools(1)
			}
			reason := "PERSIST_ERROR: 工具执行意图落盘失败，工具未执行，无副作用。"
			log.Error("工具执行意图落盘失败，阻止执行", "event", "tool.persist_denied", "tool", call.Function.Name, "tool_call_id", call.ID, "err", startErr)
			res := tools.Failure(call.Function.Name, reason)
			if cb.OnToolRes != nil {
				cb.OnToolRes(call.Function.Name, false, res.Output)
			}
			out = append(out, pair(call, res))
			continue
		}
		res := a.executeTool(toolCtx, sessionID, call, ex, expanded)
		infra.ToolFinished(ctx, sessionID, toolRec, res.Output, res.Error)
		if cb.OnToolRes != nil {
			cb.OnToolRes(call.Function.Name, res.Error == "", res.Output)
		}
		out = append(out, pair(call, res))
	}
	return out
}

func (a *Agent) executeTool(ctx context.Context, sessionID int64, call llm.ToolCall, ex *budget.Exec, expanded map[int64]bool) (result tools.Result) {
	if call.Function.Name == "history" || call.Function.Name == "skill" {
		done := tools.BeginToolLog(ctx, sessionID, call.Function.Name, call.Function.Arguments)
		defer func() { done(result, len(result.Output)) }()
	}
	if ex != nil {
		defer ex.SettleTools(1)
		defer func() {
			if value := recover(); value != nil {
				logging.FromContext(ctx, "agent").Error("工具执行异常", "event", "tool.panic", "tool", call.Function.Name, "err", logging.Redact(fmt.Sprint(value)))
				result = tools.Failure(call.Function.Name, "工具执行异常，结果和副作用未能确认。")
			}
		}()
	}
	if call.Function.Name == "history" {
		return a.history(ctx, sessionID, call, expanded)
	}
	if call.Function.Name == "skill" {
		return a.skill(ctx, sessionID, call)
	}
	res := tools.Execute(ctx, sessionID, call.Function.Name, call.Function.Arguments)
	if call.Function.Name == tools.Agent && res.Error == "" {
		var in struct {
			Op string `json:"op"`
		}
		if json.Unmarshal([]byte(call.Function.Arguments), &in) == nil && strings.EqualFold(strings.TrimSpace(in.Op), "spawn") {
			infra.RecordSubagentSpawn(ctx)
		}
	}
	return res
}

func emitError(cb Callbacks, err error) {
	if cb.OnError != nil {
		cb.OnError(err)
	}
}

// finishHandoff bypasses ordinary tools, compaction and retries. RunSubagent
// falls back to the last persisted result if no valid handoff is available.
func (a *Agent) finishHandoff(ctx context.Context, sid int64, working []llm.Message, snap budget.Snapshot) (string, error) {
	req := append(working, llm.Message{Role: llm.RoleUser, Name: "handoff", Content: "结束当前任务。仅交接已验证成果、证据与产物位置、未覆盖范围。简短思考，直接输出交接正文。不要调用工具。"})
	input := compaction.EstimateRequestTokens(req)
	limit := min(int64(4096), snap.TokenRemaining-int64(input))
	if limit <= 0 || (a.comp != nil && !a.comp.Fits(req, 4*len(req))) {
		return "", budget.ErrCanceled
	}
	stop, cancel := context.WithDeadline(ctx, snap.LeaseUntil)
	defer cancel()
	reply, _, err := a.llm.ChatMax(budget.WithHandoff(stop), req, nil, int(limit))
	if err != nil || stop.Err() != nil || len(reply.ToolCalls) > 0 || strings.TrimSpace(reply.Content) == "" {
		return "", errors.Join(budget.ErrCanceled, err, stop.Err())
	}
	if err := a.store.SaveMessage(sid, reply); err != nil {
		return reply.Content, errors.Join(budget.ErrCanceled, err)
	}
	return reply.Content, budget.ErrCanceled
}

// --- Run：AgentLoop ---

// Run 执行一轮完整对话：保存用户消息、循环调用 LLM 直至最终回答。
// 上下文管理与持久化正常启用；once 配置跳过上下文管理。
// promptName 为空时使用 default 配置。
func (a *Agent) Run(ctx context.Context, sessionID int64, userText, promptName string, cb Callbacks) (answer string, runErr error) {
	return a.run(ctx, sessionID, userText, promptName, a.Exploration(), cb)
}

// RunWithExploration 使用调用方指定的探索/预算配置运行本次任务，不修改 Agent 全局配置。
func (a *Agent) RunWithExploration(ctx context.Context, sessionID int64, userText, promptName string, ex Exploration, cb Callbacks) (string, error) {
	return a.run(ctx, sessionID, userText, promptName, ex, cb)
}

func (a *Agent) run(ctx context.Context, sessionID int64, userText, promptName string, x Exploration, cb Callbacks) (answer string, runErr error) {
	// 同一会话串行执行，避免 SQLite 消息序列交错。
	st := a.acquireSession(sessionID)
	defer a.releaseSession(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()

	ctx = logging.WithSession(ctx, sessionID, tools.IsSubagent(ctx))
	log := logging.FromContext(ctx, "agent")
	runStart := time.Now()

	p := prompt.Get(promptName)

	// 运行上下文未显式绑定时，回读会话持久化工作目录（覆盖 TUI 恢复与直接 Agent.Run 调用）。
	if _, ok := tools.WorkdirFromContext(ctx, sessionID); !ok && sessionID > 0 {
		if wd, err := a.store.GetSessionWorkdir(sessionID); err == nil && strings.TrimSpace(wd) != "" {
			ctx = tools.WithSessionWorkdir(ctx, sessionID, wd)
		}
	}

	// 持续会话根 Run（含无工具的 controller 与 single_agent）统一创建任务级账本并约束 Token/墙钟。
	var pool *budget.Pool
	if ex := budget.FromContext(ctx); ex != nil {
		pool = ex.Pool()
	} else if !p.Once && !tools.IsSubagent(ctx) {
		lim := x.Limits
		np, perr := budget.NewPool(lim, nil)
		if perr != nil {
			log.Error("根预算配置非法", "event", "budget.config_error", "err", perr)
			emitError(cb, perr)
			return "", perr
		}
		pool = np
		if a.rootHook != nil {
			a.rootHook(pool)
		}
		var cancelRoot context.CancelFunc
		ctx, cancelRoot = context.WithDeadline(budget.WithExec(ctx, pool.Parent()), pool.Deadline())
		ctx = tools.WithDynamic(ctx, x.Default)
		log.Info("根预算已创建", "event", "budget.root_start", "root_task_id", pool.RootID,
			"tokens", lim.Tokens, "seconds", int(lim.Duration.Seconds()))
		emitMetrics(cb, pool, 0, a.comp.ContextWindow())
		defer func() {
			// 退出：先禁止新增准入并取消全部子执行，再有界等待清理，清理耗时计入根墙钟。
			pool.Close()
			cancelRoot()
			left := tools.WaitRootChildren(pool.RootID, 5*time.Second)
			tools.ReleaseRoot(pool.RootID)
			if left != 0 {
				err := fmt.Errorf("根任务清理超时，仍有 %d 个子执行尚未确认退出", left)
				runErr = errors.Join(runErr, err)
				emitError(cb, err)
			}
			snap := pool.Snapshot()
			if cb.OnSettled != nil {
				cb.OnSettled(snap)
			}
			emitMetrics(cb, pool, 0, a.comp.ContextWindow())
			log.Info("根预算结算", "event", "budget.root_end", "root_task_id", pool.RootID,
				"token_used", snap.TokenUsed, "token_total", snap.TokenTotal, "token_overshoot", snap.TokenOvershoot,
				"req_used", snap.ReqUsed, "tool_used", snap.ToolUsed,
				"prompt_tokens", snap.Usage.PromptTokens, "cached_tokens", snap.Usage.CachedTokens,
				"completion_tokens", snap.Usage.CompletionTokens, "unknown_usage_reqs", snap.UnknownReqs,
				"children_not_exited", left, "invariant_err", fmt.Sprint(pool.Invariant()),
				"duration_ms", time.Since(runStart).Milliseconds())
		}()
	}

	userMsg := llm.Message{Role: llm.RoleUser, Content: userText}
	if !p.ToolCall && !p.Once {
		// controller 各批次输入属周期性观测状态，标记非空 Name 以便 Auto 归档进摘要而非永久堆叠。
		userMsg.Name = "controller-input"
	}
	if err := a.store.SaveMessageID(sessionID, &userMsg); err != nil {
		log.Error("保存用户消息失败", "event", "run.persist_error", "phase", "user_msg", "err", err)
		emitError(cb, err)
		return "", err
	}
	history, err := a.store.LoadContext(ctx, sessionID)
	if err != nil {
		log.Error("加载会话历史失败", "event", "run.load_error", "err", err)
		emitError(cb, err)
		return "", err
	}

	var comp *compaction.Compactor
	if !p.Once {
		comp = a.comp
	}
	// anchor 仅存在于单次 Run 生命周期内，天然杜绝跨轮误用 MicroCompact 后的旧 promptTokens。
	var anchor tokenAnchor

	// working 是发给模型的视图（system + 最后 boundary 之后的 API 视图），
	// 随循环增长；完整历史只存在于 store。
	isSub := tools.IsSubagent(ctx)
	sysContent := a.systemPromptFor(promptName, p, isSub)
	if p.ToolCall && !p.Once && !isSub && sessionID > 0 {
		snap, serr := a.store.GetSessionBootstrap(sessionID)
		if serr != nil {
			log.Warn("读取会话启动快照失败", "event", "run.bootstrap_error", "err", serr)
		}
		if snap == "" {
			snap = buildBootstrapSnapshot(ctx, sessionID)
			if snap != "" {
				if werr := a.store.SetSessionBootstrap(sessionID, snap); werr != nil {
					log.Warn("保存会话启动快照失败", "event", "run.bootstrap_error", "err", werr)
				}
			}
		}
		if snap != "" {
			sysContent += "\n\n" + snap
		}
	}
	sysMsg := llm.Message{Role: llm.RoleSystem, Content: sysContent}
	allowSubagents := !isSub && !p.DisableSubagents
	defs := toolDefsWithOptions(p.ToolCall, isSub, allowSubagents)
	if p.ToolCall && !p.Once {
		defs = append(defs, historyTool())
		if cat := loadSessionSkillsCtx(ctx, sessionID); cat != nil && len(cat.Skills) > 0 {
			defs = append(defs, skillTool())
		}
	}
	policy := newToolPolicy(p, isSub, defs)
	overhead := fixedOverhead(sysMsg, defs)
	working := append([]llm.Message{sysMsg}, compaction.APIView(history)...)
	compaction.BoundUsers(working)
	// 连续失败可留下多条用户输入。只保护末次助手调用，绝不跨过后续助手回复。
	for j := len(working) - 1; j > 0; j-- {
		m := &working[j]
		if m.Role == llm.RoleUser && m.Name == "" || m.Role == llm.RoleTool {
			continue
		}
		m.Pending = len(m.ToolCalls) > 0
		break
	}

	log.Info("Agent Run 开始",
		"event", "run.start",
		"prompt", promptName,
		"once", p.Once,
		"user_bytes", len(userText),
		"user_preview", logging.Preview(userText, 120),
		"history_msgs", len(history),
		"api_view_msgs", len(working)-1,
		"fixed_overhead_tok", overhead,
	)

	ctx, jobs := tools.WithJobs(ctx)
	exitNotified := false
	defer func() {
		jobs.Close()
		// A final reply or cancellation can race completion after the last drain.
		if events := jobs.Drain(); len(events) > 0 {
			runErr = errors.Join(runErr, a.store.SaveMessages(sessionID, events))
		}
	}()
	const budgetSummaryCooldown = 10
	budgetMilestones := []float64{0.75, 0.50, 0.25}
	nextMilestone := 0
	lastSummaryIter := -budgetSummaryCooldown - 1

	ex := budget.FromContext(ctx)
	reactiveCount := 0
	for i := 0; pool != nil || i < maxUnbudgetedIterations; i++ {
		ctx = infra.BeginIteration(ctx, sessionID, i+1)
		if corr, pid, gerr := infra.GateCorrection(ctx, "turn"); gerr != nil {
			log.Warn("运行在安全边界终止", "event", "run.gate_stop", "iter", i+1, "point", "turn", "err", gerr)
			emitError(cb, gerr)
			return "", gerr
		} else if corr != "" {
			cm, cerr := a.persistCorrection(ctx, sessionID, corr, "turn", pid)
			if cerr != nil {
				emitError(cb, cerr)
				return "", cerr
			}
			working = append(working, cm)
		}
		if pool != nil && !isSub {
			// 根作用域内的通知仅进入临时请求视图。
			if events := tools.DrainRootEvents(sessionID, pool.RootID); len(events) > 0 {
				working = append(working, llm.Message{Role: llm.RoleUser, Name: "subagent-event", Content: formatSubagentEvents(events)})
			}
		}
		log.Debug("迭代开始",
			"event", "run.iter_start",
			"iter", i+1,
			"working_msgs", len(working),
			"anchor_prompt_tok", anchor.promptTokens,
			"anchor_msg_count", anchor.msgCount,
		)
		if ex != nil {
			// 安全边界：子执行额度/租约耗尽 → 同一 Run 内 budget_wait（不新增 user 消息、不重置循环）。
			if gerr := ex.Gate(ctx); gerr != nil {
				log.Warn("预算边界终止", "event", "run.budget_stop", "iter", i+1, "err", gerr)
				emitError(cb, gerr)
				return "", gerr
			}
		}
		if events := jobs.Drain(); len(events) > 0 {
			if err := a.store.SaveMessages(sessionID, events); err != nil {
				emitError(cb, err)
				return "", err
			}
			working = append(working, events...)
		}
		if isSub && ex != nil {
			if snap := ex.Snapshot(); snap.Graceful {
				return a.finishHandoff(ctx, sessionID, working, snap)
			}
		}
		var pre compactOutcome
		var err error
		working, pre, err = a.preCompact(ctx, comp, sessionID, working, overhead, &anchor, cb)
		if err != nil {
			log.Error("前置压缩失败", "event", "run.persist_error", "iter", i+1, "phase", "pre_compact", "err", err)
			emitError(cb, err)
			return "", err
		}

		if corr, pid, gerr := infra.GateCorrection(ctx, "pre_request"); gerr != nil {
			log.Warn("运行在安全边界终止", "event", "run.gate_stop", "iter", i+1, "point", "pre_request", "err", gerr)
			emitError(cb, gerr)
			return "", gerr
		} else if corr != "" {
			cm, cerr := a.persistCorrection(ctx, sessionID, corr, "pre_request", pid)
			if cerr != nil {
				emitError(cb, cerr)
				return "", cerr
			}
			working = append(working, cm)
		}
		if pre.summarySaved {
			lastSummaryIter = i
		}
		if ex != nil && nextMilestone < len(budgetMilestones) {
			ratio := ex.RemainingRatio()
			if ratio <= budgetMilestones[nextMilestone] {
				if i-lastSummaryIter <= budgetSummaryCooldown {
					// 10 轮以内已保存带预算快照的摘要，消费已跨里程碑并跳过。
					for nextMilestone < len(budgetMilestones) && ratio <= budgetMilestones[nextMilestone] {
						nextMilestone++
					}
				} else if i > 0 && len(working) > 0 && working[len(working)-1].Role == llm.RoleTool {
					crossed := 0.0
					for nextMilestone < len(budgetMilestones) && ratio <= budgetMilestones[nextMilestone] {
						crossed = budgetMilestones[nextMilestone]
						nextMilestone++
					}
					working = append(working, llm.Message{
						Role:    llm.RoleUser,
						Name:    "budget-notice",
						Content: a.formatBudgetNotice(ex.PromptSnapshot()),
					})
					log.Info("触发预算水位提示",
						"event", "budget.notice",
						"iter", i+1,
						"milestone", crossed,
						"remaining_ratio", ratio,
					)
				}
			}
		}

		var reply llm.Message
		var ptok int
		var reactive compactOutcome
		allowReactive := !pre.fired && reactiveCount < maxReactivePerRun
		llmT0 := time.Now()
		chatCB := cb
		checkExit := !isSub && !exitNotified && jobs.Pending() > 0
		if checkExit {
			chatCB.OnDelta = nil
		} // provisional final answers must not reach the UI
		reply, ptok, working, reactive, err = a.chat(ctx, comp, sessionID, working, defs, allowReactive, &anchor, overhead, chatCB)
		if checkExit && err == nil && len(reply.ToolCalls) > 0 && cb.OnDelta != nil && reply.Content != "" {
			cb.OnDelta(reply.Content)
		}
		if reactive.fired {
			reactiveCount++
		}
		if reactive.summarySaved {
			lastSummaryIter = i
		}
		if err != nil && ex != nil && ex.Kind == "child" && errors.Is(err, budget.ErrNeedWait) {
			// Auto/Reactive 用掉最后额度：回到边界等待；已保存的压缩结果保留（working 已更新）。
			log.Info("请求前额度耗尽，回到边界等待", "event", "run.budget_rewait", "iter", i+1)
			continue
		}
		if err != nil {
			log.Warn("LLM 调用失败",
				"event", "run.finish",
				"iters", i+1,
				"reactive_count", reactiveCount,
				"duration_ms", time.Since(runStart).Milliseconds(),
				"err", err,
			)
			emitError(cb, err)
			return "", err
		}
		// 仅对可比较的连续请求记录估算偏差，其中还含协议开销，不能直接当作视觉 Token。
		if ptok > 0 && anchor.promptTokens > 0 && anchor.msgCount < len(working)-1 {
			delta := working[1+anchor.msgCount:]
			for _, m := range delta {
				if len(m.Images) > 0 {
					predicted := anchor.estimate(delta)
					log.Info("图片批次输入估算偏差", "event", "run.image_usage", "iter", i+1, "estimated_prompt_tokens", predicted, "prompt_tokens", ptok, "difference", ptok-predicted)
					break
				}
			}
		}
		log.Info("迭代 LLM 完成",
			"event", "run.iter_llm_done",
			"iter", i+1,
			"prompt_tokens", ptok,
			"content_bytes", len(reply.Content),
			"tool_calls", len(reply.ToolCalls),
			"reactive_fired", reactive.fired,
			"duration_ms", time.Since(llmT0).Milliseconds(),
		)
		if len(reply.ToolCalls) == 0 && strings.TrimSpace(reply.Content) == "" {
			emitError(cb, errEmptyReply)
			return "", errEmptyReply
		}
		for j := range working {
			working[j].Pending = false
		}
		if ptok > 0 {
			anchor = tokenAnchor{promptTokens: ptok, msgCount: len(working) - 1}
		}
		if isSub && ex != nil {
			ex.RecordWorkContext(ptok, a.comp.ContextWindow())
		}
		emitMetrics(cb, pool, ptok, a.comp.ContextWindow())

		if len(reply.ToolCalls) == 0 {
			if checkExit {
				exitNotified = true
				working = append(working, llm.Message{Role: llm.RoleUser, Name: "bash-event", Pending: true, Content: fmt.Sprintf("[系统通知] 尚有 %d 个后台命令的结果未送达，结束本轮将取消仍在运行的命令。", jobs.Pending())})
				continue
			}
			if err := a.store.SaveMessageID(sessionID, &reply); err != nil {
				log.Error("保存助手最终回复失败", "event", "run.persist_error", "iter", i+1, "phase", "final_reply", "err", err)
				emitError(cb, err)
				return "", err
			}
			infra.RecordTurnDone(ctx, sessionID, true, reply.ID, nil)
			log.Info("Agent Run 完成",
				"event", "run.finish",
				"iters", i+1,
				"reactive_count", reactiveCount,
				"reply_bytes", len(reply.Content),
				"duration_ms", time.Since(runStart).Milliseconds(),
			)
			if cb.OnAssistant != nil {
				cb.OnAssistant(reply.Content)
			}
			return reply.Content, nil
		}

		// 无工具配置（如 controller）收到伪造工具调用：全部拒绝落库后直接中止，不执行且不回灌 role=tool。
		if !policy.allowTools {
			for _, call := range reply.ToolCalls {
				infra.ToolDenied(ctx, sessionID, call.Function.Name, call.ID, call.Function.Arguments, "PERMISSION_DENIED: 当前运行配置禁止调用本地工具，未执行，无副作用。")
			}
			err := fmt.Errorf("PERMISSION_DENIED: 当前运行配置(%s)禁止调用本地工具", promptName)
			emitError(cb, err)
			return "", err
		}

		// 有工具调用：执行完成后再将 assistant(tool_calls) 与全部 tool 结果单事务原子落盘，避免中断留下悬空调用。
		toolsT0 := time.Now()
		toolMsgs := a.execCallsWithPolicy(ctx, sessionID, reply.ToolCalls, policy, cb)
		toolErrs, totalOutBytes, maxOutBytes := 0, 0, 0
		newImages, newImageBytes := 0, 0
		for _, tm := range toolMsgs {
			newImages += len(tm.Images)
			for _, img := range tm.Images {
				newImageBytes += len(img.DataURL)
			}
			n := len(tm.Content)
			totalOutBytes += n
			if n > maxOutBytes {
				maxOutBytes = n
			}
			if strings.HasPrefix(tm.Content, "ERROR:") {
				toolErrs++
			}
		}
		log.Info("批量工具执行完成",
			"event", "run.tools_done",
			"iter", i+1,
			"count", len(toolMsgs),
			"errors", toolErrs,
			"total_output_bytes", totalOutBytes,
			"new_images", newImages, "new_image_data_url_bytes", newImageBytes,
			"max_output_bytes", maxOutBytes,
			"duration_ms", time.Since(toolsT0).Milliseconds(),
		)
		batch := make([]llm.Message, 0, 1+len(toolMsgs))
		batch = append(batch, reply)
		batch = append(batch, toolMsgs...)
		// 先保存完整 A/T 批次（含取消时的未执行/中断标记）再处理取消，避免丢失已完成的真实工具结果且不产生悬空 tool_call。
		if err := a.store.SaveMessages(sessionID, batch); err != nil {
			ids := make([]string, len(reply.ToolCalls))
			for j, call := range reply.ToolCalls {
				ids[j] = call.ID
			}
			err = fmt.Errorf("工具可能已执行，回执未保存，重试前请检查现场（%s）: %w", strings.Join(ids, ", "), err)
			log.Error("保存工具调用批次失败", "event", "run.persist_error", "iter", i+1, "phase", "tool_batch", "err", err)
			emitError(cb, err)
			return "", err
		}
		toolIDs := make([]int64, 0, len(batch)-1)
		for j := 1; j < len(batch); j++ {
			toolIDs = append(toolIDs, batch[j].ID)
		}
		infra.RecordTurnDone(ctx, sessionID, false, batch[0].ID, toolIDs)
		if cerr := ctx.Err(); cerr != nil {
			log.Warn("工具执行期间任务被取消/超时",
				"event", "run.canceled",
				"iter", i+1,
				"duration_ms", time.Since(runStart).Milliseconds(),
				"err", cerr,
			)
			emitError(cb, cerr)
			return "", cerr
		}
		reply, toolMsgs = batch[0], batch[1:]
		var collectedImages []llm.ImagePart
		for idx := range toolMsgs {
			if len(toolMsgs[idx].Images) > 0 {
				for _, img := range toolMsgs[idx].Images {
					img.ToolCallID = toolMsgs[idx].ToolCallID
					collectedImages = append(collectedImages, img)
				}
				toolMsgs[idx].Images = nil
			}
		}
		reply.Pending = true
		working = append(working, reply)
		working = append(working, toolMsgs...)
		if len(collectedImages) > 0 {
			working = append(working, llm.Message{
				Role:    llm.RoleUser,
				Name:    "tool-images",
				Content: imageHeader(collectedImages),
				Images:  collectedImages,
			})
		}
	}
	err = fmt.Errorf("无预算工具循环达到 %d 次上限，已中止", maxUnbudgetedIterations)
	log.Warn("达到工具循环上限", "event", "run.max_iterations", "iters", maxUnbudgetedIterations, "duration_ms", time.Since(runStart).Milliseconds())
	emitError(cb, err)
	return "", err
}

// --- RunOnce：单请求 ---

// RunOnce 单请求功能：一次 LLM 调用，不管理上下文、不持久化。
// once=true 的提示词（安全审核、决策判断等）经由此路径运行。
func (a *Agent) RunOnce(ctx context.Context, userText, promptName string, cb Callbacks) (string, error) {
	p := prompt.Get(promptName)
	log := logging.FromContext(ctx, "agent")
	t0 := time.Now()
	log.Info("RunOnce 开始", "event", "run_once.start", "prompt", promptName, "user_bytes", len(userText))

	isSub := tools.IsSubagent(ctx)
	allowSubagents := !isSub && !p.DisableSubagents
	defs := toolDefsWithOptions(p.ToolCall, isSub, allowSubagents)
	policy := newToolPolicy(p, isSub, defs)
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: a.systemPromptFor(promptName, p, isSub)},
		{Role: llm.RoleUser, Content: userText},
	}
	reply, _, err := a.llm.ChatStream(ctx, msgs, defs, cb.OnDelta)
	if err != nil {
		log.Warn("RunOnce 失败", "event", "run_once.finish", "prompt", promptName, "duration_ms", time.Since(t0).Milliseconds(), "err", err)
		emitError(cb, err)
		return "", err
	}

	if len(reply.ToolCalls) == 0 {
		if strings.TrimSpace(reply.Content) == "" {
			log.Warn("RunOnce 空回复", "event", "run_once.finish", "prompt", promptName, "tool_calls", 0, "reply_bytes", len(reply.Content), "duration_ms", time.Since(t0).Milliseconds(), "err", errEmptyReply)
			emitError(cb, errEmptyReply)
			return "", errEmptyReply
		}
		log.Info("RunOnce 完成", "event", "run_once.finish", "prompt", promptName, "tool_calls", 0, "reply_bytes", len(reply.Content), "duration_ms", time.Since(t0).Milliseconds())
		if cb.OnAssistant != nil {
			cb.OnAssistant(reply.Content)
		}
		return reply.Content, nil
	}
	if !policy.allowTools {
		for _, call := range reply.ToolCalls {
			infra.ToolDenied(ctx, 0, call.Function.Name, call.ID, call.Function.Arguments, "PERMISSION_DENIED: 当前运行配置禁止调用本地工具，未执行，无副作用。")
		}
		err := fmt.Errorf("PERMISSION_DENIED: 当前运行配置(%s)禁止调用本地工具", promptName)
		emitError(cb, err)
		return "", err
	}

	// 单请求语义：工具执行一次，结果直接返回，不回灌二次请求。
	toolMsgs := a.execCallsWithPolicy(ctx, 0, reply.ToolCalls, policy, cb)
	var b strings.Builder
	b.WriteString("[单请求模式：模型请求了工具调用，以下为执行结果]\n")
	for i, m := range toolMsgs {
		fmt.Fprintf(&b, "\n#%d %s\n%s", i+1, m.Name, m.Content)
	}
	out := b.String()
	log.Info("RunOnce 完成", "event", "run_once.finish", "prompt", promptName, "tool_calls", len(toolMsgs), "reply_bytes", len(out), "duration_ms", time.Since(t0).Milliseconds())
	if cb.OnAssistant != nil {
		cb.OnAssistant(out)
	}
	return out, nil
}

// --- Run 内部的上下文管理（RunOnce 不使用） ---

func formatSubagentEvents(events []tools.SubagentEvent) string {
	var b strings.Builder
	b.WriteString("[子代理状态通知]")
	for _, ev := range events {
		fmt.Fprintf(&b, "\n- session=#%d execution_id=%s lease_version=%d status=%s log=%s", ev.SubSession, ev.ExecutionID, ev.LeaseVersion, ev.Status, ev.LogPath)
		if ev.Err != "" {
			fmt.Fprintf(&b, " err=%s", logging.Preview(ev.Err, 120))
		}
	}
	return b.String()
}

func fixedOverhead(sysMsg llm.Message, defs []llm.Tool) int {
	tok := compaction.EstimateRequestTokens([]llm.Message{sysMsg})
	for _, d := range defs {
		b := len(d.Function.Name) + len(d.Function.Description)
		if len(d.Function.Parameters) > 0 {
			if raw, err := json.Marshal(d.Function.Parameters); err == nil {
				b += len(raw)
			}
		}
		tok += b/3 + 8
	}
	return tok
}

// 归档或重试可以不带摘要。只有本轮成功保存边界及紧邻摘要才启动预算提醒冷却。
type compactOutcome struct {
	fired, summarySaved bool
}

func (a *Agent) preCompact(ctx context.Context, comp *compaction.Compactor, sessionID int64, working []llm.Message, overhead int, anchor *tokenAnchor, cb Callbacks) ([]llm.Message, compactOutcome, error) {
	if comp == nil {
		return working, compactOutcome{}, nil
	}
	system := working[0]
	apiView := working[1:]

	inputTok := 0
	if anchor.promptTokens > 0 && anchor.msgCount <= len(apiView) {
		delta := apiView[anchor.msgCount:]
		inputTok = anchor.estimate(delta)
	}

	pr := comp.Pre(ctx, apiView, inputTok, overhead)
	if pr.Err != nil {
		return working, compactOutcome{}, pr.Err
	}
	if len(pr.Added) == 0 && !pr.MicroChanged {
		return working, compactOutcome{}, nil
	}
	if err := a.saveCompaction(ctx, sessionID, working, &pr, overhead, "auto", cb); err != nil {
		return working, compactOutcome{}, err
	}

	*anchor = tokenAnchor{}
	return append([]llm.Message{system}, pr.Msgs...), compactOutcome{fired: pr.Fired, summarySaved: len(pr.Added) > 1}, nil
}

func (a *Agent) formatBudgetNotice(snapshot string) string {
	return strings.TrimRight(snapshot, "\n") + "\n" + a.prompts.Text("notice")
}

func imageHeader(images []llm.ImagePart) string {
	var sources []string
	for _, img := range images {
		sources = append(sources, img.ToolCallID)
	}
	return "[read_file 图片，按顺序对应 tool_call_id: " + strings.Join(sources, ", ") + "，跨轮恢复需重新读取]"
}

func dropRejectedImage(view []llm.Message, err error) bool {
	i, j, ok := llm.InvalidImage(err)
	if !ok {
		return false
	}
	if i < 0 {
		// 无定位信息时，只允许降级尚未送达的最新工具组。
		i = len(view) - 1
		for i >= 0 && (view[i].Name == "subagent-event" || view[i].Name == "budget-notice") {
			i--
		}
		k := i - 1
		for k >= 0 && view[k].Role == llm.RoleTool {
			k--
		}
		if k < 0 || !view[k].Pending {
			return false
		}
	}
	if i >= len(view) || view[i].Role != llm.RoleUser || view[i].Name != "tool-images" {
		return false
	}
	m := &view[i]
	if len(m.Images) == 0 || j >= len(m.Images) {
		return false
	}
	if j < 0 {
		m.Images = nil
		m.Content += "[模型无法解码本批图片，已移除，请重新提取或转换格式]"
	} else {
		id := m.Images[j].ToolCallID
		m.Images = slices.Delete(m.Images, j, j+1)
		m.Content = "[模型无法解码图片，tool_call_id: " + id + "，请重新提取或转换格式]"
		if len(m.Images) > 0 {
			m.Content += imageHeader(m.Images)
		}
	}
	return true
}

func (a *Agent) chat(ctx context.Context, comp *compaction.Compactor, sessionID int64, working []llm.Message, defs []llm.Tool, allowReactive bool, anchor *tokenAnchor, overhead int, cb Callbacks) (llm.Message, int, []llm.Message, compactOutcome, error) {
	recovered := false
	send := func(view []llm.Message) (llm.Message, int, error) {
		reply, ptok, err := a.llm.ChatStream(ctx, view, defs, cb.OnDelta)
		if err != nil && !recovered && ctx.Err() == nil && dropRejectedImage(view, err) {
			recovered = true
			*anchor = tokenAnchor{}
			return a.llm.ChatStream(ctx, view, defs, cb.OnDelta)
		}
		return reply, ptok, err
	}
	reply, ptok, err := send(working)
	if err == nil || comp == nil || !allowReactive || !compaction.IsOverflow(err) {
		return reply, ptok, working, compactOutcome{}, err
	}
	// Reactive：先 MicroCompact 减容再强制一次 AutoCompact，并将新视图写回 working。
	pr := comp.Reactive(ctx, working[1:], overhead)
	if pr.Err != nil {
		return reply, ptok, working, compactOutcome{fired: true}, pr.Err
	}
	if !pr.Fired && !pr.MicroChanged {
		return reply, ptok, working, compactOutcome{}, err
	}
	if err := a.saveCompaction(ctx, sessionID, working, &pr, overhead, "reactive", cb); err != nil {
		return reply, ptok, working, compactOutcome{fired: true}, err
	}
	retryView := append([]llm.Message{working[0]}, pr.Msgs...)
	if corr, pid, gerr := infra.GateCorrection(ctx, "pre_request"); gerr != nil {
		return reply, ptok, retryView, compactOutcome{fired: true, summarySaved: len(pr.Added) > 1}, gerr
	} else if corr != "" {
		cm, cerr := a.persistCorrection(ctx, sessionID, corr, "pre_request", pid)
		if cerr != nil {
			return reply, ptok, retryView, compactOutcome{fired: true, summarySaved: len(pr.Added) > 1}, cerr
		}
		retryView = append(retryView, cm)
	}
	*anchor = tokenAnchor{}
	rReply, rPtok, rErr := send(retryView)
	return rReply, rPtok, retryView, compactOutcome{fired: true, summarySaved: len(pr.Added) > 1}, rErr
}

func (a *Agent) persistCorrection(ctx context.Context, sessionID int64, text, point, pauseID string) (llm.Message, error) {
	msg := llm.Message{Role: llm.RoleUser, Name: "supervisor-correction", Content: text}
	if err := a.store.SaveMessageID(sessionID, &msg); err != nil {
		return llm.Message{}, fmt.Errorf("保存监督纠偏消息失败: %w", err)
	}
	infra.RecordCorrectionInjected(ctx, sessionID, msg.ID, point, pauseID)
	return msg, nil
}

func (a *Agent) saveCompaction(ctx context.Context, sessionID int64, working []llm.Message, pr *compaction.PreResult, overhead int, trigger string, cb Callbacks) error {
	if len(pr.Added) == 0 {
		return nil
	}
	before := working
	if len(working) > 0 && working[0].Role == llm.RoleSystem {
		before = working[1:]
	}
	end := pr.Added[0].TailStart()
	ctx = logging.WithSummaryAttempt(ctx, rand.Text())
	audit := newSummaryAudit()
	defer audit.log(ctx, sessionID, end, trigger, overhead, time.Now())
	rangeStart, _ := compaction.Archive(before)
	infra.CompactionStarted(ctx, sessionID, trigger, rangeStart, end)

	var note string
	if ctx.Err() != nil {
		audit.reason = "parent_canceled"
	} else {
		note = a.archiveSummary(ctx, sessionID, before, end, audit)
	}
	if note != "" {
		candidate := pr.WithSummary(note)
		audit.adopted = false
		if compaction.EstimateTokens(candidate.Msgs) >= compaction.EstimateTokens(before) {
			audit.reject = "not_smaller"
		} else if !a.comp.Fits(candidate.Msgs, overhead) {
			audit.reject = "capacity"
		} else {
			audit.adopted = true
			*pr = candidate
		}
	}
	compactionDone := func(saved bool) {
		infra.CompactionDone(ctx, sessionID, infra.CompactionInfo{
			Trigger: trigger, RangeStart: rangeStart, RangeEnd: end, TailStartID: end,
			Summarized: pr.Summarized, SummaryGenerated: audit.generated, SummaryAdopted: audit.adopted,
			Reason: audit.reason, Saved: saved,
		})
	}
	if err := ctx.Err(); err != nil {
		compactionDone(false)
		return err
	}
	if err := a.store.SaveMessages(sessionID, pr.Added); err != nil {
		audit.save = "failed"
		compactionDone(false)
		return fmt.Errorf("保存上下文边界失败: %w", err)
	}
	audit.save = "saved"
	compactionDone(true)
	if cb.OnCompact != nil {
		cb.OnCompact(trigger, pr.Summarized)
	}
	return nil
}
