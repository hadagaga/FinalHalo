package compaction

import (
	"path/filepath"

	"reflect"
	"strings"
	"testing"

	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/store"
)

func TestPersistentTailIdentity(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sess, err := db.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	msgs := []llm.Message{mkUser(boundary(5).Content), mkAsst(strings.Repeat("x", 30000)), mkUser("u2"), mkAsst("tail")}
	if err := db.SaveMessages(sess.ID, msgs); err != nil {
		t.Fatal(err)
	}
	c := New(Config{KeepRecent: 2})
	result, _ := c.autoCompact(t.Context(), msgs, 0, localTokens(msgs), "auto")
	if !result.Fired || len(result.Added) != 1 {
		t.Fatal(result.Fired)
	}
	if err := db.SaveMessages(sess.ID, result.Added); err != nil {
		t.Fatal(err)
	}
	raw, err := db.LoadContext(t.Context(), sess.ID)
	if err != nil || len(raw) != 4 {
		t.Fatal(err, len(raw))
	}
	restored := APIView(raw)
	if len(restored) != 4 || restored[0].ID != msgs[0].ID || restored[1].TailStart() != msgs[2].ID || !reflect.DeepEqual(result.Msgs, restored) {
		t.Fatal(restored)
	}
}

func TestRepeatedIDsAreLocalToToolGroup(t *testing.T) {
	c := New(Config{})
	var msgs []llm.Message
	for i := 0; i < 6; i++ {
		msgs = append(msgs, mkToolPair("same", "bash", "#literal"+strings.Repeat("a", 1000))...)
	}
	msgs = assignIDs(msgs)
	out, n, _ := c.applyMicroCompact(t.Context(), msgs, localTokens(msgs), true)
	if n != 1 || !out[0].MicroCleared || out[11].Content != msgs[11].Content {
		t.Fatal("incorrect recent window", n)
	}
	if _, n, _ := c.applyMicroCompact(t.Context(), out, localTokens(out), true); n != 0 {
		t.Fatal("already cleared")
	}
}

func TestMicroLongArgumentsAndUser(t *testing.T) {
	t.Setenv("FINALHALO_MAX_TOOL_OUTPUT", "200")
	user := mkUser("HEAD" + strings.Repeat("中", 30000) + "TAIL")
	msgs := []llm.Message{user}
	for i := 0; i < 6; i++ {
		msgs = append(msgs, mkToolPair("c", "write_file", "done")...)
	}
	msgs[1].Content = "analysis"
	msgs[1].ToolCalls[0].Function.Arguments = strings.Repeat("x", 5000)
	msgs[2].CreatedAt = "2026-12-01 01:02:03"
	msgs = assignIDs(msgs)
	BoundUsers(msgs)
	if !strings.HasPrefix(msgs[0].Content, "HEAD") || !strings.HasSuffix(msgs[0].Content, "TAIL") || !strings.Contains(msgs[0].Content, "#1") {
		t.Fatal("user")
	}
	out, n, _ := New(Config{}).applyMicroCompact(t.Context(), msgs, localTokens(msgs), true)
	if n != 0 || !reflect.DeepEqual(out, msgs) {
		t.Fatal(n, out[1].Content)
	}
	assertValidToolPairs(t, out)
}

func TestPendingFallbackAndUserFloor(t *testing.T) {
	c := New(Config{ContextWindow: 5000, MaxOutputTokens: 1000, KeepRecent: 1})
	batch := assignIDs(append([]llm.Message{mkUser("goal")}, mkToolPair("1", "bash", "[exit_code=1]"+strings.Repeat("x", 24000))...))
	batch[1].Pending = true
	for _, pr := range []PreResult{c.Pre(t.Context(), batch, 0, 0), c.Reactive(t.Context(), batch, 0)} {
		if pr.Err != nil || len(pr.Msgs) != 3 || !reflect.DeepEqual(pr.Msgs[1].ToolCalls, batch[1].ToolCalls) || pr.Msgs[1].Content != batch[1].Content || pr.Msgs[2].ToolCallID != "1" || !strings.Contains(pr.Msgs[2].Content, "#3") || !strings.Contains(pr.Msgs[2].Content, "exit_code=1") {
			t.Fatal(pr.Err, len(pr.Msgs))
		}
	}
	batch[0].Content = strings.Repeat("u", 20000)
	if c.Pre(t.Context(), batch, 0, 0).Err == nil {
		t.Fatal("silently lost user input")
	}
}
