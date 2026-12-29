package tui

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"

	"github.com/hadagaga/FinalHalo/internal/agent"
	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/prompt"
	"github.com/hadagaga/FinalHalo/internal/store"
)

type SessionMsg struct{ Session int64 }
type DeltaMsg string // 流式文本增量

type AssistantMsg string // assistant 定稿文本

type ToolCallMsg struct {
	Name string
	Args string
}

type ToolResultMsg struct {
	Name   string
	OK     bool
	Output string
}

type CompactMsg struct {
	Trigger    string
	Summarized int
}

type MetricsMsg = agent.Metrics

type SessionDeletedMsg struct {
	Session int64
	Err     error
}

type SessionRenamedMsg struct {
	Session int64
	Title   string
	Err     error
}

type SessionErrorMsg struct{ Message string }

type DoneMsg struct{ Error string } // 本轮执行结束（Error 非空即失败）

type HistoryMessage = llm.Message
type SessionInfo = store.SessionInfo
type HistoryMsg struct {
	Session  int64
	Messages []HistoryMessage
	Before   int64
}
type SessionsLoadedMsg struct {
	Sessions []SessionInfo
	Err      error
}

type ContextAuditMsg struct {
	Request  string
	Session  int64
	Messages []HistoryMessage
	Err      error
}

// local 的操作由 Update 串行发起，退出后才调用 close。
type local struct {
	ctx         context.Context
	agent       *agent.Agent
	db          *store.Store
	send        func(tea.Msg)
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	session     int64
	lastRequest atomic.Pointer[ContextAuditMsg]
}

func (c *local) abort() {
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
}

func (c *local) close() {
	c.abort()
	c.wg.Wait()
	_ = c.db.DeleteEmptySession(c.session)
}

func (c *local) list() tea.Cmd {
	return func() tea.Msg {
		list, err := c.db.ListSessions(100)
		return SessionsLoadedMsg{list, err}
	}
}

func (c *local) loadContextAudit(id int64) tea.Cmd {
	return func() tea.Msg {
		msgs, err := c.db.LoadContext(c.ctx, id)
		if err != nil {
			return ContextAuditMsg{Session: id, Err: err}
		}
		result := ContextAuditMsg{Session: id, Messages: compaction.APIView(msgs)}
		if last := c.lastRequest.Load(); last != nil && last.Session == id {
			result.Request = last.Request
		}
		return result
	}
}

func (c *local) thinkingOptions() []string {
	if c.agent == nil {
		return []string{"auto"}
	}
	return c.agent.ThinkingOptions()
}

func (c *local) thinking() string {
	if c.agent == nil {
		return "auto"
	}
	return c.agent.Thinking()
}

func (c *local) setThinking(level string) {
	if c.agent != nil {
		c.agent.SetThinking(level)
	}
}

func (c *local) deleteSession(id int64) tea.Cmd {
	return func() tea.Msg {
		err := c.agent.DeleteSession(id)
		return SessionDeletedMsg{Session: id, Err: err}
	}
}

func (c *local) renameSession(id int64, title string) tea.Cmd {
	return func() tea.Msg {
		err := c.db.RenameSession(id, title)
		return SessionRenamedMsg{Session: id, Title: title, Err: err}
	}
}

func (c *local) switchSession(id int64) tea.Msg {
	var result tea.Msg
	if id == 0 {
		sess, err := c.db.NewSession("")
		if err != nil {
			return SessionErrorMsg{err.Error()}
		}
		id = sess.ID
		result = SessionMsg{id}
	} else {
		ok, err := c.db.HasSession(id)
		if err != nil {
			return SessionErrorMsg{err.Error()}
		}
		if !ok {
			return SessionErrorMsg{fmt.Sprintf("会话 #%d 不存在", id)}
		}
		msgs, before, err := c.db.DisplayPage(c.ctx, id, 0)
		if err != nil {
			return SessionErrorMsg{err.Error()}
		}
		result = HistoryMsg{id, msgs, before}
	}
	if c.session != id {
		_ = c.db.DeleteEmptySession(c.session)
	}
	c.session = id
	return result
}

func (c *local) displayPageBefore(id, before int64) ([]llm.Message, int64, error) {
	return c.db.DisplayPage(c.ctx, id, before)
}

func (c *local) submit(text, name string) error {
	if c.session <= 0 {
		return errors.New("会话尚未初始化")
	}
	if err := c.ctx.Err(); err != nil {
		return err
	}
	c.abort()
	ctx, cancel := context.WithCancel(c.ctx)
	c.cancel = cancel
	id := c.session
	c.wg.Go(func() {
		defer cancel()
		cb := agent.Callbacks{
			OnDelta:     func(text string) { c.send(DeltaMsg(text)) },
			OnAssistant: func(text string) { c.send(AssistantMsg(text)) },
			OnToolCall:  func(name, args string) { c.send(ToolCallMsg{name, args}) },
			OnToolRes:   func(name string, ok bool, out string) { c.send(ToolResultMsg{name, ok, out}) },
			OnCompact:   func(trigger string, n int) { c.send(CompactMsg{trigger, n}) },
			OnMetrics:   func(m agent.Metrics) { c.send(MetricsMsg(m)) },
		}
		var err error
		if prompt.Get(name).Once {
			_, err = c.agent.RunOnce(ctx, text, name, cb)
		} else {
			ctx = llm.WithRequestAudit(ctx, id, func(request string) { c.lastRequest.Store(&ContextAuditMsg{Session: id, Request: request}) })
			_, err = c.agent.Run(ctx, id, text, name, cb)
		}
		done := DoneMsg{}
		if err != nil {
			done.Error = err.Error()
		}
		c.send(done)
	})
	return nil
}
