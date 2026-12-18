// picker — 交互式会话选择器（模态覆盖层）：支持搜索过滤、新建会话、切换恢复与滚轮选择。
package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

type pickerAction int

const (
	pickerNone pickerAction = iota
	pickerClose
	pickerNew
	pickerResume
	pickerRefresh
	pickerDelete
	pickerRename
)

type pickerItem struct {
	isNew   bool
	session SessionInfo
}

type sessionPicker struct {
	open          bool
	loading       bool
	err           string
	sessions      []SessionInfo
	filter        string
	cursor        int
	offset        int
	currentID     int64
	confirmDelID  int64  // 非 0 表示正在等待删除确认
	renamingID    int64  // 非 0 表示正在重命名该会话
	renameBuf     string // 重命名输入缓冲
}

var (
	stylePickerBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("62")).
			Padding(1, 2)
	stylePickerTitle = lipgloss.NewStyle().Foreground(lipgloss.Color("220")).Bold(true)
	stylePickerSel   = lipgloss.NewStyle().Foreground(lipgloss.Color("255")).Background(lipgloss.Color("62")).Bold(true)
	stylePickerCur   = lipgloss.NewStyle().Foreground(lipgloss.Color("71")).Bold(true)
)

func (p *sessionPicker) openModal(currentID int64) {
	p.open = true
	p.loading = true
	p.err = ""
	p.filter = ""
	p.cursor = 0
	p.offset = 0
	p.currentID = currentID
	p.confirmDelID = 0
	p.renamingID = 0
	p.renameBuf = ""
}

func (p *sessionPicker) closeModal() {
	p.open = false
	p.confirmDelID = 0
	p.renamingID = 0
	p.renameBuf = ""
}

func (p *sessionPicker) setSessions(list []SessionInfo, err error) {
	p.loading = false
	if err != nil {
		p.err = err.Error()
		return
	}
	p.err = ""
	p.sessions = list
	p.clampCursor(10)
}

func (p *sessionPicker) filteredItems() []pickerItem {
	items := []pickerItem{{isNew: true}}
	q := strings.ToLower(strings.TrimSpace(p.filter))
	for _, s := range p.sessions {
		if q != "" {
			idStr := fmt.Sprintf("#%d", s.ID)
			rawID := fmt.Sprintf("%d", s.ID)
			title := strings.ToLower(s.Title)
			if !strings.Contains(title, q) && !strings.Contains(idStr, q) && !strings.Contains(rawID, q) {
				continue
			}
		}
		items = append(items, pickerItem{session: s})
	}
	return items
}

func (p *sessionPicker) clampCursor(visibleRows int) {
	items := p.filteredItems()
	if len(items) == 0 {
		p.cursor = 0
		p.offset = 0
		return
	}
	if p.cursor < 0 {
		p.cursor = 0
	}
	if p.cursor >= len(items) {
		p.cursor = len(items) - 1
	}
	if visibleRows < 1 {
		visibleRows = 1
	}
	if p.cursor < p.offset {
		p.offset = p.cursor
	}
	if p.cursor >= p.offset+visibleRows {
		p.offset = p.cursor - visibleRows + 1
	}
	maxOff := max(0, len(items)-visibleRows)
	if p.offset > maxOff {
		p.offset = maxOff
	}
	if p.offset < 0 {
		p.offset = 0
	}
}

func (p *sessionPicker) handleKey(msg tea.KeyPressMsg, visibleRows int) (pickerAction, int64) {
	// 1. 删除二次确认模式
	if p.confirmDelID > 0 {
		switch msg.String() {
		case "y", "Y", "enter":
			id := p.confirmDelID
			p.confirmDelID = 0
			return pickerDelete, id
		case "n", "N", "esc":
			p.confirmDelID = 0
			return pickerNone, 0
		}
		return pickerNone, 0
	}

	// 2. 内联重命名模式
	if p.renamingID > 0 {
		switch msg.String() {
		case "esc":
			p.renamingID = 0
			p.renameBuf = ""
			return pickerNone, 0
		case "enter":
			id := p.renamingID
			p.renamingID = 0
			return pickerRename, id
		case "backspace":
			if r := []rune(p.renameBuf); len(r) > 0 {
				p.renameBuf = string(r[:len(r)-1])
			}
			return pickerNone, 0
		default:
			k := msg.Key()
			if k.Text != "" && !k.Mod.Contains(tea.ModCtrl) && !k.Mod.Contains(tea.ModAlt) {
				p.renameBuf += k.Text
			}
			return pickerNone, 0
		}
	}

	switch msg.String() {
	case "esc":
		p.closeModal()
		return pickerClose, 0
	case "ctrl+r":
		p.loading = true
		p.err = ""
		return pickerRefresh, 0
	case "ctrl+x":
		items := p.filteredItems()
		if p.cursor >= 0 && p.cursor < len(items) && !items[p.cursor].isNew {
			p.confirmDelID = items[p.cursor].session.ID
		}
		return pickerNone, 0
	case "ctrl+e":
		items := p.filteredItems()
		if p.cursor >= 0 && p.cursor < len(items) && !items[p.cursor].isNew {
			p.renamingID = items[p.cursor].session.ID
			p.renameBuf = strings.TrimSpace(sanitize(items[p.cursor].session.Title))
		}
		return pickerNone, 0
	case "up", "ctrl+p":
		p.cursor--
		p.clampCursor(visibleRows)
		return pickerNone, 0
	case "down", "ctrl+n":
		p.cursor++
		p.clampCursor(visibleRows)
		return pickerNone, 0
	case "pgup":
		p.cursor -= max(1, visibleRows/2)
		p.clampCursor(visibleRows)
		return pickerNone, 0
	case "pgdown":
		p.cursor += max(1, visibleRows/2)
		p.clampCursor(visibleRows)
		return pickerNone, 0
	case "enter":
		items := p.filteredItems()
		if len(items) == 0 || p.cursor < 0 || p.cursor >= len(items) {
			return pickerNone, 0
		}
		sel := items[p.cursor]
		p.closeModal()
		if sel.isNew {
			return pickerNew, 0
		}
		return pickerResume, sel.session.ID
	case "backspace":
		if r := []rune(p.filter); len(r) > 0 {
			p.filter = string(r[:len(r)-1])
			p.cursor = 0
			p.offset = 0
			p.clampCursor(visibleRows)
		}
		return pickerNone, 0
	default:
		k := msg.Key()
		if k.Text != "" && !k.Mod.Contains(tea.ModCtrl) && !k.Mod.Contains(tea.ModAlt) {
			p.filter += k.Text
			p.cursor = 0
			p.offset = 0
			p.clampCursor(visibleRows)
		}
		return pickerNone, 0
	}
}

func (p *sessionPicker) handleWheel(msg tea.MouseWheelMsg, visibleRows int) {
	switch msg.Button {
	case tea.MouseWheelUp:
		p.cursor--
		p.clampCursor(visibleRows)
	case tea.MouseWheelDown:
		p.cursor++
		p.clampCursor(visibleRows)
	}
}

func (p *sessionPicker) visibleRowsForHeight(areaHeight int) int {
	if areaHeight < 10 {
		return max(1, areaHeight-1)
	}
	return areaHeight - 8
}

func (p *sessionPicker) View(areaWidth, areaHeight int) string {
	compact := areaHeight < 10
	boxW := min(92, areaWidth)
	innerW := boxW
	boxStyle := stylePickerBox
	if compact || areaWidth < 24 {
		boxStyle = lipgloss.NewStyle()
	} else {
		innerW -= 6
	}
	visRows := p.visibleRowsForHeight(areaHeight)
	p.clampCursor(visRows)

	var lines []string
	header := "筛选: " + sanitize(p.filter) + "▏"
	if p.confirmDelID > 0 {
		header = fmt.Sprintf("确认删除会话 #%d？按 y/Enter 确认，Esc 取消", p.confirmDelID)
	} else if p.renamingID > 0 {
		header = fmt.Sprintf("重命名 #%d: %s▏（Enter 保存，Esc 取消）", p.renamingID, sanitize(p.renameBuf))
	} else if p.err != "" {
		header = "加载失败: " + sanitize(p.err)
	} else if p.loading {
		header += " 加载中…"
	}
	if areaHeight > 1 {
		lines = append(lines, stylePickerTitle.Render(ansi.Truncate(header, innerW, "…")))
	}

	items := p.filteredItems()
	end := min(len(items), p.offset+visRows)
	if len(items) == 0 {
		lines = append(lines, styleDim.Render("  (无匹配会话)"))
	} else {
		for idx := p.offset; idx < end; idx++ {
			it := items[idx]
			selected := idx == p.cursor
			var row string
			if it.isNew {
				row = "  + 新建会话"
			} else {
				curMark := " "
				if it.session.ID == p.currentID {
					curMark = "*"
				}
				name := strings.TrimSpace(sanitize(it.session.Title))
				if name == "" {
					name = "（无标题）"
				}
				titleWidth := max(12, innerW-36)
				name = padOrTruncate(name, titleWidth)
				row = fmt.Sprintf("%s #%-4d %s %3d条 %s",
					curMark, it.session.ID, name, it.session.Messages, oneLine(it.session.UpdatedAt, 19))
			}
			row = padOrTruncate(row, innerW)
			if selected {
				runes := []rune(row)
				if len(runes) > 0 {
					runes[0] = '▸'
				}
				lines = append(lines, stylePickerSel.Render(string(runes)))
			} else if !it.isNew && it.session.ID == p.currentID {
				lines = append(lines, stylePickerCur.Render(row))
			} else {
				lines = append(lines, row)
			}
		}
	}

	if !compact {
		lines = append(lines, "", styleDim.Render(ansi.Truncate("↑/↓ 选择 · Enter 确认 · Ctrl+E 重命名 · Ctrl+X 删除 · Ctrl+R 刷新 · Esc 关闭", innerW, "…")))
	}

	box := boxStyle.Width(boxW).Render(strings.Join(lines, "\n"))
	return lipgloss.Place(areaWidth, areaHeight, lipgloss.Center, lipgloss.Center, box)
}

// --- 交互式 Prompt 选择器 ---

type promptOption struct {
	name string
	once bool
}

type promptPicker struct {
	open    bool
	options []promptOption
	cursor  int
	current string
}

func (pp *promptPicker) openModal(current string, opts []promptOption) {
	pp.open = true
	pp.current = current
	pp.options = opts
	pp.cursor = 0
	for i, o := range opts {
		if o.name == current {
			pp.cursor = i
			break
		}
	}
}

func (pp *promptPicker) closeModal() {
	pp.open = false
}

func (pp *promptPicker) handleKey(msg tea.KeyPressMsg) (selected string, closed bool) {
	switch msg.String() {
	case "esc":
		pp.closeModal()
		return "", true
	case "up", "ctrl+p", "k":
		if pp.cursor > 0 {
			pp.cursor--
		}
	case "down", "ctrl+n", "j":
		if pp.cursor < len(pp.options)-1 {
			pp.cursor++
		}
	case "enter":
		if pp.cursor >= 0 && pp.cursor < len(pp.options) {
			name := pp.options[pp.cursor].name
			pp.closeModal()
			return name, true
		}
		pp.closeModal()
		return "", true
	}
	return "", false
}

func (pp *promptPicker) View(areaWidth, areaHeight int) string {
	boxW := min(56, max(24, areaWidth))
	innerW := max(16, boxW-6)
	var lines []string
	lines = append(lines, stylePickerTitle.Render(ansi.Truncate("选择提示词模式 (Prompt)", innerW, "…")), "")
	for i, opt := range pp.options {
		mark := " "
		if opt.name == pp.current {
			mark = "*"
		}
		label := opt.name
		if opt.once {
			label += " (once)"
		}
		row := padOrTruncate(fmt.Sprintf("%s %s", mark, label), innerW)
		if i == pp.cursor {
			runes := []rune(row)
			if len(runes) > 0 {
				runes[0] = '▸'
			}
			lines = append(lines, stylePickerSel.Render(string(runes)))
		} else if opt.name == pp.current {
			lines = append(lines, stylePickerCur.Render(row))
		} else {
			lines = append(lines, row)
		}
	}
	lines = append(lines, "", styleDim.Render(ansi.Truncate("↑/↓ 选择 · Enter 切换 · Esc 取消", innerW, "…")))
	box := stylePickerBox.Width(boxW).Render(strings.Join(lines, "\n"))
	return lipgloss.Place(areaWidth, areaHeight, lipgloss.Center, lipgloss.Center, box)
}

func padOrTruncate(s string, width int) string {
	if width <= 0 {
		return ""
	}
	s = ansi.Truncate(s, width, "…")
	return s + strings.Repeat(" ", max(0, width-lipgloss.Width(s)))
}
