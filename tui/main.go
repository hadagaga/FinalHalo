package tui

import (
	"context"
	"encoding/json"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/hadagaga/FinalHalo/internal/agent"
	"github.com/hadagaga/FinalHalo/internal/store"
)

// Run 在程序退出后等待当前请求和数据库操作结束。
func Run(ctx context.Context, a *agent.Agent, db *store.Store, name string, session int64) error {
	c := &local{ctx: ctx, agent: a, db: db}
	p := tea.NewProgram(newModel(c, name, session), tea.WithContext(ctx))
	c.send = p.Send
	_, err := p.Run()
	c.close()
	return err
}

// summarizeArgs 工具参数压缩成一行展示。
func summarizeArgs(args string) string {
	var m map[string]any
	if json.Unmarshal([]byte(args), &m) == nil {
		for _, k := range []string{"command", "code", "path", "query", "task"} {
			if s, ok := m[k].(string); ok {
				return oneLine(sanitize(s), 80)
			}
		}
	}
	return oneLine(sanitize(args), 80)
}

// oneLine 压成一行并截断。
func oneLine(s string, n int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ⏎ ")
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
