package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hadagaga/FinalHalo/internal/prompt"
	"github.com/hadagaga/FinalHalo/internal/store"
)

func TestRunBypassesSetup(t *testing.T) {
	if os.Getenv("FH_TEST_RUN_CHILD") == "1" {
		os.Exit(run(context.Background(), []string{"run", "--json", "--config", "batch.toml"}))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"batch-ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "batch.toml"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	// 隔离标准流和用户配置，误入安装向导时限时失败。
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunBypassesSetup$")
	cmd.Dir = dir
	cmd.Env = []string{"FH_TEST_RUN_CHILD=1", "HOME=" + dir, "FINALHALO_DATA_DIR=" + filepath.Join(dir, "data"),
		"FINALHALO_BASE_URL=" + srv.URL, "FINALHALO_API_KEY=mock", "FINALHALO_LOG_FILE=none"}
	cmd.Stdin = strings.NewReader("batch task")
	var diag bytes.Buffer
	cmd.Stderr = &diag
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run: %v, context=%v, stdout=%s stderr=%s", err, ctx.Err(), out, &diag)
	}
	var got result
	if json.Unmarshal(out, &got) != nil || got.Status != "completed" || got.Answer != "batch-ok" || got.Session != 1 {
		t.Fatalf("unexpected stdout: %s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, ".finalhalo")); !os.IsNotExist(err) {
		t.Fatalf("unexpected personal directory, stat error: %v", err)
	}
}

func TestRunTask(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			t.Error("invalid request")
			w.WriteHeader(400)
			return
		}
		last := req.Messages[len(req.Messages)-1].Content
		delta := `{"content":"answer"}`
		switch last {
		case "continue":
			if len(req.Messages) != 4 || req.Messages[1].Content != "first\n" || req.Messages[2].Content != "answer" {
				t.Error("history missing")
			}
		case "budget":
			delta = `{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"agent","arguments":"{\"op\":\"budget\"}"}}]}`
		case "empty":
			delta = `{"content":"   "}`
		case "interrupt":
			cancel()
			<-r.Context().Done()
			return
		case "slow":
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":6}}}\n\ndata: [DONE]\n\n", delta)
	}))
	defer srv.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FINALHALO_CONFIG", path)
	t.Setenv("FINALHALO_BASE_URL", srv.URL)
	t.Setenv("FINALHALO_API_KEY", "mock")
	t.Setenv("FINALHALO_DATA_DIR", dir)
	t.Setenv("FINALHALO_DB", filepath.Join(dir, "test.db"))
	t.Setenv("FINALHALO_LOG_FILE", "none")
	t.Setenv("FINALHALO_ROOT_TOKENS", "10000")
	t.Setenv("FINALHALO_ROOT_SECONDS", "30")
	t.Setenv("FINALHALO_LLM_TIMEOUT", "10")
	var out, diag bytes.Buffer
	check := func(code int, status, input string, args ...string) result {
		t.Helper()
		out.Reset()
		diag.Reset()
		got := runTask(ctx, append([]string{"--json"}, args...), strings.NewReader(input), &out, &diag)
		var r result
		if err := json.Unmarshal(out.Bytes(), &r); err != nil || got != code || r.Status != status || (r.Error == nil) != (code == 0) {
			t.Fatalf("exit=%d stdout=%s stderr=%s", got, &out, &diag)
		}
		return r
	}
	check(2, "invalid_input", "  ")
	check(2, "invalid_input", "x", "--session", "999")
	check(2, "invalid_input", "x", "--config", path+".missing")
	r := check(0, "completed", "first\n", "--config", path)
	if r.Session != 1 || r.Answer != "answer" || r.Usage != (store.RunUsage{PromptTokens: 10, CachedTokens: 6, CompletionTokens: 2, TotalTokens: 12, Requests: 1}) {
		t.Fatalf("%+v", r)
	}
	db, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	record, err := db.LatestRun(r.Session)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if record.Usage != r.Usage {
		t.Fatalf("stored=%+v CLI=%+v", record.Usage, r.Usage)
	}
	if record.BudgetTokens != 10000 || record.BudgetSeconds != 30 {
		t.Fatalf("run budget: %d tokens, %ds", record.BudgetTokens, record.BudgetSeconds)
	}
	if record.PromptName != prompt.DefaultName {
		t.Fatalf("run prompt_name=%q want default", record.PromptName)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(record.ModelConfig), &meta); err != nil {
		t.Fatalf("model_config json: %v (%q)", err, record.ModelConfig)
	}
	if meta["prompt_name"] != prompt.DefaultName || meta["allow_tools"] != true || meta["allow_subagents"] != true || meta["once"] != false {
		t.Fatalf("run permissions metadata=%v", meta)
	}
	if perms, _ := meta["permissions"].(map[string]any); perms["allow_tools"] != true || perms["allow_subagents"] != true {
		t.Fatalf("run permissions block=%v", meta["permissions"])
	}
	if meta["context_window"] == nil || meta["workdir"] == nil {
		t.Fatalf("run context/workdir metadata=%v", meta)
	}
	out.Reset()
	if code := runTask(ctx, []string{"--session", "1", "continue"}, nil, &out, &diag); code != 0 || out.String() != "answer\n" {
		t.Fatal(code, &out, &diag)
	}
	t.Setenv("FINALHALO_ROOT_TOKENS", "5")
	if r := check(3, "budget_exhausted", "budget"); r.Usage.TotalTokens != 12 {
		t.Fatal(r)
	} else {
		db, err := store.Open(filepath.Join(dir, "test.db"))
		if err != nil {
			t.Fatal(err)
		}
		rec, err := db.LatestRun(r.Session)
		db.Close()
		if err != nil || rec.TokenOvershoot != 7 {
			t.Fatalf("expected token_overshoot=7, got rec=%+v err=%v", rec, err)
		}
	}
	check(1, "failed", "empty")
	t.Setenv("FINALHALO_ROOT_SECONDS", "1")
	check(4, "timeout", "slow")
	t.Setenv("FINALHALO_ROOT_SECONDS", "30")
	t.Setenv("FINALHALO_LLM_TIMEOUT", "1")
	check(1, "failed", "slow")
	check(130, "interrupted", "interrupt")
}

func TestInterruptedInput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	in, w := io.Pipe()
	defer w.Close()
	defer in.Close()
	cancel()
	if runTask(ctx, nil, in, io.Discard, io.Discard) != 130 {
		t.Fatal("expected interruption")
	}
}

func TestRunPromptsOverride(t *testing.T) {
	var gotSystem string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			w.WriteHeader(400)
			return
		}
		if req.Messages[0].Role == "system" {
			gotSystem = req.Messages[0].Content
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"override-ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	promptsPath := filepath.Join(dir, "custom_prompts.toml")
	if err := os.WriteFile(promptsPath, []byte("default = \"CUSTOM_MAIN_SYSTEM\"\nsubagent = \"CUSTOM_SUB_SYSTEM\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	badPrompts := filepath.Join(dir, "bad_prompts.toml")
	if err := os.WriteFile(badPrompts, []byte("unknown_role = \"oops\"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("FINALHALO_CONFIG", cfgPath)
	t.Setenv("FINALHALO_BASE_URL", srv.URL)
	t.Setenv("FINALHALO_API_KEY", "mock")
	t.Setenv("FINALHALO_DATA_DIR", dir)
	t.Setenv("FINALHALO_DB", filepath.Join(dir, "test.db"))
	t.Setenv("FINALHALO_LOG_FILE", "none")

	var out, diag bytes.Buffer
	if code := runTask(t.Context(), []string{"--json", "--config", cfgPath, "--prompts", badPrompts, "hi"}, nil, &out, &diag); code != 2 {
		t.Fatalf("expected exit 2 for bad prompts, got %d stdout=%s stderr=%s", code, &out, &diag)
	}
	out.Reset()
	diag.Reset()
	if code := runTask(t.Context(), []string{"--json", "--config", cfgPath, "--prompts", promptsPath, "hi"}, nil, &out, &diag); code != 0 {
		t.Fatalf("expected exit 0, got %d stdout=%s stderr=%s", code, &out, &diag)
	}
	if !strings.HasPrefix(gotSystem, "CUSTOM_MAIN_SYSTEM") || !strings.Contains(gotSystem, "[启动快照]") {
		t.Fatalf("expected custom system prompt with bootstrap snapshot, got %q", gotSystem)
	}
}
