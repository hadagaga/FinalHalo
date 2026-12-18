// audit_modal — 上下文审计全屏视图与思考强度选择器。
package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

type contextAuditModal struct {
	open     bool
	session  int64
	request  string
	messages []HistoryMessage
	errText  string
	vp       viewport.Model
	width    int
	height   int
}

func (a *contextAuditModal) setSize(w, h int) {
	a.width = w
	a.height = h
	vpW := max(20, w-4)
	vpH := max(5, h-6)
	a.vp.SetWidth(vpW)
	a.vp.SetHeight(vpH)
	if a.open {
		a.renderContent()
	}
}

func (a *contextAuditModal) show(session int64, msgs []HistoryMessage, err error, w, h int) {
	a.open = true
	a.session = session
	a.messages = msgs
	if err != nil {
		a.errText = err.Error()
	} else {
		a.errText = ""
	}
	a.setSize(w, h)
	a.vp.GotoTop()
}

func (a *contextAuditModal) renderContent() {
	if a.errText != "" {
		a.vp.SetContent("加载上下文失败: " + a.errText)
		return
	}
	if len(a.messages) == 0 {
		a.vp.SetContent("（当前会话暂无上下文消息）")
		return
	}
	innerW := max(20, a.vp.Width()-2)
	var b strings.Builder
	if a.request != "" {
		b.WriteString("最近主请求结构（发送前）\n" + a.request + "\n")
	}
	b.WriteString("数据库重建视图（不含运行时变更）\n")
	for i, msg := range a.messages {
		var meta []string
		meta = append(meta, fmt.Sprintf("[%d]", i))
		if msg.ID > 0 {
			meta = append(meta, fmt.Sprintf("#%d", msg.ID))
		}
		meta = append(meta, strings.ToUpper(msg.Role))
		if msg.Name != "" {
			meta = append(meta, "name="+msg.Name)
		}
		if len(msg.ToolCalls) > 0 {
			var names []string
			for _, tc := range msg.ToolCalls {
				names = append(names, tc.Function.Name)
			}
			meta = append(meta, "tools="+strings.Join(names, ","))
		}
		if len(msg.ReasoningContent) > 0 {
			meta = append(meta, fmt.Sprintf("reasoning=%dB", len(msg.ReasoningContent)))
		}
		if msg.Truncated {
			meta = append(meta, "truncated")
		}
		if msg.MicroCleared {
			meta = append(meta, "micro_cleared")
		}
		meta = append(meta, fmt.Sprintf("content=%dB", len(msg.Content)))

		hdr := styleSidebarTitle.Render(strings.Join(meta, " · "))
		b.WriteString(hdr + "\n")
		if msg.ReasoningContent != "" {
			b.WriteString(styleDim.Render("  [reasoning] "+ansi.Truncate(strings.ReplaceAll(msg.ReasoningContent, "\n", " "), max(10, innerW-14), "…")) + "\n")
		}
		if len(msg.ToolCalls) > 0 {
			for _, tc := range msg.ToolCalls {
				b.WriteString(styleDim.Render(fmt.Sprintf("  [call %s] %s(%s)", tc.ID, tc.Function.Name, tc.Function.Arguments)) + "\n")
			}
		}
		if msg.Content != "" {
			b.WriteString(msg.Content + "\n")
		}
		b.WriteString(styleRule.Render(strings.Repeat("─", innerW)) + "\n")
	}
	a.vp.SetContent(b.String())
}

func (a *contextAuditModal) handleKey(msg tea.KeyPressMsg) (closed bool, refresh bool) {
	switch msg.String() {
	case "esc", "q", "ctrl+k":
		a.open = false
		return true, false
	case "r":
		return false, true
	case "up", "k":
		a.vp.ScrollUp(1)
	case "down", "j":
		a.vp.ScrollDown(1)
	case "pgup", "ctrl+u":
		a.vp.PageUp()
	case "pgdown", "ctrl+d":
		a.vp.PageDown()
	case "g", "home":
		a.vp.GotoTop()
	case "G", "end":
		a.vp.GotoBottom()
	}
	return false, false
}

func (a *contextAuditModal) view(metrics MetricsMsg) string {
	ctxInfo := ""
	if metrics.ContextWindow > 0 && metrics.PromptTokens > 0 {
		pct := min(100, metrics.PromptTokens*100/metrics.ContextWindow)
		ctxInfo = fmt.Sprintf(" · 窗口占比 %d%% (%s/%s)", pct, formatTokens(int64(metrics.PromptTokens)), formatTokens(int64(metrics.ContextWindow)))
	}
	header := styleBar.Width(a.width).Render(fmt.Sprintf(" 上下文审计 · Session #%d · 共 %d 条消息%s · %.0f%%",
		a.session, len(a.messages), ctxInfo, a.vp.ScrollPercent()*100))
	footer := styleDim.Render(" ↑/↓/j/k 滚动 · PgUp/PgDn 翻页 · g/G 首尾 · r 刷新 · Esc/q/Ctrl+K 关闭")
	body := lipgloss.NewStyle().Padding(0, 1).Render(a.vp.View())
	return lipgloss.JoinVertical(lipgloss.Left, header, body, footer)
}

type thinkingModal struct {
	open    bool
	options []string
	cursor  int
	current string
}

func (t *thinkingModal) show(options []string, current string) {
	t.open = true
	t.options = options
	t.current = current
	t.cursor = 0
	for i, opt := range options {
		if opt == current {
			t.cursor = i
			break
		}
	}
}

func (t *thinkingModal) handleKey(msg tea.KeyPressMsg) (selected string, done bool) {
	switch msg.String() {
	case "esc", "q", "ctrl+t":
		t.open = false
		return "", true
	case "left", "up", "h", "k", "shift+tab":
		if len(t.options) > 0 {
			t.cursor = (t.cursor - 1 + len(t.options)) % len(t.options)
		}
	case "right", "down", "l", "j", "tab":
		if len(t.options) > 0 {
			t.cursor = (t.cursor + 1) % len(t.options)
		}
	case "enter", " ":
		t.open = false
		if t.cursor >= 0 && t.cursor < len(t.options) {
			return t.options[t.cursor], true
		}
		return "", true
	}
	return "", false
}

func (t *thinkingModal) view(width int) string {
	var items []string
	for i, opt := range t.options {
		mark := "[ ]"
		if i == t.cursor {
			mark = "[x]"
		}
		label := fmt.Sprintf("%s %s", mark, opt)
		if i == t.cursor {
			items = append(items, styleSidebarTitle.Render(label))
		} else {
			items = append(items, styleDim.Render(label))
		}
	}
	boxW := min(max(44, width-8), 72)
	content := strings.Join([]string{
		styleSidebarTitle.Render("思考强度选择（即时生效）"),
		styleRule.Render(strings.Repeat("─", max(10, boxW-4))),
		"",
		strings.Join(items, "   "),
		"",
		styleDim.Render("←/→/↑/↓ 选择 · Enter/Space 确认 · Esc 取消"),
	}, "\n")
	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("141")).
		Padding(1, 2).
		Width(boxW).
		Render(content)
}

func formatRemainSec(sec int64) string {
	if sec >= 3600 {
		return fmt.Sprintf("%dh%02dm", sec/3600, (sec%3600)/60)
	}
	if sec >= 60 {
		return fmt.Sprintf("%dm%02ds", sec/60, sec%60)
	}
	return fmt.Sprintf("%ds", sec)
}
