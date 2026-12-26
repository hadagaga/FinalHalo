package tools

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

func readHeader(total, start, end int) string {
	return fmt.Sprintf("[共 %d 行，显示 %d-%d 行]", total, start, end)
}

// 仅缓存一页。读完其余内容以准确统计总行数和起始行剩余字符数。
func readText(ctx context.Context, src io.Reader, start, pos, limit, budget int) Result {
	if pos < 1 {
		return Result{Error: "char_offset 必须从 1 开始"}
	}
	rd := bufio.NewReader(src)
	var page strings.Builder
	total, col, firstLen, kept := 0, 0, 0, 0

	for {
		if rd.Buffered() < utf8.UTFMax && ctx.Err() != nil {
			return Result{Error: ctx.Err().Error()}
		}
		// 收齐页面后按块计数，保留精确总行数及末行无换行符的语义。
		if total >= start && (kept >= budget || total-start+1 >= limit) {
			partial := col > 0
			for {
				if err := ctx.Err(); err != nil {
					return Result{Error: err.Error()}
				}
				part, err := rd.Peek(rd.Size())
				if len(part) > 0 {
					total += bytes.Count(part, []byte{'\n'})
					partial = part[len(part)-1] != '\n'
					_, _ = rd.Discard(len(part))
				}
				if err == io.EOF {
					break
				}
				if err != nil {
					return Result{Error: err.Error()}
				}
			}
			if partial {
				total++
			}
			break
		}
		if total+1 < start {
			part, err := rd.ReadSlice('\n')
			col += len(part)
			if err == bufio.ErrBufferFull {
				continue
			}
			if err != nil && err != io.EOF {
				return Result{Error: err.Error()}
			}
			if col > 0 {
				total++
			}
			col = 0
			if err == io.EOF {
				break
			}
			continue
		}
		ch, _, err := rd.ReadRune()
		if err == io.EOF {
			if col > 0 {
				total++
			}
			break
		}
		if err != nil {
			return Result{Error: err.Error()}
		}
		line := total + 1
		if ch != '\n' {
			col++
			if line == start {
				firstLen = col
			}
		}
		if line >= start && line-start < limit && kept < budget && (line > start || col >= pos || ch == '\n') {
			page.WriteRune(ch)
			kept++
		}
		if ch == '\n' {
			total++
			col = 0
		}
	}
	if total == 0 && start == 1 && pos == 1 {
		if budget < utf8.RuneCountInString("[共 0 行]") {
			return Result{Error: "max_tool_output 太小，无法容纳页头"}
		}
		return Result{Output: "[共 0 行]"}
	}
	if start > total {
		return Result{Error: fmt.Sprintf("offset 越界: 共 %d 行", total)}
	}
	if pos > max(1, firstLen) {
		return Result{Error: fmt.Sprintf("char_offset 越界: 第 %d 行共 %d 字符", start, firstLen)}
	}

	raw := page.String()
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	var body strings.Builder
	used, end := 0, start-1
	for i, line := range lines {
		number := start + i
		prefix := fmt.Sprintf("\n%6d\t", number)
		header := readHeader(total, start, number)
		space := budget - used - utf8.RuneCountInString(header) - utf8.RuneCountInString(prefix)
		size := utf8.RuneCountInString(line)
		if size > space {
			// 后续行放不下时停在上一完整行，下一请求按行号继续。
			if i > 0 {
				break
			}
			chars := []rune(line)
			remaining := firstLen - pos + 1
			for take := space; take > 0; {
				footer := fmt.Sprintf("\n[left %d characters, next char_offset=%d]", remaining-take, pos+take)
				available := space - utf8.RuneCountInString(footer)
				if take <= available {
					return Result{Output: header + prefix + string(chars[:take]) + footer, Truncated: true}
				}
				take = available
			}
			return Result{Error: "max_tool_output 太小，无法容纳行号、正文和续读提示"}
		}
		body.WriteString(prefix)
		body.WriteString(line)
		used += utf8.RuneCountInString(prefix) + size
		end = number
	}
	return Result{Output: readHeader(total, start, end) + body.String(), Truncated: end-start+1 < len(lines)}
}

// HistoryPage 沿用 read_file 的行和字符续读协议。短消息默认原样展示。
func HistoryPage(ctx context.Context, text string, offset, pos, limit, budget int) Result {
	if budget <= 0 {
		return Result{Error: "max_tool_output 太小，无法容纳历史页头"}
	}
	if offset == 0 && pos == 0 && limit == 0 && utf8.RuneCountInString(text) <= budget {
		return Result{Output: text}
	}
	if limit == 0 {
		limit = maxReadLines()
	}
	return readText(ctx, strings.NewReader(text), max(1, offset), max(1, pos), min(limit, maxReadLines()), budget)
}
