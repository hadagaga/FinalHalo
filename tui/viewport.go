// viewport — 零全量扫描 O(1) 滚动视口，替代 bubbles/v2/viewport 的 SoftWrap 运行期全量测宽。
// 核心思路：仅在条目写入或终端宽度变化时做一次按宽度预折行（ansi.Hardwrap），
// 运行期滚轮/按键滚动、YOffset 查询、AtBottom 判定及 View() 仅做 O(height) 切片拼接。
package tui

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

type textSelection struct {
	active   bool
	dragging bool
	startRow int
	startCol int
	endRow   int
	endCol   int
}

func (s textSelection) normalized() (r1, c1, r2, c2 int) {
	r1, c1, r2, c2 = s.startRow, s.startCol, s.endRow, s.endCol
	if r1 > r2 || (r1 == r2 && c1 > c2) {
		r1, c1, r2, c2 = r2, c2, r1, c1
	}
	return
}

func (s textSelection) isEmpty() bool {
	return !s.active || (s.startRow == s.endRow && s.startCol == s.endCol)
}

type scrollView struct {
	width           int
	height          int
	yOffset         int
	mouseWheelDelta int
	lines           []string // 已按 width 预折行的物理显示行
	rawLines        []string // 未软折行的逻辑行（供 GetContent 保持测试与剪贴兼容）
	sel             textSelection
}

func newScrollView(width, height int) scrollView {
	return scrollView{
		width:           max(1, width),
		height:          max(1, height),
		mouseWheelDelta: 3,
	}
}

func (sv scrollView) Width() int  { return sv.width }
func (sv scrollView) Height() int { return sv.height }

func (sv *scrollView) SetWidth(w int) {
	if w < 1 {
		w = 1
	}
	sv.width = w
}

func (sv *scrollView) SetHeight(h int) {
	if h < 1 {
		h = 1
	}
	sv.height = h
	if maxY := sv.maxYOffset(); sv.yOffset > maxY {
		sv.yOffset = maxY
	}
}

func (sv scrollView) YOffset() int { return sv.yOffset }

func (sv scrollView) maxYOffset() int {
	return max(0, len(sv.lines)-sv.height)
}

func (sv *scrollView) SetYOffset(n int) {
	maxY := sv.maxYOffset()
	if n < 0 {
		n = 0
	} else if n > maxY {
		n = maxY
	}
	sv.yOffset = n
}

func (sv scrollView) AtTop() bool    { return sv.yOffset <= 0 }
func (sv scrollView) AtBottom() bool { return sv.yOffset >= sv.maxYOffset() }

func (sv scrollView) ScrollPercent() float64 {
	maxY := sv.maxYOffset()
	if maxY == 0 {
		return 1.0
	}
	v := float64(sv.yOffset) / float64(maxY)
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func (sv *scrollView) ScrollUp(n int) {
	if n <= 0 || sv.AtTop() {
		return
	}
	sv.SetYOffset(sv.yOffset - n)
}

func (sv *scrollView) ScrollDown(n int) {
	if n <= 0 || sv.AtBottom() {
		return
	}
	sv.SetYOffset(sv.yOffset + n)
}

func (sv *scrollView) PageUp()       { sv.ScrollUp(sv.height) }
func (sv *scrollView) PageDown()     { sv.ScrollDown(sv.height) }
func (sv *scrollView) HalfPageUp()   { sv.ScrollUp(max(1, sv.height/2)) }
func (sv *scrollView) HalfPageDown() { sv.ScrollDown(max(1, sv.height/2)) }
func (sv *scrollView) GotoTop()      { sv.SetYOffset(0) }
func (sv *scrollView) GotoBottom()   { sv.SetYOffset(sv.maxYOffset()) }

func (sv *scrollView) HandleWheel(msg tea.MouseWheelMsg) {
	delta := sv.mouseWheelDelta
	if delta <= 0 {
		delta = 3
	}
	switch msg.Button {
	case tea.MouseWheelUp:
		sv.ScrollUp(delta)
	case tea.MouseWheelDown:
		sv.ScrollDown(delta)
	}
}

// SetContent 替换全量物理行与逻辑行；若当前偏移未超出新上限则保持原位，不主动跳底。
func (sv *scrollView) SetContent(physLines, rawLines []string) {
	sv.lines = slices.Clone(physLines)
	sv.rawLines = slices.Clone(rawLines)
	if maxY := sv.maxYOffset(); sv.yOffset > maxY {
		sv.yOffset = maxY
	}
}

// ReplaceTail 保留前 keepPhys/keepRaw 静态前缀，仅替换增量尾部（流式输出 O(1) 热路径）。
func (sv *scrollView) ReplaceTail(keepPhys, keepRaw int, tailPhys, tailRaw []string) {
	keepPhys = min(max(0, keepPhys), len(sv.lines))
	keepRaw = min(max(0, keepRaw), len(sv.rawLines))

	nextPhys := make([]string, keepPhys+len(tailPhys))
	copy(nextPhys, sv.lines[:keepPhys])
	copy(nextPhys[keepPhys:], tailPhys)
	sv.lines = nextPhys

	nextRaw := make([]string, keepRaw+len(tailRaw))
	copy(nextRaw, sv.rawLines[:keepRaw])
	copy(nextRaw[keepRaw:], tailRaw)
	sv.rawLines = nextRaw

	if maxY := sv.maxYOffset(); sv.yOffset > maxY {
		sv.yOffset = maxY
	}
}

// View O(height) 截取当前可见行，严格返回恰好 height 行（不足补空行），无二次折行开销。
func (sv scrollView) View() string {
	if sv.width <= 0 || sv.height <= 0 {
		return ""
	}
	start := min(max(0, sv.yOffset), sv.maxYOffset())
	end := min(len(sv.lines), start+sv.height)
	visible := sv.lines[start:end]

	var b strings.Builder
	for i := 0; i < sv.height; i++ {
		if i > 0 {
			b.WriteByte('\n')
		}
		if i < len(visible) {
			ln := visible[i]
			if !sv.sel.isEmpty() {
				ln = sv.applySelectionHighlight(start+i, ln)
			}
			b.WriteString(ln)
		}
	}
	return b.String()
}

// StartSelection 在视口相对坐标 (viewRow, viewCol) 处开始鼠标选区。
func (sv *scrollView) StartSelection(viewRow, viewCol int) {
	if len(sv.lines) == 0 {
		return
	}
	row := min(max(0, sv.yOffset+viewRow), len(sv.lines)-1)
	col := max(0, viewCol)
	sv.sel = textSelection{
		active:   true,
		dragging: true,
		startRow: row,
		startCol: col,
		endRow:   row,
		endCol:   col,
	}
}

// UpdateSelection 更新鼠标拖拽终点。
func (sv *scrollView) UpdateSelection(viewRow, viewCol int) {
	if !sv.sel.dragging || len(sv.lines) == 0 {
		return
	}
	sv.sel.endRow = min(max(0, sv.yOffset+viewRow), len(sv.lines)-1)
	sv.sel.endCol = max(0, viewCol)
}

// EndSelection 结束拖拽并返回选中的纯文本（同时清除高亮）。
func (sv *scrollView) EndSelection() string {
	if !sv.sel.dragging {
		return ""
	}
	sv.sel.dragging = false
	txt := sv.SelectedText()
	sv.sel = textSelection{}
	return txt
}

// SelectedText 提取当前选区内的纯文本（去除 ANSI 转义码，按显示列宽精准切片）。
func (sv scrollView) SelectedText() string {
	if sv.sel.isEmpty() || len(sv.lines) == 0 {
		return ""
	}
	r1, c1, r2, c2 := sv.sel.normalized()
	r1 = min(max(0, r1), len(sv.lines)-1)
	r2 = min(max(0, r2), len(sv.lines)-1)

	var parts []string
	for r := r1; r <= r2; r++ {
		plain := ansi.Strip(sv.lines[r])
		switch {
		case r1 == r2:
			parts = append(parts, sliceByDisplayWidth(plain, c1, c2))
		case r == r1:
			parts = append(parts, sliceByDisplayWidth(plain, c1, -1))
		case r == r2:
			parts = append(parts, sliceByDisplayWidth(plain, 0, c2))
		default:
			parts = append(parts, plain)
		}
	}
	return strings.TrimRight(strings.Join(parts, "\n"), " ")
}

func (sv scrollView) applySelectionHighlight(physRow int, styledLine string) string {
	r1, c1, r2, c2 := sv.sel.normalized()
	if physRow < r1 || physRow > r2 {
		return styledLine
	}
	plain := ansi.Strip(styledLine)
	w := ansi.StringWidth(plain)
	from, to := 0, w
	if physRow == r1 {
		from = min(c1, w)
	}
	if physRow == r2 {
		to = min(c2, w)
	}
	if from >= to {
		return styledLine
	}
	pre := sliceByDisplayWidth(plain, 0, from)
	mid := sliceByDisplayWidth(plain, from, to)
	suf := sliceByDisplayWidth(plain, to, -1)
	return pre + "\x1b[7m" + mid + "\x1b[27m" + suf
}

func sliceByDisplayWidth(s string, startCol, endCol int) string {
	if startCol < 0 {
		startCol = 0
	}
	var b strings.Builder
	col := 0
	for _, r := range s {
		rw := ansi.StringWidth(string(r))
		if endCol >= 0 && col >= endCol {
			break
		}
		if col+rw > startCol {
			b.WriteRune(r)
		}
		col += rw
	}
	return b.String()
}

// SearchLines 在物理行中不区分大小写搜索 query，返回所有匹配行号（0-based）。
func (sv scrollView) SearchLines(query string) []int {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}
	var hits []int
	for i, ln := range sv.lines {
		plain := strings.ToLower(ansi.Strip(ln))
		if strings.Contains(plain, q) {
			hits = append(hits, i)
		}
	}
	return hits
}

// wrapToWidth 将渲染文本规范化并按 width 预折行，返回（物理行，逻辑行）。
// 每条物理行保证显示宽度严格 <= width 且不含 \r/\n/\t。
func wrapToWidth(rendered string, width int) (physLines, rawLines []string) {
	clean := strings.ReplaceAll(rendered, "\r\n", "\n")
	clean = strings.ReplaceAll(clean, "\r", "")
	clean = strings.ReplaceAll(clean, "\t", "    ")
	rawLines = strings.Split(clean, "\n")
	if width <= 0 {
		return slices.Clone(rawLines), rawLines
	}
	physLines = make([]string, 0, len(rawLines))
	for _, ln := range rawLines {
		if ansi.StringWidth(ln) <= width {
			physLines = append(physLines, ln)
			continue
		}
		wrapped := ansi.Hardwrap(ln, width, false)
		physLines = append(physLines, strings.Split(wrapped, "\n")...)
	}
	return physLines, rawLines
}
