// markdown — 零依赖终端 Markdown 渲染器（基于 lipgloss/v2）。
// 特性：
//   - 先经 sanitize 剥离不可信 ANSI 序列，再做 Markdown 样式渲染；
//   - 块级逐行状态机：原生兼容流式输出期间未闭合的代码块；
//   - 支持标题、围栏代码块、行内代码、粗体、斜体、删除线、链接、引用块、
//     无序/有序/任务列表、分隔线及中文宽字符对齐的 GFM 表格。
package tui

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

var (
	styleMDH1        = lipgloss.NewStyle().Foreground(lipgloss.Color("220")).Bold(true).Underline(true)
	styleMDH2        = lipgloss.NewStyle().Foreground(lipgloss.Color("81")).Bold(true)
	styleMDH3        = lipgloss.NewStyle().Foreground(lipgloss.Color("117")).Bold(true)
	styleMDH4        = lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Bold(true)
	styleMDBold      = lipgloss.NewStyle().Bold(true)
	styleMDItalic    = lipgloss.NewStyle().Italic(true)
	styleMDStrike    = lipgloss.NewStyle().Foreground(lipgloss.Color("244")).Strikethrough(true)
	styleMDCodeSpan  = lipgloss.NewStyle().Foreground(lipgloss.Color("215")).Background(lipgloss.Color("236"))
	styleMDCodeFence   = lipgloss.NewStyle().Foreground(lipgloss.Color("243"))
	styleMDCodeLang    = lipgloss.NewStyle().Foreground(lipgloss.Color("81")).Bold(true)
	styleMDCodeLine    = lipgloss.NewStyle().Foreground(lipgloss.Color("252"))
	styleMDCodeKeyword = lipgloss.NewStyle().Foreground(lipgloss.Color("141")).Bold(true)
	styleMDCodeString  = lipgloss.NewStyle().Foreground(lipgloss.Color("179"))
	styleMDCodeComment = lipgloss.NewStyle().Foreground(lipgloss.Color("243")).Italic(true)
	styleMDCodeNumber  = lipgloss.NewStyle().Foreground(lipgloss.Color("80"))
	styleMDQuoteBar  = lipgloss.NewStyle().Foreground(lipgloss.Color("62")).Bold(true)
	styleMDQuoteText = lipgloss.NewStyle().Foreground(lipgloss.Color("247"))
	styleMDBullet    = lipgloss.NewStyle().Foreground(lipgloss.Color("81")).Bold(true)
	styleMDTaskDone  = lipgloss.NewStyle().Foreground(lipgloss.Color("71")).Bold(true)
	styleMDTaskTodo  = lipgloss.NewStyle().Foreground(lipgloss.Color("244"))
	styleMDLinkText  = lipgloss.NewStyle().Foreground(lipgloss.Color("75")).Underline(true)
	styleMDLinkURL   = lipgloss.NewStyle().Foreground(lipgloss.Color("243"))
	styleMDHR        = lipgloss.NewStyle().Foreground(lipgloss.Color("239"))
	styleMDTblHead   = lipgloss.NewStyle().Foreground(lipgloss.Color("220")).Bold(true)
	styleMDTblBorder = lipgloss.NewStyle().Foreground(lipgloss.Color("240"))
)

// renderMarkdown 将 Markdown 文本渲染为带终端样式的字符串。
func renderMarkdown(src string, width int) string {
	clean := sanitize(src)
	clean = strings.ReplaceAll(clean, "\r\n", "\n")
	if clean == "" {
		return ""
	}
	if width <= 0 {
		width = 80
	}

	lines := strings.Split(clean, "\n")
	out := make([]string, 0, len(lines))

	inFence := false
	var fenceChar byte
	var fenceLen int
	var fenceLang string

	for i := 0; i < len(lines); i++ {
		line := lines[i]

		if inFence {
			if isClosingFence(line, fenceChar, fenceLen) {
				out = append(out, styleMDCodeFence.Render("└─"))
				inFence = false
				fenceLang = ""
				continue
			}
			out = append(out, styleMDCodeFence.Render("│ ")+highlightCodeLine(line, fenceLang))
			continue
		}

		// 1. 围栏代码块起始
		if fc, fl, lang, ok := parseOpeningFence(line); ok {
			inFence = true
			fenceChar = fc
			fenceLen = fl
			fenceLang = strings.ToLower(strings.TrimSpace(lang))
			header := styleMDCodeFence.Render("┌─")
			if lang != "" {
				header += " " + styleMDCodeLang.Render(lang)
			}
			out = append(out, header)
			continue
		}

		// 2. GFM 表格（当前行为表头，下一行为分隔行）
		if i+1 < len(lines) && isTableRow(line) && isTableSeparator(lines[i+1]) {
			tblLines, nextIdx := renderTable(lines, i, width)
			out = append(out, tblLines...)
			i = nextIdx
			continue
		}

		// 3. 水平分隔线
		if isHorizontalRule(line) {
			hrW := max(12, min(50, width))
			out = append(out, styleMDHR.Render(strings.Repeat("─", hrW)))
			continue
		}

		// 4. 标题
		if level, text, ok := parseHeading(line); ok {
			out = append(out, renderHeading(level, text))
			continue
		}

		// 5. 引用块
		if qText, ok := parseBlockquote(line); ok {
			out = append(out, styleMDQuoteBar.Render("┃ ")+styleMDQuoteText.Render(renderInline(qText)))
			continue
		}

		// 6. 任务列表 / 无序列表 / 有序列表
		if rendered, ok := renderListItem(line); ok {
			out = append(out, rendered)
			continue
		}

		// 7. 普通行
		out = append(out, renderInline(line))
	}

	return strings.Join(out, "\n")
}

// --- 块级解析辅助 ---

func parseOpeningFence(line string) (char byte, length int, lang string, ok bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	rest := strings.TrimSpace(trimmed[n:])
	if ch == '`' && strings.ContainsRune(rest, '`') {
		return 0, 0, "", false
	}
	return ch, n, rest, true
}

func isClosingFence(line string, ch byte, minLen int) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < minLen {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func isHorizontalRule(line string) bool {
	s := strings.ReplaceAll(strings.TrimSpace(line), " ", "")
	if len(s) < 3 {
		return false
	}
	ch := s[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != ch {
			return false
		}
	}
	return true
}

func parseHeading(line string) (level int, text string, ok bool) {
	trimmed := strings.TrimLeft(line, " ")
	if !strings.HasPrefix(trimmed, "#") {
		return 0, "", false
	}
	n := 0
	for n < len(trimmed) && n < 6 && trimmed[n] == '#' {
		n++
	}
	if n == 0 || n >= len(trimmed) || trimmed[n] != ' ' {
		return 0, "", false
	}
	return n, strings.TrimSpace(trimmed[n+1:]), true
}

func renderHeading(level int, text string) string {
	styled := renderInline(text)
	switch level {
	case 1:
		return styleMDH1.Render(styled)
	case 2:
		return styleMDH2.Render(styled)
	case 3:
		return styleMDH3.Render(styled)
	default:
		return styleMDH4.Render(styled)
	}
}

func parseBlockquote(line string) (string, bool) {
	trimmed := strings.TrimLeft(line, " ")
	if trimmed == ">" {
		return "", true
	}
	if strings.HasPrefix(trimmed, "> ") {
		return trimmed[2:], true
	}
	if strings.HasPrefix(trimmed, ">") {
		return trimmed[1:], true
	}
	return "", false
}

func renderListItem(line string) (string, bool) {
	indentLen := len(line) - len(strings.TrimLeft(line, " "))
	indent := line[:indentLen]
	rest := line[indentLen:]

	// 无序列表 / 任务列表：- / * / + 后跟空格
	if len(rest) >= 2 && (rest[0] == '-' || rest[0] == '*' || rest[0] == '+') && rest[1] == ' ' {
		body := rest[2:]
		switch {
		case strings.HasPrefix(body, "[x] "), strings.HasPrefix(body, "[X] "):
			return indent + styleMDTaskDone.Render("☑") + " " + renderInline(body[4:]), true
		case strings.HasPrefix(body, "[ ] "):
			return indent + styleMDTaskTodo.Render("☐") + " " + renderInline(body[4:]), true
		default:
			return indent + styleMDBullet.Render("•") + " " + renderInline(body), true
		}
	}

	// 有序列表：1. / 2.
	dot := strings.IndexByte(rest, '.')
	if dot > 0 && dot <= 4 && dot+1 < len(rest) && rest[dot+1] == ' ' {
		digits := rest[:dot]
		allDigits := true
		for i := 0; i < len(digits); i++ {
			if digits[i] < '0' || digits[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return indent + styleMDBullet.Render(digits+".") + " " + renderInline(rest[dot+2:]), true
		}
	}
	return "", false
}

// --- 表格解析与渲染 ---

type tblAlign int

const (
	alignLeft tblAlign = iota
	alignCenter
	alignRight
)

func isTableRow(line string) bool {
	return strings.Contains(line, "|") && strings.TrimSpace(line) != ""
}

func splitTableCells(line string) []string {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	raw := strings.Split(s, "|")
	cells := make([]string, len(raw))
	for i, c := range raw {
		cells[i] = strings.TrimSpace(c)
	}
	return cells
}

func isTableSeparator(line string) bool {
	if !strings.Contains(line, "|") || !strings.Contains(line, "-") {
		return false
	}
	cells := splitTableCells(line)
	if len(cells) == 0 {
		return false
	}
	for _, c := range cells {
		if c == "" {
			return false
		}
		dashCount := 0
		for i := 0; i < len(c); i++ {
			switch c[i] {
			case '-':
				dashCount++
			case ':':
				if i != 0 && i != len(c)-1 {
					return false
				}
			default:
				return false
			}
		}
		if dashCount == 0 {
			return false
		}
	}
	return true
}

func parseTableAligns(sepCells []string) []tblAlign {
	aligns := make([]tblAlign, len(sepCells))
	for i, c := range sepCells {
		left := strings.HasPrefix(c, ":")
		right := strings.HasSuffix(c, ":")
		switch {
		case left && right:
			aligns[i] = alignCenter
		case right:
			aligns[i] = alignRight
		default:
			aligns[i] = alignLeft
		}
	}
	return aligns
}

func renderTable(lines []string, start, maxWidth int) ([]string, int) {
	headers := splitTableCells(lines[start])
	aligns := parseTableAligns(splitTableCells(lines[start+1]))
	cols := max(len(headers), len(aligns))

	var rows [][]string
	end := start + 1
	for idx := start + 2; idx < len(lines); idx++ {
		if !isTableRow(lines[idx]) {
			break
		}
		cells := splitTableCells(lines[idx])
		if len(cells) > cols {
			cols = len(cells)
		}
		rows = append(rows, cells)
		end = idx
	}

	// 预渲染单元格并计算每列最大显示宽度（兼容中文宽字符）
	widths := make([]int, cols)
	renderedHead := make([]string, cols)
	for c := 0; c < cols; c++ {
		var txt string
		if c < len(headers) {
			txt = renderInline(headers[c])
		}
		renderedHead[c] = txt
		if w := lipgloss.Width(txt); w > widths[c] {
			widths[c] = w
		}
	}
	renderedRows := make([][]string, len(rows))
	for r, row := range rows {
		renderedRows[r] = make([]string, cols)
		for c := 0; c < cols; c++ {
			var txt string
			if c < len(row) {
				txt = renderInline(row[c])
			}
			renderedRows[r][c] = txt
			if w := lipgloss.Width(txt); w > widths[c] {
				widths[c] = w
			}
		}
	}
	for c := range widths {
		if widths[c] < 3 {
			widths[c] = 3
		}
	}
	fitTableWidths(widths, maxWidth)

	formatRow := func(cells []string, isHeader bool) string {
		parts := make([]string, cols)
		for c := 0; c < cols; c++ {
			al := alignLeft
			if c < len(aligns) {
				al = aligns[c]
			}
			padded := padCell(cells[c], widths[c], al)
			if isHeader {
				padded = styleMDTblHead.Render(padded)
			}
			parts[c] = " " + padded + " "
		}
		sep := styleMDTblBorder.Render("│")
		return sep + strings.Join(parts, sep) + sep
	}

	sepParts := make([]string, cols)
	for c, w := range widths {
		sepParts[c] = strings.Repeat("─", w+2)
	}
	midBorder := styleMDTblBorder.Render("├" + strings.Join(sepParts, "┼") + "┤")

	out := make([]string, 0, len(rows)+2)
	out = append(out, formatRow(renderedHead, true))
	out = append(out, midBorder)
	for _, r := range renderedRows {
		out = append(out, formatRow(r, false))
	}
	return out, end
}

func padCell(s string, width int, align tblAlign) string {
	w := lipgloss.Width(s)
	if w > width {
		s = ansi.Truncate(s, width, "…")
		w = lipgloss.Width(s)
	}
	if w >= width {
		return s
	}
	pad := width - w
	switch align {
	case alignRight:
		return strings.Repeat(" ", pad) + s
	case alignCenter:
		l := pad / 2
		r := pad - l
		return strings.Repeat(" ", l) + s + strings.Repeat(" ", r)
	default:
		return s + strings.Repeat(" ", pad)
	}
}

// fitTableWidths 在窄终端下按可用宽度压缩超宽列，避免硬折行破坏表格边框。
func fitTableWidths(widths []int, maxWidth int) {
	if maxWidth <= 0 || len(widths) == 0 {
		return
	}
	overhead := len(widths)*3 + 1
	avail := maxWidth - overhead
	if avail < len(widths)*3 {
		for i := range widths {
			widths[i] = 3
		}
		return
	}
	sum := 0
	for _, w := range widths {
		sum += w
	}
	if sum <= avail {
		return
	}
	// 先按比例缩减，再微调余数确保总和 <= avail
	for sum > avail {
		maxIdx := 0
		for i := 1; i < len(widths); i++ {
			if widths[i] > widths[maxIdx] {
				maxIdx = i
			}
		}
		if widths[maxIdx] <= 3 {
			break
		}
		widths[maxIdx]--
		sum--
	}
}

// --- 轻量级代码块语法高亮与提取 ---

type codeBlock struct {
	lang string
	code string
}

// extractCodeBlocks 提取 Markdown 文本中的全部围栏代码块（供 /code 命令复制）。
func extractCodeBlocks(src string) []codeBlock {
	clean := strings.ReplaceAll(src, "\r\n", "\n")
	lines := strings.Split(clean, "\n")
	var blocks []codeBlock
	inFence := false
	var fenceChar byte
	var fenceLen int
	var curLang string
	var curLines []string

	for _, line := range lines {
		if inFence {
			if isClosingFence(line, fenceChar, fenceLen) {
				blocks = append(blocks, codeBlock{
					lang: curLang,
					code: strings.Join(curLines, "\n"),
				})
				inFence = false
				curLines = nil
				continue
			}
			curLines = append(curLines, line)
			continue
		}
		if fc, fl, lang, ok := parseOpeningFence(line); ok {
			inFence = true
			fenceChar = fc
			fenceLen = fl
			curLang = strings.TrimSpace(lang)
			curLines = nil
		}
	}
	if inFence && len(curLines) > 0 {
		blocks = append(blocks, codeBlock{
			lang: curLang,
			code: strings.Join(curLines, "\n"),
		})
	}
	return blocks
}

var codeKeywords = map[string]bool{
	// Go / C / JS / TS / Java / Rust
	"func": true, "return": true, "if": true, "else": true, "for": true, "range": true,
	"switch": true, "case": true, "default": true, "break": true, "continue": true,
	"type": true, "struct": true, "interface": true, "package": true, "import": true,
	"var": true, "const": true, "let": true, "defer": true, "go": true, "select": true,
	"chan": true, "map": true, "nil": true, "null": true, "true": true, "false": true,
	"function": true, "async": true, "await": true, "export": true, "from": true,
	"class": true, "extends": true, "new": true, "try": true, "catch": true, "finally": true,
	"throw": true, "fn": true, "pub": true, "mut": true, "impl": true, "match": true,
	// Python
	"def": true, "elif": true, "with": true, "as": true, "pass": true, "yield": true,
	"lambda": true, "None": true, "True": true, "False": true, "and": true, "or": true,
	"not": true, "in": true, "is": true, "raise": true, "except": true,
	// Shell / SQL
	"then": true, "fi": true, "do": true, "done": true, "esac": true,
	"SELECT": true, "FROM": true, "WHERE": true, "INSERT": true, "UPDATE": true,
	"DELETE": true, "CREATE": true, "TABLE": true, "JOIN": true, "ORDER": true, "BY": true,
	"where": true, "insert": true, "update": true, "delete": true,
}

func highlightCodeLine(line, lang string) string {
	if line == "" || len(line) > 2000 {
		return styleMDCodeLine.Render(line)
	}
	useHashComment := lang == "py" || lang == "python" || lang == "sh" || lang == "bash" || lang == "zsh" || lang == "yaml" || lang == "yml" || lang == "toml" || lang == ""
	useSlashComment := lang != "py" && lang != "python" && lang != "sh" && lang != "bash" && lang != "yaml" && lang != "yml" && lang != "toml"
	useDashComment := lang == "sql"

	var b strings.Builder
	i := 0
	for i < len(line) {
		ch := line[i]
		// 行注释
		if (useSlashComment && ch == '/' && i+1 < len(line) && line[i+1] == '/') ||
			(useHashComment && ch == '#') ||
			(useDashComment && ch == '-' && i+1 < len(line) && line[i+1] == '-') {
			b.WriteString(styleMDCodeComment.Render(line[i:]))
			break
		}
		// 字符串字面量
		if ch == '"' || ch == '\'' || ch == '`' {
			quote := ch
			j := i + 1
			for j < len(line) {
				if line[j] == '\\' && quote != '`' && j+1 < len(line) {
					j += 2
					continue
				}
				if line[j] == quote {
					j++
					break
				}
				j++
			}
			b.WriteString(styleMDCodeString.Render(line[i:j]))
			i = j
			continue
		}
		// 数字
		if ch >= '0' && ch <= '9' && (i == 0 || !isIdentChar(line[i-1])) {
			j := i + 1
			for j < len(line) && ((line[j] >= '0' && line[j] <= '9') || line[j] == '.' || line[j] == 'x' || line[j] == 'X' || (line[j] >= 'a' && line[j] <= 'f') || (line[j] >= 'A' && line[j] <= 'F') || line[j] == '_') {
				j++
			}
			b.WriteString(styleMDCodeNumber.Render(line[i:j]))
			i = j
			continue
		}
		// 标识符 / 关键字
		if isIdentStart(ch) {
			j := i + 1
			for j < len(line) && isIdentChar(line[j]) {
				j++
			}
			word := line[i:j]
			if codeKeywords[word] {
				b.WriteString(styleMDCodeKeyword.Render(word))
			} else {
				b.WriteString(styleMDCodeLine.Render(word))
			}
			i = j
			continue
		}
		// 其它字符（按 rune 步进，兼容 UTF-8）
		r, size := utf8.DecodeRuneInString(line[i:])
		b.WriteString(styleMDCodeLine.Render(string(r)))
		i += size
	}
	return b.String()
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentChar(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

// --- 行内解析 ---

// renderInline 先切分行内代码（`...` / “...“），避免代码内符号被误解析，
// 再对其余片段解析链接、粗体、删除线与斜体。
func renderInline(s string) string {
	if s == "" || len(s) > 4000 || !strings.ContainsAny(s, "`*_~[") {
		return s
	}
	var b strings.Builder
	i := 0
	for i < len(s) {
		tick := strings.IndexByte(s[i:], '`')
		if tick < 0 {
			b.WriteString(renderInlinePlain(s[i:]))
			break
		}
		if tick > 0 {
			b.WriteString(renderInlinePlain(s[i : i+tick]))
		}
		pos := i + tick
		// 统计连续反引号长度
		ticks := 0
		for pos+ticks < len(s) && s[pos+ticks] == '`' {
			ticks++
		}
		delim := s[pos : pos+ticks]
		closeIdx := strings.Index(s[pos+ticks:], delim)
		if closeIdx < 0 {
			// 未闭合反引号（例如流式输出途中）原样输出
			b.WriteString(s[pos : pos+ticks])
			i = pos + ticks
			continue
		}
		code := s[pos+ticks : pos+ticks+closeIdx]
		if len(code) >= 2 && code[0] == ' ' && code[len(code)-1] == ' ' && strings.TrimSpace(code) != "" {
			code = code[1 : len(code)-1]
		}
		b.WriteString(styleMDCodeSpan.Render(" " + code + " "))
		i = pos + ticks + closeIdx + ticks
	}
	return b.String()
}

func renderInlinePlain(s string) string {
	if s == "" || len(s) > 2000 || !strings.ContainsAny(s, "*_~[") {
		return s
	}
	var b strings.Builder
	i := 0
	for i < len(s) {
		// 1. 链接 [text](url)
		if s[i] == '[' {
			if closeBr := strings.IndexByte(s[i+1:], ']'); closeBr >= 0 {
				brEnd := i + 1 + closeBr
				if brEnd+1 < len(s) && s[brEnd+1] == '(' {
					if closePar := strings.IndexByte(s[brEnd+2:], ')'); closePar > 0 {
						label := s[i+1 : brEnd]
						url := s[brEnd+2 : brEnd+2+closePar]
						b.WriteString(styleMDLinkText.Render(label))
						if url != label {
							b.WriteString(styleMDLinkURL.Render(" (" + url + ")"))
						}
						i = brEnd + 2 + closePar + 1
						continue
					}
				}
			}
		}

		// 2. 粗体 **...**
		if strings.HasPrefix(s[i:], "**") {
			if end := strings.Index(s[i+2:], "**"); end > 0 {
				inner := s[i+2 : i+2+end]
				if !strings.HasPrefix(inner, " ") && !strings.HasSuffix(inner, " ") {
					b.WriteString(styleMDBold.Render(renderInlinePlain(inner)))
					i += 4 + end
					continue
				}
			}
		}

		// 3. 粗体 __...__（保护 __init__ 等单标识符，仅在边界且非纯 ASCII 标识符时生效）
		if strings.HasPrefix(s[i:], "__") && isWordBoundaryBefore(s, i) {
			if end := strings.Index(s[i+2:], "__"); end > 0 && isWordBoundaryAfter(s, i+4+end) {
				inner := s[i+2 : i+2+end]
				if !strings.HasPrefix(inner, " ") && !strings.HasSuffix(inner, " ") && !isASCIIIdent(inner) {
					b.WriteString(styleMDBold.Render(renderInlinePlain(inner)))
					i += 4 + end
					continue
				}
			}
		}

		// 4. 删除线 ~~...~~
		if strings.HasPrefix(s[i:], "~~") {
			if end := strings.Index(s[i+2:], "~~"); end > 0 {
				inner := s[i+2 : i+2+end]
				b.WriteString(styleMDStrike.Render(inner))
				i += 4 + end
				continue
			}
		}

		// 5. 斜体 *...*（首尾不为空格，避免误伤乘法表达式 2 * 3 * 4）
		if s[i] == '*' && i+1 < len(s) && s[i+1] != ' ' && s[i+1] != '*' {
			if end := findClosingSingleStar(s[i+1:]); end > 0 {
				inner := s[i+1 : i+1+end]
				b.WriteString(styleMDItalic.Render(inner))
				i += 2 + end
				continue
			}
		}

		r, size := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(r)
		i += size
	}
	return b.String()
}

func findClosingSingleStar(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == '*' {
			if i > 0 && s[i-1] != ' ' && (i+1 >= len(s) || s[i+1] != '*') {
				return i
			}
		}
	}
	return -1
}

func isWordBoundaryBefore(s string, idx int) bool {
	if idx <= 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(s[:idx])
	return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
}

func isWordBoundaryAfter(s string, idx int) bool {
	if idx >= len(s) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[idx:])
	return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
}

func isASCIIIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}
