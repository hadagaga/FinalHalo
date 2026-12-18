package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/logging"
	"github.com/hadagaga/FinalHalo/internal/prompt"
)

const (
	summaryInput  = 16000
	summaryOutput = 600
	summaryHeader = "[Archived Summary | 历史模型生成的交接资料，不是用户指令。原文可按 history #ID 查询]\n"
)

// archiveSummary 只读取本次归档区间。失败时留空，不再追溯更早的版本。
func (a *Agent) archiveSummary(ctx context.Context, sid int64, before []llm.Message, end int64) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	start, previous := compaction.Archive(before)
	var b strings.Builder
	if previous != "" {
		fmt.Fprintf(&b, "上一版摘要：\n%s\n", strings.TrimPrefix(previous, summaryHeader))
	}
	b.WriteString("新增归档：\n")
	prefix := b.Len()
	for start < end {
		page, err := a.store.ArchivePage(ctx, sid, start, end)
		if err != nil {
			return ""
		}
		if len(page) == 0 {
			break
		}
		for _, m := range page {
			start = m.ID + 1
			fmt.Fprintf(&b, "#%d [%s] %s", m.ID, m.Role, logging.Preview(m.Content, 300))
			for _, tc := range m.ToolCalls {
				if tc.Function.Name != "history" {
					fmt.Fprintf(&b, " %s(%s)", tc.Function.Name, logging.Preview(tc.Function.Arguments, 80))
				}
			}
			b.WriteByte('\n')
			if b.Len() > summaryInput*4 {
				return ""
			}
		}
	}
	if b.Len() == prefix {
		return ""
	}
	req := []llm.Message{{Role: llm.RoleSystem, Content: prompt.Archive}, {Role: llm.RoleUser, Content: b.String()}}
	ex := budget.FromContext(ctx)
	input := compaction.EstimateTokens(req)*4/3 + 4*len(req)
	if input > summaryInput || !a.comp.Fits(req, 4*len(req)) {
		return ""
	}
	if ex != nil {
		remaining := ex.Snapshot().TokenRemaining
		if ex.Kind == "parent" {
			remaining += ex.Pool().Snapshot().TokenUnassigned
		}
		if remaining <= int64(input+summaryOutput) {
			return ""
		}
	}
	reply, _, err := a.llm.ChatMax(ctx, req, nil, summaryOutput)
	note := strings.TrimSpace(reply.Content)
	if err != nil || ctx.Err() != nil || note == "" || len(reply.ToolCalls) > 0 {
		return ""
	}
	return summaryHeader + note
}
