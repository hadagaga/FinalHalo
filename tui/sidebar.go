// sidebar — 右侧子 Agent 实时状态侧边栏。
package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/hadagaga/FinalHalo/internal/tools"
)

const (
	sidebarWidth    = 36
	sidebarMinTermW = 90
)

var (
	styleSidebarBorder = lipgloss.NewStyle().
				Border(lipgloss.NormalBorder(), false, false, false, true).
				BorderForeground(lipgloss.Color("238")).
				PaddingLeft(1)
	styleSidebarTitle = lipgloss.NewStyle().Foreground(lipgloss.Color("141")).Bold(true)
	styleSidebarRun   = lipgloss.NewStyle().Foreground(lipgloss.Color("220")).Bold(true)
	styleSidebarDone  = lipgloss.NewStyle().Foreground(lipgloss.Color("71")).Bold(true)
	styleSidebarWait  = lipgloss.NewStyle().Foreground(lipgloss.Color("214")).Bold(true)
	styleSidebarFail  = lipgloss.NewStyle().Foreground(lipgloss.Color("203")).Bold(true)
)

func renderSubagentSidebar(snaps []tools.SubagentSnapshot, width, height int) string {
	if width < 10 || height < 1 {
		return ""
	}
	innerW := max(8, width-2) // 扣除左边框(1) + 左内边距(1)

	var lines []string
	title := fmt.Sprintf("◈ 子 Agent (%d)", len(snaps))
	lines = append(lines, styleSidebarTitle.Render(ansi.Truncate(title, innerW, "…")))
	lines = append(lines, styleRule.Render(strings.Repeat("─", innerW)))

	if len(snaps) == 0 {
		lines = append(lines, "", styleDim.Render(ansi.Truncate("暂无子 Agent 执行记录", innerW, "…")))
		lines = append(lines, styleDim.Render(ansi.Truncate("按 Ctrl+B 收起侧边栏", innerW, "…")))
	} else {
		for idx, s := range snaps {
			if idx > 0 {
				lines = append(lines, styleRule.Render(strings.Repeat("·", innerW)))
			}
			icon, stStyle := "●", styleSidebarRun
			switch strings.ToLower(s.Status) {
			case "done", "completed":
				icon, stStyle = "✓", styleSidebarDone
			case "budget_wait", "waiting":
				icon, stStyle = "⏸", styleSidebarWait
			case "failed", "canceled", "error":
				icon, stStyle = "✗", styleSidebarFail
			}
			label := s.ExecutionID
			if label == "" {
				label = fmt.Sprintf("sub-#%d", s.SubSession)
			}
			hdr := fmt.Sprintf("%s %s (#%d) [%s]", icon, label, s.SubSession, s.Status)
			lines = append(lines, stStyle.Render(ansi.Truncate(hdr, innerW, "…")))

			meta := fmt.Sprintf("  Tok %s · Req %d · Tool %d", formatTokens(s.TokenUsed), s.ReqUsed, s.ToolUsed)
			lines = append(lines, styleDim.Render(ansi.Truncate(meta, innerW, "…")))

			for _, logLine := range s.RecentLogs {
				clean := strings.TrimSpace(sanitize(logLine))
				if clean == "" {
					continue
				}
				lines = append(lines, styleDim.Render(ansi.Truncate("  "+clean, innerW, "…")))
			}
		}
	}

	// 严格裁剪/补齐到 height 行，保证与左侧 viewport 高度一致
	if len(lines) > height {
		lines = lines[:height]
	}
	for len(lines) < height {
		lines = append(lines, "")
	}
	return styleSidebarBorder.Width(width).Height(height).Render(strings.Join(lines, "\n"))
}
