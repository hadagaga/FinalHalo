package logging

import (
	"regexp"
	"strings"
)

type redactRule struct {
	re       *regexp.Regexp
	repl     string
	requires string
}

const credentialName = "(?:FINALHALO_DB_KEY|FINALHALO_API_KEY|OPENAI_API_KEY|API_KEY)"

var credentialAttr = regexp.MustCompile("(?i)^" + credentialName + "$")

var defaultRedactRules = []redactRule{
	{re: regexp.MustCompile(`(?:sk-|pk-|ghp_|xoxb-)[A-Za-z0-9_-]{20,}|AKIA[A-Z0-9]{16}`), repl: "[REDACTED:api_key]"},
	{re: regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/-]{16,}=*`), repl: "Bearer [REDACTED]"},
	{requires: "=", re: regexp.MustCompile(`(?i)(` + credentialName + `)\s*=\s*(?:\\"(?:\\\\\\\\|\\\\\\"|\\\\[^"\\]|\\[^"\\]|[^"\\])*\\"|"(?:\\.|[^"\\])*"|'[^']*'|[^\s"'&;]+)`), repl: `$1=[REDACTED]`},
	{requires: "\"", re: regexp.MustCompile(`(?i)("` + credentialName + `"\s*:\s*)"(?:\\.|[^"\\])*"`), repl: `$1"[REDACTED]"`},
}

// Redact 清洗日志与预览中的凭据。
func Redact(s string) string {
	if s == "" {
		return s
	}
	for _, rule := range defaultRedactRules {
		if strings.Contains(s, rule.requires) {
			s = rule.re.ReplaceAllString(s, rule.repl)
		}
	}
	return s
}
