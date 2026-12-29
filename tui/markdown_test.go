package tui

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
)

func TestMarkdownHeadingsQuotesListsAndHR(t *testing.T) {
	src := strings.Join([]string{
		"# 主标题",
		"## 二级标题",
		"---",
		"> 引用内容 with **bold**",
		"- 第一项",
		"  - [x] 已完成任务",
		"  - [ ] 待办任务",
		"1. 有序条目",
	}, "\n")

	out := renderMarkdown(src, 40)
	plain := sanitize(out)
	for _, want := range []string{"主标题", "二级标题", "────────────", "┃ 引用内容 with bold", "• 第一项", "☑ 已完成任务", "☐ 待办任务", "1. 有序条目"} {
		if !strings.Contains(plain, want) {
			t.Errorf("渲染结果缺少 %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "**bold**") {
		t.Errorf("粗体标记未解析:\n%s", plain)
	}
}

func TestMarkdownCodeBlocksClosedAndStreaming(t *testing.T) {
	closed := "前文\n```python\nprint('**not_bold**')\n```\n后文"
	outClosed := sanitize(renderMarkdown(closed, 60))
	if !strings.Contains(outClosed, "┌─ python") ||
		!strings.Contains(outClosed, "│ print('**not_bold**')") ||
		!strings.Contains(outClosed, "└─") {
		t.Fatalf("闭合代码块渲染异常:\n%s", outClosed)
	}

	// 流式尚未闭合的代码块也应安全渲染且不解析内部语法
	streaming := "```bash\nls -la # **raw**"
	outStreaming := sanitize(renderMarkdown(streaming, 60))
	if !strings.Contains(outStreaming, "┌─ bash") || !strings.Contains(outStreaming, "│ ls -la # **raw**") {
		t.Fatalf("流式未闭合代码块渲染异常:\n%s", outStreaming)
	}
	if strings.Contains(outStreaming, "└─") {
		t.Fatalf("未闭合代码块不应提前输出闭合边框:\n%s", outStreaming)
	}
}

func TestMarkdownInlineProtectionAndIdentifiers(t *testing.T) {
	src := "变量 foo_bar_baz 和 `__init__` 算式 2 * 3 * 4 行内代码 `**raw**` 链接 [文档](https://example.com) 删除线 ~~old~~ 斜体 *em* 粗体 **hello world**"
	out := sanitize(renderMarkdown(src, 200))

	for _, keep := range []string{"foo_bar_baz", "__init__", "2 * 3 * 4", "**raw**", "文档 (https://example.com)", "old", "em", "hello world"} {
		if !strings.Contains(out, keep) {
			t.Errorf("行内渲染异常，缺少 %q:\n%s", keep, out)
		}
	}
	if strings.Contains(out, "~~old~~") || strings.Contains(out, "*em*") || strings.Contains(out, "**hello world**") {
		t.Errorf("删除线/斜体/粗体标记未解析:\n%s", out)
	}
}

func TestMarkdownTableAlignmentAndSanitize(t *testing.T) {
	src := strings.Join([]string{
		"| 工具 | 状态 | 说明 |",
		"| :--- | :---: | ---: |",
		"| bash | OK | 100 |",
		"| \x1b[31mpython3\x1b[0m | FAIL | 20 |",
	}, "\n")

	out := renderMarkdown(src, 80)
	if strings.Contains(out, "\x1b[31m") {
		t.Fatalf("不可信 ANSI 序列未被 sanitize 清除:\n%q", out)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 4 {
		t.Fatalf("表格行数 = %d, want 4:\n%s", len(lines), out)
	}
	// 各行显示宽度应完全对齐
	w0 := lipgloss.Width(lines[0])
	for i, line := range lines {
		if w := lipgloss.Width(line); w != w0 {
			t.Errorf("第 %d 行宽度 %d != 表头宽度 %d:\n%s", i, w, w0, out)
		}
	}
	if !strings.Contains(lines[1], "┼") {
		t.Errorf("表格分隔行异常: %q", lines[1])
	}
}
