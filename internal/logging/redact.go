package logging

import (
	"regexp"
	"sync/atomic"
)

// Redactor 定义日志脱敏器接口，作为统一脱敏入口，便于后续热插拔或替换为成熟第三方脱敏库。
type Redactor interface {
	Redact(string) string
}

// RedactorFunc 函数式适配器，方便快速注册自定义脱敏实现。
type RedactorFunc func(string) string

// Redact 实现 Redactor 接口。
func (f RedactorFunc) Redact(s string) string {
	return f(s)
}

type redactorBox struct {
	r Redactor
}

var activeRedactor atomic.Pointer[redactorBox]

func init() {
	activeRedactor.Store(&redactorBox{r: defaultRedactor{}})
}

// SetRedactor 替换全局日志脱敏实现；传入 nil 时恢复默认脱敏规则。
func SetRedactor(r Redactor) {
	if r == nil {
		r = defaultRedactor{}
	}
	activeRedactor.Store(&redactorBox{r: r})
}

// Redact 统一日志脱敏入口，所有日志属性与预览文本均经由此函数清洗凭据。
func Redact(s string) string {
	if s == "" {
		return s
	}
	box := activeRedactor.Load()
	if box == nil || box.r == nil {
		return defaultRedactor{}.Redact(s)
	}
	return box.r.Redact(s)
}

type redactRule struct {
	re   *regexp.Regexp
	repl string
}

var defaultRedactRules = []redactRule{
	{re: regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`), repl: "[REDACTED:api_key]"},
	{re: regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/-]{16,}=*`), repl: "Bearer [REDACTED]"},
	{re: regexp.MustCompile(`(?i)(FINALHALO_API_KEY|OPENAI_API_KEY|API_KEY)\s*=\s*(?:"[^"]*"|'[^']*'|[^\s"'&;]+)`), repl: `$1=[REDACTED]`},
}

type defaultRedactor struct{}

func (defaultRedactor) Redact(s string) string {
	out := s
	for _, rule := range defaultRedactRules {
		out = rule.re.ReplaceAllString(out, rule.repl)
	}
	return out
}
