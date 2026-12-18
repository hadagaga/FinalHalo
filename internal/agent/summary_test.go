package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/llm"
)

func TestSummaryLifecycle(t *testing.T) {
	for _, reactive := range []bool{false, true} {
		t.Run(fmt.Sprint(reactive), func(t *testing.T) {
			s := newScriptable(t, contentChunks("done"), contentChunks("again"), contentChunks("resume"))
			s.summaryReply = "new-note #4"
			a, db := newTestAgent(t, s)
			a.comp = compaction.New(compaction.Config{ContextWindow: 60000, MaxOutputTokens: 1000, KeepRecent: 1})
			sess, _ := db.NewSession("")
			size := 140000
			if reactive {
				size = 4000
				s.errAt[1] = struct {
					code int
					msg  string
				}{400, "maximum context length exceeded"}
			}
			seed := []llm.Message{
				{Role: "assistant", Content: "ancient"},
				{Role: "user", Name: llm.BoundaryName, Content: "[Archived before #4 | history]"},
				{Role: "user", Name: llm.SummaryName, Content: summaryHeader + "previous-note"},
				{Role: "assistant", Content: "fresh", ToolCalls: []llm.ToolCall{{Type: "function", ID: "c", Function: llm.Function{Name: "bash", Arguments: "{}"}}}},
				{Role: "tool", Name: "bash", ToolCallID: "c", Content: strings.Repeat("x", size)},
				{Role: "assistant", Content: "completed"},
			}
			if err := db.SaveMessages(sess.ID, seed); err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{"exclusive-tail", "next"} {
				if _, err := a.Run(t.Context(), sess.ID, q, "", Callbacks{}); err != nil {
					t.Fatal(err)
				}
			}
			if len(s.summaryReqs) != 1 {
				t.Fatal(len(s.summaryReqs))
			}
			var r struct {
				Messages []reqMsg `json:"messages"`
				Max      int      `json:"max_completion_tokens"`
				Tools    []any    `json:"tools"`
			}
			if err := json.Unmarshal(s.summaryReqs[0], &r); err != nil || len(r.Messages) != 2 || len(r.Tools) != 0 || r.Max != 600 {
				t.Fatal(string(s.summaryReqs[0]))
			}
			in := r.Messages[1].Content
			if strings.Count(in, "previous-note") != 1 || strings.Contains(in, "ancient") || strings.Contains(in, "exclusive-tail") || !strings.Contains(in, "#4 [assistant] fresh") {
				t.Fatal(in)
			}
			for _, req := range s.reqs[len(s.reqs)-2:] {
				n := 0
				for i, m := range req {
					if strings.Contains(m.Content, "new-note") {
						n++
						if i == 0 || !strings.Contains(req[i-1].Content, "Archived before #7") {
							t.Fatal(req)
						}
					}
				}
				if n != 1 {
					t.Fatal(n)
				}
			}
		})
	}
}

func TestSummaryFailureAndLimits(t *testing.T) {
	s := newScriptable(t, contentChunks("done"))
	a, db := newTestAgent(t, s)
	sess, _ := db.NewSession("")
	var msgs []llm.Message
	for i := 0; i < 75; i++ {
		msgs = append(msgs, llm.Message{Role: "assistant", Content: strings.Repeat("文", 300)})
	}
	if err := db.SaveMessages(sess.ID, msgs); err != nil {
		t.Fatal(err)
	}
	if a.archiveSummary(t.Context(), sess.ID, nil, 76) != "" || len(s.summaryReqs) != 0 {
		t.Fatal("oversized input sent")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	pr := a.comp.Reactive(t.Context(), msgs[:12], 0)
	if !pr.Fired {
		t.Fatal("missing boundary")
	}
	if err := a.saveCompaction(ctx, sess.ID, msgs[:12], &pr, 0, "reactive", Callbacks{}); err == nil {
		t.Fatal("ignored cancellation")
	}
	pool, err := budget.NewPool(a.exploration().Limits, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := a.saveCompaction(budget.WithExec(t.Context(), pool.Parent()), sess.ID, msgs[:12], &pr, 0, "reactive", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	raw, err := db.LoadMessages(sess.ID)
	if err != nil || len(raw) != 76 || len(pr.Added) != 1 || len(s.summaryReqs) != 1 || !compaction.IsBoundary(raw[75]) {
		t.Fatal(len(raw), err)
	}
}

func TestPureAssistantExpand(t *testing.T) {
	s := newScriptable(t, toolCallChunks("history", `{"action":"expand","id":1,"offset":2,"limit":1}`), contentChunks("done"))
	a, db := newTestAgent(t, s)
	a.comp = compaction.New(compaction.Config{ContextWindow: 96000, KeepRecent: 1})
	sess, _ := db.NewSession("")
	body := strings.Repeat("文", 22000) + "\nMIDDLE_EVIDENCE\n" + strings.Repeat("文", 22000)
	if err := db.SaveMessage(sess.ID, llm.Message{Role: "assistant", Content: body}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run(t.Context(), sess.ID, "question", "", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	if len(s.summaryReqs) != 0 || len(s.reqs) != 2 || !strings.Contains(s.reqs[0][1].Content, "Folded assistant #1") || strings.Contains(s.reqs[0][1].Content, "MIDDLE_EVIDENCE") || s.reqs[1][1].Content != s.reqs[0][1].Content || !strings.Contains(s.reqs[1][len(s.reqs[1])-1].Content, "MIDDLE_EVIDENCE") {
		t.Fatal("unexpected history view")
	}
	saved, err := db.LoadMessages(sess.ID)
	if err != nil || saved[0].Content != body {
		t.Fatal("lost original", err)
	}
}

func TestSummaryBudgetAndPending(t *testing.T) {
	s := newScriptable(t)
	s.summaryReply = strings.Repeat("z", 600)
	a, db := newTestAgent(t, s)
	sess, _ := db.NewSession("")
	msgs := []llm.Message{{Role: "assistant", Content: strings.Repeat("x", 1200)}, {Role: "assistant", Content: "tail"}}
	if err := db.SaveMessages(sess.ID, msgs); err != nil {
		t.Fatal(err)
	}
	lim := a.exploration().Limits
	lim.Tokens, lim.ParentTokenReserve = 100, 10
	low, err := budget.NewPool(lim, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer low.Close()
	if note := a.archiveSummary(budget.WithExec(t.Context(), low.Parent()), sess.ID, nil, 2); note != "" || len(s.summaryReqs) != 0 {
		t.Fatal("low budget")
	}
	pool, err := budget.NewPool(a.exploration().Limits, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx := budget.WithExec(t.Context(), pool.Parent())
	a.comp = compaction.New(compaction.Config{ContextWindow: 5000, MaxOutputTokens: 1000, KeepRecent: 1})
	msgs = append(msgs, llm.Message{ID: 3, Role: "assistant", Pending: true, ToolCalls: []llm.ToolCall{{ID: "r", Type: "function", Function: llm.Function{Name: "history", Arguments: "{}"}}}}, llm.Message{ID: 4, Role: "tool", Name: "history", ToolCallID: "r", Content: strings.Repeat("x", 11600)})
	pr := a.comp.Reactive(ctx, msgs, 0)
	if !pr.Fired || !a.comp.Fits(pr.Msgs, 0) {
		t.Fatal("invalid fixture")
	}
	if err = a.saveCompaction(ctx, sess.ID, msgs, &pr, 0, "reactive", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	if len(pr.Added) != 1 || !pr.Msgs[len(pr.Msgs)-2].Pending || pr.Msgs[len(pr.Msgs)-1].Content != msgs[3].Content || pool.Snapshot().TokenUsed != 30 || len(s.summaryReqs) != 1 {
		t.Fatal("summary displaced pending evidence or usage mismatch")
	}
}

// 使用真实的子超时，避免为测试引入额外的运行配置。
func TestSummaryTimeoutGap(t *testing.T) {
	if testing.Short() {
		t.Skip("10s timeout")
	}
	s := newScriptable(t, contentChunks("one"), contentChunks("two"), contentChunks("three"))
	a, db := newTestAgent(t, s)
	a.comp = compaction.New(compaction.Config{ContextWindow: 60000, MaxOutputTokens: 1000, KeepRecent: 1})
	sess, _ := db.NewSession("")
	for i := 1; i <= 3; i++ {
		s.mu.Lock()
		s.summaryWait = i == 2
		s.summaryReply = fmt.Sprintf("summary-%d", i)
		s.mu.Unlock()
		seed := []llm.Message{
			{Role: "assistant", ToolCalls: []llm.ToolCall{{Type: "function", ID: "c", Function: llm.Function{Name: "bash", Arguments: "{}"}}}},
			{Role: "tool", Name: "bash", ToolCallID: "c", Content: fmt.Sprintf("result-%d", i) + strings.Repeat("x", 140000)},
			{Role: "assistant", Content: "completed"},
		}
		if err := db.SaveMessages(sess.ID, seed); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Run(t.Context(), sess.ID, "continue", "", Callbacks{}); err != nil {
			t.Fatal(err)
		}
		raw, err := db.LoadContext(t.Context(), sess.ID)
		tail, note := compaction.Archive(compaction.APIView(raw))
		want := summaryHeader + fmt.Sprintf("summary-%d", i)
		if i == 2 {
			want = ""
		}
		if err != nil || tail == 0 || note != want {
			t.Fatal(i, err, tail, note)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.summaryReqs) != 3 || !strings.Contains(string(s.summaryReqs[1]), "summary-1") || strings.Contains(string(s.summaryReqs[2]), "summary-1") || strings.Contains(string(s.summaryReqs[2]), "result-2") {
		t.Fatal("unexpected recursion across missing summary")
	}
}
