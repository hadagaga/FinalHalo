// entries — TUI 结构化对话条目、历史回放转换与渲染层。
// 取代纯字符串拼接：支持窗口尺寸变化重排、流式去重、工具输出折叠/展开，
// 以及按真实角色还原历史会话（user / assistant / tool_call / tool / compact）。
package tui

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hadagaga/FinalHalo/internal/llm"

	"charm.land/lipgloss/v2"
)

// --- 样式 ---

var (
	styleUser     = lipgloss.NewStyle().Foreground(lipgloss.Color("39")).Bold(true)
	styleAgent    = lipgloss.NewStyle().Foreground(lipgloss.Color("220")).Bold(true)
	styleTool     = lipgloss.NewStyle().Foreground(lipgloss.Color("71")).Bold(true)
	styleToolErr  = lipgloss.NewStyle().Foreground(lipgloss.Color("203")).Bold(true)
	styleSubagent = lipgloss.NewStyle().Foreground(lipgloss.Color("141")).Bold(true)
	styleDuration = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	styleDim      = lipgloss.NewStyle().Foreground(lipgloss.Color("241"))
	styleErr      = lipgloss.NewStyle().Foreground(lipgloss.Color("203")).Bold(true)
	styleSys      = lipgloss.NewStyle().Foreground(lipgloss.Color("110"))
	styleCompact  = lipgloss.NewStyle().Foreground(lipgloss.Color("179"))
	styleRule     = lipgloss.NewStyle().Foreground(lipgloss.Color("238"))
)

const (
	toolPreviewLines          = 6
	toolPreviewMaxLineRunes   = 240
	toolPreviewMaxTotalRunes  = 1200
	toolExpandedMaxLineRunes  = 2000
	toolExpandedMaxTotalRunes = 16000
	toolArgsExpandedMaxRunes  = 8000
)

// --- 控制字符过滤：工具与模型输出不可信，防止 ANSI 序列改变终端状态 ---

var csiRe = regexp.MustCompile("\x1b\\[[0-9;?=]*[ -/]*[@-~]|\x1b\\][^\x07\n]*(\x07|\x1b\\\\)")

func sanitize(s string) string {
	s = csiRe.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\n' || r == '\t' || (r >= 0x20 && r != 0x7f) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// --- 结构化条目 ---

type entryKind int

const (
	entryUser entryKind = iota
	entryAssistant
	entryToolCall
	entryToolResult
	entryCompact
	entryError
	entrySystem
)

type entry struct {
	kind         entryKind
	text         string
	name         string        // 工具名
	args         string        // 工具参数 JSON
	ok           bool          // 工具执行是否成功
	streaming    bool          // 是否正在接收流式增量
	toolID       int           // 工具调用序号（1-based，用于按条展开/折叠）
	duration     time.Duration // 工具执行耗时
	expanded     *bool         // 单条独立展开覆盖（nil 表示跟随全局）
	isSubagent   bool          // 是否为子 Agent 调用
	cachedPhys   []string      // 预折行物理行缓存
	cachedRaw    []string      // 逻辑行缓存
	cachedWidth  int
	cachedExpand bool
}

func isSubagentTool(name string) bool {
	low := strings.ToLower(name)
	return low == "agent" || strings.Contains(low, "subagent") || strings.Contains(low, "delegate") || strings.Contains(low, "spawn")
}

func effectiveExpand(e *entry, globalExpand bool) bool {
	if e != nil && e.expanded != nil {
		return *e.expanded
	}
	return globalExpand
}

func formatDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	m := int(d / time.Minute)
	s := int((d % time.Minute) / time.Second)
	return fmt.Sprintf("%dm%ds", m, s)
}

// allCodeBlocks 按对话顺序提取全部助手回复中的代码块。
func allCodeBlocks(entries []entry) []codeBlock {
	var blocks []codeBlock
	for _, e := range entries {
		if e.kind == entryAssistant && strings.TrimSpace(e.text) != "" {
			blocks = append(blocks, extractCodeBlocks(e.text)...)
		}
	}
	return blocks
}

// entriesFromHistory 将数据库中的历史消息转换为结构化条目，
// 准确区分用户、助手文本、工具调用、工具结果与压缩边界。
func entriesFromHistory(msgs []HistoryMessage) []entry {
	out := make([]entry, 0, len(msgs))
	toolSeq := 0
	for _, m := range msgs {
		switch m.Role {
		case "user":
			if m.Name == llm.SummaryName {
				continue
			}
			if m.Name == llm.BoundaryName {
				out = append(out, entry{kind: entryCompact, text: m.Content})
				continue
			}
			if strings.TrimSpace(m.Content) != "" {
				out = append(out, entry{kind: entryUser, text: m.Content})
			}

		case "assistant":
			if strings.TrimSpace(m.Content) != "" {
				out = append(out, entry{kind: entryAssistant, text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				toolSeq++
				out = append(out, entry{
					kind:       entryToolCall,
					name:       tc.Function.Name,
					args:       tc.Function.Arguments,
					toolID:     toolSeq,
					isSubagent: isSubagentTool(tc.Function.Name),
				})
			}

		case "tool":
			name := m.Name
			if name == "" {
				name = "tool"
			}
			ok := !strings.HasPrefix(m.Content, "ERROR:")
			out = append(out, entry{
				kind:       entryToolResult,
				name:       name,
				ok:         ok,
				text:       m.Content,
				toolID:     toolSeq,
				isSubagent: isSubagentTool(name),
			})

		default:
			if strings.TrimSpace(m.Content) != "" {
				out = append(out, entry{kind: entrySystem, text: m.Content})
			}
		}
	}
	return out
}

// lastAssistantText 返回最后一条非空 assistant 回复正文（供 /copy 使用）。
func lastAssistantText(entries []entry) string {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].kind == entryAssistant && strings.TrimSpace(entries[i].text) != "" {
			return entries[i].text
		}
	}
	return ""
}

// entrySeparatorLines 返回 entries[idx] 与前一条目之间的分隔行（已 <= width，无需再折行）。
func entrySeparatorLines(entries []entry, idx, width int) []string {
	if idx <= 0 {
		return nil
	}
	if entries[idx].kind == entryUser {
		sepWidth := max(20, min(60, width-4))
		sep := styleRule.Render(strings.Repeat("─", sepWidth))
		return []string{sep, ""}
	}
	prev := entries[idx-1].kind
	cur := entries[idx].kind
	if (prev == entryToolCall && cur == entryToolResult) ||
		(prev == entryToolResult && cur == entryToolCall) ||
		(prev == entryToolCall && cur == entryToolCall) {
		return nil
	}
	return []string{""}
}

// renderEntryLines 渲染单条条目并按 width 预折行；非流式条目命中缓存直接返回。
func renderEntryLines(e *entry, width int, expandTools bool) (phys, raw []string) {
	effExpand := effectiveExpand(e, expandTools)
	if !e.streaming && e.cachedWidth == width && e.cachedExpand == effExpand && len(e.cachedPhys) > 0 {
		return e.cachedPhys, e.cachedRaw
	}
	rendered := renderEntry(e, width, effExpand)
	phys, raw = wrapToWidth(rendered, width)
	if !e.streaming {
		e.cachedPhys = phys
		e.cachedRaw = raw
		e.cachedWidth = width
		e.cachedExpand = effExpand
	} else {
		e.cachedPhys = nil
		e.cachedRaw = nil
	}
	return phys, raw
}

// welcomeLines 返回空会话欢迎页的预折行与逻辑行。
func welcomeLines(width int) (phys, raw []string) {
	return wrapToWidth(strings.TrimSuffix(renderWelcome(), "\n"), width)
}

func renderEntry(e *entry, width int, expandTools bool) string {
	var b strings.Builder
	switch e.kind {
	case entryUser:
		b.WriteString(styleUser.Render("▎ You") + "\n")
		b.WriteString(indentBlock(sanitize(e.text), "  "))

	case entryAssistant:
		header := styleAgent.Render("◆ FinalHalo")
		if e.streaming {
			header += " " + styleDim.Render("…")
		}
		b.WriteString(header + "\n")
		if body := sanitize(e.text); body != "" {
			rendered := renderMarkdown(body, max(20, width-4))
			b.WriteString(indentBlock(rendered, "  "))
		}

	case entryToolCall:
		summary := summarizeArgs(e.args)
		idTag := ""
		if e.toolID > 0 {
			idTag = styleDim.Render(fmt.Sprintf("#%d ", e.toolID))
		}
		if e.isSubagent {
			b.WriteString(idTag + styleSubagent.Render("◈ [Subagent] "+e.name) + styleDim.Render("("+summary+")"))
		} else {
			b.WriteString(idTag + styleTool.Render("● "+e.name) + styleDim.Render("("+summary+")"))
		}
		if expandTools {
			full := formatArgsExpanded(e.args)
			if full != "" && full != summary {
				b.WriteString("\n" + renderLinesDim(strings.Split(full, "\n"), "    "))
			}
		}

	case entryToolResult:
		mark, st := "✓", styleTool
		if e.isSubagent {
			st = styleSubagent
		}
		if !e.ok {
			mark, st = "✗", styleToolErr
		}
		prefix := "  "
		if e.isSubagent {
			prefix = "  ↳ "
		}
		durStr := ""
		if ds := formatDuration(e.duration); ds != "" {
			durStr = " " + styleDuration.Render("("+ds+")")
		}
		b.WriteString(st.Render(prefix+mark+" "+e.name) + durStr)
		body := renderToolOutput(sanitize(e.text), expandTools, e.toolID)
		if body != "" {
			b.WriteString("\n" + body)
		}

	case entryCompact:
		b.WriteString(styleCompact.Render("⌁ " + sanitize(e.text)))

	case entryError:
		b.WriteString(styleErr.Render("✗ " + sanitize(e.text)))

	case entrySystem:
		b.WriteString(styleSys.Render("· " + sanitize(e.text)))
	}
	return b.String()
}

func renderWelcome() string {
	lines := []string{
		"",
		styleAgent.Render("  FinalHalo TUI"),
		styleDim.Render("  输入任务并按 Enter 发送；Shift+Enter / Alt+Enter / Ctrl+J 换行。"),
		"",
		styleDim.Render("  常用快捷键："),
		styleDim.Render("    PgUp / PgDn / 滚轮   上下滚动历史（滚回底部恢复自动跟随）"),
		styleDim.Render("    Ctrl+S               打开会话选择器（切换 / 新建会话）"),
		styleDim.Render("    Ctrl+O               展开 / 折叠工具参数与完整输出"),
		styleDim.Render("    Esc                  中断执行 / 关闭弹窗 / 回到顶部外的底部"),
		styleDim.Render("    Ctrl+C               退出 TUI"),
		"",
		styleDim.Render("  斜杠命令：/new  /sessions  /resume <id>  /prompt [name]  /tools  /copy  /clear  /help"),
	}
	return strings.Join(lines, "\n") + "\n"
}

// renderLinesDim 逐行渲染前缀与灰色样式，防止 lipgloss 对多行块右侧填充空格导致体积数倍膨胀。
func renderLinesDim(lines []string, prefix string) string {
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(styleDim.Render(prefix + line))
	}
	return b.String()
}

func truncateRunes(s string, maxRunes int) (string, int, bool) {
	if maxRunes <= 0 {
		cnt := utf8.RuneCountInString(s)
		return "", cnt, cnt > 0
	}
	total := utf8.RuneCountInString(s)
	if total <= maxRunes {
		return s, 0, false
	}
	idx := 0
	for n := 0; n < maxRunes && idx < len(s); n++ {
		_, size := utf8.DecodeRuneInString(s[idx:])
		idx += size
	}
	return s[:idx], total - maxRunes, true
}

func headTailRunes(s string, keepEach int) (head, tail string, omitted int) {
	r := []rune(s)
	if len(r) <= keepEach*2 {
		return s, "", 0
	}
	return string(r[:keepEach]), string(r[len(r)-keepEach:]), len(r) - keepEach*2
}

func renderToolOutput(text string, expand bool, toolID int) string {
	trimmed := strings.TrimRight(text, "\n")
	if trimmed == "" {
		return ""
	}
	if !expand {
		rawLines := strings.Split(trimmed, "\n")
		limitLines := min(len(rawLines), toolPreviewLines)
		truncated := len(rawLines) > toolPreviewLines
		outLines := make([]string, 0, limitLines)
		used := 0
		for i := 0; i < limitLines; i++ {
			rem := toolPreviewMaxTotalRunes - used
			if rem <= 0 {
				truncated = true
				break
			}
			lineMax := min(toolPreviewMaxLineRunes, rem)
			part, omitted, cut := truncateRunes(rawLines[i], lineMax)
			if cut {
				part += fmt.Sprintf("… (+%d 字符)", omitted)
				truncated = true
			}
			used += utf8.RuneCountInString(rawLines[i])
			if cut {
				used = min(toolPreviewMaxTotalRunes, used)
			}
			outLines = append(outLines, part)
		}
		rendered := renderLinesDim(outLines, "    ")
		if !truncated {
			return rendered
		}
		totalRunes := utf8.RuneCountInString(trimmed)
		hint := fmt.Sprintf("    … (共 %d 行 / %d 字符，已折叠，按 Ctrl+O 展开)", len(rawLines), totalRunes)
		if toolID > 0 {
			hint = fmt.Sprintf("    … (共 %d 行 / %d 字符，已折叠，按 Ctrl+O 或 /tools %d 展开)", len(rawLines), totalRunes, toolID)
		}
		return rendered + "\n" + styleSys.Render(hint)
	}

	viewText := trimmed
	if utf8.RuneCountInString(viewText) > toolExpandedMaxTotalRunes {
		h, tl, om := headTailRunes(viewText, toolExpandedMaxTotalRunes/2)
		viewText = h + fmt.Sprintf("\n... [已省略 %d 字符长输出] ...\n", om) + tl
	}
	rawLines := strings.Split(viewText, "\n")
	outLines := make([]string, 0, len(rawLines))
	for _, ln := range rawLines {
		part, omitted, cut := truncateRunes(ln, toolExpandedMaxLineRunes)
		if cut {
			part += fmt.Sprintf("… (+%d 字符)", omitted)
		}
		outLines = append(outLines, part)
	}
	return renderLinesDim(outLines, "    ")
}

func formatArgsExpanded(raw string) string {
	s := strings.TrimSpace(sanitize(raw))
	if s == "" {
		return ""
	}
	var v any
	if json.Unmarshal([]byte(s), &v) == nil {
		if b, err := json.MarshalIndent(v, "", "  "); err == nil {
			s = sanitize(string(b))
		}
	}
	if part, omitted, cut := truncateRunes(s, toolArgsExpandedMaxRunes); cut {
		return part + fmt.Sprintf("\n... (+%d 字符)", omitted)
	}
	return s
}

func indentBlock(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = prefix + lines[i]
	}
	return strings.Join(lines, "\n")
}
