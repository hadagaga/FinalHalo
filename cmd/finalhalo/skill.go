package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hadagaga/FinalHalo/internal/config"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/skills"
)

func runSkillCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printSkillHelp(stderr)
		return 2
	}
	switch args[0] {
	case "index", "build":
		return runSkillIndex(args[1:], stdout, stderr)
	case "list":
		return runSkillList(args[1:], stdout, stderr)
	case "info":
		return runSkillInfo(args[1:], stdout, stderr)
	case "search", "query":
		return runSkillSearch(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		printSkillHelp(stdout)
		return 0
	default:
		printSkillHelp(stderr)
		return 2
	}
}

func printSkillHelp(w io.Writer) {
	fmt.Fprint(w, `用法:
  finalhalo skill index  [--registry PATH] [--skills-dir PATH] [--out PATH] [--include-headings] [--max-desc 180]
  finalhalo skill search [--skills-dir PATH] [--catalog PATH] [--top 5] [--local] [--json] <query>
  finalhalo skill list   [--skills-dir PATH] [--catalog PATH] [--category CAT] [--json]
  finalhalo skill info   [--skills-dir PATH] [--catalog PATH]
`)
}

func defaultSkillsDir() string {
	if v := strings.TrimSpace(os.Getenv("FINALHALO_SKILLS_DIR")); v != "" {
		return v
	}
	if cfg, err := config.Load(""); err == nil && cfg.Paths.SkillsDir != "" {
		return cfg.Paths.SkillsDir
	}
	return "skills"
}

func runSkillIndex(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("skill index", flag.ContinueOnError)
	fs.SetOutput(stderr)
	registry := fs.String("registry", "", "skills-manager registry.yaml 路径")
	skillsDir := fs.String("skills-dir", defaultSkillsDir(), "技能目录路径")
	out := fs.String("out", "", "输出 catalog.json 路径（必填）")
	includeHeadings := fs.Bool("include-headings", true, "提取 SKILL.md ##/### 标题")
	maxDesc := fs.Int("max-desc", skills.DefaultDescRunes, "每条描述最大 rune 数（0=不截断）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*out) == "" {
		fmt.Fprintln(stderr, "请指定 --out PATH")
		return 2
	}
	cat, err := skills.BuildCatalog(*registry, *skillsDir, *includeHeadings, *maxDesc)
	if err != nil {
		fmt.Fprintln(stderr, "构建技能目录失败:", err)
		return 1
	}
	if err := skills.WriteCatalog(*out, cat); err != nil {
		fmt.Fprintln(stderr, "写入技能目录失败:", err)
		return 1
	}
	fi, _ := os.Stat(*out)
	var size int64
	if fi != nil {
		size = fi.Size()
	}
	fmt.Fprintf(stdout, "indexed %d skills (%d bytes) -> %s\n", cat.Count, size, *out)
	return 0
}

func runSkillList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("skill list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	skillsDir := fs.String("skills-dir", defaultSkillsDir(), "技能目录路径")
	catalogPath := fs.String("catalog", os.Getenv("SKILL_SEARCH_CATALOG"), "catalog.json 路径")
	category := fs.String("category", "", "按分类过滤")
	asJSON := fs.Bool("json", false, "JSON 输出")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cat, err := skills.Load(*skillsDir, *catalogPath)
	if err != nil || cat == nil {
		fmt.Fprintln(stderr, "未找到技能目录:", err)
		return 1
	}
	list := cat.FilterByCategory(*category)
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(list)
		return 0
	}
	for _, s := range list {
		fmt.Fprintf(stdout, "%s [%s]\n  %s\n", s.Name, strings.Join(s.Categories, ","), s.Description)
	}
	return 0
}

func runSkillInfo(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("skill info", flag.ContinueOnError)
	fs.SetOutput(stderr)
	skillsDir := fs.String("skills-dir", defaultSkillsDir(), "技能目录路径")
	catalogPath := fs.String("catalog", os.Getenv("SKILL_SEARCH_CATALOG"), "catalog.json 路径")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cat, err := skills.Load(*skillsDir, *catalogPath)
	if err != nil || cat == nil {
		fmt.Fprintln(stderr, "未找到技能目录:", err)
		return 1
	}
	sys := skills.BuildRouterSystem(cat.Skills)
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]any{
		"count":               cat.Count,
		"source_dir":          cat.SourceDir,
		"system_prompt_bytes": len(sys),
		"categories":          cat.CategorySummary(),
	})
	return 0
}

func runSkillSearch(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("skill search", flag.ContinueOnError)
	fs.SetOutput(stderr)
	skillsDir := fs.String("skills-dir", defaultSkillsDir(), "技能目录路径")
	catalogPath := fs.String("catalog", os.Getenv("SKILL_SEARCH_CATALOG"), "catalog.json 路径")
	top := fs.Int("top", 5, "返回条数")
	localOnly := fs.Bool("local", false, "仅使用本地双语 BM25")
	asJSON := fs.Bool("json", false, "JSON 输出")
	cfgFlag := fs.String("config", "", "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	q := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if q == "" {
		fmt.Fprintln(stderr, "请提供检索词")
		return 2
	}
	cat, err := skills.Load(*skillsDir, *catalogPath)
	if err != nil || cat == nil {
		fmt.Fprintln(stderr, "未找到技能目录:", err)
		return 1
	}
	var hits []skills.Hit
	fallback := true
	if !*localOnly {
		cfg, loadErr := config.Load(*cfgFlag)
		if loadErr == nil && cfg.LLM.APIKey != "" && cfg.LLM.BaseURL != "" && cfg.LLM.Model != "" {
			cli := llm.NewClient(llm.Config{BaseURL: cfg.LLM.BaseURL, APIKey: cfg.LLM.APIKey, Model: cfg.LLM.Model})
			raw, routeErr := skills.RequestRoute(ctx, cli, cat.Skills, q, *top)
			if routeErr != nil {
				fmt.Fprintf(stderr, "skill search: chat failed (%v), falling back to local BM25\n", routeErr)
			} else if hits, err = skills.ParseRouterJSON(raw, cat.Skills, *top); err != nil {
				fmt.Fprintf(stderr, "skill search: router JSON error (%v), falling back to local BM25\n", err)
			} else {
				fallback = false
			}
		}
	}
	if fallback {
		hits = skills.SearchBM25(cat.Skills, q, *top)
	}
	if *asJSON {
		if hits == nil {
			hits = []skills.Hit{}
		}
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(hits)
		return 0
	}
	if len(hits) == 0 {
		fmt.Fprintln(stdout, "(no matching skills)")
		return 0
	}
	for i, h := range hits {
		path := cat.SkillFilePath(skills.Skill{Name: h.Name, Path: h.Path})
		fmt.Fprintf(stdout, "#%d %s [%s] (%s%s) -> %s\n  %s\n", i+1, h.Name, strings.Join(h.Categories, ","), h.Source, func() string {
			if h.Reason != "" {
				return ": " + h.Reason
			}
			if h.Score > 0 {
				return fmt.Sprintf(": %.3f", h.Score)
			}
			return ""
		}(), path, h.Description)
	}
	return 0
}
