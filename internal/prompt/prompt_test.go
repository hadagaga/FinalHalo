package prompt

import (
	"strings"
	"testing"
)

func TestBuiltins(t *testing.T) {
	all := All()
	if len(all) != 3 || Get("audit").Prompt == "" || !Get("audit").Once || !Get("audit").ToolCall || Get("judge").Prompt == "" || !Get("judge").Once || Get("judge").ToolCall {
		t.Fatalf("内置请求模式异常: %+v", all)
	}
	delete(all, DefaultName)
	if Get("") != Get(DefaultName) || Get("unknown") != Get(DefaultName) {
		t.Fatal("默认提示回退异常")
	}
	d := Get("")
	if d.Once || !d.ToolCall || d.Prompt == "" {
		t.Fatalf("default 配置异常: %+v", d)
	}
	for _, want := range []string{"skills-manager-cli", "read_file", "write_file", "python3", "bash", "当前会话工作目录", "history", "需要交接或后续复用时"} {
		if !strings.Contains(d.Prompt, want) {
			t.Fatalf("default 提示词缺少 %q: %q", want, d.Prompt)
		}
	}
	if strings.Contains(d.Prompt, "RUN_RESULT") {
		t.Fatalf("default 提示词不应复述工具协议细节: %q", d.Prompt)
	}
}
