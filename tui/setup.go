package tui

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/BurntSushi/toml"
	"github.com/charmbracelet/x/ansi"
	"github.com/hadagaga/FinalHalo/internal/config"
)

type setupStep int

const (
	unlock setupStep = iota
	endpoint
	modelName
	apiKey
	repeatPass
	review
)

type setup struct {
	draft                       config.Config
	path, pass, notice, summary string
	steps                       []setupStep
	index, width, height        int
	input                       textinput.Model
	accepted, fresh             bool
}

func ReadPassphrase(ctx context.Context, path string, fresh, retry bool) (string, error) {
	s := &setup{steps: []setupStep{unlock}, path: path, fresh: fresh}
	if retry {
		s.notice = "解锁失败，请核对口令或检查文件是否损坏"
	}
	err := s.run(ctx)
	return s.pass, err
}

func newSetup(d config.Config, path, pass string) *setup {
	s := &setup{draft: d, path: path, pass: pass}
	if strings.TrimSpace(d.LLM.BaseURL) == "" {
		s.steps = append(s.steps, endpoint)
	}
	if strings.TrimSpace(d.LLM.Model) == "" {
		s.steps = append(s.steps, modelName)
	}
	if d.ConfigFile == "" && d.LLM.APIKey == "" {
		s.steps = append(s.steps, apiKey)
	}
	if pass != "" {
		s.steps = append(s.steps, repeatPass)
	}
	s.steps = append(s.steps, review)
	return s
}

func Install(ctx context.Context, d *config.Config, path, pass string) error {
	s := newSetup(*d, path, pass)
	if err := s.run(ctx); err != nil {
		return err
	}
	*d = s.draft
	return nil
}

func (s *setup) run(ctx context.Context) error {
	_, err := tea.NewProgram(s, tea.WithContext(ctx)).Run()
	if err != nil {
		return err
	}
	if !s.accepted {
		return context.Canceled
	}
	return nil
}

func (s *setup) Init() tea.Cmd {
	s.input = textinput.New()
	s.input.SetWidth(max(1, min(56, s.width-6)))
	switch s.steps[s.index] {
	case endpoint:
		s.input.SetValue(s.draft.LLM.BaseURL)
	case modelName:
		s.input.SetValue(s.draft.LLM.Model)
	case apiKey:
		s.input.SetValue(s.draft.LLM.APIKey)
		s.input.EchoMode = textinput.EchoPassword
	case review:
		s.summary, s.notice = s.preview()
		return nil
	default:
		s.input.EchoMode = textinput.EchoPassword
	}
	return s.input.Focus()
}

func (s *setup) preview() (string, string) {
	body, err := s.draft.InstallText(s.path)
	if err != nil {
		return "", err.Error()
	}
	// Show persisted defaults without applying temporary environment overrides.
	var c config.Config
	if _, err = toml.Decode(body, &c); err != nil {
		return "", "配置预览失败"
	}
	u, _ := url.Parse(c.LLM.BaseURL)
	key := "未设置"
	if c.LLM.APIKey != "" {
		key = "已设置"
	}
	return fmt.Sprintf("端点主机  %s\n模型      %s\nAPI Key   %s\n上下文    %d tokens\n数据库    %s\n数据目录  %s", u.Host, sanitize(c.LLM.Model), key, c.Context.ContextWindow, sanitize(s.path), sanitize(c.Paths.DataDir)), ""
}

func (s *setup) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	step := s.steps[s.index]
	switch m := msg.(type) {
	case tea.WindowSizeMsg:
		s.width, s.height = m.Width, m.Height
		s.input.SetWidth(max(1, min(56, m.Width-6)))
	case tea.KeyPressMsg:
		switch m.String() {
		case "ctrl+c":
			return s, tea.Quit
		case "esc":
			if s.index == 0 {
				return s, tea.Quit
			}
			s.index--
			s.notice = ""
			return s, s.Init()
		case "enter":
			if lipgloss.Height(s.body()) > s.height {
				return s, nil
			}
			value := s.input.Value()
			if step != apiKey && step != review && strings.TrimSpace(value) == "" {
				s.notice = "此项不能为空"
				return s, nil
			}
			switch step {
			case unlock:
				s.pass = value
			case endpoint:
				v := strings.TrimSpace(value)
				u, e := url.Parse(v)
				if e != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
					s.notice = "请输入不含凭据、查询或片段的 HTTP(S) 地址"
					return s, nil
				}
				s.draft.LLM.BaseURL = v
			case modelName:
				s.draft.LLM.Model = strings.TrimSpace(value)
			case apiKey:
				s.draft.LLM.APIKey = value
			case repeatPass:
				if value != s.pass {
					s.input.Reset()
					s.notice = "两次口令不一致，请重新确认"
					return s, nil
				}
			case review:
				if s.notice != "" {
					return s, nil
				}
			}
			if s.index == len(s.steps)-1 {
				s.accepted = true
				return s, tea.Quit
			}
			s.index++
			s.notice = ""
			return s, s.Init()
		}
	}
	if step == review {
		return s, nil
	}
	var cmd tea.Cmd
	s.input, cmd = s.input.Update(msg)
	return s, cmd
}

func (s *setup) body() string {
	step := s.steps[s.index]
	title := []string{"输入已有个人库口令", "模型端点", "模型名称", "API Key（可留空）", "再次输入解锁口令", "确认安装"}[step]
	hint := []string{"请输入原口令", "例如 https://example.org/v1", "填写服务商提供的模型 ID", "留空可在运行时通过环境变量提供", "确认首次安装使用的口令", "确认后写入加密个人库"}[step]
	if step == unlock {
		if s.fresh {
			title = "设置新个人库口令"
			hint = "口令遗失后无法找回"
		}
		hint += "\n" + s.path
	}
	w := max(1, min(64, s.width-2))
	content := s.input.View()
	action := "Enter 继续"
	if step == review {
		content = s.summary
		action = "Enter 安装"
		if s.notice != "" {
			action = "请修正配置后重试"
		}
	}
	back := "Esc 返回"
	if s.index == 0 {
		back = "Esc 取消"
	}
	heading := fmt.Sprintf("FinalHalo   %d/%d   %s", s.index+1, len(s.steps), title)
	lines := []string{styleBar.Render(heading), styleDim.Render(hint), "", content}
	if s.notice != "" {
		lines = append(lines, styleBarWarn.Render(s.notice))
	}
	lines = append(lines, styleRule.Render(strings.Repeat("─", w)), styleDim.Render(action+"   "+back+"   Ctrl+C 退出"))
	return ansi.Hardwrap(strings.Join(lines, "\n"), w, true)
}

func (s *setup) View() tea.View {
	body := s.body()
	w := max(1, s.width-2)
	if lipgloss.Height(body) > s.height {
		body = ansi.Hardwrap("请放大终端以查看全部内容 · Ctrl+C 退出", w, true)
	}
	v := tea.NewView(lipgloss.Place(s.width, s.height, lipgloss.Center, lipgloss.Center, body))
	v.AltScreen = true
	return v
}
