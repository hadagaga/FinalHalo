// picker — 交互式会话选择器与 Prompt 选择器。
// 列表页、滚动与过滤视图由 bubbles/list 托管；这里仅保留会话直连操作（新建/删除确认/重命名）。
package tui

import (
	"fmt"
	"io"
	"strings"

	"charm.land/bubbles/v2/list"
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
	current bool
	session SessionInfo
}

func (i pickerItem) FilterValue() string {
	if i.isNew {
		return "新建会话"
	}
	return fmt.Sprintf("#%d %s", i.session.ID, i.session.Title)
}

func (i pickerItem) Title() string {
	if i.isNew {
		return "  + 新建会话"
	}
	cur := " "
	if i.current {
		cur = "*"
	}
	return fmt.Sprintf("%s #%-4d %s %3d条 %s", cur, i.session.ID, i.session.Title, i.session.Messages, oneLine(i.session.UpdatedAt, 19))
}

func (i pickerItem) Description() string { return "" }

type sessionDelegate struct{}

func (sessionDelegate) Height() int                         { return 1 }
func (sessionDelegate) Spacing() int                        { return 0 }
func (sessionDelegate) Update(tea.Msg, *list.Model) tea.Cmd { return nil }
func (d sessionDelegate) Render(w io.Writer, m list.Model, index int, item list.Item) {
	it, ok := item.(pickerItem)
	if !ok {
		return
	}
	row := padOrTruncate(sanitize(it.Title()), m.Width())
	if index != m.Index() {
		if it.current && !it.isNew {
			row = stylePickerCur.Render(row)
		}
		fmt.Fprint(w, row)
		return
	}
	runes := []rune(row)
	if len(runes) > 0 {
		runes[0] = '▸'
	}
	fmt.Fprint(w, stylePickerSel.Render(string(runes)))
}

type sessionPicker struct {
	open         bool
	loading      bool
	err          string
	sessions     []SessionInfo
	filter       string
	currentID    int64
	confirmDelID int64
	renamingID   int64
	renameBuf    string
	list         list.Model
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

func newSessionList() list.Model {
	l := list.New(nil, sessionDelegate{}, 40, 10)
	l.SetShowTitle(false)
	l.SetShowStatusBar(false)
	l.SetShowPagination(false)
	l.SetShowHelp(false)
	l.SetShowFilter(false)
	l.DisableQuitKeybindings()
	return l
}

func (p *sessionPicker) ensureList() {
	if p.list.Width() == 0 {
		p.list = newSessionList()
	}
}

func (p *sessionPicker) openModal(currentID int64) {
	p.ensureList()
	p.open = true
	p.loading = true
	p.err = ""
	p.filter = ""
	p.currentID = currentID
	p.confirmDelID = 0
	p.renamingID = 0
	p.renameBuf = ""
	p.syncList(10, 40)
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
	p.syncList(10, 40)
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
		items = append(items, pickerItem{session: s, current: s.ID == p.currentID})
	}
	return items
}

func (p *sessionPicker) syncList(visibleRows, width int) {
	p.ensureList()
	items := p.filteredItems()
	li := make([]list.Item, len(items))
	for i, it := range items {
		li[i] = it
	}
	p.list.SetItems(li)
	if visibleRows < 1 {
		visibleRows = 1
	}
	if width < 1 {
		width = 20
	}
	p.list.SetSize(width, visibleRows)
	if len(items) > 0 {
		p.list.Select(min(max(0, p.list.Index()), len(items)-1))
	}
}

func (p *sessionPicker) selected() (pickerItem, bool) {
	items := p.filteredItems()
	if len(items) == 0 {
		return pickerItem{}, false
	}
	idx := min(max(0, p.list.Index()), len(items)-1)
	return items[idx], true
}

func (p *sessionPicker) handleKey(msg tea.KeyPressMsg, visibleRows int) (pickerAction, int64) {
	p.ensureList()
	if p.confirmDelID > 0 {
		switch msg.String() {
		case "y", "Y", "enter":
			id := p.confirmDelID
			p.confirmDelID = 0
			return pickerDelete, id
		case "n", "N", "esc":
			p.confirmDelID = 0
		}
		return pickerNone, 0
	}
	if p.renamingID > 0 {
		switch msg.String() {
		case "esc":
			p.renamingID, p.renameBuf = 0, ""
		case "enter":
			id := p.renamingID
			p.renamingID = 0
			return pickerRename, id
		case "backspace":
			if r := []rune(p.renameBuf); len(r) > 0 {
				p.renameBuf = string(r[:len(r)-1])
			}
		default:
			k := msg.Key()
			if k.Text != "" && !k.Mod.Contains(tea.ModCtrl) && !k.Mod.Contains(tea.ModAlt) {
				p.renameBuf += k.Text
			}
		}
		return pickerNone, 0
	}

	switch msg.String() {
	case "esc":
		p.closeModal()
		return pickerClose, 0
	case "ctrl+r":
		p.loading, p.err = true, ""
		return pickerRefresh, 0
	case "ctrl+x":
		if it, ok := p.selected(); ok && !it.isNew {
			p.confirmDelID = it.session.ID
		}
		return pickerNone, 0
	case "ctrl+e":
		if it, ok := p.selected(); ok && !it.isNew {
			p.renamingID = it.session.ID
			p.renameBuf = strings.TrimSpace(sanitize(it.session.Title))
		}
		return pickerNone, 0
	case "up", "ctrl+p":
		p.list.CursorUp()
		return pickerNone, 0
	case "down", "ctrl+n":
		p.list.CursorDown()
		return pickerNone, 0
	case "pgup":
		p.list.PrevPage()
		return pickerNone, 0
	case "pgdown":
		p.list.NextPage()
		return pickerNone, 0
	case "enter":
		it, ok := p.selected()
		if !ok {
			return pickerNone, 0
		}
		p.closeModal()
		if it.isNew {
			return pickerNew, 0
		}
		return pickerResume, it.session.ID
	case "backspace":
		if r := []rune(p.filter); len(r) > 0 {
			p.filter = string(r[:len(r)-1])
			p.syncList(visibleRows, p.list.Width())
		}
		return pickerNone, 0
	default:
		k := msg.Key()
		if k.Text != "" && !k.Mod.Contains(tea.ModCtrl) && !k.Mod.Contains(tea.ModAlt) {
			p.filter += k.Text
			p.syncList(visibleRows, p.list.Width())
		}
		return pickerNone, 0
	}
}

func (p *sessionPicker) handleWheel(msg tea.MouseWheelMsg, visibleRows int) {
	switch msg.Button {
	case tea.MouseWheelUp:
		p.list.CursorUp()
	case tea.MouseWheelDown:
		p.list.CursorDown()
	}
	_ = visibleRows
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
	p.syncList(visRows, max(1, innerW))

	header := "筛选: " + sanitize(p.filter) + "▏"
	switch {
	case p.confirmDelID > 0:
		header = fmt.Sprintf("确认删除会话 #%d？按 y/Enter 确认，Esc 取消", p.confirmDelID)
	case p.renamingID > 0:
		header = fmt.Sprintf("重命名 #%d: %s▏（Enter 保存，Esc 取消）", p.renamingID, sanitize(p.renameBuf))
	case p.err != "":
		header = "加载失败: " + sanitize(p.err)
	case p.loading:
		header += " 加载中…"
	}
	lines := []string{}
	if areaHeight > 1 {
		lines = append(lines, stylePickerTitle.Render(ansi.Truncate(header, innerW, "…")))
	}
	listView := strings.TrimRight(p.list.View(), "\n")
	if len(p.filteredItems()) == 0 {
		listView = styleDim.Render("  (无匹配会话)")
	}
	if listView != "" {
		lines = append(lines, strings.Split(listView, "\n")...)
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

func (pp *promptPicker) closeModal() { pp.open = false }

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
