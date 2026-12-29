package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitWritesJSONLFileAndRespectsLevel(t *testing.T) {
	t.Cleanup(func() {
		_ = Close()
		SetLogger(nil)
	})

	dir := t.TempDir()
	logPath := filepath.Join(dir, "nested", "audit.log")
	if err := Init(Config{Level: "warn", File: logPath}); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}

	L("agent").Info("should_be_filtered", "event", "filtered")
	ctx := WithSession(context.Background(), 42, true)
	FromContext(ctx, "tools").Warn("huge_output", "event", "tool.exec_done", "bytes", 30035)

	if err := Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	// 重复 Close 应安全无错
	if err := Close(); err != nil {
		t.Fatalf("重复 Close 不应报错: %v", err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("读取日志文件失败: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("期望 1 条 WARN JSONL 记录，实际 %d 条:\n%s", len(lines), string(raw))
	}

	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("JSONL 解析失败: %v", err)
	}
	if rec["component"] != "tools" || rec["event"] != "tool.exec_done" {
		t.Fatalf("字段不符: %+v", rec)
	}
	if rec["session"] != float64(42) || rec["subagent"] != true {
		t.Fatalf("上下文 session/subagent 丢失: %+v", rec)
	}
}

func TestInitInvalidFileFallsBackGracefully(t *testing.T) {
	t.Cleanup(func() {
		_ = Close()
		SetLogger(nil)
	})

	dir := t.TempDir()
	// 把已有目录路径当作文件打开，触发失败降级分支
	if err := Init(Config{Level: "info", File: dir}); err == nil {
		t.Fatal("把目录作为日志文件路径时应返回错误")
	}
}

func TestSetLoggerAndEnsureSession(t *testing.T) {
	t.Cleanup(func() { SetLogger(nil) })

	var buf bytes.Buffer
	SetLogger(WriterLogger(&buf, "debug"))

	EnsureSession(context.Background(), "llm", 99).Debug("req_start", "event", "llm.request_start")
	out := buf.String()
	if !strings.Contains(out, `"component":"llm"`) || !strings.Contains(out, `"session":99`) || !strings.Contains(out, `"event":"llm.request_start"`) {
		t.Fatalf("EnsureSession 输出异常: %s", out)
	}
}

func TestPreviewAndTextStats(t *testing.T) {
	got := Preview("  你好\n世界\t测试超长截断  ", 6)
	if got != "你好 世界..." {
		t.Fatalf("Preview rune 截断异常: got %q", got)
	}
	if Preview("   \x1b[31m\n\t ", 10) != "[31m" {
		t.Fatalf("Preview 控制符过滤异常: got %q", Preview("   \x1b[31m\n\t ", 10))
	}

	b, lines, maxL := TextStats("abc\n12345\nxy\n")
	if b != 13 || lines != 3 || maxL != 5 {
		t.Fatalf("TextStats 异常: bytes=%d lines=%d maxL=%d", b, lines, maxL)
	}
	b0, l0, m0 := TextStats("")
	if b0 != 0 || l0 != 0 || m0 != 0 {
		t.Fatalf("空串 TextStats 应全为 0: %d %d %d", b0, l0, m0)
	}
}

func TestRedact(t *testing.T) {

	sk := "sk-proj_abcdefghijklmnopqrstuvwxyz123456"
	bearer := "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.payload.sig=="
	envKV := "FINALHALO_API_KEY=secret_token_value OPENAI_API_KEY=sk-short API_KEY='quoted_secret'"

	raw := "curl -H '" + bearer + "' && export " + envKV + " key=" + sk
	got := Redact(raw)
	for _, secret := range []string{sk, "sk-short", "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9", "secret_token_value", "quoted_secret"} {
		if strings.Contains(got, secret) {
			t.Fatalf("默认脱敏后仍泄漏 %q: %s", secret, got)
		}
	}
	if !strings.Contains(got, "FINALHALO_API_KEY=[REDACTED]") || !strings.Contains(got, "[REDACTED:api_key]") || !strings.Contains(got, "Bearer [REDACTED]") {
		t.Fatalf("脱敏占位符缺失: %s", got)
	}

	// Preview 也经由统一 Redact 入口
	prev := Preview("Authorization: "+bearer+" key="+sk, 120)
	if strings.Contains(prev, sk) || strings.Contains(prev, "eyJhbGci") {
		t.Fatalf("Preview 应同步脱敏: %s", prev)
	}

	// WriterLogger 对 string 与 error 属性均脱敏
	var buf bytes.Buffer
	l := WriterLogger(&buf, "info")
	l.Warn("auth failed", "token", sk, "err", errors.New("bad header: "+bearer))
	logOut := buf.String()
	if strings.Contains(logOut, sk) || strings.Contains(logOut, "eyJhbGci") {
		t.Fatalf("JSON 日志仍泄漏敏感信息: %s", logOut)
	}
	if !strings.Contains(logOut, "[REDACTED:api_key]") || !strings.Contains(logOut, "Bearer [REDACTED]") {
		t.Fatalf("JSON 日志未应用脱敏占位符: %s", logOut)
	}
}

func TestReinitDisablesFile(t *testing.T) {
	t.Cleanup(func() { _ = Close(); SetLogger(nil) })
	path := filepath.Join(t.TempDir(), "audit.log")
	for _, disabled := range []string{"none", "-", ""} {
		if err := Init(Config{File: path}); err != nil {
			t.Fatal(err)
		}
		L("test").Info("before")
		if err := Init(Config{File: disabled}); err != nil {
			t.Fatal(err)
		}
		L("test").Error("after")
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.Count(data, []byte("before")) != 3 || bytes.Contains(data, []byte("after")) {
		t.Fatal(string(data), err)
	}
}

func TestCredentialRedaction(t *testing.T) {
	for _, secret := range []string{"pk-" + strings.Repeat("a", 24), "AKIA" + strings.Repeat("B", 16), "ghp_" + strings.Repeat("c", 36), "xoxb-1234567890-1234567890-abcdefghijklmnop"} {
		if strings.Contains(Preview("test "+secret, 120), secret) {
			t.Errorf("unmasked prefix %s", secret[:3])
		}
	}
	var buf bytes.Buffer
	l := WriterLogger(&buf, "info")
	l.Info("safe", "FINALHALO_DB_KEY", "private-value", "args", `{"api_key":"private-json"}`, "err", errors.New("FINALHALO_DB_KEY='private phrase'"), "cmd", `{"cmd":"export FINALHALO_DB_KEY=\"private space\""}`)
	if strings.Contains(buf.String(), "private") || !strings.Contains(buf.String(), "REDACTED") {
		t.Fatal("credential in log")
	}
	if Redact("pk-short api_key_count=3") != "pk-short api_key_count=3" {
		t.Fatal("unrelated text masked")
	}
	// JSON 转义引号内嵌 \" 与尾反斜杠 \\ 不应提前截断泄漏，且不吞掉后续字段。
	for _, tc := range []struct {
		in, leak, keep string
	}{
		{`{"cmd":"export FINALHALO_API_KEY=\"a\\\"secret-tail\""}`, "secret-tail", "REDACTED"},
		{`{"cmd":"export FINALHALO_API_KEY=\"a\\\\\" keep-ok"}`, `a\\\\`, "keep-ok"},
		{`{"cmd":"export FINALHALO_API_KEY=\"first\" other=\"keep-ok\""}`, "first", `other=\"keep-ok\"`},
	} {
		got := Redact(tc.in)
		if strings.Contains(got, tc.leak) || !strings.Contains(got, tc.keep) {
			t.Errorf("in=%s got=%s (want no %q, keep %q)", tc.in, got, tc.leak, tc.keep)
		}
	}
}
