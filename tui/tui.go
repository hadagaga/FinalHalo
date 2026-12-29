// tui — Bubble Tea v2 界面：对话区（viewport）+ 输入区（textarea）+ 会话选择器 + 状态栏。
// 职责严格限制为展示与交互：提交输入、渲染流式输出、上下滚动、工具展开/折叠、
// 会话切换、Prompt 切换、发送中断。所有业务状态以后端为唯一权威。
package tui

import (
	"fmt"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/hadagaga/FinalHalo/internal/prompt"
	"github.com/hadagaga/FinalHalo/internal/tools"
)

// --- 顶部栏 / 底栏样式 ---

var (
	styleBar     = lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Background(lipgloss.Color("62")).Padding(0, 1)
	styleBarWarn = lipgloss.NewStyle().Foreground(lipgloss.Color("232")).Background(lipgloss.Color("214")).Padding(0, 1)
)

const (
	minInputHeight = 2
	maxInputHeight = 6
)

type slashCmd struct {
	name string
	desc string
}

var slashCommands = []slashCmd{
	{name: "/new", desc: "新建会话"},
	{name: "/sessions", desc: "打开会话选择器"},
	{name: "/resume", desc: "<id> 恢复指定会话"},
	{name: "/prompt", desc: "[name] 打开选择器或切换提示词"},
	{name: "/context", desc: "打开当前完整上下文审计视图 (Ctrl+K)"},
	{name: "/thinking", desc: "选择模型思考强度档位 (Ctrl+T)"},
	{name: "/tools", desc: "[id] 展开/折叠全部或指定工具 (Ctrl+O)"},
	{name: "/sidebar", desc: "展开/收起子 Agent 侧边栏 (Ctrl+B)"},
	{name: "/mouse", desc: "切换鼠标捕获（默认开启滚轮+左键拖拽自动复制）"},
	{name: "/copy", desc: "复制最后一条回复到剪贴板"},
	{name: "/code", desc: "[n|list] 复制指定编号代码块（默认最后一个）"},
	{name: "/clear", desc: "清空当前屏幕（不删除会话）"},
	{name: "/help", desc: "显示快捷键与命令帮助"},
	{name: "/exit", desc: "退出 TUI"},
}

// --- Model ---

type model struct {
	client       *local
	input        textarea.Model
	output       scrollView
	spinner      spinner.Model
	picker       sessionPicker
	promptPicker promptPicker
	auditModal   contextAuditModal
	thinkModal   thinkingModal

	entries            []entry
	renderedWidth      int
	renderedExpand     bool
	staticEntriesCount int
	staticPhysLen      int
	staticRawLen       int

	recoveryRequired bool

	running            bool
	runStarted         time.Time
	activeTool         string
	toolResultObserved bool
	toolSeq            int
	toolStartAt        map[string]time.Time
	metrics            MetricsMsg

	session       int64
	sessionTitle  string
	historyBefore int64

	promptName string

	autoFollow   bool
	unreadBelow  bool
	expandTools  bool
	mouseEnabled bool
	sidebarOpen  bool
	subagents    []tools.SubagentSnapshot
	copyNotice   string

	cmdCursor   int
	searchOpen  bool
	searchQuery string
	searchHits  []int
	searchIdx   int

	inputHistory []string
	historyIdx   int
	inputDraft   string

	width, height int
	inputHeight   int
	cachedVPView  string
}

func newModel(c *local, promptName string, initSession int64) model {
	if strings.TrimSpace(promptName) == "" {
		promptName = "default"
	}
	ta := textarea.New()
	textStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("255")).Background(lipgloss.Color("234"))
	mutedStyle := textStyle.Foreground(lipgloss.Color("250"))
	styles := ta.Styles()
	for _, state := range []*textarea.StyleState{&styles.Focused, &styles.Blurred} {
		state.Base = textStyle
		state.Text = textStyle
		state.CursorLine = textStyle
		state.Placeholder = mutedStyle
		state.LineNumber = mutedStyle
		state.CursorLineNumber = mutedStyle
		state.Prompt = mutedStyle
		state.EndOfBuffer = mutedStyle
		state.Selection = textStyle.Background(lipgloss.Color("24"))
	}
	styles.Cursor.Color = lipgloss.Color("255")
	ta.SetStyles(styles)
	ta.Placeholder = "输入任务…（Enter 发送，Ctrl+J/Alt+Enter 换行，/help 帮助）"
	ta.ShowLineNumbers = false
	ta.SetVirtualCursor(false)
	ta.SetHeight(minInputHeight)
	ta.SetWidth(79)
	ta.Focus()

	vp := newScrollView(80, 20)

	sp := spinner.New(spinner.WithSpinner(spinner.Dot))

	m := model{
		client:       c,
		input:        ta,
		output:       vp,
		spinner:      sp,
		promptName:   promptName,
		autoFollow:   true,
		mouseEnabled: true,
		historyIdx:   -1,
		width:        80,
		height:       28,
		inputHeight:  minInputHeight,
	}
	m.syncViewport(true)
	if c != nil {
		initial, _ := m.Update(c.switchSession(initSession))
		m = initial.(model)
	}
	return m
}

func (m model) Init() tea.Cmd { return m.spinner.Tick }

// --- 更新 ---

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.adjustLayout()
		m.auditModal.setSize(m.width, m.height)
		m.syncViewport(m.autoFollow)

	case spinner.TickMsg:
		if m.running {
			sp, cmd := m.spinner.Update(msg)
			m.spinner = sp
			m.refreshSubagents()
			cmds = append(cmds, cmd)
		}

	// --- 鼠标滚轮与左键拖拽自动复制 ---

	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft && !m.picker.open && !m.promptPicker.open {
			if msg.Y >= 1 && msg.Y < 1+m.output.Height() && msg.X >= 0 && msg.X < m.output.Width() {
				m.copyNotice = ""
				m.output.StartSelection(msg.Y-1, msg.X)
				m.refreshViewportView()
			}
		}
		return m, nil

	case tea.MouseMotionMsg:
		if m.output.sel.dragging {
			m.output.UpdateSelection(msg.Y-1, msg.X)
			m.refreshViewportView()
		}
		return m, nil

	case tea.MouseReleaseMsg:
		if m.output.sel.dragging {
			txt := m.output.EndSelection()
			m.refreshViewportView()
			if strings.TrimSpace(txt) != "" {
				m.copyNotice = fmt.Sprintf("已复制 %d 字符", len([]rune(txt)))
				return m, copyToClipboardCmd(txt)
			}
		}
		return m, nil

	case tea.MouseWheelMsg:
		if m.picker.open {
			vis := m.picker.visibleRowsForHeight(m.output.Height())
			m.picker.handleWheel(msg, vis)
			return m, nil
		}
		m.output.HandleWheel(msg)
		if msg.Button == tea.MouseWheelUp {
			m.autoFollow = false
		} else {
			m.autoFollow = m.output.AtBottom()
			if m.autoFollow {
				m.unreadBelow = false
			}
		}
		m.refreshViewportView()
		return m, nil

	// --- 本地会话事件 ---

	case SessionMsg:
		m.historyBefore = 0
		m.subagents = nil
		m.toolSeq = 0
		reset := m.session != 0 || m.recoveryRequired
		m.session = msg.Session
		m.recoveryRequired = false
		if reset {
			m.running = false
			m.activeTool = ""
			m.entries = nil
			m.resetRenderCursor()
			m.sessionTitle = ""
			m.autoFollow = true
			m.unreadBelow = false
			m.appendEntry(entry{kind: entrySystem, text: fmt.Sprintf("已创建并切换到新会话 #%d", msg.Session)}, true)
		}

	case DeltaMsg:
		if n := len(m.entries); n > 0 && m.entries[n-1].kind == entryAssistant && m.entries[n-1].streaming {
			m.entries[n-1].text += string(msg)
		} else {
			m.entries = append(m.entries, entry{
				kind:      entryAssistant,
				text:      string(msg),
				streaming: true,
			})
		}
		m.syncViewport(false)
		if !m.autoFollow {
			m.unreadBelow = true
		}

	case AssistantMsg:
		if n := len(m.entries); n > 0 && m.entries[n-1].kind == entryAssistant && m.entries[n-1].streaming {
			m.entries[n-1].text = string(msg)
			m.entries[n-1].streaming = false
			m.syncViewport(false)
			if !m.autoFollow {
				m.unreadBelow = true
			}
		} else {
			m.appendEntry(entry{kind: entryAssistant, text: string(msg)}, false)
		}

	case ToolCallMsg:
		m.endStreaming()
		m.activeTool = msg.Name
		m.toolResultObserved = false
		m.toolSeq++
		if m.toolStartAt == nil {
			m.toolStartAt = make(map[string]time.Time)
		}
		m.toolStartAt[msg.Name] = time.Now()
		m.appendEntry(entry{
			kind:       entryToolCall,
			name:       msg.Name,
			args:       msg.Args,
			toolID:     m.toolSeq,
			isSubagent: isSubagentTool(msg.Name),
		}, false)
		m.refreshSubagents()

	case ToolResultMsg:
		m.endStreaming()
		m.activeTool = msg.Name
		m.toolResultObserved = true
		var dur time.Duration
		if m.toolStartAt != nil {
			if t0, ok := m.toolStartAt[msg.Name]; ok {
				dur = time.Since(t0)
				delete(m.toolStartAt, msg.Name)
			}
		}
		m.appendEntry(entry{
			kind:       entryToolResult,
			name:       msg.Name,
			ok:         msg.OK,
			text:       msg.Output,
			toolID:     m.toolSeq,
			duration:   dur,
			isSubagent: isSubagentTool(msg.Name),
		}, false)
		m.refreshSubagents()

	case MetricsMsg:
		m.metrics = msg

	case ContextAuditMsg:
		m.auditModal.request = msg.Request
		m.auditModal.show(msg.Session, msg.Messages, msg.Err, m.width, m.height)

	case SessionDeletedMsg:
		if msg.Err != nil {
			m.picker.err = "删除失败: " + msg.Err.Error()
		} else {
			if msg.Session == m.session {
				m.session = 0
				m.sessionTitle = ""
				m.recoveryRequired = true
			}
			m.appendEntry(entry{kind: entrySystem, text: fmt.Sprintf("已删除会话 #%d", msg.Session)}, false)
			if m.client != nil {
				cmds = append(cmds, m.client.list())
			}
		}

	case SessionRenamedMsg:
		if msg.Err != nil {
			m.picker.err = "重命名失败: " + msg.Err.Error()
		} else {
			if msg.Session == m.session {
				m.sessionTitle = msg.Title
			}
			m.appendEntry(entry{kind: entrySystem, text: fmt.Sprintf("已将会话 #%d 重命名为: %s", msg.Session, msg.Title)}, false)
			if m.client != nil {
				cmds = append(cmds, m.client.list())
			}
		}

	case CompactMsg:
		m.endStreaming()
		m.appendEntry(entry{
			kind: entryCompact,
			text: fmt.Sprintf("上下文压缩（%s，已摘要 %d 条消息）", msg.Trigger, msg.Summarized),
		}, false)

	case SessionErrorMsg:
		m.recoveryRequired = true
		m.endStreaming()
		m.appendEntry(entry{kind: entryError, text: msg.Message}, false)

	case DoneMsg:
		m.refreshSubagents()
		ended := m.endStreaming()
		m.noteUnknownToolResult()
		m.running = false
		m.activeTool = ""
		if msg.Error != "" {
			m.appendEntry(entry{kind: entryError, text: "本轮失败: " + msg.Error}, false)
		} else if ended {
			m.syncViewport(false)
		}
		if m.client != nil {
			cmds = append(cmds, m.client.list())
		}

	case HistoryMsg:
		m.historyBefore = msg.Before
		m.subagents = nil
		m.recoveryRequired = false
		m.running = false
		m.activeTool = ""
		m.session = msg.Session
		m.sessionTitle = m.lookupTitle(msg.Session)
		m.entries = entriesFromHistory(msg.Messages)
		m.numberTools()
		m.resetRenderCursor()
		if len(m.entries) == 0 {
			m.entries = append(m.entries, entry{
				kind: entrySystem,
				text: fmt.Sprintf("已恢复会话 #%d（暂无历史消息）", msg.Session),
			})
		}
		m.autoFollow = true
		m.unreadBelow = false
		m.syncViewport(true)

	case SessionsLoadedMsg:
		m.picker.setSessions(msg.Sessions, msg.Err)
		if msg.Err == nil && m.session > 0 {
			if t := m.lookupTitleFromList(msg.Sessions, m.session); t != "" {
				m.sessionTitle = t
			}
		}

	// --- 粘贴（Bracketed Paste，如 Cmd+V）---

	case tea.PasteMsg:
		content := strings.ReplaceAll(msg.Content, "\r\n", "\n")
		content = strings.ReplaceAll(content, "\r", "\n")
		switch {
		case m.picker.open:
			clean := oneLine(sanitize(content), 200)
			if m.picker.renamingID > 0 {
				m.picker.renameBuf += clean
			} else if m.picker.confirmDelID == 0 {
				m.picker.filter += clean
				m.picker.syncList(m.picker.visibleRowsForHeight(m.output.Height()), max(1, min(86, m.width)))
			}
			return m, nil
		case m.searchOpen:
			m.searchQuery += oneLine(sanitize(content), 200)
			m.runSearch()
			return m, nil
		case !m.promptPicker.open:
			m.input.InsertString(content)
			m.adjustLayout()
			return m, nil
		}

	// --- 按键 ---

	case tea.KeyPressMsg:
		if cmd := m.handleGlobalKey(msg); cmd != nil {
			return m, cmd
		}
		if m.auditModal.open {
			_, refresh := m.auditModal.handleKey(msg)
			if refresh && m.client != nil && m.session > 0 {
				return m, m.client.loadContextAudit(m.session)
			}
			return m, nil
		}
		if m.thinkModal.open {
			if sel, done := m.thinkModal.handleKey(msg); done && sel != "" && m.client != nil {
				m.client.setThinking(sel)
				m.appendEntry(entry{kind: entrySystem, text: fmt.Sprintf("已切换思考强度为: %s", sel)}, false)
			}
			return m, nil
		}
		if m.promptPicker.open {
			if sel, closed := m.promptPicker.handleKey(msg); closed && sel != "" {
				m.promptName = sel
				m.appendEntry(entry{kind: entrySystem, text: fmt.Sprintf("已切换提示词模式为: %s", m.promptName)}, false)
			}
			return m, nil
		}
		if m.picker.open {
			vis := m.picker.visibleRowsForHeight(m.output.Height())
			act, sid := m.picker.handleKey(msg, vis)
			return m.applyPickerAction(act, sid)
		}
		if m.searchOpen {
			return m.handleSearchKey(msg)
		}
		return m.handleChatKey(msg)
	}

	return m, tea.Batch(cmds...)
}

func (m *model) handleGlobalKey(msg tea.KeyPressMsg) tea.Cmd {
	if msg.String() == "ctrl+c" {
		return tea.Quit
	}
	return nil
}

func (m model) applyPickerAction(act pickerAction, sid int64) (tea.Model, tea.Cmd) {
	switch act {
	case pickerRefresh:
		if m.client != nil {
			return m, m.client.list()
		}
	case pickerNew:
		return m.changeSession(0)
	case pickerResume:
		return m.changeSession(sid)
	case pickerDelete:
		if m.running && sid == m.session {
			m.picker.err = "当前任务运行中，无法删除会话"
			return m, nil
		}
		if m.client != nil && sid > 0 {
			return m, m.client.deleteSession(sid)
		}
	case pickerRename:
		if m.client != nil && sid > 0 {
			title := strings.TrimSpace(m.picker.renameBuf)
			m.picker.renameBuf = ""
			if title != "" {
				return m, m.client.renameSession(sid, title)
			}
		}
	}
	return m, nil
}

func (m model) handleChatKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		if m.running {
			if m.client != nil {
				m.client.abort()
			}
			m.appendEntry(entry{kind: entrySystem, text: "已请求中断当前任务"}, false)
			return m, nil
		}
		if !m.autoFollow {
			m.autoFollow = true
			m.unreadBelow = false
			m.output.GotoBottom()
			m.refreshViewportView()
		}
		return m, nil

	case "ctrl+s":
		m.picker.openModal(m.session)
		if m.client != nil {
			return m, m.client.list()
		}
		return m, nil

	case "ctrl+o":
		m.expandTools = !m.expandTools
		for i := range m.entries {
			m.entries[i].expanded = nil
		}
		m.resetRenderCursor()
		m.syncViewport(false)
		return m, nil

	case "ctrl+b":
		m.sidebarOpen = !m.sidebarOpen
		m.adjustLayout()
		m.syncViewport(m.autoFollow)
		return m, nil

	case "ctrl+k":
		if m.client != nil && m.session > 0 {
			return m, m.client.loadContextAudit(m.session)
		}
		m.appendEntry(entry{kind: entrySystem, text: "当前无活跃会话可审计"}, false)
		return m, nil

	case "ctrl+t":
		if m.client != nil {
			m.thinkModal.show(m.client.thinkingOptions(), m.client.thinking())
		}
		return m, nil

	case "ctrl+f":
		m.searchOpen = true
		m.searchQuery = ""
		m.searchHits = nil
		m.searchIdx = 0
		return m, nil

	case "tab":
		if matches := m.matchedSlashCommands(); len(matches) > 0 {
			idx := min(max(0, m.cmdCursor), len(matches)-1)
			chosen := matches[idx].name
			if chosen == "/resume" || chosen == "/prompt" || chosen == "/code" {
				chosen += " "
			}
			m.input.SetValue(chosen)
			m.input.MoveToEnd()
			m.cmdCursor = 0
			m.adjustLayout()
			return m, nil
		}

	// 滚动快捷键（无需失焦输入框即可直接滚动历史）
	case "pgup":
		if m.output.YOffset() == 0 && m.historyBefore > 0 && m.client != nil && m.session > 0 {
			rows, next, err := m.client.displayPageBefore(m.session, m.historyBefore)
			if err != nil {
				m.appendEntry(entry{kind: entryError, text: err.Error()}, false)
				return m, nil
			}
			m.historyBefore = next
			oldHeight := m.output.maxYOffset()
			m.entries = append(entriesFromHistory(rows), m.entries...)
			m.numberTools()
			m.resetRenderCursor()
			m.autoFollow = false
			m.syncViewport(false)
			m.output.SetYOffset(m.output.maxYOffset() - oldHeight)
		}
		m.output.PageUp()
		m.syncScrollState()
		return m, nil
	case "pgdown":
		m.output.PageDown()
		m.syncScrollState()
		return m, nil
	case "ctrl+u":
		m.output.HalfPageUp()
		m.syncScrollState()
		return m, nil
	case "ctrl+d":
		m.output.HalfPageDown()
		m.syncScrollState()
		return m, nil
	case "alt+up":
		m.output.ScrollUp(3)
		m.syncScrollState()
		return m, nil
	case "alt+down":
		m.output.ScrollDown(3)
		m.syncScrollState()
		return m, nil
	case "ctrl+home":
		m.output.GotoTop()
		m.syncScrollState()
		return m, nil
	case "ctrl+end":
		m.output.GotoBottom()
		m.syncScrollState()
		return m, nil
	case "home":
		if m.input.Value() == "" {
			m.output.GotoTop()
			m.syncScrollState()
			return m, nil
		}
	case "end":
		if m.input.Value() == "" {
			m.output.GotoBottom()
			m.syncScrollState()
			return m, nil
		}

	// 多行换行
	case "shift+enter", "alt+enter", "ctrl+j":
		m.input.InsertString("\n")
		m.adjustLayout()
		return m, nil

	// 输入历史上下翻找（若斜杠命令弹窗打开则切换候选）
	case "up":
		if matches := m.matchedSlashCommands(); len(matches) > 0 {
			if m.cmdCursor > 0 {
				m.cmdCursor--
			} else {
				m.cmdCursor = len(matches) - 1
			}
			return m, nil
		}
		if m.input.Line() == 0 && len(m.inputHistory) > 0 {
			m.historyPrev()
			return m, nil
		}
	case "down":
		if matches := m.matchedSlashCommands(); len(matches) > 0 {
			m.cmdCursor = (m.cmdCursor + 1) % len(matches)
			return m, nil
		}
		if m.input.Line() >= m.input.LineCount()-1 && m.historyIdx >= 0 {
			m.historyNext()
			return m, nil
		}

	// 提交发送
	case "enter":
		text := strings.TrimSpace(m.input.Value())
		if text == "" {
			return m, nil
		}
		if matches := m.matchedSlashCommands(); len(matches) > 0 && !strings.Contains(text, " ") {
			idx := min(max(0, m.cmdCursor), len(matches)-1)
			if matches[idx].name != text {
				chosen := matches[idx].name
				m.cmdCursor = 0
				if chosen == "/resume" {
					m.input.SetValue(chosen + " ")
					m.input.MoveToEnd()
					m.adjustLayout()
					return m, nil
				}
				return m.handleCommand(chosen)
			}
		}
		m.cmdCursor = 0
		return m.handleCommand(text)
	}

	ta, cmd := m.input.Update(msg)
	m.input = ta
	m.adjustLayout()
	return m, cmd
}

func (m *model) syncScrollState() {
	m.autoFollow = m.output.AtBottom()
	if m.autoFollow {
		m.unreadBelow = false
	}
	m.refreshViewportView()
}

// handleCommand 斜杠命令在 TUI 本地解析，不发送给 LLM；其余发送 user。
func (m model) handleCommand(text string) (tea.Model, tea.Cmd) {
	name, arg := text, ""
	if i := strings.IndexFunc(text, unicode.IsSpace); i >= 0 {
		name, arg = text[:i], strings.TrimSpace(text[i:])
	}
	for _, command := range slashCommands {
		if text == command.name || ((name == "/resume" || name == "/prompt" || name == "/tools" || name == "/code") && name == command.name) {
			m.acceptInput(text)
			break
		}
	}
	if text == "/quit" {
		m.acceptInput(text)
	}
	switch {
	case text == "/exit" || text == "/quit":
		return m, tea.Quit

	case text == "/new":
		return m.changeSession(0)

	case text == "/sessions":
		m.picker.openModal(m.session)
		if m.client != nil {
			return m, m.client.list()
		}
		return m, nil

	case name == "/resume":
		id, err := strconv.ParseInt(arg, 10, 64)
		if err != nil || id <= 0 {
			m.appendEntry(entry{kind: entrySystem, text: "用法: /resume <会话ID>（或按 Ctrl+S 交互选择）"}, false)
			return m, nil
		}
		return m.changeSession(id)

	case name == "/prompt":
		all := prompt.All()
		if arg == "" {
			var opts []promptOption
			for tag, p := range all {
				opts = append(opts, promptOption{name: tag, once: p.Once})
			}
			sort.Slice(opts, func(i, j int) bool { return opts[i].name < opts[j].name })
			m.promptPicker.openModal(m.promptName, opts)
			return m, nil
		}
		if _, ok := all[arg]; !ok {
			var names []string
			for tag := range all {
				names = append(names, tag)
			}
			sort.Strings(names)
			m.appendEntry(entry{
				kind: entryError,
				text: fmt.Sprintf("未知提示词 %q（可用: %s）", arg, strings.Join(names, ", ")),
			}, false)
			return m, nil
		}
		m.promptName = arg
		m.appendEntry(entry{kind: entrySystem, text: fmt.Sprintf("已切换提示词模式为: %s", m.promptName)}, false)
		return m, nil

	case name == "/tools":
		if arg != "" {
			argClean := strings.TrimPrefix(arg, "#")
			id, err := strconv.Atoi(argClean)
			if err != nil || id <= 0 {
				m.appendEntry(entry{kind: entrySystem, text: "用法: /tools [编号]（无参数切换全部，如 /tools 2 单独切换 #2）"}, false)
				return m, nil
			}
			found := false
			var nextVal bool
			for i := range m.entries {
				if m.entries[i].toolID == id && (m.entries[i].kind == entryToolCall || m.entries[i].kind == entryToolResult) {
					if !found {
						nextVal = !effectiveExpand(&m.entries[i], m.expandTools)
						found = true
					}
					v := nextVal
					m.entries[i].expanded = &v
				}
			}
			if !found {
				m.appendEntry(entry{kind: entrySystem, text: fmt.Sprintf("未找到编号 #%d 的工具调用", id)}, false)
				return m, nil
			}
			m.resetRenderCursor()
			m.syncViewport(false)
			state := "折叠"
			if nextVal {
				state = "展开"
			}
			m.appendEntry(entry{kind: entrySystem, text: fmt.Sprintf("工具 #%d 已切换为: %s", id, state)}, false)
			return m, nil
		}
		m.expandTools = !m.expandTools
		for i := range m.entries {
			m.entries[i].expanded = nil
		}
		m.resetRenderCursor()
		m.syncViewport(false)
		state := "折叠"
		if m.expandTools {
			state = "展开"
		}
		m.appendEntry(entry{kind: entrySystem, text: "工具详情已切换为: " + state}, false)
		return m, nil

	case name == "/code":
		blocks := allCodeBlocks(m.entries)
		if len(blocks) == 0 {
			m.appendEntry(entry{kind: entrySystem, text: "当前对话暂无可复制的代码块"}, false)
			return m, nil
		}
		if arg == "list" {
			var lines []string
			lines = append(lines, fmt.Sprintf("当前对话共有 %d 个代码块（用 /code <编号> 复制）：", len(blocks)))
			for i, b := range blocks {
				lang := b.lang
				if lang == "" {
					lang = "text"
				}
				lines = append(lines, fmt.Sprintf("  #%d [%s] %s", i+1, lang, oneLine(b.code, 50)))
			}
			m.appendEntry(entry{kind: entrySystem, text: strings.Join(lines, "\n")}, false)
			return m, nil
		}
		idx := len(blocks) - 1
		if arg != "" {
			n, err := strconv.Atoi(strings.TrimPrefix(arg, "#"))
			if err != nil || n < 1 || n > len(blocks) {
				m.appendEntry(entry{kind: entrySystem, text: fmt.Sprintf("用法: /code [1..%d|list]", len(blocks))}, false)
				return m, nil
			}
			idx = n - 1
		}
		chosen := blocks[idx]
		m.appendEntry(entry{
			kind: entrySystem,
			text: fmt.Sprintf("已复制代码块 #%d（%d 字符）到剪贴板", idx+1, len([]rune(chosen.code))),
		}, false)
		return m, copyToClipboardCmd(chosen.code)

	case text == "/sidebar":
		m.sidebarOpen = !m.sidebarOpen
		m.adjustLayout()
		m.syncViewport(m.autoFollow)
		return m, nil

	case text == "/mouse":
		m.mouseEnabled = !m.mouseEnabled
		if m.mouseEnabled {
			m.appendEntry(entry{kind: entrySystem, text: "已开启鼠标滚轮模式（划选复制请按住 Option/Shift，或再次输入 /mouse 关闭）"}, false)
		} else {
			m.appendEntry(entry{kind: entrySystem, text: "已关闭鼠标捕获（可直接鼠标划选复制，滚动请用 PgUp/PgDn 或 Ctrl+U/D）"}, false)
		}
		return m, nil

	case text == "/copy":
		txt := lastAssistantText(m.entries)
		if txt == "" {
			m.appendEntry(entry{kind: entrySystem, text: "当前对话暂无可复制的助手回复"}, false)
			return m, nil
		}
		m.appendEntry(entry{kind: entrySystem, text: fmt.Sprintf("已复制最后一条助手回复（%d 字符）到剪贴板", len([]rune(txt)))}, false)
		return m, copyToClipboardCmd(txt)

	case text == "/context" || text == "/ctx":
		if m.client != nil && m.session > 0 {
			return m, m.client.loadContextAudit(m.session)
		}
		m.appendEntry(entry{kind: entrySystem, text: "当前无活跃会话可审计"}, false)
		return m, nil

	case text == "/thinking":
		if m.client != nil {
			m.thinkModal.show(m.client.thinkingOptions(), m.client.thinking())
		}
		return m, nil

	case text == "/clear":
		m.historyBefore = 0
		m.entries = nil
		m.resetRenderCursor()
		m.autoFollow = true
		m.unreadBelow = false
		m.syncViewport(true)
		return m, nil

	case text == "/help":
		m.appendEntry(entry{kind: entrySystem, text: helpText()}, false)
		return m, nil

	default:
		if strings.HasPrefix(name, "/resume") || strings.HasPrefix(name, "/prompt") {
			m.appendEntry(entry{kind: entryError, text: "未知命令，输入 /help 查看可用命令"}, false)
			return m, nil
		}
		return m.submitMessage(text)
	}
}

func (m *model) acceptInput(text string) {
	m.pushHistory(text)
	m.input.Reset()
	m.adjustLayout()
}

func (m model) submitMessage(text string) (tea.Model, tea.Cmd) {
	if m.running {
		m.appendEntry(entry{kind: entrySystem, text: "任务执行中，请先按 Esc 中断后再发送新指令"}, false)
		return m, nil
	}
	if m.recoveryRequired || (m.client != nil && m.session == 0) {
		m.appendEntry(entry{kind: entryError, text: "请用 /sessions 或 /new 重新选择会话"}, false)
		return m, nil
	}
	if m.client != nil {
		if err := m.client.submit(text, m.promptName); err != nil {
			m.appendEntry(entry{kind: entryError, text: "发送失败，已保留草稿: " + err.Error()}, false)
			return m, nil
		}
	}
	m.acceptInput(text)
	if m.sessionTitle == "" {
		m.sessionTitle = oneLine(text, 30)
	}
	m.entries = append(m.entries, entry{kind: entryUser, text: text})
	m.running = true
	m.runStarted = time.Now()
	m.activeTool = ""
	m.autoFollow = true
	m.unreadBelow = false
	m.syncViewport(true)
	return m, m.spinner.Tick
}

func (m model) changeSession(id int64) (tea.Model, tea.Cmd) {
	if m.running {
		m.appendEntry(entry{kind: entrySystem, text: "任务执行中，请先按 Esc 中断后再切换会话"}, false)
		return m, nil
	}
	if m.client != nil {
		return m.Update(m.client.switchSession(id))
	}
	return m, nil
}

func helpText() string {
	return strings.TrimSpace(`可用命令与快捷键：
  /new             新建会话（切屏）
  /sessions        打开交互式会话选择器（也可按 Ctrl+S）
  /resume <id>     恢复并切屏到指定会话
  /prompt [name]   查看或切换提示词模式（如 default / audit / judge）
  /context         打开当前完整上下文审计视图（也可按 Ctrl+K）
  /thinking        选择模型思考强度档位（也可按 Ctrl+T）
  /tools [id]      展开/折叠工具参数与输出（也可按 Ctrl+O）
  /sidebar         展开/收起子 Agent 侧边栏（也可按 Ctrl+B）
  /mouse           切换鼠标滚轮捕获（默认开启：滚轮滚动 + 左键拖拽自动复制）
  /copy            复制最后一条助手回复到剪贴板
  /code [n|list]   复制指定编号代码块（默认最后一个）
  /clear           清空当前屏幕（不删除本地会话）
  /help            查看帮助
  /exit | /quit    退出 TUI（也可按 Ctrl+C）

快捷键：
  Enter            发送消息
  Shift/Alt+Enter  换行（或 Ctrl+J）
  ↑ / ↓            浏览输入历史
  PgUp / PgDn      上下翻页，顶部再按 PgUp 加载更早消息（支持鼠标滚轮、Ctrl+U/D、Alt+↑/↓）
  Esc              中断当前执行 / 关闭弹窗 / 回到历史底部`)
}

// --- 辅助：输入历史、布局、渲染同步 ---

func (m *model) pushHistory(text string) {
	if n := len(m.inputHistory); n == 0 || m.inputHistory[n-1] != text {
		m.inputHistory = append(m.inputHistory, text)
	}
	m.historyIdx = -1
	m.inputDraft = ""
}

func (m *model) historyPrev() {
	if len(m.inputHistory) == 0 {
		return
	}
	if m.historyIdx == -1 {
		m.inputDraft = m.input.Value()
		m.historyIdx = len(m.inputHistory) - 1
	} else if m.historyIdx > 0 {
		m.historyIdx--
	}
	m.input.SetValue(m.inputHistory[m.historyIdx])
	m.input.MoveToEnd()
	m.adjustLayout()
}

func (m *model) historyNext() {
	if m.historyIdx < 0 {
		return
	}
	if m.historyIdx < len(m.inputHistory)-1 {
		m.historyIdx++
		m.input.SetValue(m.inputHistory[m.historyIdx])
	} else {
		m.historyIdx = -1
		m.input.SetValue(m.inputDraft)
	}
	m.input.MoveToEnd()
	m.adjustLayout()
}

func (m *model) adjustLayout() {
	lines := strings.Count(m.input.Value(), "\n") + 1
	ih := max(minInputHeight, min(maxInputHeight, lines))
	if m.height > 0 && ih > m.height-4 {
		ih = max(1, m.height-4)
	}
	m.inputHeight = ih
	m.input.SetHeight(ih)
	oldW, oldH := m.output.Width(), m.output.Height()
	m.input.SetWidth(max(1, m.width-1))
	vpW := max(1, m.width)
	if m.showSidebar() {
		vpW = max(20, m.width-sidebarWidth)
	}
	m.output.SetWidth(vpW)
	// 布局：状态栏(1) + 分隔线(1) + 输入框(inputHeight) + 提示行(1) = inputHeight + 3
	m.output.SetHeight(max(1, m.height-ih-3))
	if oldW == m.output.Width() && oldH != m.output.Height() {
		m.refreshViewportView()
	}
}

func (m *model) noteUnknownToolResult() {
	if m.activeTool != "" && !m.toolResultObserved {
		m.appendEntry(entry{kind: entrySystem, text: "最近观察到的工具调用未收到后续结果，状态未知: " + sanitize(m.activeTool)}, false)
	}
}

func (m *model) endStreaming() bool {
	if n := len(m.entries); n > 0 && m.entries[n-1].kind == entryAssistant && m.entries[n-1].streaming {
		m.entries[n-1].streaming = false
		return true
	}
	return false
}

func (m *model) numberTools() {
	m.toolSeq = 0
	for i := range m.entries {
		e := &m.entries[i]
		if e.kind == entryToolCall {
			m.toolSeq++
		}
		if (e.kind == entryToolCall || e.kind == entryToolResult) && e.toolID != m.toolSeq {
			e.toolID = m.toolSeq
			e.cachedWidth = 0
		}
	}
}

func (m *model) resetRenderCursor() {
	m.staticEntriesCount = 0
	m.staticPhysLen = 0
	m.staticRawLen = 0
}

func (m *model) appendEntry(e entry, forceBottom bool) {
	m.entries = append(m.entries, e)
	m.syncViewport(forceBottom)
	if !forceBottom && !m.autoFollow && !m.output.AtBottom() {
		m.unreadBelow = true
	}
}

func (m *model) syncViewport(forceBottom bool) {
	prevY := m.output.YOffset()
	w := max(1, m.output.Width())

	switch {
	case len(m.entries) == 0:
		phys, raw := welcomeLines(w)
		m.output.SetContent(phys, raw)
		m.renderedWidth = w
		m.renderedExpand = m.expandTools
		m.resetRenderCursor()

	case m.renderedWidth != w || m.renderedExpand != m.expandTools || m.staticEntriesCount > len(m.entries):
		commitCount := len(m.entries)
		if m.entries[len(m.entries)-1].streaming {
			commitCount--
		}
		allPhys := make([]string, 0, len(m.entries)*4)
		allRaw := make([]string, 0, len(m.entries)*4)
		committedPhys, committedRaw := 0, 0
		for i := range m.entries {
			if i == commitCount {
				committedPhys = len(allPhys)
				committedRaw = len(allRaw)
			}
			seps := entrySeparatorLines(m.entries, i, w)
			allPhys = append(allPhys, seps...)
			allRaw = append(allRaw, seps...)
			p, r := renderEntryLines(&m.entries[i], w, m.expandTools)
			allPhys = append(allPhys, p...)
			allRaw = append(allRaw, r...)
		}
		if commitCount == len(m.entries) {
			committedPhys = len(allPhys)
			committedRaw = len(allRaw)
		}
		m.output.SetContent(allPhys, allRaw)
		m.renderedWidth = w
		m.renderedExpand = m.expandTools
		m.staticEntriesCount = commitCount
		m.staticPhysLen = committedPhys
		m.staticRawLen = committedRaw

	case m.staticEntriesCount < len(m.entries):
		commitCount := len(m.entries)
		if m.entries[len(m.entries)-1].streaming {
			commitCount--
		}
		var tailPhys, tailRaw []string
		deltaCommitPhys, deltaCommitRaw := 0, 0
		for i := m.staticEntriesCount; i < len(m.entries); i++ {
			if i == commitCount {
				deltaCommitPhys = len(tailPhys)
				deltaCommitRaw = len(tailRaw)
			}
			seps := entrySeparatorLines(m.entries, i, w)
			tailPhys = append(tailPhys, seps...)
			tailRaw = append(tailRaw, seps...)
			p, r := renderEntryLines(&m.entries[i], w, m.expandTools)
			tailPhys = append(tailPhys, p...)
			tailRaw = append(tailRaw, r...)
		}
		if commitCount == len(m.entries) {
			deltaCommitPhys = len(tailPhys)
			deltaCommitRaw = len(tailRaw)
		}
		m.output.ReplaceTail(m.staticPhysLen, m.staticRawLen, tailPhys, tailRaw)
		m.staticEntriesCount = commitCount
		m.staticPhysLen += deltaCommitPhys
		m.staticRawLen += deltaCommitRaw
	}

	if forceBottom || m.autoFollow {
		m.output.GotoBottom()
		m.unreadBelow = false
	} else {
		m.output.SetYOffset(prevY)
	}
	m.refreshViewportView()
}

func (m *model) refreshViewportView() {
	m.cachedVPView = m.output.View()
}

func (m *model) lookupTitle(sid int64) string {
	return m.lookupTitleFromList(m.picker.sessions, sid)
}

func (m *model) lookupTitleFromList(list []SessionInfo, sid int64) string {
	for _, s := range list {
		if s.ID == sid {
			return s.Title
		}
	}
	return ""
}

// --- 渲染 ---

func (m model) View() tea.View {
	if m.auditModal.open {
		v := tea.NewView(m.auditModal.view(m.metrics))
		v.AltScreen = true
		return v
	}
	bar := m.renderStatusBar()
	var body string
	if m.thinkModal.open {
		body = lipgloss.Place(max(1, m.width), max(1, m.output.Height()), lipgloss.Center, lipgloss.Center, m.thinkModal.view(m.width))
	} else if m.promptPicker.open {
		body = m.promptPicker.View(m.width, m.output.Height())
	} else if m.picker.open {
		body = m.picker.View(m.width, m.output.Height())
	} else {
		body = m.cachedVPView
		if body == "" {
			body = m.output.View()
		}
		if popup := m.renderSlashPopup(); popup != "" {
			body = overlayBottom(body, popup, m.output.Height())
		}
		if m.showSidebar() {
			sb := renderSubagentSidebar(m.subagents, sidebarWidth, m.output.Height())
			body = lipgloss.JoinHorizontal(lipgloss.Top, lipgloss.NewStyle().Width(m.output.Width()).Render(body), sb)
		}
	}
	promptBox := m.input.View()
	hint := styleDim.Render(m.renderHintLine())
	sep := styleRule.Render(strings.Repeat("─", max(1, m.width)))
	frame := bar + "\n" + body + "\n" + sep + "\n" + promptBox + "\n" + hint
	if m.height < 5 {
		frame = promptBox
		if m.picker.open {
			frame = body
		}
	}
	lines := strings.Split(frame, "\n")
	lines = lines[:min(len(lines), max(1, m.height))]
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, max(1, m.width), "")
	}
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	if m.mouseEnabled {
		v.MouseMode = tea.MouseModeCellMotion
	}
	if !m.picker.open && !m.promptPicker.open && !m.searchOpen && !m.thinkModal.open {
		if c := m.input.Cursor(); c != nil {
			cursor := *c
			if m.height >= 5 {
				// 精确累加 bar + body + sep 的实际渲染行数
				cursor.Y += strings.Count(bar, "\n") + 1 + strings.Count(body, "\n") + 1 + strings.Count(sep, "\n") + 1
			}
			if cursor.Y >= 0 && cursor.Y < max(1, m.height) && cursor.X >= 0 && cursor.X < max(1, m.width) {
				v.Cursor = &cursor
			}
		}
	}
	return v
}

func (m model) renderStatusBar() string {
	var left strings.Builder
	left.WriteString(" FinalHalo")
	if m.recoveryRequired {
		left.WriteString(" · 会话未恢复")
	} else if m.session > 0 {
		left.WriteString(fmt.Sprintf(" · #%d", m.session))
		if t := strings.TrimSpace(sanitize(m.sessionTitle)); t != "" {
			left.WriteString(" " + oneLine(t, 24))
		}
	} else {
		left.WriteString(" · 准备会话…")
	}
	left.WriteString(fmt.Sprintf(" [%s]", m.promptName))
	if m.client != nil {
		left.WriteString(fmt.Sprintf(" [思考:%s]", m.client.thinking()))
	}
	if m.running {
		sec := int(time.Since(m.runStarted).Seconds())
		left.WriteString(" · " + m.spinner.View() + fmt.Sprintf(" %ds", sec))
		if m.activeTool != "" {
			label := " · 最近调用 "
			if m.toolResultObserved {
				label = " · 最近收到结果 "
			}
			left.WriteString(label + sanitize(m.activeTool))
		}
	}

	var right []string
	if m.copyNotice != "" {
		right = append(right, m.copyNotice)
	}
	if m.metrics.ContextWindow > 0 && m.metrics.PromptTokens > 0 {
		pct := min(100, m.metrics.PromptTokens*100/m.metrics.ContextWindow)
		right = append(right, fmt.Sprintf("Ctx %d%%(%s/%s)", pct, formatTokens(int64(m.metrics.PromptTokens)), formatTokens(int64(m.metrics.ContextWindow))))
	}
	if m.metrics.BudgetTokensTotal > 0 || m.metrics.BudgetTokensUsed > 0 {
		tokStr := formatTokens(m.metrics.BudgetTokensUsed)
		if m.metrics.BudgetTokensTotal > 0 {
			bpct := min(100, int(m.metrics.BudgetTokensUsed*100/m.metrics.BudgetTokensTotal))
			bStr := fmt.Sprintf("预算 %s/%s(%d%%)", tokStr, formatTokens(m.metrics.BudgetTokensTotal), bpct)
			if m.metrics.BudgetRemainingSec > 0 {
				bStr += " " + formatRemainSec(m.metrics.BudgetRemainingSec)
			}
			right = append(right, bStr)
		} else {
			right = append(right, "Tok "+tokStr)
		}
	}
	if m.expandTools {
		right = append(right, "工具:展开")
	}
	if m.unreadBelow {
		right = append(right, "↓新消息(Esc回底)")
	} else if !m.autoFollow {
		right = append(right, fmt.Sprintf("%d%%", int(m.output.ScrollPercent()*100)))
	} else {
		right = append(right, "BOT")
	}

	avail := max(1, m.width-2) // 扣除 styleBar.Padding(0, 1) 的左右 2 列
	rightStr := strings.Join(right, " · ") + " "
	if ansi.StringWidth(rightStr) > avail {
		rightStr = ansi.Truncate(rightStr, avail, "")
	}
	leftStr := left.String()
	maxLeft := max(0, avail-ansi.StringWidth(rightStr)-1)
	if maxLeft == 0 {
		leftStr = ""
	} else if ansi.StringWidth(leftStr) > maxLeft {
		leftStr = ansi.Truncate(leftStr, maxLeft, "…")
	}
	gap := max(0, avail-ansi.StringWidth(leftStr)-ansi.StringWidth(rightStr))
	text := leftStr + strings.Repeat(" ", gap) + rightStr

	switch {
	case m.unreadBelow:
		return styleBarWarn.Width(m.width).Render(text)
	default:
		return styleBar.Width(m.width).Render(text)
	}
}

func (m model) renderHintLine() string {
	maxW := max(10, m.width)
	if m.searchOpen {
		status := "无匹配"
		if len(m.searchHits) > 0 {
			status = fmt.Sprintf("%d/%d", m.searchIdx+1, len(m.searchHits))
		}
		line := fmt.Sprintf(" 搜索: %s▏  (%s · Enter 下一个 · Shift+Tab 上一个 · Esc 退出)", sanitize(m.searchQuery), status)
		return ansi.Truncate(line, maxW, "…")
	}
	val := strings.TrimSpace(m.input.Value())
	if strings.HasPrefix(val, "/") && !strings.Contains(val, "\n") {
		var matches []string
		for _, c := range slashCommands {
			if strings.HasPrefix(c.name, val) || val == "/" {
				matches = append(matches, c.name+" "+c.desc)
			}
		}
		if len(matches) > 0 {
			return ansi.Truncate(" Tab 补全 · ↑/↓ 选择 · "+oneLine(strings.Join(matches, "  ·  "), max(40, m.width-20)), maxW, "…")
		}
	}
	var line string
	switch {
	case m.promptPicker.open:
		line = " 提示词选择器：↑/↓ 选择 · Enter 切换 · Esc 关闭"
	case m.picker.open:
		line = " 会话选择器：↑/↓ 选择 · Enter 切换 · Ctrl+E 重命名 · Ctrl+X 删除 · Esc 关闭"
	case m.running:
		line = " 执行中 · Esc 中断 · Ctrl+F 搜索 · PgUp/PgDn 历史 · Ctrl+O 展开工具 · Ctrl+C 退出"
	default:
		line = " Enter 发送 · Ctrl+J/Alt+Enter 换行 · Ctrl+S 切会话 · Ctrl+F 搜索 · Ctrl+O 工具 · /help"
	}
	return ansi.Truncate(line, maxW, "…")
}

// --- 斜杠命令弹窗、对话搜索与指标格式化 ---

func (m model) matchedSlashCommands() []slashCmd {
	val := strings.TrimSpace(m.input.Value())
	if !strings.HasPrefix(val, "/") || strings.Contains(val, "\n") || strings.Contains(val, " ") {
		return nil
	}
	var out []slashCmd
	for _, c := range slashCommands {
		if val == "/" || strings.HasPrefix(c.name, val) {
			out = append(out, c)
		}
	}
	return out
}

func (m model) renderSlashPopup() string {
	matches := m.matchedSlashCommands()
	if len(matches) == 0 || m.output.Height() < 4 {
		return ""
	}
	maxShow := min(len(matches), min(6, m.output.Height()-2))
	idx := min(max(0, m.cmdCursor), len(matches)-1)
	start := 0
	if idx >= maxShow {
		start = idx - maxShow + 1
	}
	innerW := min(68, max(24, m.width-6))
	var rows []string
	for i := start; i < start+maxShow; i++ {
		c := matches[i]
		line := padOrTruncate(fmt.Sprintf(" %-10s %s", c.name, c.desc), innerW)
		if i == idx {
			rows = append(rows, stylePickerSel.Render(line))
		} else {
			rows = append(rows, styleDim.Render(line))
		}
	}
	return stylePickerBox.Padding(0, 1).Render(strings.Join(rows, "\n"))
}

func overlayBottom(base, overlay string, totalH int) string {
	baseLines := strings.Split(base, "\n")
	ovLines := strings.Split(overlay, "\n")
	if len(ovLines) >= len(baseLines) {
		return strings.Join(ovLines[len(ovLines)-min(len(ovLines), totalH):], "\n")
	}
	cut := len(baseLines) - len(ovLines)
	res := make([]string, 0, len(baseLines))
	res = append(res, baseLines[:cut]...)
	res = append(res, ovLines...)
	return strings.Join(res, "\n")
}

func (m model) handleSearchKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.searchOpen = false
		return m, nil
	case "enter", "ctrl+n":
		if len(m.searchHits) > 0 {
			m.searchIdx = (m.searchIdx + 1) % len(m.searchHits)
			m.jumpToSearchHit()
		}
		return m, nil
	case "shift+tab", "ctrl+p":
		if len(m.searchHits) > 0 {
			m.searchIdx = (m.searchIdx - 1 + len(m.searchHits)) % len(m.searchHits)
			m.jumpToSearchHit()
		}
		return m, nil
	case "backspace":
		if r := []rune(m.searchQuery); len(r) > 0 {
			m.searchQuery = string(r[:len(r)-1])
			m.runSearch()
		}
		return m, nil
	default:
		k := msg.Key()
		if k.Text != "" && !k.Mod.Contains(tea.ModCtrl) && !k.Mod.Contains(tea.ModAlt) {
			m.searchQuery += k.Text
			m.runSearch()
		}
		return m, nil
	}
}

func (m *model) runSearch() {
	m.searchHits = m.output.SearchLines(m.searchQuery)
	m.searchIdx = 0
	if len(m.searchHits) > 0 {
		m.jumpToSearchHit()
	}
}

func (m *model) jumpToSearchHit() {
	if len(m.searchHits) == 0 {
		return
	}
	target := max(0, m.searchHits[m.searchIdx]-2)
	m.output.SetYOffset(target)
	m.syncScrollState()
}

func formatTokens(n int64) string {
	if n >= 1000000 {
		return fmt.Sprintf("%.1fM", float64(n)/1000000)
	}
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}

func (m model) showSidebar() bool {
	return m.sidebarOpen && m.width >= sidebarMinTermW
}

func (m *model) refreshSubagents() {
	if m.session <= 0 {
		return
	}
	snaps := tools.ListSubagents(m.session)
	m.subagents = snaps
	if len(snaps) > 0 {
		if !m.sidebarOpen && m.width >= sidebarMinTermW {
			m.sidebarOpen = true
			m.adjustLayout()
			m.syncViewport(m.autoFollow)
		}
	}
}

// copyToClipboardCmd 同时写入系统原生剪贴板（pbcopy/xclip/wl-copy/clip）与 OSC 52，
// 解决 macOS Terminal.app 等未启用 OSC 52 写入的终端剪贴板无效问题。
func copyToClipboardCmd(text string) tea.Cmd {
	native := func() tea.Msg {
		var cmd *exec.Cmd
		switch runtime.GOOS {
		case "darwin":
			cmd = exec.Command("pbcopy")
		case "windows":
			cmd = exec.Command("cmd", "/c", "clip")
		default:
			if p, err := exec.LookPath("wl-copy"); err == nil {
				cmd = exec.Command(p)
			} else if p, err := exec.LookPath("xclip"); err == nil {
				cmd = exec.Command(p, "-selection", "clipboard")
			} else if p, err := exec.LookPath("xsel"); err == nil {
				cmd = exec.Command(p, "--clipboard", "--input")
			}
		}
		if cmd != nil {
			cmd.Stdin = strings.NewReader(text)
			_ = cmd.Run()
		}
		return nil
	}
	return tea.Batch(native, tea.SetClipboard(text))
}
