package tui

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/hadagaga/FinalHalo/internal/agent"
	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/store"
)

func TestLocalSessionLifecycle(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := &local{db: db, ctx: context.Background()}
	first := c.switchSession(0).(SessionMsg).Session
	if err := db.SaveMessage(first, llm.Message{Role: llm.RoleUser, Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	empty := c.switchSession(0).(SessionMsg).Session
	if _, ok := c.switchSession(999).(SessionErrorMsg); !ok || c.session != empty {
		t.Fatal("失败不应切换会话")
	}
	hist := c.switchSession(first).(HistoryMsg)
	if len(hist.Messages) != 1 || hist.Messages[0].Content != "hello" {
		t.Fatal(hist)
	}
	if exists, err := db.HasSession(empty); err != nil || exists {
		t.Fatal("未清除空会话")
	}
	c.close()
	if exists, err := db.HasSession(first); err != nil || !exists {
		t.Fatal("已保存会话丢失")
	}
}

func TestSanitize(t *testing.T) {
	// ANSI 序列与控制字符必须被清除（工具输出不可信）
	in := "\x1b[31mred\x1b[0m plain\x07\x1b]0;title\x07\n\tend"
	out := sanitize(in)
	for _, bad := range []string{"\x1b", "\x07"} {
		if strings.Contains(out, bad) {
			t.Fatalf("控制字符未清除: %q", out)
		}
	}
	if !strings.Contains(out, "red") || !strings.Contains(out, "plain") ||
		!strings.Contains(out, "\n") || !strings.Contains(out, "\tend") {
		t.Fatalf("正常内容被误伤: %q", out)
	}
}

func TestLocalCancelContinueAndExit(t *testing.T) {
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
		w.(http.Flusher).Flush()
		if n == 1 || n == 4 {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				t.Error("请求未取消")
			}
			return
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	db, err := store.Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := agent.New(llm.NewClient(llm.Config{BaseURL: srv.URL, APIKey: "mock", Model: "mock"}), db, compaction.New(compaction.Config{}))
	events := make(chan tea.Msg, 16)
	c := &local{db: db, agent: a, ctx: context.Background(), send: func(m tea.Msg) { events <- m }}
	defer c.close()
	m := newModel(c, "default", 0)
	id := m.session
	next := func() tea.Msg {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case msg := <-events:
				m, _ = updateModel(m, msg)
				if _, ok := msg.(MetricsMsg); ok {
					continue
				}
				return msg
			case <-deadline:
				t.Fatal("等待本地事件超时")
				return nil
			}
		}
	}
	for i, name := range []string{"default", "default", "judge", "default"} {
		m.promptName = name
		m.input.SetValue("hello")
		m, _ = updateModel(m, pressKey(tea.KeyEnter))
		if !m.running || next() != DeltaMsg("hello") {
			t.Fatal("未收到流式输出")
		}
		if i == 1 {
			audit := c.loadContextAudit(id)().(ContextAuditMsg)
			if !strings.Contains(audit.Request, "system") || !strings.Contains(audit.Request, "user") || strings.Contains(audit.Request, "hello") {
				t.Fatal("request structure missing or leaking text", audit.Request)
			}
		}
		if i == 3 {
			c.close()
			return
		}
		if i == 0 {
			m, _ = updateModel(m, pressKey(tea.KeyEscape))
		} else if next() != AssistantMsg("hello") {
			t.Fatal("缺少完整回复")
		}
		done, ok := next().(DoneMsg)
		if !ok || (done.Error != "") != (i == 0) || m.running || m.session != id {
			t.Fatalf("第%d轮状态错误: %+v", i, done)
		}
		if i == 2 {
			msgs, err := db.LoadMessages(id)
			if err != nil || len(msgs) != 3 {
				t.Fatalf("中断/恢复/Once 持久化异常: %v %v", msgs, err)
			}
		}
	}
}

func TestOlderMessagesAtTop(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "page.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := db.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	rows := []llm.Message{{Role: "user", Content: "first"}, {Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "p", Function: llm.Function{Name: "bash"}}}}, {Role: "tool", Name: "bash", ToolCallID: "p", Content: "result"}}
	for i := range 127 {
		rows = append(rows, llm.Message{Role: "user", Content: fmt.Sprint(i)})
	}
	if err = db.SaveMessages(s.ID, rows); err != nil {
		t.Fatal(err)
	}
	if last, err := db.LastResult(s.ID); err != nil || last.Content != "result" {
		t.Fatal(last, err)
	}
	c := &local{db: db, ctx: t.Context()}
	m := newModel(c, "", s.ID)
	if m.historyBefore != rows[1].ID || len(m.entries) != 129 {
		t.Fatal(m.historyBefore, len(m.entries))
	}
	m.output.GotoTop()
	m, _ = updateModel(m, pressKey(tea.KeyPgUp))
	if m.historyBefore != 0 || len(m.entries) != 130 || m.entries[0].text != "first" || m.entries[129].text != "126" {
		t.Fatal(m.historyBefore, len(m.entries))
	}
}
