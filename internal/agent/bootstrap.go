package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hadagaga/FinalHalo/internal/tools"
)

const (
	bootstrapMaxAgentsMD   = 8 * 1024
	bootstrapMaxCategories = 1024
)

// bootstrapNow 供测试注入固定日期，避免跨日导致快照断言不稳定。
var bootstrapNow = time.Now

// buildBootstrapSnapshot 采集极简 Turn-0 静态启动快照（仅在会话首次运行时执行并冻结落库）：
// 运行环境指纹、内置技能分类概览（零 fork）、AGENTS.md 项目规范。
func buildBootstrapSnapshot(ctx context.Context, sessionID int64) string {
	workdir := tools.ResolvePathsCtx(ctx, sessionID).Session
	if workdir == "" {
		if cwd, err := os.Getwd(); err == nil {
			workdir = cwd
		}
	}

	var b strings.Builder
	b.WriteString("[启动快照]\n")
	// 1. 运行环境指纹（零 fork，日期仅到日以保护 KV-Cache）
	fmt.Fprintf(&b, "env: os=%s/%s workdir=%s date=%s\n",
		runtime.GOOS, runtime.GOARCH, workdir, bootstrapNow().Format("2006-01-02"))

	// 2. 内置技能分类概览（零 fork 直接读 catalog.json / registry.yaml / SKILL.md）
	if cat := loadSessionSkillsCtx(ctx, sessionID); cat != nil && len(cat.Skills) > 0 {
		if summary := cat.CategorySummary(); summary != "" && len(summary) <= bootstrapMaxCategories {
			b.WriteString("\n[可用技能分类]（内置 skill 工具：op=search 语义检索 / op=list 按分类列举，命中后用 read_file 读返回的 SKILL.md 路径）\n")
			b.WriteString(summary)
			b.WriteByte('\n')
		}
	}

	// 3. AGENTS.md 项目规范（仓库内向上查至 git 根，仓库外仅查 workdir，限 8KB）
	if agentsPath, agentsText := loadAgentsMD(workdir); agentsText != "" {
		fmt.Fprintf(&b, "\n[AGENTS.md: %s]\n", agentsPath)
		b.WriteString(agentsText)
		b.WriteByte('\n')
	}

	return strings.TrimRight(b.String(), "\n")
}

// findGitRoot 仅用于在查找 AGENTS.md 时界定仓库边界（不输出 branch 等易变状态）。
func findGitRoot(start string) string {
	if start == "" {
		return ""
	}
	dir, err := filepath.Abs(start)
	if err != nil {
		return ""
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func loadAgentsMD(workdir string) (path, content string) {
	if workdir == "" {
		return "", ""
	}
	dir, err := filepath.Abs(workdir)
	if err != nil {
		return "", ""
	}
	stopAt := dir
	if gitRoot := findGitRoot(dir); gitRoot != "" {
		stopAt = gitRoot
	}
	for {
		candidate := filepath.Join(dir, "AGENTS.md")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			raw, rerr := os.ReadFile(candidate)
			if rerr == nil {
				text := strings.TrimSpace(string(raw))
				if text != "" {
					return candidate, truncateUTF8(text, bootstrapMaxAgentsMD)
				}
			}
		}
		if dir == stopAt {
			return "", ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ""
		}
		dir = parent
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return strings.TrimRight(s[:end], "\n") + "\n...[truncated]"
}
