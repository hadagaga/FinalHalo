package skills

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/hadagaga/FinalHalo/internal/llm"
)

const routerSystemHeader = `你是技能检索路由器。仅从下方目录中选择与用户查询最相关的技能。
输出严格 JSON 数组（不要 Markdown 代码块、不要额外文字）：
[{"name":"<目录中的精确名称>","reason":"<15字内理由>"}]
规则：
1. 最多返回 user 中指定的 top 条，按相关度从高到低排序。
2. 仅使用下方 [SKILLS] 中真实存在的技能名称，不得编造或改写。
3. 若目录中确实没有相关技能，直接返回 []，严禁硬凑不相关的技能。

[SKILLS]
`

type routerItem struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// BuildRouterSystem 生成字节级固定的 system 前缀以最大化 Prompt Cache 命中。
func BuildRouterSystem(list []Skill) string {
	var b strings.Builder
	b.WriteString(routerSystemHeader)
	for _, s := range list {
		cats := "general"
		if len(s.Categories) > 0 {
			cats = strings.Join(s.Categories, ",")
		}
		fmt.Fprintf(&b, "%s [%s]: %s", s.Name, cats, s.Description)
		if len(s.Headings) > 0 {
			fmt.Fprintf(&b, " | sections: %s", strings.Join(s.Headings, "; "))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// RequestRoute 发出一次技能路由请求。调用方分别处理取消与解析失败。
func RequestRoute(ctx context.Context, client *llm.Client, list []Skill, query string, top int) (string, error) {
	ctx, cancel := context.WithTimeout(llm.WithThinking(ctx, "off"), 20*time.Second)
	defer cancel()
	reply, _, err := client.ChatMax(ctx, RouterMessages(list, query, top), nil, 512)
	return reply.Content, err
}

// RouterMessages 构造单次 Chat 路由请求消息。
func RouterMessages(list []Skill, query string, top int) []llm.Message {
	return []llm.Message{
		{Role: llm.RoleSystem, Content: BuildRouterSystem(list)},
		{Role: llm.RoleUser, Content: fmt.Sprintf("top=%d\nquery: %s", top, query)},
	}
}

var jsonFenceRe = regexp.MustCompile("(?s)```(?:json)?\\s*(\\[.*?\\])\\s*```")

// ParseRouterJSON 校验模型返回的 JSON 数组，过滤幻觉名称与重复项，并从本地目录回填元数据。
func ParseRouterJSON(raw string, list []Skill, top int) ([]Hit, error) {
	if top <= 0 {
		return nil, nil
	}
	s := strings.TrimSpace(raw)
	if m := jsonFenceRe.FindStringSubmatch(s); len(m) == 2 {
		s = m[1]
	} else if start := strings.IndexByte(s, '['); start >= 0 {
		if end := strings.LastIndexByte(s, ']'); end > start {
			s = s[start : end+1]
		}
	}
	var items []routerItem
	if err := json.Unmarshal([]byte(s), &items); err != nil {
		return nil, fmt.Errorf("invalid router JSON: %w", err)
	}
	byName := make(map[string]Skill, len(list))
	for _, sk := range list {
		byName[sk.Name] = sk
	}
	seen := make(map[string]bool, len(items))
	var hits []Hit
	for _, it := range items {
		name := strings.TrimSpace(it.Name)
		if name == "" || seen[name] {
			continue
		}
		sk, ok := byName[name]
		if !ok {
			continue
		}
		seen[name] = true
		hits = append(hits, Hit{
			Name:        sk.Name,
			Reason:      strings.TrimSpace(it.Reason),
			Source:      "chat",
			Categories:  sk.Categories,
			Description: sk.Description,
			Path:        sk.Path,
		})
		if len(hits) >= top {
			break
		}
	}
	return hits, nil
}
