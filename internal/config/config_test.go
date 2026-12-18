package config

import (
	"os"
	"path/filepath"
	"testing"
)

func clearConfigEnv(t *testing.T) {
	t.Helper()
	keys := []string{
		"FINALHALO_CONFIG", "FINALHALO_MICRO_MODE",
		"FINALHALO_BASE_URL", "FINALHALO_API_KEY", "FINALHALO_MODEL", "FINALHALO_LLM_TIMEOUT",
		"FINALHALO_CONTEXT_WINDOW", "FINALHALO_MAX_OUTPUT_TOKENS", "FINALHALO_KEEP_RECENT",
		"FINALHALO_DATA_DIR", "FINALHALO_MEMORY_DIR", "FINALHALO_TOOL_DIR", "FINALHALO_SKILLS_DIR",
		"FINALHALO_DB",
		"FINALHALO_MAX_TOOL_OUTPUT", "FINALHALO_EXEC_TIMEOUT", "FINALHALO_MAX_READ_LINES",
		"FINALHALO_MAX_SUBAGENTS",
		"FINALHALO_ROOT_TOKENS", "FINALHALO_ROOT_SECONDS", "FINALHALO_PARENT_TOKEN_RESERVE", "FINALHALO_DEFAULT_LEASE_TOKENS", "FINALHALO_DEFAULT_LEASE_SECONDS",
		"FINALHALO_LOG_LEVEL", "FINALHALO_LOG_FORMAT", "FINALHALO_LOG_FILE",
	}
	for _, k := range keys {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
}

func TestSectionedTOMLLoadAndEnvPriority(t *testing.T) {
	clearConfigEnv(t)

	dir := t.TempDir()
	tomlPath := filepath.Join(dir, "config.toml")
	err := os.WriteFile(tomlPath, []byte(`
[llm]
base_url = "http://file-endpoint/v1"
api_key  = "file-key"
model    = "file-model"
timeout  = 120


[context]
context_window    = 128000
max_output_tokens = 4096
keep_recent       = 6

[paths]
data_dir   = "rel-data"
skills_dir = "rel-skills"

[tools]
max_tool_output = 12345
exec_timeout    = 45
max_read_lines  = 500

[subagent]
max_concurrent      = 4
[exploration]
root_tokens = 10000
root_seconds = 60
`), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	c, err := Load(tomlPath)
	if err != nil {
		t.Fatalf("Load 失败: %v", err)
	}
	if c.LLM.BaseURL != "http://file-endpoint/v1" || c.LLM.APIKey != "file-key" || c.LLM.Model != "file-model" || c.LLM.Timeout != 120 {
		t.Fatalf("[llm] 未加载: %+v", c.LLM)
	}
	if c.Context.ContextWindow != 128000 || c.Context.MaxOutputTokens != 4096 || c.Context.KeepRecent != 6 {
		t.Fatalf("[context] 未加载: %+v", c.Context)
	}
	if c.Exploration.RootTokens != 10000 || c.Exploration.RootSeconds != 60 || c.Exploration.ParentTokenReserve != 1000 {
		t.Fatalf("预算配置异常: %+v", c.Exploration)
	}
	if c.Tools.MaxToolOutput != 12345 || c.Tools.ExecTimeout != 45 || c.Tools.MaxReadLines != 500 {
		t.Fatalf("[tools] 未加载: %+v", c.Tools)
	}
	if c.Subagent.MaxConcurrent != 4 {
		t.Fatalf("[subagent] 未加载: %+v", c.Subagent)
	}

	// 相对路径已解析为绝对路径，且不回灌污染进程环境变量
	if !filepath.IsAbs(c.Paths.DataDir) || filepath.Base(c.Paths.DataDir) != "rel-data" {
		t.Fatalf("DataDir 应为绝对路径: %q", c.Paths.DataDir)
	}
	if !filepath.IsAbs(c.Paths.SkillsDir) || filepath.Base(c.Paths.SkillsDir) != "rel-skills" {
		t.Fatalf("SkillsDir 应为绝对路径: %q", c.Paths.SkillsDir)
	}
	if filepath.Dir(c.Paths.DBFile) != c.Paths.DataDir {
		t.Fatalf("DBFile 应默认落在 DataDir 下: %+v", c.Paths)
	}
	if os.Getenv("FINALHALO_DATA_DIR") != "" {
		t.Fatalf("Load 不应回灌修改进程全局环境变量: got %q", os.Getenv("FINALHALO_DATA_DIR"))
	}

	// 环境变量覆盖文件
	t.Setenv("FINALHALO_API_KEY", "env-key-wins")
	t.Setenv("FINALHALO_CONTEXT_WINDOW", "32100")
	t.Setenv("FINALHALO_MAX_SUBAGENTS", "7")
	c2, err := Load(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	if c2.LLM.APIKey != "env-key-wins" || c2.Context.ContextWindow != 32100 || c2.Subagent.MaxConcurrent != 7 {
		t.Fatalf("环境变量应优先: %+v", c2)
	}
}

func TestDefaultsWithoutFile(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	t.Chdir(dir)
	// 隔离用户家目录下的 ~/.finalhalo/config.toml
	t.Setenv("HOME", dir)

	c, err := Load("")
	if err != nil {
		t.Fatalf("无配置文件时不应报错: %v", err)
	}
	if c.LLM.BaseURL != "https://api.openai.com/v1" || c.LLM.Model != "gpt-4o-mini" || c.LLM.Timeout != 600 {
		t.Fatalf("[llm] 默认值异常: %+v", c.LLM)
	}
	if c.Context.ContextWindow != 256000 || c.Context.MaxOutputTokens != 8000 || c.Context.KeepRecent != 8 {
		t.Fatalf("[context] 默认值异常: %+v", c.Context)
	}
	if c.Tools.MaxToolOutput != 30000 || c.Tools.ExecTimeout != 120 || c.Tools.MaxReadLines != 2000 {
		t.Fatalf("[tools] 默认值异常: %+v", c.Tools)
	}
	if c.Subagent.MaxConcurrent != 2 {
		t.Fatalf("[subagent] 默认值异常: %+v", c.Subagent)
	}
	if c.Log.Level != "info" || c.Log.Format != "text" || filepath.Base(c.Log.File) != "finalhalo.log" || filepath.Dir(c.Log.File) != c.Paths.DataDir {
		t.Fatalf("[log] 默认值异常: %+v", c.Log)
	}
}

func TestLogConfigAndDisableFile(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	tomlPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(tomlPath, []byte(`
[log]
level  = "debug"
format = "json"
file   = "logs/audit.jsonl"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	c, err := Load(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	if c.Log.Level != "debug" || c.Log.Format != "json" || !filepath.IsAbs(c.Log.File) || filepath.Base(c.Log.File) != "audit.jsonl" {
		t.Fatalf("[log] 文件配置异常: %+v", c.Log)
	}

	t.Setenv("FINALHALO_LOG_FILE", "none")
	t.Setenv("FINALHALO_LOG_LEVEL", "warn")
	c2, err := Load(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	if c2.Log.File != "none" || c2.Log.Level != "warn" {
		t.Fatalf("[log] 环境变量覆盖异常: %+v", c2.Log)
	}
}

func TestBrokenTOMLReturnsError(t *testing.T) {
	clearConfigEnv(t)

	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.toml")
	if err := os.WriteFile(bad, []byte("[llm\nbroken ="), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FINALHALO_CONFIG", bad)

	if _, err := Load(""); err == nil {
		t.Fatal("损坏的 config.toml 必须返回错误而非静默回退")
	}

	// 显式指定不存在的文件也应报错
	if _, err := Load(filepath.Join(dir, "missing.toml")); err == nil {
		t.Fatal("显式指定不存在的配置文件必须返回错误")
	}
}

func TestMicroMode(t *testing.T) {
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, mode := range []string{"", "standard", "capacity", "invalid"} {
		text := "[context]\n"
		if mode != "" {
			text += "micro_mode = \"" + mode + "\"\n"
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if mode == "invalid" || mode == "standard" {
			if err == nil {
				t.Fatal("invalid mode accepted")
			}
			continue
		}
		want := mode
		if want == "" {
			want = "capacity"
		}
		if err != nil || cfg.Context.MicroMode != want {
			t.Fatal(mode, err, cfg.Context.MicroMode)
		}
	}
	t.Setenv("FINALHALO_MICRO_MODE", "capacity")
	if cfg, err := Load(path); err != nil || cfg.Context.MicroMode != "capacity" {
		t.Fatal("env override", err)
	}
}
