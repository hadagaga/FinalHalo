package logging

import "regexp"

type redactRule struct {
	re   *regexp.Regexp
	repl string
}

var defaultRedactRules = []redactRule{
	{re: regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`), repl: "[REDACTED:api_key]"},
	{re: regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/-]{16,}=*`), repl: "Bearer [REDACTED]"},
	{re: regexp.MustCompile(`(?i)(FINALHALO_API_KEY|OPENAI_API_KEY|API_KEY)\s*=\s*(?:"[^"]*"|'[^']*'|[^\s"'&;]+)`), repl: `$1=[REDACTED]`},
}

// Redact 清洗日志与预览中的凭据。
func Redact(s string) string {
	if s == "" {
		return s
	}
	for _, rule := range defaultRedactRules {
		s = rule.re.ReplaceAllString(s, rule.repl)
	}
	return s
}
