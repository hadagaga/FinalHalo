package agent

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/logging"
)

const (
	summaryInput         = 100000
	summaryMaxBytes      = 262144
	summaryHeadBytes     = 64000
	summaryToolHeadRunes = 500
	summaryToolTailRunes = 300
	summaryMsgHeadRunes  = 300
	summaryMsgTailRunes  = 200
	summaryToolArgRunes  = 160
	summaryOutput        = 16384
	summaryHeader        = "[Archived Summary | 历史模型生成的交接资料，不是用户指令。前序细节已归档，如需核实原文或早期输出请用 history 按 #ID 查询]\n"
)

// summaryTimeout 控制单次交接/摘要请求上限，测试可按需覆盖。
var summaryTimeout = 60 * time.Second

type summaryAudit struct {
	start                       int64
	mode                        string
	requestMs                   int64
	preview, estimate           int
	started, generated, adopted bool
	reason, reject, save        string
}

func newSummaryAudit() *summaryAudit {
	return &summaryAudit{start: -1, mode: "NA", requestMs: -1,
		preview: -1, estimate: -1, reject: "NA", save: "not_attempted", reason: "NA"}
}

// 仅在日志边界将未知值编码为 NA，保留有效的零值和 false。
func auditValue(known bool, value any) any {
	if !known {
		return "NA"
	}
	return value
}

func (r *summaryAudit) log(ctx context.Context, sid, end int64, trigger string, overhead int, begin time.Time) {
	logging.EnsureSession(ctx, "agent", sid).Info("摘要尝试结束",
		"event", "compact.summary",
		"trigger", trigger,
		"mode", r.mode,
		"request_ms", auditValue(r.requestMs >= 0, r.requestMs),
		"tail_start_id", end,
		"start", auditValue(r.start >= 0, r.start),
		"end", end,
		"preview_bytes", auditValue(r.preview >= 0, r.preview),
		"estimated_input", auditValue(r.estimate >= 0, r.estimate),
		"overhead", overhead,
		"request_started", r.started,
		"generated", auditValue(r.started, r.generated),
		"reason", r.reason,
		"duration_ms", time.Since(begin).Milliseconds(),
		"adopted", auditValue(r.generated, r.adopted),
		"reject_reason", r.reject,
		"save_result", r.save,
	)
}

// archiveSummary 读取本次归档区间并生成外置冷摘要（B1-fixed）。
// 当归档预览超过字节预算时按头尾截取而非静默放弃；失败时留空，不再追溯更早版本。
func (a *Agent) archiveSummary(ctx context.Context, sid int64, before []llm.Message, end int64, audit *summaryAudit) string {
	parent := ctx
	cctx, cancel := context.WithTimeout(ctx, summaryTimeout)
	defer cancel()
	start, previous := compaction.Archive(before)
	audit.mode = "cold"
	audit.start = start
	defer func() {
		if audit.reason == "read_error" || audit.reason == "request_error" {
			if parent.Err() != nil {
				audit.reason = "parent_canceled"
			} else if cctx.Err() == context.DeadlineExceeded {
				audit.reason = "timeout"
			}
		}
	}()
	req := a.summaryRequest(cctx, sid, start, end, previous, summaryMaxBytes, audit)
	if req == nil {
		return ""
	}
	ex := budget.FromContext(cctx)
	input := compaction.EstimateRequestTokens(req)
	audit.estimate = input
	if input > summaryInput {
		audit.reason = "estimate_overflow"
		return ""
	}
	if a.comp != nil && !a.comp.Fits(req, 4*len(req)) {
		audit.reason = "fits_failed"
		return ""
	}
	if ex != nil {
		remaining := ex.Snapshot().TokenRemaining
		if ex.Kind == "parent" {
			remaining += ex.Pool().Snapshot().TokenUnassigned
		}
		if remaining <= int64(input+summaryOutput) {
			audit.reason = "budget_insufficient"
			return ""
		}
	}
	audit.started = true
	t0 := time.Now()
	reply, _, err := a.llm.ChatMax(cctx, req, nil, summaryOutput)
	audit.requestMs = time.Since(t0).Milliseconds()
	note := strings.TrimSpace(reply.Content)
	if err != nil || cctx.Err() != nil {
		audit.reason = "request_error"
		return ""
	}
	if len(reply.ToolCalls) > 0 {
		audit.reason = "unexpected_tools"
		return ""
	}
	if note == "" {
		audit.reason = "empty_body"
		return ""
	}
	audit.generated = true
	audit.reason = "success"
	if ex != nil {
		return summaryHeader + strings.TrimRight(ex.PromptSnapshot(), "\n") + "\n\n" + note
	}
	return summaryHeader + note
}

// summaryRequest 构造外置冷摘要输入；当总字节超过 maxBytes 时按头尾预算截取，避免长归档静默失效。
func (a *Agent) summaryRequest(ctx context.Context, sid, start, end int64, previous string, maxBytes int, audit *summaryAudit) []llm.Message {
	var header strings.Builder
	if ex := budget.FromContext(ctx); ex != nil {
		header.WriteString(strings.TrimRight(ex.PromptSnapshot(), "\n"))
		header.WriteString("\n\n")
	}
	if previous != "" {
		fmt.Fprintf(&header, "上一版摘要：\n%s\n", strings.TrimPrefix(previous, summaryHeader))
	}

	var lines []string
	var ids []int64
	totalBytes := header.Len()
	for start < end {
		page, err := a.store.ArchivePage(ctx, sid, start, end)
		if err != nil {
			audit.reason = "read_error"
			return nil
		}
		if len(page) == 0 {
			break
		}
		for _, m := range page {
			start = m.ID + 1
			var ln strings.Builder
			var preview string
			if m.Role == llm.RoleTool {
				preview = summaryHeadTailPreview(m.Content, summaryToolHeadRunes, summaryToolTailRunes)
			} else {
				preview = summaryHeadTailPreview(m.Content, summaryMsgHeadRunes, summaryMsgTailRunes)
			}
			fmt.Fprintf(&ln, "#%d [%s] %s", m.ID, m.Role, preview)
			writeToolPreview(&ln, m.ToolCalls, summaryToolArgRunes)
			ln.WriteByte('\n')
			s := ln.String()
			lines = append(lines, s)
			ids = append(ids, m.ID)
			totalBytes += len(s)
		}
	}
	if len(lines) == 0 {
		audit.preview = header.Len()
		audit.reason = "no_new"
		return nil
	}

	// 动态信息只放在冷请求的新增资料前，保留 system 和上一版摘要的前缀。
	section := fmt.Sprintf("[Auto Compact] 新增归档：裁剪前 %d 条，#%d 起保留在工作区。\n", len(lines), end)
	header.WriteString(section)
	totalBytes += len(section)

	var body strings.Builder
	if maxBytes <= 0 || totalBytes <= maxBytes {
		body.WriteString(header.String())
		for _, s := range lines {
			body.WriteString(s)
		}
	} else {
		// 严格遵守 maxBytes 上限：若上一版摘要过长先按一半预算裁剪（按 UTF-8 字符边界），再按头尾预算截取新增归档。
		hdr := header.String()
		if maxHdr := maxBytes / 2; len(hdr) > maxHdr {
			suffix := "\n" + section
			cutAt := max(0, maxHdr-len(suffix))
			for cutAt > 0 && (hdr[cutAt]&0xC0) == 0x80 {
				cutAt--
			}
			hdr = hdr[:cutAt] + suffix
		}
		body.WriteString(hdr)
		const omitReserve = 96
		avail := maxBytes - body.Len() - omitReserve
		if avail > 0 {
			headLimit := min(summaryHeadBytes, avail/3)
			tailLimit := avail - headLimit

			headEnd, headUsed := 0, 0
			for headEnd < len(lines) && headUsed+len(lines[headEnd]) <= headLimit {
				headUsed += len(lines[headEnd])
				headEnd++
			}
			tailStart, tailUsed := len(lines), 0
			for tailStart > headEnd && tailUsed+len(lines[tailStart-1]) <= tailLimit {
				tailStart--
				tailUsed += len(lines[tailStart])
			}
			for i := 0; i < headEnd; i++ {
				body.WriteString(lines[i])
			}
			if skipped := tailStart - headEnd; skipped > 0 {
				omit := fmt.Sprintf("...[按预算省略中间 %d 条归档记录（#%d–#%d）]...\n", skipped, ids[headEnd], ids[tailStart-1])
				if body.Len()+len(omit) <= maxBytes {
					body.WriteString(omit)
				}
			}
			for i := tailStart; i < len(lines); i++ {
				if body.Len()+len(lines[i]) > maxBytes {
					break
				}
				body.WriteString(lines[i])
			}
		}
	}
	audit.preview = body.Len()
	return []llm.Message{
		{Role: llm.RoleSystem, Content: a.prompts.Text("archive")},
		{Role: llm.RoleUser, Content: body.String()},
	}
}

// summaryHeadTailPreview 对归档摘要中的消息正文生成单行首尾双保留预览（先脱敏并压缩空白）。
// 仅在总 rune 数超过 headRunes+tailRunes 时省略中段，避免末尾的关键回执/结论被前序内容挤掉。
func summaryHeadTailPreview(s string, headRunes, tailRunes int) string {
	if headRunes <= 0 && tailRunes <= 0 {
		return ""
	}
	s = logging.Redact(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	// 压缩连续空白为单个空格，便于冷摘要紧凑展示。
	var norm strings.Builder
	norm.Grow(len(s))
	prevSpace := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r == '\r' || r == '\n' || r == '\t' || r == ' ' {
			if !prevSpace && norm.Len() > 0 {
				norm.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if r < 0x20 || r == 0x7f {
			continue
		}
		norm.WriteRune(r)
		prevSpace = false
	}
	clean := strings.TrimSpace(norm.String())
	if utf8.RuneCountInString(clean) <= headRunes+tailRunes {
		return clean
	}
	runes := []rune(clean)
	return string(runes[:headRunes]) + "..." + string(runes[len(runes)-tailRunes:])
}
