// Package compaction 根据上下文预算生成模型视图，持久化由调用方处理。
package compaction

import (
	"context"
	"fmt"
	"strings"

	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/logging"
	"github.com/hadagaga/FinalHalo/internal/tools"
)

// Config 压缩器配置。
type Config struct {
	// ContextWindow 模型总上下文窗口（tokens，默认 256000）。
	ContextWindow int
	// MaxOutputTokens 模型最大输出能力；输出预留取 min(MaxOutputTokens, 20000)（默认 8000）。
	MaxOutputTokens int
	// KeepRecent AutoCompact 优先保留的尾部消息数（默认 8）。
	KeepRecent int
	// CapacityOnly 仅在容量紧张或溢出重试时执行 Micro。
	CapacityOnly bool
}

func (c *Config) defaults() {
	if c.ContextWindow == 0 {
		c.ContextWindow = 256000
	}
	if c.MaxOutputTokens == 0 {
		c.MaxOutputTokens = 8000
	}
	if c.KeepRecent == 0 {
		c.KeepRecent = 8
	}
}

const (
	microKeepRecent       = 5 // 保留的最近工具组数
	assistantMinBytes     = 1500
	assistantPreviewChars = 300
	microMinClearBytes    = 500   // 跳过短结果（保留状态/flag等关键短输出）
	microMinSavingsTokens = 15000 // 滞回最小释放收益，避免频繁打碎 KV Cache
	toolResultGrowthGuess = 15000 // 单轮工具结果增长估计
)

func IsBoundary(m llm.Message) bool { return m.Role == llm.RoleUser && m.Name == llm.BoundaryName }

func isSummary(m llm.Message) bool { return m.Role == llm.RoleUser && m.Name == llm.SummaryName }

// Archive 返回最新边界和紧随它的摘要，不跨过失败边界寻找旧版本。
func Archive(msgs []llm.Message) (start int64, summary string) {
	i := LastBoundaryIndex(msgs)
	if i < 0 {
		return 0, ""
	}
	if i+1 < len(msgs) && isSummary(msgs[i+1]) {
		summary = msgs[i+1].Content
	}
	return msgs[i].TailStart(), summary
}

func boundary(start int64) llm.Message {
	return llm.Message{Role: llm.RoleUser, Name: llm.BoundaryName, Content: fmt.Sprintf("[Archived before #%d | history]", start)}
}

// Compactor 只保存不可变阈值配置。
type Compactor struct {
	cfg Config
}

// New 构造压缩器。
func New(cfg Config) *Compactor {
	cfg.defaults()
	return &Compactor{cfg: cfg}
}

// --- 阈值计算 ---

// reservedForOutput 输出预留 = min(MaxOutputTokens, 20000)。
func (c *Compactor) reservedForOutput() int {
	r := c.cfg.MaxOutputTokens
	if r > 20000 || r == 0 {
		r = 20000
	}
	return r
}

// ContextWindow 返回配置的模型总上下文窗口大小（tokens）。
func (c *Compactor) ContextWindow() int {
	if c == nil {
		return 0
	}
	return c.cfg.ContextWindow
}

func (c *Compactor) effectiveWindow() int { return c.cfg.ContextWindow - c.reservedForOutput() }

// buffer 按有效窗口分级。
func (c *Compactor) buffer() int {
	switch ew := c.effectiveWindow(); {
	case ew >= 800000:
		return 50000
	case ew >= 400000:
		return 30000
	default:
		return 13000
	}
}

func (c *Compactor) autoThreshold() int { return c.effectiveWindow() - c.buffer() }

func (c *Compactor) microThreshold() int {
	t := c.effectiveWindow() * 4 / 10
	if t > 60000 {
		return 60000
	}
	return t
}

func (c *Compactor) microMinSavings() int {
	s := c.effectiveWindow() / 10
	if s > microMinSavingsTokens {
		return microMinSavingsTokens
	}
	return s
}

func (c *Compactor) maxTurnGrowth() int { return c.reservedForOutput() + toolResultGrowthGuess }

// predictiveOver 预测下一轮（含工具结果增长）是否溢出。
func (c *Compactor) predictiveOver(tok int) bool {
	return tok+c.maxTurnGrowth() > c.effectiveWindow()
}

// localTokens 估算消息正文、推理内容和调用参数。固定开销及服务端锚点仅参与触发判断。
func localTokens(msgs []llm.Message) int {
	return localFromUnits(messageSize(msgs, weightedBytes))
}

func localFromUnits(units int) int {
	return units / 4 * 4 / 3
}

// EstimateTokens 按 ASCII ~4 字节/token、非 ASCII 字节加权估算消息组 token 数。
func EstimateTokens(msgs []llm.Message) int {
	return messageSize(msgs, weightedBytes) / 4
}

func messageSize(msgs []llm.Message, size func(string) int) int {
	units := 0
	for _, m := range msgs {
		units += size(m.Content) + size(m.ReasoningContent)
		for _, tc := range m.ToolCalls {
			units += size(tc.Function.Name) + size(tc.Function.Arguments)
		}
	}
	return units
}

func weightedBytes(s string) int {
	ascii, nonASCII := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] < 0x80 {
			ascii++
		} else {
			nonASCII++
		}
	}
	return ascii + nonASCII*3/2
}

// PreResult Pre 的结果。
type PreResult struct {
	Err          error
	Msgs         []llm.Message // 处理后的 API 视图（可直接发送，含最近一次可读归档提示）
	Added        []llm.Message // 需事务写入的边界与可选摘要
	Fired        bool          // 是否触发了 AutoCompact（用于避免 Reactive 重复触发）
	MicroChanged bool          // 包含纯 Assistant 折叠
	MicroCleared int           // MicroCompact 实际清除的旧工具结果条数
	Summarized   int           // AutoCompact 实际归档的消息条数
}

// Pre 在每次模型请求前处理历史（计入 system+tools 固定开销 fixedOverhead）：
// 先按阈值/滞回执行 MicroCompact 清旧工具结果，再按阈值/预测触发 AutoCompact。
// MicroCompact 只改内存视图；AutoCompact 的 boundary 由调用方持久化（Added）。
func (c *Compactor) Pre(ctx context.Context, msgs []llm.Message, inputTokens, fixedOverhead int) PreResult {
	if c.cfg.ContextWindow <= 0 {
		return PreResult{Msgs: msgs}
	}
	return c.compact(ctx, msgs, inputTokens, fixedOverhead, false)
}

// Reactive 溢出时强制尝试两级压缩，Auto 未减容时仍可使用 Micro 结果。
func (c *Compactor) Reactive(ctx context.Context, msgs []llm.Message, overhead int) PreResult {
	return c.compact(ctx, msgs, 0, overhead, true)
}

func (c *Compactor) compact(ctx context.Context, msgs []llm.Message, inputTokens, overhead int, reactive bool) PreResult {
	log := logging.FromContext(ctx, "compaction")
	tok := inputTokens
	before := -1
	if tok <= 0 {
		before = localTokens(msgs)
		tok = before + overhead
	}
	urgent := reactive || tok >= c.autoThreshold() || c.predictiveOver(tok)
	skip := !reactive && tok <= c.microThreshold()
	if c.cfg.CapacityOnly {
		skip = !urgent
	}
	if before < 0 {
		// 每字节权重至多 1.5，故 localTokens 至多为字节数的一半。
		// 低锚点只在上界也安全时省去正文扫描。
		if !skip || messageSize(msgs, func(s string) int { return len(s) })/2+overhead > c.effectiveWindow() {
			before = localTokens(msgs)
		}
	}
	localOver := before >= 0 && before+overhead > c.effectiveWindow()
	if skip && !localOver {
		log.Debug("前置检查未达阈值，跳过压缩", "event", "compact.pre_skip", "tokens", tok, "micro_threshold", c.microThreshold(), "msgs", len(msgs))
		return PreResult{Msgs: msgs}
	}
	trigger := "auto"
	if reactive {
		trigger = "reactive"
		log.Warn("触发溢出 Reactive 压缩", "event", "compact.reactive_start", "before_tokens", tok, "msgs", len(msgs))
	}
	work, cleared, after := c.applyMicroCompact(ctx, msgs, before, urgent || localOver)
	microChanged := after < before
	if microChanged && !reactive {
		tok = max(after+overhead, inputTokens-max(0, before-after))
	}
	result := PreResult{Msgs: work}
	if after+overhead > c.effectiveWindow() || reactive || tok >= c.autoThreshold() || c.predictiveOver(tok) {
		result, after = c.autoCompact(ctx, work, overhead, after, trigger)
	}
	// 容量不足时只把本轮尚未送达的整组降为有 ID 的预览，原文仍在数据库。
	if after+overhead > c.effectiveWindow() || (reactive && !result.Fired && after >= before) {
		for i, m := range result.Msgs {
			if !m.Pending || len(m.ToolCalls) == 0 {
				continue
			}
			end := groupEnd(result.Msgs, i)
			preview, count := foldGroup(result.Msgs[i:end])
			if localTokens(preview) >= localTokens(result.Msgs[i:end]) {
				continue
			}
			view := append([]llm.Message(nil), result.Msgs[:i]...)
			view = append(view, preview...)
			result.Msgs = append(view, result.Msgs[end:]...)
			cleared += count
			after = localTokens(result.Msgs)
			break
		}
		if after+overhead > c.effectiveWindow() {
			result.Err = fmt.Errorf("保留的用户消息及必要上下文超过窗口（估算 %d，可用 %d），请缩小输入或新建会话", after+overhead, c.effectiveWindow())
			return result
		}
	}
	result.MicroChanged = microChanged || cleared > 0
	result.MicroCleared = cleared
	if reactive {
		if !result.Fired && after >= before {
			log.Warn("Reactive 压缩未能减小体积", "event", "compact.reactive_done", "fired", false, "before_tokens", before)
			return PreResult{Msgs: msgs}
		}
		log.Warn("Reactive 压缩完成", "event", "compact.reactive_done", "fired", result.Fired, "micro_cleared", cleared, "summarized", result.Summarized, "before_tokens", before, "after_tokens", after)
	}
	return result
}

// IsOverflow 判断 err 是否为上下文超长错误。
func IsOverflow(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "too long") || strings.Contains(s, "context length") ||
		strings.Contains(s, "context_length") || strings.Contains(s, "maximum context") ||
		strings.Contains(s, "status 413") || strings.Contains(s, "context window")
}

// --- 工作区几何 ---

// workingBounds 返回 [start, tailStart)：start 是最后 boundary 之后；
// [start, tailStart) 是可归档区间，tailStart 是保留尾部的起点。
// 切点经过 safeCut 调整，保证配对完整（见下）。
func (c *Compactor) workingBounds(msgs []llm.Message) (start, tailStart int) {
	start = LastBoundaryIndex(msgs) + 1
	if start < len(msgs) && isSummary(msgs[start]) {
		start++
	}
	tailStart = lastNNonMarkerStart(msgs[start:], c.cfg.KeepRecent) + start
	tailStart = c.safeCut(msgs, start, tailStart)
	for i, m := range msgs[:tailStart] {
		if m.Pending {
			tailStart = i
			break
		}
	}
	return
}

// safeCut 调整归档切点：切点处必须是 user 或 assistant（含带 tool_calls 的起始消息），
// 优先向前回退以完整保留整组原子工具交互（防止并发多工具调用把尾部压成 0）；
// 仅当 (start, want] 内无安全点时再前向查找；若整个工作区同属一个超大工具组则兜底到 n。
func (c *Compactor) safeCut(msgs []llm.Message, start, want int) int {
	if want <= start {
		return start
	}
	n := len(msgs)
	safeAt := func(i int) bool {
		if i < 0 || i >= n {
			return false
		}
		m := msgs[i]
		return m.Role == llm.RoleUser || m.Role == llm.RoleAssistant
	}
	for cut := want; cut > start; cut-- {
		if safeAt(cut) {
			return cut
		}
	}
	for cut := want + 1; cut < n; cut++ {
		if safeAt(cut) {
			return cut
		}
	}
	return n
}

func LastBoundaryIndex(msgs []llm.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if IsBoundary(msgs[i]) {
			return i
		}
	}
	return -1
}

func lastNNonMarkerStart(msgs []llm.Message, keep int) int {
	count, i := 0, len(msgs)
	for i > 0 && count < keep {
		i--
		if !IsBoundary(msgs[i]) {
			count++
		}
	}
	return i
}

// --- MicroCompact ---

// BoundUsers 在第一次发送前处理超长用户输入。SQLite 中保留原文。
func BoundUsers(msgs []llm.Message) {
	limit := tools.OutputLimit()
	for i, m := range msgs {
		if m.Role == llm.RoleUser && m.ID > 0 && m.Name == "" && len(m.Content) > limit {
			msgs[i].Content = tools.FoldText(m.Content, limit, fmt.Sprintf("\n[Folded user #%d, history.expand]\n", m.ID))
			msgs[i].MicroCleared = msgs[i].Content != m.Content
		}
	}
}

func microCut(msgs []llm.Message) int {
	n := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if len(msgs[i].ToolCalls) > 0 {
			n++
			if n == microKeepRecent {
				return i
			}
		}
	}
	return 0
}

func groupEnd(msgs []llm.Message, i int) int {
	j := i + 1
	for j < len(msgs) && msgs[j].Role == llm.RoleTool {
		j++
	}
	return j
}

func resultPreview(m llm.Message) string {
	if m.Name == tools.Bash || m.Name == tools.Python {
		if first, errOut, ok := strings.Cut(m.Content, "\n[stderr]\n"); ok {
			return logging.Preview(first, 96) + " stderr: " + logging.Preview(errOut, 64)
		}
	}
	return logging.Preview(m.Content, 160)
}

// foldGroup 只替换工具正文，保持调用、推理及回执一一对应。
func foldGroup(group []llm.Message) ([]llm.Message, int) {
	out := append([]llm.Message(nil), group...)
	n := 0
	for i := 1; i < len(out); i++ {
		m := &out[i]
		if m.MicroCleared {
			continue
		}
		var preview string
		// history 回执本身不允许回读，保留宿主页头中的原始 ID 和游标。
		if m.Name == "history" {
			head, _, _ := strings.Cut(m.Content, "\n")
			preview = "[Folded history query]"
			if strings.HasPrefix(head, "[History #") {
				preview = "[Folded history.expand] " + head
			}
		} else {
			preview = fmt.Sprintf("[Folded tool output #%d, history.expand] %s", m.ID, resultPreview(*m))
		}
		if m.Truncated {
			preview += " [truncated]"
		}
		if len(preview) >= len(m.Content) {
			continue
		}
		m.Content = preview
		m.MicroCleared = true
		n++
	}
	out[0].MicroCleared = n > 0
	return out, n
}

func (c *Compactor) applyMicroCompact(ctx context.Context, msgs []llm.Message, before int, urgent bool) ([]llm.Message, int, int) {
	cut := microCut(msgs)
	_, assistantCut := c.workingBounds(msgs)
	var out []llm.Message
	n, last := 0, 0
	for i := 0; i < max(cut, assistantCut); i++ {
		a := msgs[i]
		if a.ID <= 0 || a.Pending || a.Role != llm.RoleAssistant || a.MicroCleared {
			continue
		}
		if len(a.ToolCalls) == 0 {
			if i >= assistantCut || len(a.Content) <= assistantMinBytes {
				continue
			}
			a.MicroCleared = true
			a.Content = tools.FoldText(a.Content, assistantPreviewChars, fmt.Sprintf("\n[Folded assistant #%d, history.expand]\n", a.ID))
			out = append(out, msgs[last:i]...)
			out = append(out, a)
			last = i + 1
			continue
		}
		if i >= cut {
			continue
		}
		end := groupEnd(msgs, i)
		if end-i-1 != len(a.ToolCalls) {
			continue
		}
		size := 0
		for _, m := range msgs[i+1 : end] {
			size += len(m.Content)
		}
		if size <= microMinClearBytes {
			continue
		}
		folded, count := foldGroup(msgs[i:end])
		if count == 0 {
			continue
		}
		out = append(out, msgs[last:i]...)
		out = append(out, folded...)
		n += count
		last = end
		i = end - 1
	}
	if last == 0 {
		return msgs, 0, before
	}
	out = append(out, msgs[last:]...)
	after := localTokens(out)
	if after >= before || (!urgent && before-after < c.microMinSavings()) {
		return msgs, 0, before
	}
	logging.FromContext(ctx, "compaction").Info("折叠历史消息", "event", "compact.micro", "cleared", n, "tokens_before", before, "tokens_after", after)
	return out, n, after
}

func (c *Compactor) autoCompact(ctx context.Context, msgs []llm.Message, overhead, before int, trigger string) (PreResult, int) {
	start, cut := c.workingBounds(msgs)
	// 先保留 KeepRecent。真正装不下时才按整组继续释放，不能吞掉本轮待送达批次。
	if before+overhead > c.effectiveWindow() {
		need := before + overhead - c.effectiveWindow()
		for i := start; i < len(msgs) && need > 0; {
			m := msgs[i]
			if m.Pending {
				break
			}
			j := groupEnd(msgs, i)
			if m.Role != llm.RoleUser {
				need -= localTokens(msgs[i:j])
				cut = max(cut, j)
			}
			i = j
		}
	}
	if cut <= start {
		return PreResult{Msgs: msgs}, before
	}
	for cut < len(msgs) && msgs[cut].ID <= 0 && !msgs[cut].Pending {
		cut++
	}
	if cut == len(msgs) || msgs[cut].ID <= 0 {
		return PreResult{Msgs: msgs}, before
	}
	tail := msgs[cut].ID
	marker := boundary(tail)
	out := project(msgs, tail, "")
	units := messageSize(out, weightedBytes)
	// 边界本身也占空间。按整组扣减未取整的权重，避免每推进一组就重扫全文。
	for i := cut; i < len(msgs) && localFromUnits(units)+overhead > c.effectiveWindow(); {
		if msgs[i].Pending {
			break
		}
		if msgs[i].Role == llm.RoleUser {
			i++
			continue
		}
		end := groupEnd(msgs, i)
		if end == len(msgs) || msgs[end].ID <= 0 {
			break
		}
		next := boundary(msgs[end].ID)
		units -= messageSize(msgs[i:end], weightedBytes)
		units += weightedBytes(next.Content) - weightedBytes(marker.Content)
		marker, cut, i = next, end, end
	}
	if msgs[cut].ID != tail {
		out = project(msgs, msgs[cut].ID, "")
	}
	after := localFromUnits(units)
	n := 0
	for _, m := range msgs[start:cut] {
		if m.ID > 0 && m.Role != llm.RoleUser {
			n++
		}
	}
	if n == 0 {
		return PreResult{Msgs: msgs}, before
	}
	if after >= before {
		return PreResult{Msgs: msgs}, before
	}
	logging.FromContext(ctx, "compaction").Info("归档旧交互", "event", "compact.auto_done", "trigger", trigger, "archived", n, "tail_start_id", tail, "tokens_after", after)
	return PreResult{Msgs: out, Added: []llm.Message{marker}, Summarized: n, Fired: true}, after
}

// project 运行时和重载共用同一条按 ID 投影的路径。尾部以外只保留真实 User。
func project(msgs []llm.Message, start int64, summary string) []llm.Message {
	out := make([]llm.Message, 0, len(msgs)+1)
	added := false
	for _, m := range msgs {
		if IsBoundary(m) || isSummary(m) {
			continue
		}
		if start > 0 && m.ID < start {
			if m.ID > 0 && m.Role == llm.RoleUser && m.Name == "" {
				out = append(out, m)
			}
			if m.ID == 0 && added {
				out = append(out, m)
			}
			continue
		}
		if start > 0 && !added {
			out = append(out, boundary(start))
			if summary != "" {
				out = append(out, llm.Message{Role: llm.RoleUser, Name: llm.SummaryName, Content: summary})
			}
			added = true
		}
		out = append(out, m)
	}
	return out
}

// sanitizeToolPairs 清洗历史序列中的孤儿 tool 消息与中断遗留的悬空 assistant(tool_calls)，
// 确保重放给 API 的消息序列配对 100% 合法。
func sanitizeToolPairs(msgs []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if isSummary(m) && (i == 0 || !IsBoundary(msgs[i-1])) {
			continue
		}
		if m.Role == llm.RoleTool {
			continue
		}
		if m.Role == llm.RoleAssistant && len(m.ToolCalls) > 0 {
			need := make(map[string]bool, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				need[tc.ID] = true
			}
			j := i + 1
			matched := make([]llm.Message, 0, len(m.ToolCalls))
			for j < len(msgs) && msgs[j].Role == llm.RoleTool {
				if need[msgs[j].ToolCallID] {
					delete(need, msgs[j].ToolCallID)
					matched = append(matched, msgs[j])
				}
				j++
			}
			if len(need) == 0 && len(matched) == len(m.ToolCalls) && m.ToolCallsValid() {
				out = append(out, m)
				out = append(out, matched...)
			} else {
				logging.L("compaction").Warn("跳过不完整工具组", "message_id", m.ID)
			}
			i = j - 1
			continue
		}
		out = append(out, m)
	}
	return out
}

// APIView 只使用最新边界，其余元消息不进入模型请求。
func APIView(msgs []llm.Message) []llm.Message {
	start, summary := Archive(msgs)
	if start > 0 {
		msgs = project(msgs, start, summary)
	}
	return sanitizeToolPairs(msgs)
}

func (c *Compactor) Fits(msgs []llm.Message, overhead int) bool {
	return localTokens(msgs)+overhead <= c.effectiveWindow()
}

// WithSummary 构造候选视图，容量检查通过后才由 Agent 提交。
func (r PreResult) WithSummary(note string) PreResult {
	r.Msgs = project(r.Msgs, r.Added[0].TailStart(), note)
	r.Added = append(r.Added, llm.Message{Role: llm.RoleUser, Name: llm.SummaryName, Content: note})
	return r
}
