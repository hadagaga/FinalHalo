package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/store"
)

func TestHistorySearch(t *testing.T) {
	s := newScriptable(t, toolCallChunks("history", `{"action":"search","query":"evidence"}`), contentChunks("ok"))
	a, db := newTestAgent(t, s)
	sess, _ := db.NewSession("")
	if err := db.SaveMessage(sess.ID, llm.Message{Role: "assistant", Content: "evidence"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run(t.Context(), sess.ID, "find", "", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	for _, m := range s.reqs[1] {
		if m.Role == "tool" && strings.Contains(m.Content, "evidence") {
			return
		}
	}
	t.Fatal("history result absent")
}

func TestExpandHistoryThroughModel(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		auto, capacity, archiveOnResume bool
		window                          int
	}{
		{"standard-micro", false, false, false, 60000},
		{"standard-auto", true, false, false, 60000},
		{"capacity-micro", false, true, true, 45000},
		{"capacity-auto", true, true, false, 60000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auto := tc.auto
			s := newScriptable(t, toolCallChunksWithID("read", 500, "history", `{"action":"expand","id":3}`), contentChunks("ok"), contentChunks("resume"))
			a, db := newTestAgent(t, s)
			a.comp = compaction.New(compaction.Config{ContextWindow: tc.window, MaxOutputTokens: 1000, KeepRecent: 2, CapacityOnly: tc.capacity})
			sess, _ := db.NewSession("")
			seed := []llm.Message{{Role: "user", Content: "initial-goal"}}
			for i := 0; i < 6; i++ {
				body := "short"
				if i == 0 {
					body = strings.Repeat("中", 18000) + "UNIQUE_EVIDENCE"
				}
				id := fmt.Sprint(i)
				seed = append(seed, llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Type: "function", Function: llm.Function{Name: "bash", Arguments: "{}"}}}}, llm.Message{Role: "tool", Name: "bash", ToolCallID: id, Content: body})
			}
			if auto {
				seed[3].Content = strings.Repeat("文", 30000)
			}
			if err := db.SaveMessages(sess.ID, seed); err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{"find", "next"} {
				if _, err := a.Run(t.Context(), sess.ID, q, "", Callbacks{}); err != nil {
					t.Fatal(err)
				}
			}
			if len(s.reqs) != 3 {
				t.Fatal(len(s.reqs))
			}
			for i, req := range s.reqs {
				assertReqMessagesValid(t, req)
				var joined string
				for _, m := range req {
					joined += m.Content + "\n"
				}
				// 45k 窗口重载后，已送达的回执触发独立 Auto，允许随旧组归档。
				archived := tc.archiveOnResume && i == 2
				wantPage := i > 0 && !archived
				if strings.Count(joined, "initial-goal") != 1 || strings.Contains(joined, "[Archived before") != (auto || archived) || strings.Contains(joined, "[History #3 ") != wantPage || strings.Count(joined, "UNIQUE_EVIDENCE") != map[bool]int{true: 1}[wantPage] {
					t.Fatalf("request %d: archive=%t page=%t evidence=%d", i, strings.Contains(joined, "[Archived before"), strings.Contains(joined, "[History #3 "), strings.Count(joined, "UNIQUE_EVIDENCE"))
				}
				if i == 1 && strings.Index(joined, "UNIQUE_EVIDENCE") < strings.Index(joined, "find") {
					t.Fatal("wrong order")
				}
			}
			assertHistoryPrefix(t, s.rawBodies[0], s.rawBodies[1])
			if tc.archiveOnResume {
				page := a.expand(t.Context(), sess.ID, historyArgs{ID: 3}, nil)
				if page.Error != "" || !strings.Contains(page.Output, "UNIQUE_EVIDENCE") {
					t.Fatal("source no longer readable")
				}
			} else {
				assertHistoryPrefix(t, s.rawBodies[1], s.rawBodies[2])
			}
			msgs, _ := db.LoadMessages(sess.ID)
			count := 0
			for _, m := range msgs {
				count += strings.Count(m.Content, "UNIQUE_EVIDENCE")
				if m.Name == "history" && !strings.Contains(m.Content, "UNIQUE_EVIDENCE") {
					t.Fatal("receipt", len(m.Content))
				}
			}
			if count != 2 {
				t.Fatal(count)
			}
		})
	}
}

func TestHistoryCharacterPages(t *testing.T) {
	t.Setenv("FINALHALO_MAX_TOOL_OUTPUT", "180")
	a, db := newTestAgent(t, newScriptable(t))
	sess, _ := db.NewSession("")
	m := llm.Message{Role: "user", Content: strings.Repeat("中", 500) + "\nAPI_KEY=test-secret"}
	if e := db.SaveMessageID(sess.ID, &m); e != nil {
		t.Fatal(e)
	}
	open := map[int64]bool{}
	pos := 1
	for pos <= 500 {
		r := a.expand(t.Context(), sess.ID, historyArgs{ID: m.ID, CharOffset: pos, Limit: 1}, open)
		if r.Error != "" || utf8.RuneCountInString(r.Output) > 180 || strings.Contains(r.Output, "test-secret") {
			t.Fatal(r)
		}
		n := strings.Count(r.Output, "中")
		if n == 0 || pos+n < 501 && !strings.Contains(r.Output, fmt.Sprintf("next char_offset=%d]", pos+n)) {
			t.Fatal(r)
		}
		if a.expand(t.Context(), sess.ID, historyArgs{ID: m.ID}, open).Error == "" {
			t.Fatal("duplicate")
		}
		clear(open)
		pos += n
	}
	if pos != 501 {
		t.Fatal(pos)
	}
	r := a.expand(t.Context(), sess.ID, historyArgs{ID: m.ID, Offset: 2}, open)
	if r.Error != "" || strings.Contains(r.Output, "test-secret") {
		t.Fatal(r)
	}
	if a.expand(t.Context(), sess.ID+1, historyArgs{ID: m.ID}, map[int64]bool{}).Error == "" {
		t.Fatal("session")
	}
}

func TestHistoryNarrowPagePreservesFullReceipt(t *testing.T) {
	s := newScriptable(t, toolCallChunksWithID("r1", 500, "history", `{"action":"expand","id":2}`), toolCallChunksWithID("r2", 500, "history", `{"action":"expand","id":2,"offset":2,"limit":1}`), contentChunks("ok"))
	a, db := newTestAgent(t, s)
	sess, _ := db.NewSession("")
	body := "first\nSECOND\n" + strings.Repeat("E", 2000) + "last"
	seed := []llm.Message{{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "src", Type: "function", Function: llm.Function{Name: "read_file", Arguments: "{}"}}}}, {Role: "tool", Name: "read_file", ToolCallID: "src", Content: body}, {Role: "assistant", Content: "tail"}, {Role: "user", Name: llm.BoundaryName, Content: "[Archived before #3 | history]"}}
	if e := db.SaveMessages(sess.ID, seed); e != nil {
		t.Fatal(e)
	}
	if _, e := a.Run(t.Context(), sess.ID, "read", "", Callbacks{}); e != nil {
		t.Fatal(e)
	}
	for _, req := range s.reqs {
		assertReqMessagesValid(t, req)
	}
	assertHistoryPrefix(t, s.rawBodies[1], s.rawBodies[2])
	req := s.reqs[2]
	last := req[len(req)-1]
	if !strings.Contains(req[len(req)-3].Content, body) || !strings.Contains(last.Content, "SECOND") || strings.Contains(last.Content, "first") || last.Role != "tool" {
		t.Fatal("page overlap")
	}
	all, e := db.LoadMessages(sess.ID)
	if e != nil {
		t.Fatal(e)
	}
	if all[1].Content != body || !strings.Contains(all[len(all)-4].Content, body) {
		t.Fatal("storage")
	}
	if _, e = db.HistoryGroup(t.Context(), sess.ID, all[len(all)-4].ID); e == nil {
		t.Fatal("recursion")
	}
}

func TestHistoryFoldUsesSourceID(t *testing.T) {
	a, db := newTestAgent(t, newScriptable(t))
	sess, _ := db.NewSession("")
	v := llm.Message{Role: "assistant", Content: strings.Repeat("z", 5000) + "\nproof"}
	if e := db.SaveMessageID(sess.ID, &v); e != nil {
		t.Fatal(e)
	}
	page := a.expand(t.Context(), sess.ID, historyArgs{ID: v.ID}, map[int64]bool{})
	if page.Error != "" {
		t.Fatal(page)
	}
	var m []llm.Message
	for i := 0; i < 6; i++ {
		id := fmt.Sprint(i)
		body := "ok"
		if i == 0 {
			body = page.Output
		}
		m = append(m, llm.Message{ID: int64(2*i + 2), Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Type: "function", Function: llm.Function{Name: "history", Arguments: "{}"}}}}, llm.Message{ID: int64(2*i + 3), Role: "tool", Name: "history", ToolCallID: id, Content: body})
	}
	c := compaction.New(compaction.Config{ContextWindow: 64000, KeepRecent: 16})
	p := c.Pre(t.Context(), m, 63000, 0)
	if !p.MicroChanged {
		t.Fatal("micro")
	}
	found := false
	for _, x := range p.Msgs {
		if x.ID == 3 {
			found = strings.HasPrefix(x.Content, "[Folded history.expand] [History #1 offset=1 char_offset=1]")
		}
	}
	if !found {
		t.Fatal("source ID")
	}
	r := a.expand(t.Context(), sess.ID, historyArgs{ID: v.ID, Offset: 2}, map[int64]bool{})
	if r.Error != "" || !strings.Contains(r.Output, "proof") {
		t.Fatal(r)
	}
}

func TestHistoryCallRedaction(t *testing.T) {
	a, db := newTestAgent(t, newScriptable(t))
	sess, _ := db.NewSession("")
	seed := []llm.Message{{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "src", Type: "function", Function: llm.Function{Name: "bash", Arguments: `{"command":"echo API_KEY=test-secret"}`}}}}, {Role: "tool", Name: "bash", ToolCallID: "src", Content: "PRIVATE"}}
	if e := db.SaveMessages(sess.ID, seed); e != nil {
		t.Fatal(e)
	}
	r := a.expand(t.Context(), sess.ID, historyArgs{ID: 1}, map[int64]bool{})
	if r.Error != "" || !strings.Contains(r.Output, "bash(") || !strings.Contains(r.Output, "echo") || strings.Contains(r.Output, "test-secret") || strings.Contains(r.Output, "PRIVATE") {
		t.Fatal(r)
	}
}

func TestExpandSiblingPagesAndRetry(t *testing.T) {
	s := newScriptable(t, multiToolCallChunks(500, [3]string{"r1", "history", `{"action":"expand","id":2,"offset":2,"char_offset":2,"limit":1}`}, [3]string{"r2", "history", `{"action":"expand","id":3}`}), nil, contentChunks("ok"))
	s.errAt[2] = struct {
		code int
		msg  string
	}{400, "maximum context length exceeded"}
	a, db := newTestAgent(t, s)
	a.comp = compaction.New(compaction.Config{ContextWindow: 60000, MaxOutputTokens: 1000, KeepRecent: 2})
	sess, _ := db.NewSession("")
	var seed []llm.Message
	calls := []llm.ToolCall{}
	for _, id := range []string{"one", "two", "three"} {
		calls = append(calls, llm.ToolCall{ID: id, Type: "function", Function: llm.Function{Name: "bash", Arguments: "{}"}})
	}
	seed = append(seed, llm.Message{Role: "assistant", ToolCalls: calls})
	for i, v := range []string{"OMIT\n!KEEP\nOMIT", "SECOND", "PRIVATE"} {
		seed = append(seed, llm.Message{Role: "tool", Name: "bash", ToolCallID: calls[i].ID, Content: v})
	}
	seed = append(seed, llm.Message{Role: "assistant", Content: strings.Repeat("a", 1000)})
	if err := db.SaveMessages(sess.ID, seed); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run(t.Context(), sess.ID, "find", "", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	if len(s.reqs) != 3 {
		t.Fatal("missing retry")
	}
	for i, req := range s.reqs[1:] {
		assertReqMessagesValid(t, req)
		var joined string
		for _, m := range req {
			joined += m.Content + "\n"
		}

		if !strings.Contains(req[len(req)-2].Content, "KEEP") || strings.Contains(req[len(req)-2].Content, "OMIT") || !strings.Contains(req[len(req)-1].Content, "SECOND") || i == 1 && strings.Contains(joined, "PRIVATE") {
			t.Fatal(i, "wrong retry evidence")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	calls[0].Function = llm.Function{Name: "history", Arguments: `{"action":"expand","id":2}`}
	if res := a.execCalls(ctx, sess.ID, calls[:1], Callbacks{}); len(res) != 1 || !strings.Contains(res[0].Content, "CANCELED") {
		t.Fatal("cancel")
	}
}

func TestHistoryPageDoesNotSkipMiddle(t *testing.T) {
	t.Setenv("FINALHALO_MAX_TOOL_OUTPUT", "160")
	a, db := newTestAgent(t, newScriptable(t))
	sess, _ := db.NewSession("")
	for i := 0; i < 9; i++ {
		if err := db.SaveMessage(sess.ID, llm.Message{Role: "user", Content: strings.Repeat("x", 100)}); err != nil {
			t.Fatal(err)
		}
	}
	before := 0
	for want := 9; want > 0; want-- {
		r := a.history(t.Context(), sess.ID, llm.ToolCall{Function: llm.Function{Arguments: fmt.Sprintf(`{"action":"list","before":%d}`, before)}}, nil)
		if r.Error != "" || r.Truncated || !strings.HasPrefix(r.Output, fmt.Sprintf("#%d ", want)) {
			t.Fatal(want, r)
		}
		if want > 1 {
			_, rest, ok := strings.Cut(r.Output, "[next before=")
			if !ok {
				t.Fatal(r)
			}
			if _, err := fmt.Sscanf(rest, "%d]", &before); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestExpandKeepsUserAndRejectsDuplicatePage(t *testing.T) {
	for _, long := range []bool{false, true} {
		t.Setenv("FINALHALO_MAX_TOOL_OUTPUT", "200")
		a, db := newTestAgent(t, newScriptable(t))
		sess, _ := db.NewSession("")
		body := "goal\nconstraint\nend"
		if long {
			body = "goal" + strings.Repeat("x", 300) + "\nconstraint\n" + strings.Repeat("y", 300) + "end"
		}
		m := llm.Message{Role: "user", Content: body}
		if err := db.SaveMessageID(sess.ID, &m); err != nil {
			t.Fatal(err)
		}

		calls := []llm.ToolCall{}
		for _, offset := range []int{2, 3} {
			calls = append(calls, llm.ToolCall{ID: fmt.Sprint(offset), Function: llm.Function{Name: "history", Arguments: fmt.Sprintf(`{"action":"expand","id":%d,"offset":%d,"limit":1}`, m.ID, offset)}})
		}
		got := a.execCalls(t.Context(), sess.ID, calls, Callbacks{})
		if len(got) != 2 || !strings.Contains(got[0].Content, "constraint") || !strings.Contains(got[1].Content, "同一批次") {
			t.Fatal(got)
		}
		saved, err := db.LoadMessages(sess.ID)
		if err != nil || saved[0].Content != body {
			t.Fatal("user changed", err)
		}
	}
}

func historyWireMessages(t *testing.T, raw []byte) []byte {
	t.Helper()
	var req struct{ Messages json.RawMessage }
	if err := json.Unmarshal(raw, &req); err != nil || len(req.Messages) < 3 {
		t.Fatal("invalid request", err)
	}
	return req.Messages
}

func assertHistoryPrefix(t *testing.T, old, next []byte) {
	t.Helper()
	prev := historyWireMessages(t, old)
	if !bytes.HasPrefix(historyWireMessages(t, next), append(prev[:len(prev)-1], ',')) {
		t.Fatal("old request changed")
	}
}

func TestHistoryRestart(t *testing.T) {
	path := os.Getenv("FINALHALO_TEST_HISTORY_DB")
	child := path != ""
	if !child {
		path = filepath.Join(t.TempDir(), "history.db")
		cmd := exec.Command(os.Args[0], "-test.run=^TestHistoryRestart$")
		cmd.Dir = "internal/agent"
		cmd.Env = append(os.Environ(), "FINALHALO_TEST_HISTORY_DB="+path)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	scripts := [][]map[string]any{contentChunks("done")}
	if child {
		sess, err := db.NewSession("test")
		if err != nil || sess.ID != 1 {
			t.Fatal(err)
		}
		seed := []llm.Message{{Role: "assistant", Content: "old proof API_KEY=test-secret"}, {Role: "assistant", Content: "tail"}, {Role: "user", Name: llm.BoundaryName, Content: "[Archived before #2 | history]"}}
		if err := db.SaveMessages(1, seed); err != nil {
			t.Fatal(err)
		}
		scripts = append([][]map[string]any{toolCallChunksWithID("r", 500, "history", `{"action":"expand","id":1}`)}, scripts...)
	}
	s := newScriptable(t, scripts...)
	a := New(llm.NewClient(llm.Config{BaseURL: s.srv.URL, APIKey: "dummy", Model: "mock"}), db, compaction.New(compaction.Config{}))
	if _, err := a.Run(t.Context(), 1, "continue", "", Callbacks{}); err != nil {
		t.Fatal(err)
	}
	last := s.rawBodies[len(s.rawBodies)-1]
	if bytes.Count(last, []byte("old proof")) != 1 || bytes.Contains(last, []byte("test-secret")) {
		t.Fatal("missing or unsafe receipt")
	}
	if child {
		if err := os.WriteFile(path+".request", last, 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	prev, err := os.ReadFile(path + ".request")
	if err != nil {
		t.Fatal(err)
	}
	assertHistoryPrefix(t, prev, last)
}
