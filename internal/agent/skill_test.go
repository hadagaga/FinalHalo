package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/skills"
)

func TestBuiltinSkillToolAndBudgetClosure(t *testing.T) {
	home := t.TempDir()
	sdir := filepath.Join(home, "skills")
	if err := os.MkdirAll(filepath.Join(sdir, "php-file-audit"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sdir, "php-file-audit", "SKILL.md"), []byte("---\nname: php-file-audit\ndescription: Finds LFI/RFI and upload inclusion.\n---\n# Guide\n## session.upload_progress\nCheck include paths.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "registry.yaml"), []byte(`skills:
  php-file-audit:
    path: skills/php-file-audit
    categories:
      - web-audit
    description: Finds LFI/RFI and upload inclusion.
  sqli-sql-injection:
    path: skills/sqli-sql-injection
    categories:
      - web
    description: SQL injection playbook.
`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FINALHALO_SKILLS_DIR", sdir)
	skills.ClearCache()
	t.Cleanup(skills.ClearCache)

	var seenEffort string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ReasoningEffort string `json:"reasoning_effort"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenEffort = body.ReasoningEffort
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-1",
			"object":  "chat.completion",
			"created": 1,
			"model":   "test-model",
			"choices": []map[string]any{{
				"index":         0,
				"finish_reason": "stop",
				"message": map[string]string{
					"role":    "assistant",
					"content": `[{"name":"hallucinated","reason":"bad"},{"name":"php-file-audit","reason":"LFI"}]`,
				},
			}},
			"usage": map[string]int{"prompt_tokens": 120, "completion_tokens": 15, "total_tokens": 135},
		})
	}))
	defer srv.Close()

	a, _ := newTestAgent(t, newScriptable(t))
	a.llm = llm.NewClient(llm.Config{BaseURL: srv.URL + "/v1", APIKey: "k", Model: "test-model"})
	a.llm.SetThinking("high")

	pool, err := budget.NewPool(a.Exploration().Limits, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx := budget.WithExec(context.Background(), pool.Parent())

	// op=search 通过 ChatMax 走预算记账并关闭思考，返回绝对 SKILL.md 路径
	res := a.skill(ctx, 1, llm.ToolCall{Function: llm.Function{Name: "skill", Arguments: `{"op":"search","query":"文件包含","top":3}`}})
	if res.Error != "" || !strings.Contains(res.Output, "php-file-audit") || !strings.Contains(res.Output, filepath.Join("php-file-audit", "SKILL.md")) || strings.Contains(res.Output, "hallucinated") {
		t.Fatalf("unexpected search result: %+v", res)
	}
	if seenEffort != "none" {
		t.Fatalf("expected reasoning_effort=none for skill router, got %q", seenEffort)
	}
	if pool.Snapshot().ReqUsed != 1 || pool.Snapshot().TokenUsed != 135 {
		t.Fatalf("skill search did not settle budget pool: %+v", pool.Snapshot())
	}

	// op=list 正确过滤 categories 数组并输出绝对路径
	listRes := a.skill(ctx, 1, llm.ToolCall{Function: llm.Function{Name: "skill", Arguments: `{"op":"list","category":"web-audit"}`}})
	if listRes.Error != "" || !strings.Contains(listRes.Output, "php-file-audit") || !strings.Contains(listRes.Output, filepath.Join("php-file-audit", "SKILL.md")) || strings.Contains(listRes.Output, "sqli-sql-injection") {
		t.Fatalf("unexpected list result: %+v", listRes)
	}

	// op=get 已移除，统一交由 read_file / bash 读取
	getRes := a.skill(ctx, 1, llm.ToolCall{Function: llm.Function{Name: "skill", Arguments: `{"op":"get","name":"php-file-audit"}`}})
	if getRes.Error == "" || !strings.Contains(getRes.Output, "read_file") {
		t.Fatalf("expected op=get to be rejected pointing to read_file, got %+v", getRes)
	}

	// LLM 故障时自动降级本地 BM25
	srv.Close()
	fbRes := a.skill(context.Background(), 1, llm.ToolCall{Function: llm.Function{Name: "skill", Arguments: `{"op":"search","query":"LFI inclusion","top":3}`}})
	if fbRes.Error != "" || !strings.Contains(fbRes.Output, "bm25 fallback") || !strings.Contains(fbRes.Output, "php-file-audit") {
		t.Fatalf("unexpected fallback result: %+v", fbRes)
	}
}

func TestLocalToolAudit(t *testing.T) {
	a, db := newTestAgent(t, newScriptable(t))
	s, err := db.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMessage(s.ID, llm.Message{Role: "user", Content: "private-history"}); err != nil {
		t.Fatal(err)
	}
	logs := captureSummaryLogs(t)
	for _, tc := range []struct {
		name, args string
		ok         bool
	}{
		{"history", `{"action":"list"}`, true},
		{"skill", "private-query", false},
		{"unknown", "{}", false},
	} {
		call := llm.ToolCall{Function: llm.Function{Name: tc.name, Arguments: tc.args}}
		res := a.executeTool(t.Context(), s.ID, call, nil, map[int64]bool{})
		if (res.Error == "") != tc.ok {
			t.Fatalf("%s: %v", tc.name, res.Error)
		}
		fields := map[string]any{"tool": tc.name, "session": float64(s.ID)}
		if logs.Len() == 0 || matchingEvents(t, logs, "tool.exec_start", fields) != 1 {
			t.Errorf("%s start", tc.name)
			continue
		}
		fields["ok"] = tc.ok
		if matchingEvents(t, logs, "tool.exec_done", fields) != 1 {
			t.Errorf("%s done", tc.name)
		}
	}
	if strings.Contains(logs.String(), "private-") {
		t.Fatal("private tool data logged")
	}
}
