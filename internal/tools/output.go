package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const maxArchiveBytes = 512 << 20

// 每个流独占一个 writer 和归档额度。保留足够的字节以容纳多字节字符。
type processOutput struct {
	ctx         context.Context
	sessionID   int64
	limit, size int
	head, tail  bytes.Buffer
	diskLeft    int
	file        *os.File
	ref         string
	incomplete  bool
}

func (o *processOutput) Write(p []byte) (int, error) {
	n := len(p)
	o.size += n
	capacity := o.limit * utf8.UTFMax
	if o.size <= capacity {
		return o.head.Write(p)
	}
	if o.size-n <= capacity {
		o.startArchive()
		o.spill(o.head.Bytes())
		o.keepTail(o.head.Bytes())
		o.head.Write(p[:capacity-o.head.Len()])
	}
	o.spill(p)
	o.keepTail(p)
	return n, nil // 归档错误不应使子进程收到断管信号
}

func (o *processOutput) keepTail(p []byte) {
	capacity := o.limit * utf8.UTFMax
	if len(p) >= capacity {
		o.tail.Reset()
		p = p[len(p)-capacity:]
	}
	o.tail.Next(max(0, o.tail.Len()+len(p)-capacity))
	o.tail.Write(p)
}

func (o *processOutput) startArchive() {
	ps := ResolvePathsCtx(o.ctx, o.sessionID)
	root := ps.Session
	if root == "" {
		root = ps.Data
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		o.incomplete = true
		return
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		o.incomplete = true
		return
	}
	defer dir.Close()
	folder := "history/outputs"
	if o.sessionID <= 0 {
		folder = "outputs"
	}
	if err := dir.MkdirAll(folder, 0700); err != nil {
		o.incomplete = true
		return
	}
	name := folder + "/" + rand.Text()[:16] + ".txt"
	f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		o.incomplete = true
		return
	}
	o.file = f
	o.ref = name
	if o.sessionID <= 0 {
		o.ref = filepath.Join(root, name)
		if cwd, err := os.Getwd(); err == nil {
			if rel, err := filepath.Rel(cwd, o.ref); err == nil && len(rel) < len(o.ref) {
				o.ref = rel
			}
		}
	}
}

func (o *processOutput) spill(p []byte) {
	if o.incomplete || len(p) == 0 {
		return
	}
	n, err := o.file.Write(p[:min(len(p), o.diskLeft)])
	o.diskLeft -= n
	o.incomplete = err != nil || n < len(p)
}

func (o *processOutput) finish() Result {
	head := []rune(o.head.String())
	tail := head
	if o.size == o.head.Len() {
		if len(head) <= o.limit {
			return Result{Output: string(head), rawBytes: o.size}
		}
		o.startArchive()
		o.spill(o.head.Bytes())
	} else {
		tail = []rune(o.tail.String())
	}
	if o.file != nil && o.file.Close() != nil {
		o.incomplete = true
	}
	status := "完整"
	if o.incomplete {
		status = "不完整"
	}
	hint := "read_file 分页读全文，history 仅有预览"
	if o.incomplete {
		hint = "read_file 仅可读已保存部分，history 仅有预览"
	}
	marker := fmt.Sprintf("\n[字符已截断，归档%s %s][%s]\n", status, o.ref, hint)
	if utf8.RuneCountInString(marker)+2 > o.limit {
		marker = fmt.Sprintf("\n[字符已截断，归档%s %s]\n", status, o.ref)
	}
	if o.ref == "" {
		marker = "\n[字符已截断，归档不完整，未生成文件，history 仅有预览]\n"
	}
	if utf8.RuneCountInString(marker) > o.limit {
		return Result{Output: marker, Truncated: true, rawBytes: o.size}
	}
	return Result{Output: headTail(head, tail, o.limit, marker), Truncated: true, rawBytes: o.size}
}

func headTail(head, tail []rune, limit int, marker string) string {
	available := limit - utf8.RuneCountInString(marker)
	if available < 0 {
		return string(head[:limit-1]) + "…"
	}
	return string(head[:available/2]) + marker + string(tail[len(tail)-(available+1)/2:])
}

// 两个流分别限长。退出状态、分区标题和无法再缩短的归档引用必须可见。
func formatExecResult(code int, reason string, stdout, stderr Result) Result {
	r := Result{Error: reason, rawBytes: stdout.rawBytes + stderr.rawBytes, bounded: true, Truncated: stdout.Truncated || stderr.Truncated}
	var b strings.Builder
	if reason != "" {
		b.WriteString("ERROR: ")
	}
	fmt.Fprintf(&b, "[exit_code=%d]", code)
	if reason != "" {
		b.WriteString(" " + reason)
	}
	if stdout.Output != "" {
		b.WriteString("\n[stdout]\n")
		b.WriteString(stdout.Output)
	}
	if stderr.Output != "" {
		b.WriteString("\n[stderr]\n")
		b.WriteString(stderr.Output)
	}
	r.Output = b.String()
	return r
}
