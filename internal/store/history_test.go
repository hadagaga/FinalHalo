package store

import (
	"context"
	"testing"

	"github.com/hadagaga/FinalHalo/internal/llm"
)

func TestHistoryScope(t *testing.T) {
	db, e := Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	a, _ := db.NewSession("")
	b, _ := db.NewSession("")
	msgs := []llm.Message{{Role: "user", Content: "needle"}, {Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "c", Function: llm.Function{Name: "bash", Arguments: "needle"}}}}, {Role: "tool", Name: "bash", ToolCallID: "c", Content: "needle"}, {Role: "tool", Name: "history", Content: "needle"}}
	if e = db.SaveMessages(a.ID, msgs); e != nil {
		t.Fatal(e)
	}
	ctx := t.Context()
	g, e := db.HistoryGroup(ctx, a.ID, msgs[2].ID)
	if e != nil || len(g) != 3 || msgs[2].CreatedAt == "" || msgs[2].CreatedAt != g[1].CreatedAt {
		t.Fatal(e, g)
	}
	if _, e = db.HistoryGroup(ctx, b.ID, msgs[2].ID); e == nil {
		t.Fatal("wrong session")
	}
	page, next, e := db.HistoryPage(ctx, a.ID, 0, "needle", 2)
	if e != nil || len(page) != 2 || next != msgs[1].ID {
		t.Fatal(e, page, next)
	}
	page, _, e = db.HistoryPage(ctx, a.ID, next, "needle", 2)
	if e != nil || len(page) != 1 || page[0].ID != msgs[0].ID {
		t.Fatal(e, page)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, e = db.HistoryPage(canceled, a.ID, 0, "", 1); e == nil {
		t.Fatal("ignored cancel")
	}
}

func TestHistorySearchWindow(t *testing.T) {
	db, e := Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	sess, _ := db.NewSession("")
	m := make([]llm.Message, 258)
	for i := range m {
		m[i] = llm.Message{Role: "user", Content: "blank"}
	}
	m[0].Content = "first"
	m[257] = llm.Message{Role: "tool", Name: "history", Content: "first"}
	if err := db.SaveMessages(sess.ID, m); err != nil {
		t.Fatal(err)
	}
	first, next, err := db.HistoryPage(t.Context(), sess.ID, 0, "first", 10)
	if err != nil || len(first) != 0 || next != 3 {
		t.Fatal(first, next, err)
	}
	second, _, err := db.HistoryPage(t.Context(), sess.ID, next, "first", 10)
	if err != nil || len(second) != 1 || second[0].ID != 1 {
		t.Fatal(second, err)
	}
}

func TestArchiveTransaction(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a, _ := db.NewSession("")
	b, _ := db.NewSession("")
	for _, sid := range []int64{a.ID, b.ID, a.ID} {
		if err := db.SaveMessage(sid, llm.Message{Role: "assistant", Content: "entry"}); err != nil {
			t.Fatal(err)
		}
	}
	pair := []llm.Message{
		{Role: "user", Name: llm.BoundaryName, Content: "[Archived before #3 | history]"},
		{Role: "user", Name: llm.SummaryName, Content: "note"},
	}
	if _, err = db.db.Exec(`CREATE TRIGGER fail_note BEFORE INSERT ON messages WHEN NEW.name='compact-summary' BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
		t.Fatal(err)
	}
	if err = db.SaveMessages(a.ID, pair); err == nil {
		t.Fatal("expected rollback")
	}
	raw, err := db.LoadContext(t.Context(), a.ID)
	if err != nil || len(raw) != 2 || pair[0].ID != 0 {
		t.Fatal(raw, err)
	}
	if _, err = db.db.Exec("DROP TRIGGER fail_note"); err != nil {
		t.Fatal(err)
	}
	if err = db.SaveMessages(a.ID, pair); err != nil {
		t.Fatal(err)
	}
	page, err := db.ArchivePage(t.Context(), a.ID, 1, 3)
	if err != nil || len(page) != 1 || page[0].ID != 1 {
		t.Fatal(page, err)
	}
}
