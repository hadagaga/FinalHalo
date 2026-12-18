// Package logging 提供 FinalHalo 后端统一的结构化审计日志入口（基于标准库 log/slog）。
//
// 特性：
//   - 双路分发：控制台（stderr，text/json 可配）+ 可选 JSONL 审计日志文件；
//   - 统一 component / session / subagent 维度，便于测试回溯与线上故障定位；
//   - 提供零分配 TextStats 与 O(maxRunes) Preview，避免大文本输出刷爆日志。
package logging

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

// Config 日志初始化配置（对应 config.toml [log] 分块）。
type Config struct {
	Level          string // "debug" | "info" | "warn" | "error"，默认 "info"
	Format         string // "text" | "json"，控制台输出格式，默认 "text"
	File           string // 审计日志文件路径（JSONL 追加写入）；空或 "none"/"-" 表示不写文件
	DisableConsole bool   // 为 true 时不输出到 os.Stderr（TUI 模式下避免日志冲毁屏幕）
}

var (
	globalLogger atomic.Pointer[slog.Logger]

	fileMu    sync.Mutex
	auditFile *os.File
)

type ctxKey int

const (
	sessionKey ctxKey = iota + 1
	subagentKey
)

func init() {
	globalLogger.Store(newDefaultLogger())
}

func newDefaultLogger() *slog.Logger {
	h := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level:       slog.LevelInfo,
		ReplaceAttr: redactAttr,
	})
	return slog.New(h)
}

func redactAttr(_ []string, a slog.Attr) slog.Attr {
	switch a.Value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, Redact(a.Value.String()))
	case slog.KindAny:
		if err, ok := a.Value.Any().(error); ok && err != nil {
			return slog.String(a.Key, Redact(err.Error()))
		}
	}
	return a
}

// ParseLevel 解析日志级别字符串（大小写不敏感）。
func ParseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// Init 初始化全局日志：控制台写 os.Stderr，若 cfg.File 有效则同步追加写入 JSONL 文件。
// 若审计日志文件打开失败，自动降级为仅 stderr 并记录一条 WARN，同时返回错误供上层感知。
func Init(cfg Config) error {
	lvl := ParseLevel(cfg.Level)
	opts := &slog.HandlerOptions{Level: lvl, ReplaceAttr: redactAttr}

	var handlers []slog.Handler
	if !cfg.DisableConsole {
		var consoleHandler slog.Handler
		if strings.EqualFold(strings.TrimSpace(cfg.Format), "json") {
			consoleHandler = slog.NewJSONHandler(os.Stderr, opts)
		} else {
			consoleHandler = slog.NewTextHandler(os.Stderr, opts)
		}
		handlers = append(handlers, consoleHandler)
	}
	var openErr error
	var newFile *os.File

	fPath := strings.TrimSpace(cfg.File)
	if fPath != "" && !strings.EqualFold(fPath, "none") && fPath != "-" {
		if err := os.MkdirAll(filepath.Dir(fPath), 0o755); err != nil {
			openErr = fmt.Errorf("创建日志目录失败 %s: %w", filepath.Dir(fPath), err)
		} else {
			f, err := os.OpenFile(fPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				openErr = fmt.Errorf("打开审计日志文件失败 %s: %w", fPath, err)
			} else {
				newFile = f
				handlers = append(handlers, slog.NewJSONHandler(f, opts))
			}
		}
	}

	var rootHandler slog.Handler
	switch len(handlers) {
	case 0:
		rootHandler = slog.NewTextHandler(io.Discard, opts)
	case 1:
		rootHandler = handlers[0]
	default:
		rootHandler = multiHandler(handlers)
	}

	fileMu.Lock()
	oldFile := auditFile
	auditFile = newFile
	fileMu.Unlock()

	l := slog.New(rootHandler)
	globalLogger.Store(l)
	slog.SetDefault(l)

	if oldFile != nil && oldFile != newFile {
		_ = oldFile.Close()
	}
	if openErr != nil {
		l.Warn("审计日志文件不可用，已降级为仅控制台输出", "event", "log.file_open_failed", "file", fPath, "err", openErr)
	}
	return openErr
}

// Close 关闭当前打开的审计日志文件并重置句柄。可安全重复调用。
func Close() error {
	fileMu.Lock()
	f := auditFile
	auditFile = nil
	fileMu.Unlock()
	if f == nil {
		return nil
	}
	return f.Close()
}

// SetLogger 替换全局 logger（主要用于单测捕获或自定义输出）。
func SetLogger(l *slog.Logger) {
	if l == nil {
		l = newDefaultLogger()
	}
	globalLogger.Store(l)
	slog.SetDefault(l)
}

// L 返回绑定了 component 字段的统一结构化 logger。
func L(component string) *slog.Logger {
	l := globalLogger.Load()
	if l == nil {
		l = newDefaultLogger()
	}
	if component == "" {
		return l
	}
	return l.With(slog.String("component", component))
}

// WithSession 将 sessionID 与是否子代理标记写入 context，供下游链路透传。
func WithSession(ctx context.Context, sessionID int64, isSubagent bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if sessionID > 0 {
		ctx = context.WithValue(ctx, sessionKey, sessionID)
	}
	if isSubagent {
		ctx = context.WithValue(ctx, subagentKey, true)
	}
	return ctx
}

// SessionID 从 context 提取 sessionID（未设置返回 0）。
func SessionID(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}
	v, _ := ctx.Value(sessionKey).(int64)
	return v
}

// FromContext 返回带 component 以及上下文中的 session / subagent 字段的 logger。
func FromContext(ctx context.Context, component string) *slog.Logger {
	l := L(component)
	if ctx == nil {
		return l
	}
	if sid, _ := ctx.Value(sessionKey).(int64); sid > 0 {
		l = l.With(slog.Int64("session", sid))
	}
	if sub, _ := ctx.Value(subagentKey).(bool); sub {
		l = l.With(slog.Bool("subagent", true))
	}
	return l
}

// EnsureSession 返回一个确保带有 session 字段的 logger（优先 ctx，缺失则使用 fallbackSID）。
func EnsureSession(ctx context.Context, component string, fallbackSID int64) *slog.Logger {
	l := FromContext(ctx, component)
	if SessionID(ctx) <= 0 && fallbackSID > 0 {
		l = l.With(slog.Int64("session", fallbackSID))
	}
	return l
}

// Preview 提取适合写入结构化日志的单行短预览：压缩空白符，按 rune 截断至 maxRunes（O(maxRunes)）。
func Preview(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	s = Redact(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(s), maxRunes*3))
	runes := 0
	prevSpace := false
	truncated := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r == '\r' || r == '\n' || r == '\t' || r == ' ' {
			if !prevSpace && b.Len() > 0 {
				if runes >= maxRunes {
					truncated = true
					break
				}
				b.WriteByte(' ')
				runes++
				prevSpace = true
			}
			continue
		}
		if r < 0x20 || r == 0x7f {
			continue
		}
		if runes >= maxRunes {
			truncated = true
			break
		}
		b.WriteRune(r)
		runes++
		prevSpace = false
	}
	out := strings.TrimSpace(b.String())
	if truncated {
		return out + "..."
	}
	return out
}

// TextStats 零分配统计文本的总字节数、行数及最长单行字节数。
func TextStats(s string) (bytesCount, lines, maxLineBytes int) {
	bytesCount = len(s)
	if bytesCount == 0 {
		return 0, 0, 0
	}
	trimmed := strings.TrimRight(s, "\n")
	if trimmed == "" {
		return bytesCount, strings.Count(s, "\n"), 0
	}
	start := 0
	for {
		lines++
		idx := strings.IndexByte(trimmed[start:], '\n')
		if idx < 0 {
			if n := len(trimmed) - start; n > maxLineBytes {
				maxLineBytes = n
			}
			break
		}
		if idx > maxLineBytes {
			maxLineBytes = idx
		}
		start += idx + 1
	}
	return bytesCount, lines, maxLineBytes
}

// multiHandler 将同一条日志同时分发给多个 slog.Handler（console + JSONL file）。
type multiHandler []slog.Handler

func (m multiHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range m {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (m multiHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range m {
		if h.Enabled(ctx, r.Level) {
			if err := h.Handle(ctx, r.Clone()); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (m multiHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := make(multiHandler, len(m))
	for i, h := range m {
		next[i] = h.WithAttrs(attrs)
	}
	return next
}

func (m multiHandler) WithGroup(name string) slog.Handler {
	next := make(multiHandler, len(m))
	for i, h := range m {
		next[i] = h.WithGroup(name)
	}
	return next
}

// WriterLogger 构造写入指定 io.Writer 的 JSON logger，便于外部测试捕获。
func WriterLogger(w io.Writer, level string) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level:       ParseLevel(level),
		ReplaceAttr: redactAttr,
	}))
}
