// markdown — 基于 glamour/v2 的终端 Markdown 渲染适配层。
// 保留流式未闭合代码块、中文宽字符宽度控制与 /code 代码块提取。
package tui

import (
	"strings"

	"charm.land/glamour/v2"
	glamansi "charm.land/glamour/v2/ansi"
	"charm.land/glamour/v2/styles"
	xansi "github.com/charmbracelet/x/ansi"
)

func mdStr(s string) *string { return &s }
func mdBool(b bool) *bool    { return &b }
func mdUint(u uint) *uint    { return &u }

// markdownStyle 调整 glamour 的默认暗色样式，贴近 TUI 原有外观并避免整行填充。
func markdownStyle() glamansi.StyleConfig {
	st := styles.DarkStyleConfig
	st.Document = glamansi.StyleBlock{
		StylePrimitive: glamansi.StylePrimitive{Color: mdStr("252")},
		Margin:         mdUint(0),
	}
	st.Heading = glamansi.StyleBlock{StylePrimitive: glamansi.StylePrimitive{
		Color: mdStr("39"), Bold: mdBool(true),
	}}
	st.H1 = glamansi.StyleBlock{StylePrimitive: glamansi.StylePrimitive{
		Prefix: "# ", Color: mdStr("220"), Bold: mdBool(true), Underline: mdBool(true),
	}}
	st.H2 = glamansi.StyleBlock{StylePrimitive: glamansi.StylePrimitive{
		Prefix: "## ", Color: mdStr("81"), Bold: mdBool(true),
	}}
	st.H3 = glamansi.StyleBlock{StylePrimitive: glamansi.StylePrimitive{
		Prefix: "### ", Color: mdStr("117"), Bold: mdBool(true),
	}}
	st.H4 = glamansi.StyleBlock{StylePrimitive: glamansi.StylePrimitive{
		Prefix: "#### ", Color: mdStr("252"), Bold: mdBool(true),
	}}
	st.H5 = glamansi.StyleBlock{StylePrimitive: glamansi.StylePrimitive{
		Prefix: "##### ", Color: mdStr("252"), Bold: mdBool(true),
	}}
	st.H6 = glamansi.StyleBlock{StylePrimitive: glamansi.StylePrimitive{
		Prefix: "###### ", Color: mdStr("244"), Bold: mdBool(false),
	}}
	st.HorizontalRule = glamansi.StylePrimitive{Color: mdStr("240"), Format: "\n────────────\n"}
	st.BlockQuote = glamansi.StyleBlock{
		StylePrimitive: glamansi.StylePrimitive{Color: mdStr("247")},
		Indent:         mdUint(1),
		IndentToken:    mdStr("┃ "),
	}
	st.Code = glamansi.StyleBlock{
		StylePrimitive: glamansi.StylePrimitive{
			Prefix: "`", Suffix: "`",
			Color: mdStr("215"), BackgroundColor: mdStr("236"),
		},
	}
	st.CodeBlock = glamansi.StyleCodeBlock{
		StyleBlock: glamansi.StyleBlock{
			StylePrimitive: glamansi.StylePrimitive{
				Color:       mdStr("252"),
				BlockPrefix: "┌─\n",
				BlockSuffix: "└─",
			},
			Indent:      mdUint(1),
			IndentToken: mdStr("│ "),
			Margin:      mdUint(0),
		},
	}
	st.Item = glamansi.StylePrimitive{BlockPrefix: "• ", Color: mdStr("81"), Bold: mdBool(true)}
	st.Enumeration = glamansi.StylePrimitive{BlockPrefix: ". "}
	st.Task = glamansi.StyleTask{Ticked: "☑ ", Unticked: "☐ "}
	st.Link = glamansi.StylePrimitive{Prefix: "(", Suffix: ")", Color: mdStr("243")}
	st.LinkText = glamansi.StylePrimitive{Color: mdStr("75"), Underline: mdBool(true)}
	st.Table = glamansi.StyleTable{
		StyleBlock:      glamansi.StyleBlock{StylePrimitive: glamansi.StylePrimitive{Color: mdStr("252")}},
		CenterSeparator: mdStr("┼"),
		ColumnSeparator: mdStr("│"),
		RowSeparator:    mdStr("─"),
	}
	st.List = glamansi.StyleList{
		StyleBlock:  glamansi.StyleBlock{StylePrimitive: glamansi.StylePrimitive{}},
		LevelIndent: 2,
	}
	return st
}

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
	r, err := glamour.NewTermRenderer(
		glamour.WithStyles(markdownStyle()),
		glamour.WithWordWrap(0),
		glamour.WithPreservedNewLines(),
		glamour.WithTableWrap(true),
		glamour.WithHyperlinkMode(glamansi.HyperlinkModeAuto),
		glamour.WithChromaFormatter("terminal256"),
	)
	if err != nil {
		return strings.Join(fallbackMarkdown(clean, width), "\n")
	}

	lines := strings.Split(clean, "\n")
	out := make([]string, 0, len(lines))
	inFence := false
	var fenceChar byte
	var fenceLen int

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if inFence {
			if isClosingFence(line, fenceChar, fenceLen) {
				out = append(out, "└─")
				inFence = false
				continue
			}
			out = append(out, "│ "+line)
			continue
		}
		if fc, fl, lang, ok := parseOpeningFence(line); ok {
			inFence = true
			fenceChar, fenceLen = fc, fl
			header := "┌─"
			if strings.TrimSpace(lang) != "" {
				header += " " + strings.TrimSpace(lang)
			}
			out = append(out, header)
			continue
		}
		if i+1 < len(lines) && goldmarkTableRow(line) && goldmarkTableSeparator(lines[i+1]) {
			end := i + 2
			for end < len(lines) && goldmarkTableRow(lines[end]) {
				end++
			}
			rendered, err := renderMarkdownTable(strings.Join(lines[i:end], "\n"), width)
			if err != nil {
				out = append(out, fallbackMarkdown(strings.Join(lines[i:end], "\n"), width)...)
			} else {
				out = append(out, rendered...)
			}
			i = end - 1
			continue
		}
		// 将连续普通块合并渲染，避免打散引用/列表的上下文。
		j := i + 1
		for j < len(lines) {
			if _, _, _, ok := parseOpeningFence(lines[j]); ok {
				break
			}
			if isClosingFence(lines[j], '`', 3) {
				break
			}
			if j+1 < len(lines) && goldmarkTableRow(lines[j]) && goldmarkTableSeparator(lines[j+1]) {
				break
			}
			j++
		}
		chunk := strings.Join(lines[i:j], "\n")
		rendered, err := renderMarkdownChunk(r, chunk, width)
		if err != nil {
			out = append(out, fallbackMarkdown(chunk, width)...)
		} else {
			out = append(out, rendered...)
		}
		i = j - 1
	}
	if inFence {
		// 流式未闭合代码块在行尾保持开启，不擅自补闭合边框。
	}
	for len(out) > 0 && out[0] == "" {
		out = out[1:]
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

func renderMarkdownChunk(r *glamour.TermRenderer, chunk string, width int) ([]string, error) {
	text, err := r.Render(chunk)
	if err != nil {
		return nil, err
	}
	text = strings.TrimSuffix(text, "\n")
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		lines = append(lines, trimMarkdownLine(line, width))
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines, nil
}

// fallbackMarkdown 是 glamour 渲染失败时的退路，确保不可信内容仍受 sanitize 保护。
func fallbackMarkdown(src string, width int) []string {
	var out []string
	for _, line := range strings.Split(src, "\n") {
		line = trimMarkdownLine(line, width)
		out = append(out, line)
	}
	return out
}

func goldmarkTableSeparator(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || !strings.ContainsAny(trimmed, "-") {
		return false
	}
	trimmed = strings.TrimPrefix(trimmed, "|")
	trimmed = strings.TrimSuffix(trimmed, "|")
	cells := strings.Split(trimmed, "|")
	if len(cells) == 0 {
		return false
	}
	for _, cell := range cells {
		cell = strings.TrimSpace(cell)
		cell = strings.Trim(cell, ":")
		if cell == "" {
			return false
		}
		for _, r := range cell {
			if r != '-' {
				return false
			}
		}
	}
	return true
}

func goldmarkTableRow(line string) bool {
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|")
}

// renderMarkdownTable 以目标宽度渲染表格，并去掉 glamour 在表格前后添加的空行。
func renderMarkdownTable(chunk string, width int) ([]string, error) {
	tr, err := glamour.NewTermRenderer(
		glamour.WithStyles(markdownStyle()),
		glamour.WithWordWrap(width),
		glamour.WithPreservedNewLines(),
		glamour.WithTableWrap(true),
		glamour.WithHyperlinkMode(glamansi.HyperlinkModeAuto),
	)
	if err != nil {
		return nil, err
	}
	text, err := tr.Render(chunk)
	if err != nil {
		return nil, err
	}
	text = strings.TrimSuffix(text, "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && strings.TrimSpace(xansi.Strip(lines[0])) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(xansi.Strip(lines[len(lines)-1])) == "" {
		lines = lines[:len(lines)-1]
	}
	return lines, nil
}

// trimMarkdownLine 截断超过 width 的可见宽度并去掉行尾空格，保留 ANSI 样式。
func trimMarkdownLine(line string, width int) string {
	trimmed := strings.TrimRight(line, " ")
	if xansi.StringWidth(trimmed) <= width {
		return trimmed
	}
	t := xansi.Truncate(trimmed, width, "")
	return strings.TrimRight(t, " ")
}

// --- 代码块提取（供 /code 命令复制）---

type codeBlock struct {
	lang string
	code string
}

// extractCodeBlocks 提取 Markdown 文本中的全部围栏代码块。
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
				blocks = append(blocks, codeBlock{lang: curLang, code: strings.Join(curLines, "\n")})
				inFence = false
				curLines = nil
				continue
			}
			curLines = append(curLines, line)
			continue
		}
		if fc, fl, lang, ok := parseOpeningFence(line); ok {
			inFence = true
			fenceChar, fenceLen = fc, fl
			curLang = strings.TrimSpace(lang)
			curLines = nil
		}
	}
	if inFence && len(curLines) > 0 {
		blocks = append(blocks, codeBlock{lang: curLang, code: strings.Join(curLines, "\n")})
	}
	return blocks
}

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
	for i := range len(trimmed) {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}
