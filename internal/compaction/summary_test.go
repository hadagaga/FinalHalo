package compaction

import (
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/store"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSummaryProjection(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, _ := db.NewSession("")
	summary := llm.Message{Role: "user", Name: llm.SummaryName, Content: "note"}
	seed := []llm.Message{mkUser("note"), mkAsst("old"), mkAsst("tail"), boundary(3), summary}
	if err = db.SaveMessages(s.ID, seed); err != nil {
		t.Fatal(err)
	}
	raw, err := db.LoadContext(t.Context(), s.ID)
	want := []llm.Message{seed[0], boundary(3), summary, seed[2]}
	if err != nil || !reflect.DeepEqual(APIView(raw), want) || !reflect.DeepEqual(APIView(want), want) {
		t.Fatal(err, raw)
	}
	if _, err = db.HistoryGroup(t.Context(), s.ID, seed[4].ID); err == nil {
		t.Fatal("summary exposed")
	}
	if p, _, err := db.HistoryPage(t.Context(), s.ID, 0, "note", 20); err != nil || len(p) != 1 || p[0].ID != 1 {
		t.Fatal(p, err)
	}
	if err = db.SaveMessages(s.ID, []llm.Message{boundary(3), mkUser("next"), summary}); err != nil {
		t.Fatal(err)
	}
	raw, err = db.LoadContext(t.Context(), s.ID)
	if _, note := Archive(APIView(raw)); err != nil || note != "" || len(APIView(raw)) != 4 {
		t.Fatal(raw, err)
	}
}

func TestPureAssistantMicro(t *testing.T) {
	c := New(Config{ContextWindow: 96000, KeepRecent: 1})
	long := "HEAD" + strings.Repeat("文", 45000) + "TAIL"
	msgs := assignIDs([]llm.Message{mkAsst(long), mkAsst("keep")})
	r := c.Pre(t.Context(), msgs, 0, 0)
	if !r.MicroChanged || r.Fired || r.MicroCleared != 0 || !r.Msgs[0].MicroCleared || msgs[0].Content != long || r.Msgs[1].Content != "keep" {
		t.Fatal("wrong fold scope")
	}
	body := r.Msgs[0].Content
	if len([]rune(body)) != 300 || !strings.Contains(body, "#1") || !strings.HasPrefix(body, "HEAD") || !strings.HasSuffix(body, "TAIL") {
		t.Fatal("invalid preview")
	}
	if again, _, _ := c.applyMicroCompact(t.Context(), r.Msgs, localTokens(r.Msgs)); again[0].Content != body {
		t.Fatal("folded twice")
	}
	pair := mkToolPair("id", "bash", "ok")
	pair[0].Content = long
	mixed := assignIDs(append(pair, mkAsst(long)))
	if out, _, _ := c.applyMicroCompact(t.Context(), mixed, localTokens(mixed)); out[0].Content != long || out[2].Content != long {
		t.Fatal("mixed or recent changed")
	}
}
