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
	"path/filepath"
	"strings"
	"testing"
)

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
	if r.Session != 1 || r.Answer != "answer" || r.Usage != (usage{Prompt: 10, Cached: 6, Completion: 2, Total: 12, Requests: 1}) {
		t.Fatalf("%+v", r)
	}
	out.Reset()
	if code := runTask(ctx, []string{"--session", "1", "continue"}, nil, &out, &diag); code != 0 || out.String() != "answer\n" {
		t.Fatal(code, &out, &diag)
	}
	t.Setenv("FINALHALO_ROOT_TOKENS", "5")
	if r := check(3, "budget_exhausted", "budget"); r.Usage.Total != 12 {
		t.Fatal(r)
	}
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
