package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"strings"
	"unicode/utf8"

	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/logging"
	"github.com/hadagaga/FinalHalo/internal/tools"
)

type historyArgs struct {
	Action     string
	Query      string
	Before     int64
	Limit      int
	ID         int64
	Offset     int
	CharOffset int `json:"char_offset"`
}

func writeToolPreview(line *strings.Builder, calls []llm.ToolCall, argLimit int) {
	for _, tc := range calls {
		if tc.Function.Name != "history" {
			fmt.Fprintf(line, " %s(%s)", tc.Function.Name, logging.Preview(tc.Function.Arguments, argLimit))
		}
	}
}

func historyTool() llm.Tool {
	num := map[string]any{"type": "integer", "minimum": 1}
	return llm.Tool{Type: "function", Function: llm.ToolFunction{
		Name:        "history",
		Description: "浏览或按 query 搜索当前会话。每页最多扫描 256 条，before 为排他游标。expand 按 id 查阅历史正文，offset、char_offset 从 1 开始，limit 在展开时限制行数，查询时限制条数。",
		Parameters: map[string]any{
			"type": "object", "required": []string{"action"}, "additionalProperties": false,
			"properties": map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"list", "search", "expand"}},
				"query":  map[string]any{"type": "string"},
				"id":     num, "offset": num, "char_offset": num, "before": num, "limit": num,
			},
		},
	}}
}

func (a *Agent) history(ctx context.Context, sid int64, call llm.ToolCall, expanded map[int64]bool) tools.Result {
	var in historyArgs
	if err := json.Unmarshal([]byte(call.Function.Arguments), &in); err != nil || sid <= 0 {
		return tools.Failure("history", "历史请求无效")
	}
	if in.Limit < 0 || in.Before < 0 || in.Offset < 0 || in.CharOffset < 0 {
		return tools.Failure("history", "历史参数不能为负数")
	}
	if in.Action == "expand" {
		if in.ID <= 0 {
			return tools.Failure("history", "需要有效的消息 ID")
		}
		return a.expand(ctx, sid, in, expanded)
	}
	if in.Action == "list" {
		in.Query = ""
	} else if in.Action != "search" || in.Query == "" {
		return tools.Failure("history", "需要 list 或 search 与 query")
	}
	page, next, err := a.store.HistoryPage(ctx, sid, in.Before, in.Query, in.Limit)
	if err != nil {
		return tools.Failure("history", "历史查询失败")
	}
	// 按完整记录分页，不能在拼接后首尾截断而跳过中间的 ID。
	var out strings.Builder
	remaining := tools.OutputLimit()
	for i, m := range page {
		var line strings.Builder
		fmt.Fprintf(&line, "#%d %s | %s %s | %s", m.ID, m.CreatedAt, m.Role, m.Name, logging.Preview(m.Content, 160))
		writeToolPreview(&line, m.ToolCalls, 100)
		if m.Truncated {
			line.WriteString(" [truncated]")
		}
		text := line.String()
		reserve := 0
		if next > 0 || i+1 < len(page) {
			reserve = len(fmt.Sprintf("[next before=%d]", m.ID)) + 1
		}
		if utf8.RuneCountInString(text)+reserve > remaining {
			if i > 0 {
				next = page[i-1].ID
				break
			}
			if remaining-reserve < 24 {
				return tools.Failure("history", "max_tool_output 无法容纳消息 ID 和游标")
			}
			text = logging.Preview(text, remaining-reserve-1)
		}
		out.WriteString(text)
		out.WriteByte('\n')
		remaining -= utf8.RuneCountInString(text) + 1
	}
	if len(page) == 0 {
		out.WriteString("[本页无结果]\n")
	}
	if next > 0 {
		fmt.Fprintf(&out, "[next before=%d]", next)
	}
	return tools.Result{Output: strings.TrimSpace(out.String())}.LimitOutput()
}

// expand 只返回目标页，旧消息与已发送的其他页保持原样。
func (a *Agent) expand(ctx context.Context, sid int64, in historyArgs, expanded map[int64]bool) tools.Result {
	if expanded[in.ID] {
		return tools.Failure("history", "同一批次只能展开同一消息一次，请在下一轮续读")
	}
	group, err := a.store.HistoryGroup(ctx, sid, in.ID)
	if err != nil {
		return tools.Failure("history", "本会话中没有可展开的消息")
	}
	for _, m := range compaction.APIView(group) {
		if m.ID != in.ID {
			continue
		}
		body := m.Content
		if body == "" && len(m.ToolCalls) > 0 {
			var calls strings.Builder
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&calls, "%s(%s)\n", tc.Function.Name, tc.Function.Arguments)
			}
			body = calls.String()
		}
		head := fmt.Sprintf("[History #%d offset=%d char_offset=%d]\n", m.ID, max(1, in.Offset), max(1, in.CharOffset))
		page := tools.HistoryPage(ctx, logging.Redact(body), in.Offset, in.CharOffset, in.Limit, tools.OutputLimit()-len(head))
		if page.Error != "" {
			return tools.Failure("history", page.Error)
		}
		if expanded != nil {
			expanded[in.ID] = true
		}
		page.Output = head + page.Output
		return page
	}
	return tools.Failure("history", "历史消息配对不完整")
}
