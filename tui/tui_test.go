// tui 单元测试：纯内存验证交互模型，不依赖外部服务。
package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hadagaga/FinalHalo/internal/llm"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// GetContent 返回未软折行的逻辑渲染全文（与测试断言兼容）。
func (sv scrollView) GetContent() string {
	return strings.Join(sv.rawLines, "\n")
}

func pressKey(code rune, mod ...tea.KeyMod) tea.KeyPressMsg {
	var km tea.KeyMod
	for _, m := range mod {
		km |= m
	}
	return tea.KeyPressMsg(tea.Key{Code: code, Mod: km})
}

func pressRune(r rune, mod ...tea.KeyMod) tea.KeyPressMsg {
	var km tea.KeyMod
	for _, m := range mod {
		km |= m
	}
	var txt string
	if km == 0 {
		txt = string(r)
	}
	return tea.KeyPressMsg(tea.Key{Code: r, Text: txt, Mod: km})
}

func updateModel(m model, msg tea.Msg) (model, tea.Cmd) {
	next, cmd := m.Update(msg)
	return next.(model), cmd
}

func TestTUIStreamingDedupAndClear(t *testing.T) {
	m := newModel(nil, "default", 0)
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m, _ = updateModel(m, SessionMsg{Session: 12})

	m, _ = updateModel(m, DeltaMsg("第一段 "))
	m, _ = updateModel(m, DeltaMsg("第二段"))
	m, _ = updateModel(m, AssistantMsg("第一段 第二段"))
	m, _ = updateModel(m, DoneMsg{})

	var assistantCount int
	for _, e := range m.entries {
		if e.kind == entryAssistant {
			assistantCount++
		}
	}
	if assistantCount != 1 {
		t.Fatalf("流式与定稿应合并为 1 条 assistant，got %d", assistantCount)
	}
	content := sanitize(m.output.GetContent())
	if strings.Count(content, "第一段 第二段") != 1 {
		t.Fatalf("定稿文本不应重复出现: %q", content)
	}

	// /clear 应彻底清空 entries 与 viewport
	m.input.SetValue("/clear")
	m, _ = updateModel(m, pressKey(tea.KeyEnter))
	if len(m.entries) != 0 {
		t.Fatalf("/clear 后 entries 应为空，got %d", len(m.entries))
	}
	m, _ = updateModel(m, DeltaMsg("新消息"))
	if strings.Contains(m.output.GetContent(), "第一段 第二段") {
		t.Fatalf("/clear 后旧消息不应复活")
	}
}

func TestTUIScrollAndAutoFollow(t *testing.T) {
	m := newModel(nil, "default", 0)
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 80, Height: 20})

	for i := 1; i <= 40; i++ {
		m, _ = updateModel(m, AssistantMsg(fmt.Sprintf("第 %02d 行输出内容", i)))
	}
	if !m.autoFollow || !m.output.AtBottom() {
		t.Fatalf("默认应自动跟随在底部")
	}

	// 向上翻页暂停吸底
	m, _ = updateModel(m, pressKey(tea.KeyPgUp))
	if m.autoFollow || m.output.AtBottom() {
		t.Fatalf("PgUp 后应暂停 autoFollow 且离开底部")
	}
	savedOffset := m.output.YOffset()

	// 收到新消息时保持当前位置并标未读
	m, _ = updateModel(m, DeltaMsg("后台新增流式内容"))
	if m.output.YOffset() != savedOffset {
		t.Fatalf("未吸底时收到新消息不应跳转: got %d want %d", m.output.YOffset(), savedOffset)
	}
	if !m.unreadBelow {
		t.Fatalf("应标记 unreadBelow")
	}

	// 滚轮向上同样工作
	m, _ = updateModel(m, tea.MouseWheelMsg(tea.Mouse{Button: tea.MouseWheelUp}))
	if m.autoFollow {
		t.Fatalf("滚轮向上应保持非吸底")
	}

	// 空闲时按 Esc 一键回底
	m, _ = updateModel(m, pressKey(tea.KeyEscape))
	if !m.autoFollow || m.unreadBelow || !m.output.AtBottom() {
		t.Fatalf("Esc 应一键回底并清除 unreadBelow")
	}
}

func TestTUIHistoryRestoreAndSessionSwitch(t *testing.T) {
	m := newModel(nil, "default", 0)
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m, _ = updateModel(m, AssistantMsg("旧会话残留"))

	longOut := strings.Repeat("A", 150)
	m, _ = updateModel(m, HistoryMsg{
		Session: 9,
		Messages: []HistoryMessage{
			{Role: "user", Name: llm.BoundaryName, Content: "[compact-boundary trigger=auto pre_tokens=100 summarized=3]"},
			{Role: "user", Content: "请检查网络配置"},
			{Role: "assistant", Content: "我先查看接口", ToolCalls: []llm.ToolCall{
				{ID: "t1", Type: "function", Function: struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				}{Name: "bash", Arguments: `{"command":"ip a"}`}},
			}},
			{Role: "tool", Name: "bash", Content: longOut},
			{Role: "tool", Name: "bash", Content: "ERROR: permission denied"},
		},
	})

	if m.session != 9 {
		t.Fatalf("session = %d, want 9", m.session)
	}
	if strings.Contains(m.output.GetContent(), "旧会话残留") {
		t.Fatalf("恢复会话应先清屏旧内容")
	}
	if len(m.entries) != 6 {
		t.Fatalf("回放条目数 = %d, want 6", len(m.entries))
	}
	if m.entries[0].kind != entryCompact || m.entries[1].kind != entryUser ||
		m.entries[2].kind != entryAssistant || m.entries[3].kind != entryToolCall ||
		m.entries[4].kind != entryToolResult || !m.entries[4].ok ||
		m.entries[5].kind != entryToolResult || m.entries[5].ok {
		t.Fatalf("回放角色转换有误: %+v", m.entries)
	}
	if !strings.Contains(m.output.GetContent(), longOut) {
		t.Fatalf("历史回放不应截断到 100 字符")
	}

	// 新建会话应切屏清空
	m, _ = updateModel(m, SessionMsg{Session: 15})
	if m.session != 15 || len(m.entries) != 1 || m.entries[0].kind != entrySystem {
		t.Fatalf("新建会话切屏异常: session=%d entries=%+v", m.session, m.entries)
	}
}

func TestTUIToolsExpandToggle(t *testing.T) {
	m := newModel(nil, "default", 0)
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	var lines []string
	for i := 1; i <= 10; i++ {
		lines = append(lines, fmt.Sprintf("line-%02d", i))
	}
	m, _ = updateModel(m, ToolResultMsg{Name: "bash", OK: true, Output: strings.Join(lines, "\n")})
	if strings.Contains(m.output.GetContent(), "line-10") {
		t.Fatalf("默认折叠不应显示第 10 行")
	}
	if !strings.Contains(m.output.GetContent(), "Ctrl+O") {
		t.Fatalf("折叠时应提示按 Ctrl+O 展开")
	}

	m, _ = updateModel(m, pressRune('o', tea.ModCtrl))
	if !m.expandTools || !strings.Contains(m.output.GetContent(), "line-10") {
		t.Fatalf("Ctrl+O 展开后应显示完整输出")
	}
}

func TestTUISessionPicker(t *testing.T) {
	m := newModel(nil, "default", 0)
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m, _ = updateModel(m, SessionMsg{Session: 2})

	m, _ = updateModel(m, pressRune('s', tea.ModCtrl))
	if !m.picker.open {
		t.Fatalf("Ctrl+S 应打开会话选择器")
	}
	m, _ = updateModel(m, SessionsLoadedMsg{
		Sessions: []SessionInfo{
			{ID: 5, Title: "日志排查任务", Messages: 4, UpdatedAt: "2026-12-08 12:00:00"},
			{ID: 2, Title: "日常问答", Messages: 2, UpdatedAt: "2026-12-08 11:00:00"},
		},
	})
	if got := len(m.picker.filteredItems()); got != 3 {
		t.Fatalf("应包含新建项+2个会话，got %d", got)
	}

	// 输入过滤词 "日志"
	for _, r := range "日志" {
		m, _ = updateModel(m, pressRune(r))
	}
	if got := len(m.picker.filteredItems()); got != 2 {
		t.Fatalf("过滤后应剩新建项+1个匹配会话，got %d", got)
	}
	// 视图可正常渲染
	v := m.View()
	if !strings.Contains(v.Content, "日志排查任务") {
		t.Fatalf("选择器视图应包含过滤后的会话")
	}

	// Esc 关闭
	m, _ = updateModel(m, pressKey(tea.KeyEscape))
	if m.picker.open {
		t.Fatalf("Esc 应关闭选择器")
	}
}

func TestTUIMultilineInputHistoryPromptCopyAndQuit(t *testing.T) {
	m := newModel(nil, "default", 0)
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 100, Height: 30})

	// Ctrl+J 换行并动态增高
	m.input.SetValue("line1")
	m, _ = updateModel(m, pressRune('j', tea.ModCtrl))
	m.input.InsertString("line2")
	m, _ = updateModel(m, pressRune('j', tea.ModCtrl))
	if m.inputHeight < 3 {
		t.Fatalf("多行输入应增高输入框，got %d", m.inputHeight)
	}

	// 运行态保护 + Esc 中断
	m.running = true
	m.input.SetValue("新任务")
	m, _ = updateModel(m, pressKey(tea.KeyEnter))
	if !strings.Contains(m.output.GetContent(), "请先按 Esc 中断") {
		t.Fatalf("运行中提交新任务应被拦截提示")
	}
	m, _ = updateModel(m, pressKey(tea.KeyEscape))
	if !strings.Contains(m.output.GetContent(), "已请求中断") {
		t.Fatalf("运行中按 Esc 应发出中断提示")
	}
	m.running = false

	// /prompt 切换
	m.input.SetValue("/prompt audit")
	m, _ = updateModel(m, pressKey(tea.KeyEnter))
	if m.promptName != "audit" {
		t.Fatalf("promptName = %q, want audit", m.promptName)
	}

	// 输入历史 ↑ / ↓
	m.input.SetValue("草稿")
	m, _ = updateModel(m, pressKey(tea.KeyUp))
	if m.input.Value() != "/prompt audit" {
		t.Fatalf("↑ 应取出上一条命令，got %q", m.input.Value())
	}
	m, _ = updateModel(m, pressKey(tea.KeyDown))
	if m.input.Value() != "草稿" {
		t.Fatalf("↓ 应恢复原草稿，got %q", m.input.Value())
	}

	// /copy
	m, _ = updateModel(m, AssistantMsg("最终答案"))
	m.input.SetValue("/copy")
	var cmd tea.Cmd
	m, cmd = updateModel(m, pressKey(tea.KeyEnter))
	if cmd == nil {
		t.Fatalf("/copy 应返回剪贴板 Cmd")
	}

	// Ctrl+C 退出
	_, quitCmd := updateModel(m, pressRune('c', tea.ModCtrl))
	if quitCmd == nil {
		t.Fatalf("Ctrl+C 应返回 Quit Cmd")
	}
	if _, ok := quitCmd().(tea.QuitMsg); !ok {
		t.Fatalf("Ctrl+C 应产生 tea.QuitMsg")
	}
}

func TestTUIAssistantMarkdownRenderAndCopyRaw(t *testing.T) {
	m := newModel(nil, "default", 0)
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 100, Height: 30})

	rawMD := "## 检查结论\n\n- 状态：**正常**\n\n```sh\necho ok\n```"
	m, _ = updateModel(m, AssistantMsg(rawMD))

	rendered := sanitize(m.output.GetContent())
	if !strings.Contains(rendered, "• 状态：正常") ||
		!strings.Contains(rendered, "┌─ sh") ||
		!strings.Contains(rendered, "│ echo ok") ||
		!strings.Contains(rendered, "└─") {
		t.Fatalf("助手回复未按 Markdown 渲染:\n%s", rendered)
	}
	// /copy 必须保留原始 Markdown 文本
	if got := lastAssistantText(m.entries); got != rawMD {
		t.Fatalf("/copy 应拿到原始 Markdown: got %q want %q", got, rawMD)
	}
}

func TestTUILongSingleLineToolResultFoldedAndFast(t *testing.T) {
	m := newModel(nil, "default", 0)
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m.running = true

	// 复现真实事故消息形态（会话 #55 ID=5233）：共 6 行（<= toolPreviewLines），
	// 但其中两行各含 ~15,000 字符转义字面量，总长 > 30KB。
	chunk1 := `recv: b'\r\n` + strings.Repeat(`\x1b[38;2;35;56;57m `, 750)
	chunk2 := strings.Repeat(`\x1b[38;2;12;26;27m `, 750) + `[ TARGET NOT FOUND ]'`
	huge := "\n" + chunk1 + "\n\n... [17925 字符已截断] ...\n\n" + chunk2 + "\n"

	m, _ = updateModel(m, ToolResultMsg{Name: "bash", OK: true, Output: huge})

	// 1. 折叠态必须限制单行长度与总体积，杜绝 3x 矩形空格膨胀
	collapsed := m.output.GetContent()
	if len(collapsed) >= 4096 {
		t.Fatalf("折叠态超长单行未控体积: got %d bytes", len(collapsed))
	}
	if !strings.Contains(collapsed, "Ctrl+O") {
		t.Fatalf("超长单行折叠后应提示 Ctrl+O 展开")
	}

	// 2. 展开态受安全上限保护，且逐行渲染不应把其余短行填充上千空格
	m, _ = updateModel(m, pressRune('o', tea.ModCtrl))
	expanded := m.output.GetContent()
	if len(expanded) > 40000 {
		t.Fatalf("展开态存在异常膨胀: got %d bytes", len(expanded))
	}
	if strings.Contains(expanded, strings.Repeat(" ", 200)) {
		t.Fatalf("逐行渲染不应产生大段尾部空格填充")
	}

	// 3. spinner.TickMsg 期间 View() 直接命中缓存且内容一致
	cachedBefore := m.cachedVPView
	if cachedBefore == "" {
		t.Fatal("cachedVPView 应已初始化")
	}
	m, _ = updateModel(m, spinner.TickMsg{})
	if m.cachedVPView != cachedBefore {
		t.Fatal("spinner.Tick 不应重算历史 viewport 视图")
	}
	if v := m.View(); v.Content == "" {
		t.Fatal("View() 输出不应为空")
	}
}

func TestTUIStrictFrameHeightAndNoWrapOverflow(t *testing.T) {
	for _, dims := range [][2]int{{80, 24}, {90, 24}, {100, 30}, {120, 40}} {
		w, h := dims[0], dims[1]
		m := newModel(nil, "default", 0)
		m, _ = updateModel(m, tea.WindowSizeMsg{Width: w, Height: h})
		m.session = 55
		m.sessionTitle = "超长中文会话标题测试用于验证窄终端下状态栏绝对不能折行溢出"
		m.running = true
		m.activeTool = "very_long_tool_name_for_overflow_check"
		m.unreadBelow = true
		m.expandTools = true

		// 注入中英文混排超长段落以触发宽度折行
		m, _ = updateModel(m, AssistantMsg(strings.Repeat("中英混排WrapTesting测试内容 ", 20)))

		barLines := strings.Count(m.renderStatusBar(), "\n") + 1
		if barLines != 1 {
			t.Fatalf("%dx%d 状态栏折行了: lines=%d", w, h, barLines)
		}
		hintLines := strings.Count(styleDim.Render(m.renderHintLine()), "\n") + 1
		if hintLines != 1 {
			t.Fatalf("%dx%d 底栏提示折行了: lines=%d", w, h, hintLines)
		}
		totalLines := strings.Count(m.View().Content, "\n") + 1
		if totalLines != h {
			t.Fatalf("%dx%d 总视图行数=%d, want 严格等于 %d", w, h, totalLines, h)
		}
	}
}

func TestTUIIncrementalStreamingAndScrollStability(t *testing.T) {
	m := newModel(nil, "default", 0)
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 100, Height: 30})

	// 构造 500 条历史消息
	var hist []HistoryMessage
	for i := 0; i < 250; i++ {
		hist = append(hist,
			HistoryMessage{Role: "user", Content: fmt.Sprintf("第 %d 轮测试输入", i)},
			HistoryMessage{Role: "assistant", Content: fmt.Sprintf("第 %d 轮响应内容：%s", i, strings.Repeat("详细分析正文 ", 8))},
		)
	}
	m, _ = updateModel(m, HistoryMsg{Session: 88, Messages: hist})
	if !m.autoFollow || !m.output.AtBottom() {
		t.Fatal("恢复历史后应在底部且开启 autoFollow")
	}

	// 1. 滚轮向上 5 次：YOffset 必须单调严格递减，且关闭 autoFollow
	prevY := m.output.YOffset()
	for i := 0; i < 5; i++ {
		m, _ = updateModel(m, tea.MouseWheelMsg(tea.Mouse{Button: tea.MouseWheelUp}))
		if m.output.YOffset() >= prevY {
			t.Fatalf("滚轮向上第 %d 次未上移: prev=%d cur=%d", i+1, prevY, m.output.YOffset())
		}
		if m.autoFollow {
			t.Fatalf("滚轮向上后不应保持 autoFollow")
		}
		prevY = m.output.YOffset()
	}

	// 2. 在已上滑查看历史状态下持续注入大量流式 DeltaMsg 与工具事件：YOffset 必须纹丝不动
	lockedY := m.output.YOffset()
	for i := 0; i < 30; i++ {
		m, _ = updateModel(m, DeltaMsg(fmt.Sprintf("增量块-%d：%s\n", i, strings.Repeat("流式内容", 10))))
	}
	m, _ = updateModel(m, ToolCallMsg{Name: "bash", Args: `{"command":"echo test"}`})
	m, _ = updateModel(m, ToolResultMsg{Name: "bash", OK: true, Output: "line1\nline2\nline3"})
	if m.output.YOffset() != lockedY || m.autoFollow || !m.unreadBelow {
		t.Fatalf("翻阅历史期间视口发生跳动: Y %d->%d autoFollow=%v unread=%v", lockedY, m.output.YOffset(), m.autoFollow, m.unreadBelow)
	}

	// 3. Esc 回底后持续接收流式增量，YOffset 单调不降（绝不来回跳动）
	m, _ = updateModel(m, pressKey(tea.KeyEscape))
	if !m.autoFollow || !m.output.AtBottom() {
		t.Fatal("Esc 应恢复吸底")
	}
	yBottom := m.output.YOffset()
	for i := 0; i < 30; i++ {
		m, _ = updateModel(m, DeltaMsg(strings.Repeat("中文宽字符流式输出测试 ", 3)+"\n"))
		if m.output.YOffset() < yBottom || !m.output.AtBottom() {
			t.Fatalf("吸底流式期间 YOffset 回跳: prev=%d cur=%d atBottom=%v", yBottom, m.output.YOffset(), m.output.AtBottom())
		}
		yBottom = m.output.YOffset()
	}
}

func TestTUISubmitFailureKeepsDraft(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*model)
	}{
		{"recovery", func(m *model) { m.recoveryRequired = true }},
		{"busy", func(m *model) { m.running = true }},
		{"write failure", func(m *model) { m.client = &local{}; m.session = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newModel(nil, "default", 0)
			tc.setup(&m)
			m.input.SetValue("草稿")
			next, _ := updateModel(m, pressKey(tea.KeyEnter))
			if next.input.Value() != "草稿" || len(next.inputHistory) != 0 || next.running != m.running {
				t.Fatalf("提交失败改变了草稿、输入历史或运行状态")
			}
			for _, e := range next.entries {
				if e.kind == entryUser {
					t.Fatal("发送失败的草稿不应显示为已发送")
				}
			}
		})
	}
}

func TestTUIRecoveryBlocksMessagesUntilSessionConfirmed(t *testing.T) {
	m := newModel(nil, "default", 0)
	m.session = 7
	m, _ = updateModel(m, SessionErrorMsg{Message: "会话不存在"})
	m.input.SetValue("草稿")
	m, _ = updateModel(m, pressKey(tea.KeyEnter))
	if m.session != 7 || m.running || m.input.Value() != "草稿" {
		t.Fatal("恢复失败后 UI 必须保留草稿并阻止发送")
	}
	m, _ = updateModel(m, HistoryMsg{Session: 9})
	m, _ = updateModel(m, pressKey(tea.KeyEnter))
	if m.session != 9 || !m.running || m.input.Value() != "" {
		t.Fatal("收到会话历史后应允许发送草稿")
	}
}

func TestTUICommandNamesRequireBoundary(t *testing.T) {
	for _, input := range []string{"/promptfoo", "/resume123", "/resume 123x"} {
		m := newModel(nil, "default", 0)
		m.input.SetValue(input)
		m, _ = updateModel(m, pressKey(tea.KeyEnter))
		if m.promptName != "default" || m.running {
			t.Fatalf("%q 不应提交消息或改变会话与提示词", input)
		}
	}
}

func TestTUINarrowFrameKeepsInputAndPickerSelection(t *testing.T) {
	m := newModel(nil, "default", 0)
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 20, Height: 7})
	m.input.SetValue("草稿")
	for _, pickerOpen := range []bool{false, true} {
		if pickerOpen {
			m, _ = updateModel(m, pressRune('s', tea.ModCtrl))
			m, _ = updateModel(m, SessionsLoadedMsg{Sessions: []SessionInfo{{ID: 42, Title: "会话名称"}}})
			m, _ = updateModel(m, pressKey(tea.KeyDown))
		}
		lines := strings.Split(m.View().Content, "\n")
		if len(lines) != 7 {
			t.Fatalf("视图高度 = %d，预期 7", len(lines))
		}
		for _, line := range lines {
			if ansi.StringWidth(line) > 20 {
				t.Fatalf("视图行宽超出窗口: %q", line)
			}
		}
		if !strings.Contains(m.View().Content, "草稿") || (pickerOpen && !strings.Contains(m.View().Content, "#42")) {
			t.Fatal("窄窗应保留输入和当前选中会话")
		}
	}
}
