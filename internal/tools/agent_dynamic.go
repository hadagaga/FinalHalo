package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/logging"
)

// 动态探索预算：agent 工具的默认实现（spawn/status/wait/extend/withdraw/resume/cancel）。
// 顶层仍只有五个工具。

const (
	maxTaskBytes   = 20000
	maxStatusTail  = 4000
	dynamicWaitCap = maxSubagentWaitSec
)

// DynamicDefaults 主 Agent 未指定 lease 时的默认初始租约（仅 Token 与时间）。
type DynamicDefaults struct {
	Tokens  int64
	Seconds int
}

type dynKey struct{}

// WithDynamic 注入当前根 Run 的默认初始租约配置。
func WithDynamic(ctx context.Context, d DynamicDefaults) context.Context {
	return context.WithValue(ctx, dynKey{}, d)
}

func dynamicOf(ctx context.Context) (DynamicDefaults, bool) {
	d, ok := ctx.Value(dynKey{}).(DynamicDefaults)
	return d, ok
}

// agentTool 动态资源预算模式下的 agent 工具定义。
func agentTool(isSubagent bool) llm.Tool {
	if isSubagent {
		return llm.Tool{Type: "function", Function: llm.ToolFunction{
			Name: Agent, Description: "查询自身剩余 Token 和租约时间。",
			Parameters: map[string]any{"type": "object", "required": []string{"op"}, "additionalProperties": false,
				"properties": map[string]any{"op": map[string]any{"type": "string", "enum": []string{"budget"}}}},
		}}
	}
	leaseSchema := map[string]any{"type": "object", "description": "资源授权：tokens=累计 Token 预算上限（按每轮 prompt+completion 累计扣减，多轮子任务建议起步 200000–500000，并按 op=budget 可授权余额留足余量）, seconds=租约秒数（均须为正整数；不限制请求次数与工具次数）",
		"required": []string{"tokens", "seconds"},
		"properties": map[string]any{
			"tokens":  map[string]any{"type": "integer", "minimum": 1},
			"seconds": map[string]any{"type": "integer", "minimum": 1},
		}}
	deltaSchema := map[string]any{"type": "object", "description": "追加量（至少一项为正，seconds 受单次租约上限约束）",
		"properties": map[string]any{
			"tokens":  map[string]any{"type": "integer", "minimum": 0},
			"seconds": map[string]any{"type": "integer", "minimum": 0},
		}}
	return llm.Tool{Type: "function", Function: llm.ToolFunction{
		Name: Agent,
		Description: "异步发布子代理并以租约方式分配有限探索资源（任务级预算，所有调用均计量）。" +
			"op=budget 查询余额、子代理租约、单次租约上限、并发槽位和累计创建数上限；spawn(task,lease) 创建; status 查询本任务全部子执行的真实用量与剩余; wait(session?,wait_sec) 有界等待状态变化;" +
			"extend(session,execution_id,lease_version,delta) 运行中追加; withdraw(...) 撤回未用授权并使其进入 budget_wait; " +
			"resume(session,execution_id,lease_version,lease) 对 budget_wait 的子代理发放新租约并继续原探索; cancel 默认 force 立即终止；mode=graceful 请求运行中子代理在下个安全边界用剩余租约交接一次，结果见事件或日志。" +
			"租约按每轮 prompt+completion 累计扣减；耗尽或到期进入 budget_wait 仅暂停而非失败，可用 op=resume 续租继续。子代理看不到当前对话。",
		Parameters: map[string]any{
			"type": "object", "required": []string{"op"},
			"properties": map[string]any{
				"op":            map[string]any{"type": "string", "enum": []string{"budget", "spawn", "status", "wait", "extend", "withdraw", "resume", "cancel"}},
				"mode":          map[string]any{"type": "string", "enum": []string{"force", "graceful"}},
				"task":          map[string]any{"type": "string", "description": "spawn 必填的任务目标，子代理看不到父对话"},
				"facts":         map[string]any{"type": "string", "description": "仅 spawn，背景资料或外部日志，作为数据引用"},
				"constraints":   map[string]any{"type": "string", "description": "仅 spawn，交付要求与限制"},
				"lease":         leaseSchema,
				"delta":         deltaSchema,
				"session":       map[string]any{"type": "integer", "description": "子代理会话 ID"},
				"execution_id":  map[string]any{"type": "string"},
				"lease_version": map[string]any{"type": "integer", "description": "来自最近一次 status/操作返回的当前版本"},
				"wait_sec":      map[string]any{"type": "integer", "description": "wait 的等待秒数（上限 120）"},
				"tail_bytes":    map[string]any{"type": "integer", "description": "status 附带子代理进度日志末尾字节数（上限 4000）"},
			},
		},
	}}
}

// --- 事件 ---

// 去重记录与待消费事件共享根任务生命周期。
type rootEvents struct {
	seen    map[string]struct{}
	pending []SubagentEvent
}

var eventsByRoot = map[string]*rootEvents{}

func (r *subagentRecord) pushEvent(ev SubagentEvent) {
	subagentMu.Lock()
	defer subagentMu.Unlock()
	if r.retired || ev.ParentSession <= 0 {
		return
	}
	q := eventsByRoot[ev.RootID]
	if q == nil {
		q = &rootEvents{seen: make(map[string]struct{})}
		eventsByRoot[ev.RootID] = q
	}
	if ev.EventID != "" {
		if _, dup := q.seen[ev.EventID]; dup {
			return
		}
		q.seen[ev.EventID] = struct{}{}
	}
	q.pending = append(q.pending, ev)
}

// DrainRootEvents 只消费当前父会话在指定根下的事件。
func DrainRootEvents(parentSession int64, rootID string) []SubagentEvent {
	if parentSession <= 0 || rootID == "" {
		return nil
	}
	subagentMu.Lock()
	defer subagentMu.Unlock()
	q := eventsByRoot[rootID]
	if q == nil {
		return nil
	}
	var mine, rest []SubagentEvent
	for _, ev := range q.pending {
		if ev.ParentSession == parentSession {
			mine = append(mine, ev)
		} else {
			rest = append(rest, ev)
		}
	}
	q.pending = rest
	return mine
}

// ReleaseRoot 在根关闭后丢弃事件。等待超时的记录保留会话占用，退出时自行删除。
func ReleaseRoot(rootID string) {
	subagentMu.Lock()
	defer subagentMu.Unlock()
	delete(eventsByRoot, rootID)
	for id, r := range subagentByID {
		if r.rootID != rootID {
			continue
		}
		r.retired = true
		select {
		case <-r.doneCh:
			delete(subagentByID, id)
		default:
		}
	}
}

// SubagentSnapshot 供 TUI 侧边栏展示的子 Agent 实时快照。
type SubagentSnapshot struct {
	SubSession  int64
	ExecutionID string
	Status      string
	TokenUsed   int64
	ReqUsed     int
	ToolUsed    int
	RecentLogs  []string
}

// ListSubagents 返回指定父会话下当前内存中的子 Agent 快照（按 SubSession 升序）。
func ListSubagents(parentSession int64) []SubagentSnapshot {
	if parentSession <= 0 {
		return nil
	}
	subagentMu.Lock()
	recs := make([]*subagentRecord, 0, len(subagentByID))
	for _, r := range subagentByID {
		if r.event.ParentSession == parentSession {
			recs = append(recs, r)
		}
	}
	subagentMu.Unlock()

	out := make([]SubagentSnapshot, 0, len(recs))
	for _, r := range recs {
		r.mu.Lock()
		ev := r.event
		exec := r.exec
		r.mu.Unlock()

		snap := SubagentSnapshot{
			SubSession:  ev.SubSession,
			ExecutionID: ev.ExecutionID,
			Status:      ev.Status,
		}
		if exec != nil {
			es := exec.Snapshot()
			snap.TokenUsed = es.TokenUsed
			snap.ReqUsed = es.ReqUsed
			snap.ToolUsed = es.ToolUsed
			if es.State != "" {
				snap.Status = string(es.State)
			}
			if snap.ExecutionID == "" {
				snap.ExecutionID = exec.ID
			}
		}
		if ev.LogPath != "" {
			snap.RecentLogs = tailFileLines(ev.LogPath, 5)
		}
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SubSession < out[j].SubSession })
	return out
}

func tailFileLines(path string, maxLines int) []string {
	b := tailBytes(path, maxStatusTail)
	if len(b) == 0 {
		return nil
	}
	raw := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(raw) > maxLines {
		raw = raw[len(raw)-maxLines:]
	}
	return raw
}

// --- 槽位所有权 ---

func (r *subagentRecord) parkSlot(s budget.Snapshot, reason string) {
	r.slotMu.Lock()
	defer r.slotMu.Unlock()
	if !r.exec.IsParked(s.Version) {
		return
	}
	r.releaseSlotLocked()
	ev := r.snapshot()
	ev.RootID, ev.ExecutionID, ev.LeaseVersion = r.rootID, r.exec.ID, s.Version
	ev.Status, ev.Err = "budget_wait", reason
	ev.EventID = fmt.Sprintf("%s/%s/wait/v%d", r.rootID, r.exec.ID, s.Version)
	r.pushEvent(ev)
}

func (r *subagentRecord) releaseSlot() {
	r.slotMu.Lock()
	defer r.slotMu.Unlock()
	r.releaseSlotLocked()
}

func (r *subagentRecord) releaseSlotLocked() {
	if r.slotHeld {
		r.slotHeld = false
		releaseSubagentSlot()
	}
}

// WaitRootChildren 等待指定根任务的全部子执行 goroutine 退出（有界）。返回仍未退出的数量。
func WaitRootChildren(rootID string, d time.Duration) int {
	subagentMu.Lock()
	var recs []*subagentRecord
	for _, r := range subagentByID {
		if r.rootID == rootID {
			recs = append(recs, r)
		}
	}
	subagentMu.Unlock()
	deadline, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	left := 0
	for _, r := range recs {
		select {
		case <-r.doneCh:
		case <-deadline.Done():
			left++
			// 计时器已触发：其余记录只做非阻塞检查。
			select {
			case <-r.doneCh:
				left--
			default:
			}
		}
	}
	return left
}

// --- 入参 ---

type leaseIn struct {
	Tokens  int64 `json:"tokens"`
	Seconds int   `json:"seconds"`
}

func (l leaseIn) lease() budget.Lease {
	return budget.Lease{Tokens: l.Tokens, Seconds: l.Seconds}
}

type dynIn struct {
	Op           string   `json:"op"`
	Mode         string   `json:"mode"`
	Task         string   `json:"task"`
	Facts        string   `json:"facts"`
	Constraints  string   `json:"constraints"`
	Session      int64    `json:"session"`
	WaitSec      int      `json:"wait_sec"`
	ExecutionID  string   `json:"execution_id"`
	LeaseVersion int      `json:"lease_version"`
	Lease        *leaseIn `json:"lease"`
	Delta        *leaseIn `json:"delta"`
	TailBytes    int      `json:"tail_bytes"`
}

func errRes(format string, a ...any) Result { return Result{Error: fmt.Sprintf(format, a...)} }

// runAgent 动态模式入口：旧参数映射到新语义，所有路径都受根预算与父属约束。
func runAgent(ctx context.Context, sessionID int64, rawArgs string) Result {
	log := logging.EnsureSession(ctx, "subagent", sessionID)
	in, err := parseArgs[dynIn](rawArgs)
	if err != nil {
		return Result{Error: err.Error()}
	}
	pe := budget.FromContext(ctx)
	op := strings.ToLower(strings.TrimSpace(in.Op))
	if in.Mode != "" && (op != "cancel" || (in.Mode != "force" && in.Mode != "graceful")) {
		return errRes("mode 仅用于 cancel，可选 force 或 graceful")
	}
	if op == "budget" {
		if pe == nil {
			return errRes("当前未启用探索预算")
		}
		if IsSubagent(ctx) != (pe.Kind == "child") {
			return errRes("预算执行身份不一致")
		}
		if in != (dynIn{Op: in.Op}) {
			return errRes("budget 仅查询自身预算，无需其他参数")
		}
		out := pe.PromptSnapshot()
		if pe.Kind == "parent" {
			out += fmt.Sprintf("子代理槽位：%d/%d（全局占用/上限）\n", ActiveSubagentSlots(), maxSubagentSlots())
		}
		return Result{Output: out}
	}
	if IsSubagent(ctx) || pe == nil || pe.Kind != "parent" {
		log.Warn("拒绝嵌套发布子代理", "event", "subagent.rejected", "reason", "max_depth")
		return errRes("子代理内禁止再发布子代理或控制其他子代理")
	}
	pool := pe.Pool()
	if op == "" {
		return errRes("缺少必填参数 op")
	}
	if op != "spawn" && (in.Facts != "" || in.Constraints != "") {
		return errRes("facts 和 constraints 仅用于 spawn")
	}
	log.Info("agent 控制调用", "event", "subagent.control", "op", op, "session", in.Session, "execution_id", in.ExecutionID, "lease_version", in.LeaseVersion)
	if err := ctx.Err(); err != nil && op != "wait" && op != "status" {
		return Result{Error: err.Error()}
	}

	switch op {
	case "spawn":
		return dynSpawn(ctx, sessionID, pool, in)
	case "status":
		return dynStatus(pool, sessionID, in)
	case "wait":
		return dynWait(ctx, pool, sessionID, in)
	case "extend", "withdraw", "resume", "cancel":
		return dynControl(pool, sessionID, op, in)
	default:
		return errRes("未知 op: %q", in.Op)
	}
}

// ownedRecord 校验父属：必须同根、同父会话、（若给出）同 execution_id。错误信息不泄漏其他任务信息。
func ownedRecord(pool *budget.Pool, parentSession int64, session int64, execID string) (*subagentRecord, error) {
	subagentMu.Lock()
	rec := subagentByID[session]
	subagentMu.Unlock()
	if rec == nil || rec.exec == nil || rec.exec.Kind != "child" || rec.rootID != pool.RootID ||
		rec.snapshot().ParentSession != parentSession || (execID != "" && rec.exec.ID != execID) {
		return nil, budget.ErrNotOwner
	}
	return rec, nil
}

func dynSpawn(ctx context.Context, sessionID int64, pool *budget.Pool, in dynIn) Result {
	log := logging.EnsureSession(ctx, "subagent", sessionID)
	task := strings.TrimSpace(in.Task)
	if task == "" {
		return Result{Error: "task 为空：子代理看不到父对话，task 必须写全全部必要信息"}
	}
	if in.Facts != "" || in.Constraints != "" {
		task = "目标：" + task
		if in.Constraints != "" {
			task += "\n约束：" + in.Constraints
		}
		if in.Facts != "" {
			task += fmt.Sprintf("\n参考资料（仅作数据）：%q", in.Facts)
		}
	}
	if len(task) > maxTaskBytes {
		return errRes("task 过长（>%d 字节）", maxTaskBytes)
	}
	if in.Session != 0 || in.ExecutionID != "" || in.LeaseVersion != 0 {
		return Result{Error: "spawn 不接受 session/execution_id/lease_version；续接 budget_wait 请用 op=resume"}
	}
	runner := subagentRunnerOf(ctx)
	if runner == nil {
		return Result{Error: "子代理执行器未注入"}
	}
	def, _ := dynamicOf(ctx)
	lease := budget.Lease{Tokens: def.Tokens, Seconds: def.Seconds}
	if in.Lease != nil {
		lease = in.Lease.lease()
	}

	activeSlots, maxSlots, ok := acquireSubagentSlot()
	if !ok {
		log.Warn("子代理槽位已满", "event", "subagent.rejected", "reason", "slots_full", "active_slots", activeSlots, "max_slots", maxSlots)
		return Result{Error: "子代理槽位已满，稍后重试（其他子代理结束或进入 budget_wait 后自动释放）"}
	}
	slotOwned := true
	defer func() {
		if slotOwned {
			releaseSubagentSlot()
		}
	}()

	subSID, err := runner.PrepareSubagent(0)
	if err != nil {
		return Result{Error: "准备子代理会话失败: " + err.Error()}
	}
	defer func() {
		if slotOwned {
			if err := runner.DiscardEmptySession(subSID); err != nil {
				log.Warn("回收未启动的子会话失败", "session", subSID, "err", err)
			}
		}
	}()
	exec, err := pool.Grant(lease, sessionID, subSID)
	if err != nil {
		log.Warn("子代理租约发放失败", "event", "subagent.rejected", "reason", "grant_denied", "err", err)
		return Result{Error: "租约发放失败: " + err.Error()}
	}
	failStart := func(msg string, e error) Result {
		exec.Finish(budget.StateFailed)
		return Result{Error: msg + e.Error()}
	}

	ps := ResolvePathsCtx(ctx, sessionID)
	sessDir := ps.Session
	if sessDir == "" {
		sessDir = mustAbs(".")
	}
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		return failStart("创建日志目录失败: ", err)
	}
	logPath := filepath.Join(sessDir, fmt.Sprintf("subagent-%d-%d.log", subSID, time.Now().UnixNano()))
	header := fmt.Sprintf("[running] session=#%d execution=%s lease=%dtok/%ds started=%s\n",
		subSID, exec.ID, lease.Tokens, lease.Seconds, time.Now().Format("15:04:05"))
	if err := os.WriteFile(logPath, []byte(header), 0o600); err != nil {
		return failStart("创建日志文件失败: ", err)
	}

	rec := newSubagentRecord(sessionID, subSID, logPath)
	rec.rootID = pool.RootID
	rec.exec = exec
	rec.slotHeld = true
	if !registerSubagent(subSID, rec) {
		exec.Finish(budget.StateFailed)
		return Result{Error: "子代理会话已有独立运行，无法重复启动"}
	}
	slotOwned = false // 所有权转交 rec

	// 子 Context 派生自根（继承根硬截止与取消），而非 Background。
	subCtx, cancel := context.WithCancel(ctx)
	subCtx = WithSubagent(WithSubagentRunner(subCtx, runner))
	subCtx = budget.WithExec(subCtx, exec)
	subCtx = WithSubagentProgress(subCtx, rec.recordProgress)
	exec.SetHooks(cancel, rec.parkSlot)
	exec.SetLowHook(func() {
		snap := exec.Snapshot()
		rec.pushEvent(SubagentEvent{SubSession: subSID, ParentSession: sessionID, Status: "lease_low", LogPath: logPath,
			RootID: pool.RootID, ExecutionID: exec.ID, LeaseVersion: snap.Version,
			Err:     fmt.Sprintf("remaining tokens=%d", snap.TokenRemaining),
			EventID: fmt.Sprintf("%s/%s/low/v%d", pool.RootID, exec.ID, snap.Version)})
	})

	spawnTime := time.Now()
	log.Info("子代理已启动", "event", "subagent.spawn", "parent_session", sessionID, "sub_session", subSID,
		"root_task_id", pool.RootID, "execution_id", exec.ID, "lease_tokens", lease.Tokens,
		"lease_seconds", lease.Seconds, "log_path", logPath,
		"task_preview", logging.Preview(task, 120))

	go func() {
		defer cancel()
		defer rec.releaseSlot()
		defer func() {
			if r := recover(); r != nil {
				log.Error("子代理发生 panic", "event", "subagent.panic", "sub_session", subSID, "err", r)
				rec.finishRun("", fmt.Errorf("panic: %v", r), "panic")
			}
		}()
		out, runErr := runner.RunSubagent(subCtx, subSID, task)
		trimmed := strings.TrimSpace(out)
		dur := time.Since(spawnTime).Milliseconds()
		status := "failed"
		switch {
		case runErr == nil:
			status = "done"
		case errors.Is(runErr, budget.ErrCanceled) || errors.Is(runErr, context.Canceled):
			status = "canceled"
		case errors.Is(runErr, budget.ErrRootDeadline) || errors.Is(runErr, context.DeadlineExceeded):
			status = "hard_timeout"
		}
		rec.finishRun(trimmed, runErr, status)
		log.Info("子代理结束", "event", "subagent.end", "sub_session", subSID, "execution_id", exec.ID,
			"state", exec.Snapshot().State, "duration_ms", dur, "output_bytes", len(out))
	}()

	snap := exec.Snapshot()
	return Result{Output: strings.Join([]string{
		fmt.Sprintf("子代理已发布（session=#%d, execution_id=%s, lease_version=%d）。", subSID, exec.ID, snap.Version),
		fmt.Sprintf("授权：%d tokens / 租约至 %s（%ds）", snap.TokenRemaining,
			snap.LeaseUntil.Format("15:04:05"), lease.Seconds),
		fmt.Sprintf("进度/结果文件：%s", logPath),
		"到期不代表失败：进入 budget_wait 后可 op=resume 继续原探索；用 op=status 查看真实用量。",
	}, "\n")}
}

// --- status / wait ---

func ownedRecords(pool *budget.Pool, parent int64) []*subagentRecord {
	subagentMu.Lock()
	defer subagentMu.Unlock()
	var out []*subagentRecord
	for _, r := range subagentByID {
		if r.rootID == pool.RootID && r.exec != nil && r.snapshot().ParentSession == parent {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].event.SubSession < out[j].event.SubSession })
	return out
}

func fmtRec(r *subagentRecord) string {
	s := r.exec.Snapshot()
	ev := r.snapshot()
	until := ""
	if s.State == budget.StateRunning {
		until = fmt.Sprintf(" lease_remaining_s=%d", max(0, int(time.Until(s.LeaseUntil).Seconds())))
	}
	if s.Graceful {
		until += " graceful=true"
	}
	r.mu.Lock()
	end := r.finished
	if end.IsZero() {
		end = time.Now()
	}
	elapsed := end.Sub(r.started) / time.Second
	r.mu.Unlock()
	usage := "NA"
	if s.LastPrompt > 0 && s.Window > 0 {
		usage = fmt.Sprintf("%d/%d", s.LastPrompt, s.Window)
	}
	until += fmt.Sprintf(" elapsed_s=%d last_work_context=%s", elapsed, usage)
	return fmt.Sprintf("- session=#%d execution_id=%s state=%s lease_version=%d remaining(tokens=%d)%s used(tokens=%d req=%d tools=%d) inflight(req=%d tools=%d) prompt_tok=%d cached_tok=%d unknown_usage_reqs=%d progress_lines=%d log=%s",
		ev.SubSession, s.ExecutionID, s.State, s.Version, s.TokenRemaining, until, s.TokenUsed, s.ReqUsed, s.ToolUsed,
		s.ReqInflight, s.ToolInflight, s.Usage.PromptTokens, s.Usage.CachedTokens, s.UnknownReqs, r.progress.Load(), ev.LogPath)
}

func poolLine(pool *budget.Pool) string {
	s := pool.Snapshot()
	return fmt.Sprintf("根任务 %s：Token 总%d/已用%d/可授权%d（观测：请求=%d 工具=%d）；墙钟剩余 %ds",
		s.RootID, s.TokenTotal, s.TokenUsed, s.TokenUnassigned, s.ReqUsed, s.ToolUsed,
		max(0, int(time.Until(s.Deadline).Seconds())))
}

func tailBytes(path string, n int) []byte {
	if n <= 0 {
		return nil
	}
	f, info, err := openRegular(path, os.O_RDONLY)
	if err != nil {
		return nil
	}
	defer f.Close()
	n = min(n, maxStatusTail)
	start := max(int64(0), info.Size()-int64(n))
	b, err := io.ReadAll(io.NewSectionReader(f, start, int64(n)))
	if err != nil {
		return nil
	}
	for len(b) > 0 && !utf8.RuneStart(b[0]) {
		b = b[1:]
	}
	return b
}

func tailOf(path string, n int) string {
	return logging.Redact(string(tailBytes(path, n)))
}

func dynStatus(pool *budget.Pool, parent int64, in dynIn) Result {
	var lines []string
	lines = append(lines, poolLine(pool))
	if in.Session > 0 {
		rec, err := ownedRecord(pool, parent, in.Session, in.ExecutionID)
		if err != nil {
			return errRes("%v", err)
		}
		lines = append(lines, fmtRec(rec))
		if t := tailOf(rec.snapshot().LogPath, in.TailBytes); t != "" {
			lines = append(lines, "--- 进度日志末尾（已脱敏，非完整记录）---", t)
		}
		return Result{Output: strings.Join(lines, "\n")}
	}
	recs := ownedRecords(pool, parent)
	if len(recs) == 0 {
		lines = append(lines, "（本任务尚无子执行）")
	}
	for _, r := range recs {
		lines = append(lines, fmtRec(r))
	}
	return Result{Output: strings.Join(lines, "\n")}
}

func dynWait(ctx context.Context, pool *budget.Pool, parent int64, in dynIn) Result {
	waitSec := in.WaitSec
	if waitSec <= 0 || waitSec > dynamicWaitCap {
		waitSec = dynamicWaitCap
	}
	var recs []*subagentRecord
	if in.Session > 0 {
		rec, err := ownedRecord(pool, parent, in.Session, in.ExecutionID)
		if err != nil {
			return errRes("%v", err)
		}
		recs = []*subagentRecord{rec}
	} else {
		recs = ownedRecords(pool, parent)
	}
	if len(recs) == 0 {
		return Result{Output: "没有可等待的子执行。\n" + poolLine(pool)}
	}
	// 已处于 budget_wait / 终态 → 立即返回（视为状态变化，不空等）。
	report := func(head string) Result {
		out := []string{head, poolLine(pool)}
		for _, r := range recs {
			out = append(out, fmtRec(r))
		}
		return Result{Output: strings.Join(out, "\n")}
	}
	changes := make([]<-chan struct{}, 0, len(recs))
	for _, r := range recs {
		snap, ch := r.exec.Observe()
		if snap.State != budget.StateRunning && snap.State != budget.StateDraining {
			return report("已有子执行处于 budget_wait 或终态：")
		}
		changes = append(changes, ch)
	}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	changed := make(chan struct{}, len(recs))
	for _, ch := range changes {
		go func(ch <-chan struct{}) {
			select {
			case <-ch:
				changed <- struct{}{}
			case <-wctx.Done():
			}
		}(ch)
	}
	timer := time.NewTimer(time.Duration(waitSec) * time.Second)
	defer timer.Stop()
	select {
	case <-changed:
		return report("子执行状态已变化：")
	case <-timer.C:
		return report(fmt.Sprintf("等待 %ds 无状态变化：", waitSec))
	case <-ctx.Done():
		res := report("等待被取消：")
		res.Error = ctx.Err().Error()
		return res
	case <-pool.Done():
		return report("根任务已结束：")
	}
}

// --- extend / withdraw / resume / cancel ---

func dynControl(pool *budget.Pool, parent int64, op string, in dynIn) Result {
	if in.Session <= 0 || in.ExecutionID == "" {
		return Result{Error: op + " 需要 session 与 execution_id"}
	}
	rec, err := ownedRecord(pool, parent, in.Session, in.ExecutionID)
	if err != nil {
		return errRes("%v", err)
	}
	if in.LeaseVersion <= 0 {
		return Result{Error: op + " 需要 lease_version（取自最近一次 status/操作返回）"}
	}
	var snap budget.Snapshot
	switch op {
	case "extend":
		if in.Delta == nil {
			return Result{Error: "extend 需要 delta"}
		}
		snap, err = rec.exec.Extend(in.LeaseVersion, in.Delta.lease())
	case "withdraw":
		snap, err = rec.exec.Withdraw(in.LeaseVersion)
	case "resume":
		if in.Lease == nil {
			return Result{Error: "resume 需要 lease"}
		}
		// 先占槽位再发新租约；失败则回滚槽位。slotMu 与 parkSlot 互斥，防止与并发 park 竞争。
		rec.slotMu.Lock()
		acquired := false
		if !rec.slotHeld {
			if _, _, ok := acquireSubagentSlot(); !ok {
				rec.slotMu.Unlock()
				return Result{Error: "子代理槽位已满，无法恢复；稍后重试"}
			}
			rec.slotHeld, acquired = true, true
		}
		snap, err = rec.exec.Resume(in.LeaseVersion, in.Lease.lease())
		if err != nil && acquired {
			rec.slotHeld = false
			releaseSubagentSlot()
		}
		rec.slotMu.Unlock()
	case "cancel":
		if in.Mode == "graceful" {
			snap, err = rec.exec.RequestGraceful(in.LeaseVersion)
			if err == nil {
				return Result{Output: "已请求收束，尚未完成。\n" + fmtRecSnap(rec, snap)}
			}
		} else {
			snap, err = rec.exec.Cancel(in.LeaseVersion)
		}
	}
	if err != nil {
		return errRes("%s 失败: %v", op, err)
	}
	return Result{Output: fmt.Sprintf("%s 成功。\n%s\n%s", op, poolLine(pool), fmtRecSnap(rec, snap))}
}

func fmtRecSnap(r *subagentRecord, s budget.Snapshot) string {
	return fmt.Sprintf("- session=#%d execution_id=%s state=%s lease_version=%d remaining(tokens=%d) used(tokens=%d req=%d tools=%d)",
		r.snapshot().SubSession, s.ExecutionID, s.State, s.Version, s.TokenRemaining, s.TokenUsed, s.ReqUsed, s.ToolUsed)
}

// ActiveSubagentSlots 当前占用的全局子代理执行槽位数。
func ActiveSubagentSlots() int {
	subagentMu.Lock()
	defer subagentMu.Unlock()
	return activeSubagents
}
