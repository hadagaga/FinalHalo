package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/tools"
)

func TestBoundedOutputRoundTrip(t *testing.T) {
	for _, name := range []string{tools.ReadFile, tools.Bash} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("FINALHALO_MAX_TOOL_OUTPUT", "30000")
			line := strings.Repeat("中𐐀a", 27500)
			path := filepath.Join(t.TempDir(), "long")
			if err := os.WriteFile(path, []byte(line), 0600); err != nil {
				t.Fatal(err)
			}
			args := fmt.Sprintf(`{"path":%q}`, path)
			if name == tools.Bash {
				args = fmt.Sprintf(`{"command":%q}`, "cat '"+path+"' >&2; printf done")
			}
			s := newScriptable(t, toolCallChunks(name, args), contentChunks("ok"))
			a, db := newTestAgent(t, s)
			sess, err := db.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			var output string
			_, err = a.Run(t.Context(), sess.ID, "test", "", Callbacks{OnToolRes: func(_ string, ok bool, out string) {
				if ok {
					output = out
				}
			}})
			if err != nil {
				t.Fatal(err)
			}
			msgs, err := db.LoadMessages(sess.ID)
			if err != nil || len(msgs) != 4 || msgs[2].Content != output || output == "" || !msgs[2].Truncated || utf8.RuneCountInString(strings.TrimPrefix(output, "[exit_code=0]\n[stdout]\ndone\n[stderr]\n")) > 30000 {
				t.Fatal("stored output mismatch", err)
			}
			found := false
			for _, m := range s.reqs[1] {
				if m.Role == llm.RoleTool {
					found = m.Content == output
				}
			}
			if !found {
				t.Fatal("SDK changed tool output")
			}
			group, err := db.HistoryGroup(t.Context(), sess.ID, msgs[2].ID)
			if err != nil || len(group) != 2 || group[1].Content != output || !group[1].Truncated {
				t.Fatal("history mismatch", err)
			}
			if name == tools.ReadFile {
				prefix, footer, ok := strings.Cut(output, "\n[left ")
				n := utf8.RuneCountInString(strings.TrimPrefix(prefix, "[共 1 行，显示 1-1 行]\n     1\t"))
				if !ok || n < 29900 || footer != fmt.Sprintf("%d characters, next char_offset=%d]", 82500-n, n+1) {
					t.Fatal("invalid continuation", n)
				}
			} else {
				_, after, ok := strings.Cut(output, "[字符已截断，归档完整 ")
				ref, _, _ := strings.Cut(after, "]")
				raw, err := os.ReadFile(filepath.Join(tools.ResolvePaths(sess.ID).Session, ref))
				if !ok || err != nil || string(raw) != line || !strings.HasPrefix(output, "[exit_code=0]\n[stdout]\ndone\n[stderr]\n") {
					t.Fatal("raw output mismatch", err)
				}
			}
		})
	}
}

func TestToolFailureRoundTrip(t *testing.T) {
	t.Setenv("FINALHALO_MAX_TOOL_OUTPUT", "120")
	s := newScriptable(t, toolCallChunks(tools.Bash, `{"command":"seq 1 500; printf warning >&2; exit 4"}`), contentChunks("ok"))
	a, db := newTestAgent(t, s)
	sess, err := db.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	var output string
	_, err = a.Run(t.Context(), sess.ID, "test", "", Callbacks{OnToolRes: func(_ string, ok bool, v string) {
		if !ok {
			output = v
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := db.LoadMessages(sess.ID)
	if err != nil || len(msgs) != 4 || msgs[2].Content != output || !msgs[2].Truncated || !strings.HasPrefix(output, "ERROR: [exit_code=4]") || !strings.Contains(output, "history/outputs/") || !strings.HasSuffix(output, "[stderr]\nwarning") {
		t.Fatal(output, err)
	}
	for _, m := range s.reqs[1] {
		if m.Role == llm.RoleTool && m.Content == output {
			return
		}
	}
	t.Fatal("missing process error in next request")
}
