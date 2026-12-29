package prompt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuiltins(t *testing.T) {
	all := All()
	if len(all) != 5 || Get("audit").Prompt == "" || !Get("audit").Once || !Get("audit").ToolCall || Get("judge").Prompt == "" || !Get("judge").Once || Get("judge").ToolCall {
		t.Fatalf("内置请求模式异常: %+v", all)
	}
	ctrl, ok := Lookup("controller")
	if !ok || ctrl.Once || ctrl.ToolCall || !ctrl.DisableSubagents || ctrl.Prompt == "" {
		t.Fatalf("controller 配置异常: ok=%v %+v", ok, ctrl)
	}
	sa, ok := Lookup("single_agent")
	if !ok || sa.Once || !sa.ToolCall || !sa.DisableSubagents || sa.Prompt == "" || strings.Contains(sa.Prompt, "agent(op=spawn)") {
		t.Fatalf("single_agent 配置异常: ok=%v %+v", ok, sa)
	}
	if _, ok := Lookup("unknown"); ok {
		t.Fatal("Lookup 不应将未知配置回退为存在")
	}
	delete(all, DefaultName)
	if Get("") != Get(DefaultName) || Get("unknown") != Get(DefaultName) {
		t.Fatal("默认提示回退异常")
	}
	d := Get("")
	if d.Once || !d.ToolCall || d.Prompt == "" {
		t.Fatalf("default 配置异常: %+v", d)
	}
	for _, want := range []string{"skill(op=search", "read_file", "agent(op=spawn)", "python3", "bash", "当前会话工作目录", "history", "需要交接或后续复用时"} {
		if !strings.Contains(d.Prompt, want) {
			t.Fatalf("default 提示词缺少 %q: %q", want, d.Prompt)
		}
	}
	if strings.Contains(d.Prompt, "RUN_RESULT") {
		t.Fatalf("default 提示词不应复述工具协议细节: %q", d.Prompt)
	}
}

func TestLoadOverridesFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "prompts.toml")
	content := `
default = "主代理定制提示词"
subagent = "子代理定制提示词"
archive = "   "
notice = "自定义检查点"
`
	if err := os.WriteFile(good, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadOverridesFile(good)
	if err != nil {
		t.Fatalf("LoadOverridesFile failed: %v", err)
	}
	if got.Text(DefaultName) != "主代理定制提示词" || got.Text("subagent") != "子代理定制提示词" || got.Text("notice") != "自定义检查点" {
		t.Fatalf("unexpected overrides: %+v", got)
	}
	if got.Text("archive") != Archive {
		t.Fatalf("blank archive should fallback to builtin")
	}

	badKey := filepath.Join(dir, "bad_key.toml")
	if err := os.WriteFile(badKey, []byte(`sub_agent = "typo"`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOverridesFile(badKey); err == nil || !strings.Contains(err.Error(), "未知提示词键") {
		t.Fatalf("expected unknown key error, got: %v", err)
	}

	badType := filepath.Join(dir, "bad_type.toml")
	if err := os.WriteFile(badType, []byte(`default = 123`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOverridesFile(badType); err == nil || !strings.Contains(err.Error(), "必须为字符串") {
		t.Fatalf("expected type error, got: %v", err)
	}

	if _, err := LoadOverridesFile(filepath.Join(dir, "missing.toml")); err == nil {
		t.Fatal("expected missing file error")
	}
}
