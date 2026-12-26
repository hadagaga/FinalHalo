package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/logging"
	"github.com/hadagaga/FinalHalo/internal/skills"
	"github.com/hadagaga/FinalHalo/internal/tools"
)

const (
	skillDefaultTop = 5
	skillMaxTop     = 20
)

type skillArgs struct {
	Op       string `json:"op"`
	Query    string `json:"query"`
	Category string `json:"category"`
	Top      int    `json:"top"`
}

func skillTool() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        "skill",
			Description: "检索或列举本地技能目录（返回 SKILL.md 绝对路径）。op=search 按单意图中文或英文描述语义检索 Top-K（库中无相关技能返回空）；op=list 按 category 列举。命中后用 read_file 读取返回的 SKILL.md 路径（正文中的相对路径按该文件所在目录解析）。",
			Parameters: map[string]any{
				"type":                 "object",
				"required":             []string{"op"},
				"additionalProperties": false,
				"properties": map[string]any{
					"op":       map[string]any{"type": "string", "enum": []string{"search", "list"}},
					"query":    map[string]any{"type": "string", "description": "op=search 的单意图检索描述（中文或英文）"},
					"category": map[string]any{"type": "string", "description": "op=list 的分类过滤（留空列举全部名称与路径）"},
					"top":      map[string]any{"type": "integer", "minimum": 1, "maximum": skillMaxTop},
				},
			},
		},
	}
}

func loadSessionSkills(sessionID int64) *skills.Catalog {
	cat, err := skills.LoadCached(tools.ResolvePaths(sessionID).Skills)
	if err != nil {
		logging.L("agent").Warn("加载本地技能目录失败", "event", "skills.load_error", "err", err)
		return nil
	}
	return cat
}

func (a *Agent) skill(ctx context.Context, sessionID int64, call llm.ToolCall) tools.Result {
	var in skillArgs
	if err := json.Unmarshal([]byte(call.Function.Arguments), &in); err != nil {
		return tools.Failure("skill", "技能参数 JSON 无效")
	}
	cat := loadSessionSkills(sessionID)
	if cat == nil || len(cat.Skills) == 0 {
		return tools.Failure("skill", "本地未检测到可用技能目录")
	}

	switch in.Op {
	case "search":
		q := strings.TrimSpace(in.Query)
		if q == "" {
			return tools.Failure("skill", "op=search 需要非空 query")
		}
		top := in.Top
		if top <= 0 {
			top = skillDefaultTop
		} else if top > skillMaxTop {
			top = skillMaxTop
		}
		var (
			hits     []skills.Hit
			fallback bool
			fbReason string
		)
		if a.llm != nil {
			raw, err := skills.RequestRoute(ctx, a.llm, cat.Skills, q, top)
			if err != nil {
				if ctx.Err() != nil {
					return tools.Failure("skill", "CANCELED: 任务已取消或超时")
				}
				fallback = true
				fbReason = logging.Preview(err.Error(), 120)
			} else if parsed, perr := skills.ParseRouterJSON(raw, cat.Skills, top); perr != nil {
				fallback = true
				fbReason = logging.Preview(perr.Error(), 120)
			} else {
				hits = parsed
			}
		} else {
			fallback = true
			fbReason = "llm_unavailable"
		}
		if fallback {
			logging.FromContext(ctx, "agent").Warn("技能路由降级为本地 BM25", "event", "skills.search_fallback", "reason", fbReason)
			hits = skills.SearchBM25(cat.Skills, q, top)
		}
		return formatSkillHits(cat, hits, fallback).LimitOutput()

	case "list":
		list := cat.FilterByCategory(in.Category)
		if len(list) == 0 {
			return tools.Result{Output: fmt.Sprintf("分类 %q 下无技能", strings.TrimSpace(in.Category))}
		}
		var b strings.Builder
		if strings.TrimSpace(in.Category) == "" {
			fmt.Fprintf(&b, "共 %d 个技能（可传 category 过滤；用 read_file 读取对应路径）：\n", len(list))
			for _, s := range list {
				cats := strings.Join(s.Categories, ",")
				path := cat.SkillFilePath(s)
				if cats != "" {
					fmt.Fprintf(&b, "- %s [%s] -> %s\n", s.Name, cats, path)
				} else {
					fmt.Fprintf(&b, "- %s -> %s\n", s.Name, path)
				}
			}
		} else {
			fmt.Fprintf(&b, "分类 %s（%d 个；用 read_file 读取对应路径）：\n", strings.TrimSpace(in.Category), len(list))
			for _, s := range list {
				fmt.Fprintf(&b, "- %s -> %s\n  %s\n", s.Name, cat.SkillFilePath(s), s.Description)
			}
		}
		return tools.Result{Output: strings.TrimRight(b.String(), "\n")}.LimitOutput()

	default:
		return tools.Failure("skill", fmt.Sprintf("未知 op %q（支持 search/list；读取请用 read_file）", in.Op))
	}
}

func formatSkillHits(cat *skills.Catalog, hits []skills.Hit, fallback bool) tools.Result {
	var b strings.Builder
	if fallback {
		b.WriteString("[source=bm25 fallback]\n")
	}
	if len(hits) == 0 {
		b.WriteString("未找到相关技能（精确标识符可改用 bash + rg/grep 搜技能目录）。")
		return tools.Result{Output: b.String()}
	}
	b.WriteString("（用 read_file 读取对应 SKILL.md，正文相对路径按该文件所在目录解析）\n")
	for i, h := range hits {
		cats := ""
		if len(h.Categories) > 0 {
			cats = " [" + strings.Join(h.Categories, ",") + "]"
		}
		meta := ""
		if h.Source == "bm25" {
			meta = fmt.Sprintf("  score=%.3f", h.Score)
		} else if h.Reason != "" {
			meta = "  (" + h.Reason + ")"
		}
		sk := skills.Skill{Name: h.Name, Path: h.Path}
		fmt.Fprintf(&b, "#%d %s%s%s -> %s\n   %s\n", i+1, h.Name, cats, meta, cat.SkillFilePath(sk), h.Description)
	}
	return tools.Result{Output: strings.TrimRight(b.String(), "\n")}
}
