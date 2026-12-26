package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hadagaga/FinalHalo/internal/prompt"
	"github.com/hadagaga/FinalHalo/internal/skills"
	"github.com/hadagaga/FinalHalo/internal/tools"
)

func TestBuildBootstrapSnapshot_MinimalTier1AndGuards(t *testing.T) {
	origNow := bootstrapNow
	bootstrapNow = func() time.Time { return time.Date(2026, 12, 25, 11, 0, 59, 0, time.UTC) }
	t.Cleanup(func() { bootstrapNow = origNow })

	// 准备假仓库与 workdir（子目录）
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte("Rule: keep harness thin\n"+strings.Repeat("x", bootstrapMaxAgentsMD+200)), 0o644); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(repo, "sub")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}

	// 准备本地技能目录与 registry.yaml（零 fork 直读）
	hub := t.TempDir()
	sdir := filepath.Join(hub, "skills")
	if err := os.MkdirAll(filepath.Join(sdir, "sqli-sql-injection"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hub, "registry.yaml"), []byte(`skills:
  sqli-sql-injection:
    path: skills/sqli-sql-injection
    categories:
      - web
    description: SQL injection playbook.
  heap-exploitation:
    path: skills/heap-exploitation
    categories:
      - pwn
    description: Heap exploitation playbook.
`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FINALHALO_SKILLS_DIR", sdir)
	skills.ClearCache()
	t.Cleanup(skills.ClearCache)

	sid := int64(4242)
	tools.SetSessionWorkdir(sid, work)
	t.Cleanup(func() { tools.ClearSessionWorkdir(sid) })

	snap := buildBootstrapSnapshot(context.Background(), sid)
	for _, want := range []string{
		"[启动快照]",
		"env: os=",
		"workdir=" + work,
		"date=2026-12-25",
		"[可用技能分类]",
		"内置 skill 工具",
		"op=search",
		"op=list",
		"read_file",
		"web (1)",
		"pwn (1)",
		"[AGENTS.md: " + filepath.Join(repo, "AGENTS.md") + "]",
		"Rule: keep harness thin",
		"...[truncated]",
	} {
		if !strings.Contains(snap, want) {
			t.Fatalf("snapshot missing %q:\n%s", want, snap)
		}
	}
	for _, forbidden := range []string{"11:00:59", "limits:", "tools:", "files:", "git:", "skills-manager-cli", "list --category"} {
		if strings.Contains(snap, forbidden) {
			t.Fatalf("snapshot must not contain %q:\n%s", forbidden, snap)
		}
	}
}

func TestBuildBootstrapSnapshot_SilentSkipWhenMissingOrOversized(t *testing.T) {
	work := t.TempDir()
	t.Setenv("FINALHALO_SKILLS_DIR", filepath.Join(t.TempDir(), "no-skills"))
	skills.ClearCache()
	t.Cleanup(skills.ClearCache)

	sid := int64(4243)
	tools.SetSessionWorkdir(sid, work)
	t.Cleanup(func() { tools.ClearSessionWorkdir(sid) })

	snap := buildBootstrapSnapshot(context.Background(), sid)
	if strings.Contains(snap, "[可用技能分类]") {
		t.Fatalf("unexpected categories section:\n%s", snap)
	}
	if strings.Contains(snap, "[AGENTS.md:") {
		t.Fatalf("unexpected AGENTS.md section:\n%s", snap)
	}
	if !strings.Contains(snap, "[启动快照]") || !strings.Contains(snap, "env: os=") {
		t.Fatalf("missing core env section:\n%s", snap)
	}

	// 分类汇总超长应整体跳过，而不是截断误导模型
	hub := t.TempDir()
	sdir := filepath.Join(hub, "skills")
	if err := os.MkdirAll(sdir, 0o755); err != nil {
		t.Fatal(err)
	}
	var reg strings.Builder
	reg.WriteString("skills:\n")
	for i := 0; i < 40; i++ {
		reg.WriteString("  skill-" + strings.Repeat("a", i+1) + ":\n    categories:\n      - long-domain-category-" + strings.Repeat("b", 25) + "-" + string(rune('a'+i%26)) + string(rune('0'+i%10)) + "\n    description: d\n")
	}
	if err := os.WriteFile(filepath.Join(hub, "registry.yaml"), []byte(reg.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FINALHALO_SKILLS_DIR", sdir)
	skills.ClearCache()
	if snap := buildBootstrapSnapshot(context.Background(), sid); strings.Contains(snap, "[可用技能分类]") {
		t.Fatalf("oversized categories output should be skipped, got:\n%s", snap)
	}
}

func TestBootstrapSnapshotFrozenAcrossResumeAndSplit(t *testing.T) {
	t.Setenv("FINALHALO_SKILLS_DIR", filepath.Join(t.TempDir(), "no-skills"))
	skills.ClearCache()
	t.Cleanup(skills.ClearCache)

	mock := newScriptable(t, contentChunks("done"), contentChunks("done"))
	a, db := newTestAgent(t, mock)

	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "AGENTS.md"), []byte("initial-rule"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess, err := db.NewSession("bootstrap-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetSessionWorkdir(sess.ID, work); err != nil {
		t.Fatal(err)
	}
	tools.SetSessionWorkdir(sess.ID, work)
	t.Cleanup(func() { tools.ClearSessionWorkdir(sess.ID) })

	if _, err := a.Run(context.Background(), sess.ID, "turn 1", prompt.DefaultName, Callbacks{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "AGENTS.md"), []byte("changed-rule"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run(context.Background(), sess.ID, "turn 2", prompt.DefaultName, Callbacks{}); err != nil {
		t.Fatal(err)
	}
	mock.mu.Lock()
	capturedSys := append([]string(nil), mock.systems...)
	mock.mu.Unlock()
	if len(capturedSys) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(capturedSys))
	}
	if capturedSys[0] != capturedSys[1] {
		t.Fatalf("system prompt drifted across resume!\nrun1:\n%s\nrun2:\n%s", capturedSys[0], capturedSys[1])
	}
	if !strings.Contains(capturedSys[0], "initial-rule") || strings.Contains(capturedSys[0], "changed-rule") {
		t.Fatalf("frozen snapshot mismatch:\n%s", capturedSys[0])
	}

	bounds, err := db.SafeBoundaries(context.Background(), sess.ID)
	if err != nil || len(bounds) == 0 {
		t.Fatalf("boundaries err=%v len=%d", err, len(bounds))
	}
	mid := bounds[len(bounds)-1].MessageID
	sameChild, _, err := db.SplitSession(context.Background(), sess.ID, mid, work)
	if err != nil {
		t.Fatal(err)
	}
	parentSnap, _ := db.GetSessionBootstrap(sess.ID)
	sameSnap, _ := db.GetSessionBootstrap(sameChild.ID)
	if sameSnap == "" || sameSnap != parentSnap {
		t.Fatalf("same-workdir split did not inherit snapshot: parent=%q child=%q", parentSnap, sameSnap)
	}
	diffChild, _, err := db.SplitSession(context.Background(), sess.ID, mid, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	diffSnap, _ := db.GetSessionBootstrap(diffChild.ID)
	if diffSnap != "" {
		t.Fatalf("different-workdir split should reset snapshot, got %q", diffSnap)
	}
}
