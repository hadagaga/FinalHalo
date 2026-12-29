package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCatalogLoadAndSkillContentSecurity(t *testing.T) {
	home := t.TempDir()
	sdir := filepath.Join(home, "skills")
	p := filepath.Join(sdir, "php-file-audit")
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: php-file-audit\ndescription: Finds LFI/RFI and upload inclusion.\n---\n# PHP File Audit\n## session.upload_progress\nUse include carefully.\n"
	if err := os.WriteFile(filepath.Join(p, "SKILL.md"), []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := `skills:
  php-file-audit:
    path: skills/php-file-audit
    categories:
      - web-audit
    description: Finds LFI/RFI and upload inclusion.
  sqli-sql-injection:
    path: skills/sqli-sql-injection
    categories:
      - web
    description: |-
      SQL injection playbook.
      Covers UNION and blind.
`
	if err := os.WriteFile(filepath.Join(home, "registry.yaml"), []byte(reg), 0o644); err != nil {
		t.Fatal(err)
	}
	cat, err := Load(sdir, "")
	if err != nil || cat == nil || cat.Count != 2 {
		t.Fatalf("unexpected catalog: %+v err=%v", cat, err)
	}
	if len(cat.Skills[0].Headings) != 1 || cat.Skills[0].Headings[0] != "session.upload_progress" {
		t.Fatalf("headings not enriched: %+v", cat.Skills[0])
	}
	if got := cat.CategorySummary(); !strings.Contains(got, "web (1)") || !strings.Contains(got, "web-audit (1)") {
		t.Fatalf("unexpected CategorySummary: %q", got)
	}
	if list := cat.FilterByCategory("web-audit"); len(list) != 1 || list[0].Name != "php-file-audit" {
		t.Fatalf("unexpected FilterByCategory: %+v", list)
	}
	if got := cat.SkillFilePath(cat.Skills[0]); !strings.HasSuffix(got, filepath.Join("php-file-audit", "SKILL.md")) || !filepath.IsAbs(got) {
		t.Fatalf("unexpected SkillFilePath: %q", got)
	}
}

func TestRouterJSON(t *testing.T) {
	list := []Skill{
		{Name: "php-file-audit", Categories: []string{"web-audit"}, Description: "Finds LFI/RFI and upload inclusion."},
		{Name: "sqli-sql-injection", Categories: []string{"web"}, Description: "SQL injection playbook."},
	}
	msgs := RouterMessages(list, "文件包含", 5)
	if len(msgs) != 2 || !strings.Contains(msgs[0].Content, "php-file-audit") || !strings.Contains(msgs[1].Content, "query: 文件包含") {
		t.Fatalf("unexpected router messages: %+v", msgs)
	}
	hits, err := ParseRouterJSON("```json\n[{\"name\":\"fake\",\"reason\":\"bad\"},{\"name\":\"php-file-audit\",\"reason\":\"LFI\"},{\"name\":\"php-file-audit\",\"reason\":\"dup\"}]\n```", list, 5)
	if err != nil || len(hits) != 1 || hits[0].Name != "php-file-audit" || hits[0].Categories[0] != "web-audit" {
		t.Fatalf("unexpected ParseRouterJSON hits=%+v err=%v", hits, err)
	}
	empty, err := ParseRouterJSON("[]", list, 5)
	if err != nil || len(empty) != 0 {
		t.Fatalf("expected empty hits, got %+v err=%v", empty, err)
	}
	for _, top := range []int{0, -1} {
		zero, err := ParseRouterJSON(`[{"name":"php-file-audit","reason":"LFI"}]`, list, top)
		if err != nil || len(zero) != 0 {
			t.Fatalf("top=%d expected no hits, got %+v err=%v", top, zero, err)
		}
	}
}

func TestSkillCacheNestedEdit(t *testing.T) {
	t.Setenv("SKILL_SEARCH_CATALOG", "")
	t.Setenv("FINALHALO_SKILLS_CATALOG", "")
	t.Cleanup(ClearCache)
	root := filepath.Join(t.TempDir(), "skills")
	dir := filepath.Join(root, "docs", "example")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, desc := range []string{"first", "updated description"} {
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: example\ndescription: "+desc+"\n---\n# Example\n"), 0600); err != nil {
			t.Fatal(err)
		}
		cacheMu.Lock()
		key := root + "\x00"
		if e, ok := cache[key]; ok {
			e.checked = time.Time{}
			cache[key] = e
		}
		cacheMu.Unlock()
		c, err := LoadCached(root)
		if err != nil || c == nil || len(c.Skills) != 1 || c.Skills[0].Description != desc {
			t.Fatalf("want %s, got %+v %v", desc, c, err)
		}
	}
}
