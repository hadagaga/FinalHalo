package store

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/hadagaga/FinalHalo/internal/llm"
)

func TestSessionListAndResume(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 两个会话，第二个更新（消息更多）
	s1, _ := db.NewSession("第一个会话标题")
	s2, _ := db.NewSession("第二个会话标题")
	db.SaveMessage(s1.ID, llm.Message{Role: "user", Content: "hi"})
	db.SaveMessage(s2.ID, llm.Message{Role: "user", Content: "a"})
	db.SaveMessage(s2.ID, llm.Message{Role: "assistant", Content: "b"})
	db.SaveMessage(s2.ID, llm.Message{Role: "user", Content: "c"})

	list, err := db.ListSessions(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("应有 2 个会话, got %d", len(list))
	}
	// 最近更新的在前
	if list[0].ID != s2.ID {
		t.Fatalf("排序错误: first=%d want=%d", list[0].ID, s2.ID)
	}
	if list[0].Messages != 3 {
		t.Errorf("消息数: got %d want 3", list[0].Messages)
	}
	if list[1].Title != "第一个会话标题" {
		t.Errorf("标题: %q", list[1].Title)
	}

	// 恢复校验
	if ok, _ := db.HasSession(s2.ID); !ok {
		t.Error("存在会话应返回 true")
	}
	if ok, _ := db.HasSession(99999); ok {
		t.Error("不存在会话应返回 false")
	}

	// 恢复 = LoadMessages 全量回放
	msgs, err := db.LoadMessages(s2.ID)
	if err != nil || len(msgs) != 3 {
		t.Fatalf("恢复历史: %d %v", len(msgs), err)
	}

	// 空标题会话：compact-boundary 不填充，首条真实 user 消息自动回填且不覆盖已有标题
	s3, _ := db.NewSession("")
	_ = db.SaveMessage(s3.ID, llm.Message{Role: "user", Name: llm.BoundaryName, Content: "[compact-boundary trigger=auto pre_tokens=100 summarized=2]"})
	_ = db.SaveMessage(s3.ID, llm.Message{Role: "user", Content: "第一行需求\n第二行补充说明超出三十个字的部分应该被截断掉的内容"})
	_ = db.SaveMessage(s3.ID, llm.Message{Role: "user", Content: "第二条消息不应覆盖标题"})
	list, err = db.ListSessions(10)
	if err != nil {
		t.Fatal(err)
	}
	var gotTitle string
	for _, item := range list {
		if item.ID == s3.ID {
			gotTitle = item.Title
		}
	}
	if gotTitle != "第一行需求 第二行补充说明超出三十个字的部分应该被截断掉的内…" {
		t.Errorf("首条用户消息未正确回填标题或已被覆盖: %q", gotTitle)
	}
}

func TestSaveMessagesAtomic(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "atomic.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	s, err := db.NewSession("atomic")
	if err != nil {
		t.Fatal(err)
	}

	// 正常批量写入
	if err := db.SaveMessages(s.ID, []llm.Message{
		{Role: llm.RoleUser, Name: llm.BoundaryName, Content: "[compact-boundary trigger=auto pre_tokens=100 summarized=2 keep=0]"},
		{Role: llm.RoleUser, Content: "summary body"},
	}); err != nil {
		t.Fatalf("SaveMessages 失败: %v", err)
	}
	msgs, _ := db.LoadMessages(s.ID)
	if len(msgs) != 2 {
		t.Fatalf("应写入 2 条消息, got %d", len(msgs))
	}

	// 触发器模拟第二条插入失败：整批事务应回滚，不能出现第一条残留
	if _, err := db.db.Exec(`CREATE TRIGGER abort_boom BEFORE INSERT ON messages WHEN NEW.content = 'BOOM' BEGIN SELECT RAISE(ABORT, 'boom'); END;`); err != nil {
		t.Fatal(err)
	}
	err = db.SaveMessages(s.ID, []llm.Message{
		{Role: llm.RoleUser, Name: llm.BoundaryName, Content: "[compact-boundary trigger=auto pre_tokens=200 summarized=3 keep=0]"},
		{Role: llm.RoleUser, Content: "BOOM"},
	})
	if err == nil {
		t.Fatal("预期触发器中止并返回错误")
	}
	msgs, _ = db.LoadMessages(s.ID)
	if len(msgs) != 2 {
		t.Fatalf("事务回滚后消息数仍应为 2, got %d", len(msgs))
	}
}

func TestDeleteEmptySession(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "empty.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	emptySess, _ := db.NewSession("")
	nonEmptySess, _ := db.NewSession("保留")
	if err := db.SaveMessage(nonEmptySess.ID, llm.Message{Role: llm.RoleUser, Content: "hello"}); err != nil {
		t.Fatal(err)
	}

	if err := db.DeleteEmptySession(emptySess.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteEmptySession(nonEmptySess.ID); err != nil {
		t.Fatal(err)
	}

	if ok, _ := db.HasSession(emptySess.ID); ok {
		t.Fatal("空会话应被清理")
	}
	if ok, _ := db.HasSession(nonEmptySess.ID); !ok {
		t.Fatal("有消息的会话不应被误删")
	}
}

func TestMessageIDsAndCreatedAt(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "ids.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	s, err := db.NewSession("id-test")
	if err != nil {
		t.Fatal(err)
	}
	u := llm.Message{Role: llm.RoleUser, Content: "u1"}
	if err := db.SaveMessageID(s.ID, &u); err != nil {
		t.Fatalf("SaveMessageID 失败: %v", err)
	}
	if u.ID <= 0 {
		t.Fatalf("SaveMessageID 未回填自增 ID: %+v", u)
	}

	batch := []llm.Message{
		{Role: llm.RoleAssistant, Content: "", ToolCalls: []llm.ToolCall{{ID: "c1", Type: "function", Function: llm.Function{Name: "bash", Arguments: "{}"}}}},
		{Role: llm.RoleTool, ToolCallID: "c1", Name: "bash", Content: "ok"},
	}
	if err := db.SaveMessages(s.ID, batch); err != nil {
		t.Fatalf("SaveMessages 失败: %v", err)
	}
	if batch[0].ID <= u.ID || batch[1].ID <= batch[0].ID {
		t.Fatalf("SaveMessages ID 顺序异常: u=%d a=%d t=%d", u.ID, batch[0].ID, batch[1].ID)
	}

	loaded, err := db.LoadMessages(s.ID)
	if err != nil || len(loaded) != 3 {
		t.Fatalf("LoadMessages 失败: len=%d err=%v", len(loaded), err)
	}
	if loaded[0].ID != u.ID || loaded[1].ID != batch[0].ID || loaded[2].ID != batch[1].ID {
		t.Fatalf("LoadMessages ID 不匹配: loaded=[%d,%d,%d] want=[%d,%d,%d]",
			loaded[0].ID, loaded[1].ID, loaded[2].ID, u.ID, batch[0].ID, batch[1].ID)
	}
	for i, m := range loaded {
		if m.CreatedAt == "" {
			t.Errorf("第 %d 条消息缺少 CreatedAt", i)
		}
	}

	// 事务回滚不得回填 ID
	if _, err := db.db.Exec(`CREATE TRIGGER abort_id BEFORE INSERT ON messages WHEN NEW.content = 'ROLLBACK' BEGIN SELECT RAISE(ABORT, 'abort'); END;`); err != nil {
		t.Fatal(err)
	}
	failBatch := []llm.Message{
		{Role: llm.RoleUser, Content: "good"},
		{Role: llm.RoleUser, Content: "ROLLBACK"},
	}
	if err := db.SaveMessages(s.ID, failBatch); err == nil {
		t.Fatal("预期触发器中止")
	}
	if failBatch[0].ID != 0 || failBatch[1].ID != 0 {
		t.Fatalf("事务回滚后不应回填 ID: %+v", failBatch)
	}
}

func TestTruncationColumnUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	session, err := db.NewSession("test")
	if err != nil {
		t.Fatal(err)
	}
	msg := llm.Message{Role: llm.RoleTool, Content: "字符已截断"}
	if err = db.SaveMessage(session.ID, msg); err != nil {
		t.Fatal(err)
	}
	if _, err = db.db.Exec("ALTER TABLE messages DROP COLUMN truncated"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	msg.Truncated = true
	if err = db.SaveMessage(session.ID, msg); err != nil {
		t.Fatal(err)
	}
	rows, err := db.LoadMessages(session.ID)
	if err != nil || len(rows) != 2 || rows[0].Truncated || !rows[1].Truncated || rows[0].Content != rows[1].Content {
		t.Fatal(rows, err)
	}
}

func TestReasoningContentRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "reasoning.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sess, _ := db.NewSession("")
	m := llm.Message{Role: llm.RoleAssistant, Content: "done", ReasoningContent: "chain of thought", ToolCalls: []llm.ToolCall{{ID: "c1", Type: "function", Function: llm.Function{Name: "f", Arguments: "{}"}}}}
	if err := db.SaveMessageID(sess.ID, &m); err != nil {
		t.Fatal(err)
	}
	msgs, err := db.LoadMessages(sess.ID)
	if err != nil || len(msgs) != 1 || msgs[0].ReasoningContent != "chain of thought" {
		t.Fatalf("reasoning not persisted: %+v err=%v", msgs, err)
	}
}

func TestForeignKeysOnReconnect(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := db.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	db.db.SetMaxIdleConns(0)
	if err = db.DeleteSession(s.ID); err != nil {
		t.Fatal(err)
	}
	if err = db.SaveMessage(s.ID, llm.Message{Role: "user", Content: "late"}); err == nil {
		t.Fatal("orphan accepted")
	}
}

func TestOpenRequiresPath(t *testing.T) {
	t.Setenv("FINALHALO_DB", filepath.Join(t.TempDir(), "unexpected.db"))
	if db, err := Open(""); err == nil {
		db.Close()
		t.Fatal("empty database path accepted")
	}
}

func TestSplitSummaryReferences(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := db.NewSession("source")
	if err != nil {
		t.Fatal(err)
	}
	const literal = "issue #1 色值 #123456 旧引用 #1 [history:#999] "
	const original = literal + "[history:#1]"
	msgs := []llm.Message{
		{Role: "user", Content: original},
		{Role: "user", Name: llm.BoundaryName, Content: "[Archived before #1 | history]"},
		{Role: "user", Name: llm.SummaryName, Content: original},
		{Role: "assistant", Content: "done"},
	}
	if err := db.SaveMessages(s.ID, msgs); err != nil {
		t.Fatal(err)
	}
	id := s.ID
	for range 2 {
		src, err := db.LoadMessages(id)
		if err != nil {
			t.Fatal(err)
		}
		next, _, err := db.SplitSession(t.Context(), id, src[3].ID, "")
		if err != nil {
			t.Fatal(err)
		}
		got, err := db.LoadMessages(next.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got[0].Content != original || got[1].TailStart() != got[0].ID || got[2].Content != literal+fmt.Sprintf("[history:#%d]", got[0].ID) {
			t.Fatalf("split summary=%q boundary=%q", got[2].Content, got[1].Content)
		}
		id = next.ID
	}
	src, err := db.LoadMessages(s.ID)
	if err != nil || src[2].Content != original {
		t.Fatalf("source modified: %v", err)
	}
}
