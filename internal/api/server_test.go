package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hadagaga/FinalHalo/internal/config"
	"github.com/hadagaga/FinalHalo/internal/infra"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/store"
)

type mockLLM struct {
	mu          sync.Mutex
	streamCalls []map[string]any
	syncCalls   []map[string]any
	fn          func(call int, body map[string]any) (delta string, block bool)
	srv         *httptest.Server
}

func newMockLLM(t *testing.T, fn func(call int, body map[string]any) (string, bool)) *mockLLM {
	t.Helper()
	m := &mockLLM{fn: fn}
	m.srv = httptest.NewServer(m)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockLLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	stream, _ := body["stream"].(bool)
	if stream {
		m.mu.Lock()
		idx := len(m.streamCalls)
		m.streamCalls = append(m.streamCalls, body)
		fn := m.fn
		m.mu.Unlock()
		delta, block := fn(idx, body)
		if block {
			<-r.Context().Done()
			return
		}
		if delta == "" {
			delta = `{"content":"ok"}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":4}}}\n\ndata: [DONE]\n\n", delta)
		return
	}
	m.mu.Lock()
	m.syncCalls = append(m.syncCalls, body)
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"FAKE SUMMARY"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":0}}}`)
}

func (m *mockLLM) streamCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.streamCalls)
}

func (m *mockLLM) syncCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.syncCalls)
}

func (m *mockLLM) streamCall(i int) map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i < 0 || i >= len(m.streamCalls) {
		return nil
	}
	return m.streamCalls[i]
}

func toolDelta(id, name, args string) string {
	aj, _ := json.Marshal(args)
	return fmt.Sprintf(`{"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":%s}}]}`, id, name, aj)
}

func finalDelta(text string) string {
	b, _ := json.Marshal(map[string]any{"content": text})
	return string(b)
}

type testEnv struct {
	cfg  config.Config
	db   *store.Store
	srv  *Server
	http *httptest.Server
	mock *mockLLM
}

func newTestEnv(t *testing.T, mock *mockLLM, tweak func(*config.Config)) *testEnv {
	t.Helper()
	if mock == nil {
		mock = newMockLLM(t, func(int, map[string]any) (string, bool) { return finalDelta("ok"), false })
	}
	dir := t.TempDir()
	emptyCfg := filepath.Join(dir, "empty.toml")
	if err := os.WriteFile(emptyCfg, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FINALHALO_BASE_URL", mock.srv.URL)
	t.Setenv("FINALHALO_API_KEY", "test-key")
	t.Setenv("FINALHALO_MODEL", "mock-model")
	t.Setenv("FINALHALO_DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("FINALHALO_DB", filepath.Join(dir, "finalhalo.db"))
	t.Setenv("FINALHALO_LOG_FILE", "none")
	t.Setenv("FINALHALO_ROOT_TOKENS", "10000000")
	t.Setenv("FINALHALO_ROOT_SECONDS", "60")
	t.Setenv("FINALHALO_LLM_TIMEOUT", "10")
	t.Setenv("FINALHALO_MAX_SUBAGENTS", "1")
	cfg, err := config.Load(emptyCfg)
	if err != nil {
		t.Fatal(err)
	}
	if tweak != nil {
		tweak(&cfg)
	}
	db, err := store.Open(cfg.Paths.DBFile)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, db)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		srv.Close()
		db.Close()
	})
	return &testEnv{cfg: cfg, db: db, srv: srv, http: ts, mock: mock}
}

func doJSON(t *testing.T, method, url string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("响应不是 JSON: %s", raw)
		}
	}
	return resp.StatusCode, out
}

func num(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case int64:
		return x
	case int:
		return int64(x)
	}
	return 0
}

func waitState(t *testing.T, base string, sid int64, want string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last map[string]any
	for time.Now().Before(deadline) {
		code, m := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/status", base, sid), nil)
		if code == http.StatusOK {
			last = m
			if m["state"] == want {
				return m
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待状态 %q 超时，最后状态=%v", want, last)
	return nil
}

func waitRunFinished(t *testing.T, base string, runID int64, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		code, m := doJSON(t, "GET", fmt.Sprintf("%s/v1/runs/%d", base, runID), nil)
		if code == http.StatusOK {
			st, _ := m["status"].(string)
			if st != "waiting" && st != "running" && st != "paused" {
				return m
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待 run #%d 结束超时", runID)
	return nil
}

func TestSessionRunPersistenceAndWorkdir(t *testing.T) {
	var ws string
	mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) {
		if call == 0 {
			return toolDelta("call_pwd", "bash", `{"command":"pwd > pwd.txt && echo hi"}`), false
		}
		return finalDelta("done"), false
	})
	env := newTestEnv(t, mock, nil)
	ws = filepath.Join(t.TempDir(), "workspace")
	code, sessResp := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{"title": "t1", "workdir": ws})
	if code != http.StatusCreated {
		t.Fatalf("create session=%d %v", code, sessResp)
	}
	sid := num(sessResp["session_id"])
	if sid <= 0 {
		t.Fatalf("session_id=%v", sessResp)
	}
	if got, _ := sessResp["workdir"].(string); got != ws {
		t.Fatalf("workdir=%q want %q", got, ws)
	}
	code, runResp := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{"text": "hello task", "wait": true})
	if code != http.StatusOK || runResp["status"] != "completed" || runResp["answer"] != "done" {
		t.Fatalf("run=%d %v", code, runResp)
	}
	runID := num(runResp["run_id"])
	usage, _ := runResp["usage"].(map[string]any)
	if num(usage["total_tokens"]) != 24 || num(usage["prompt_tokens"]) != 20 || num(usage["completion_tokens"]) != 4 || num(usage["cached_tokens"]) != 8 || num(usage["requests"]) != 2 || num(usage["tool_calls"]) != 1 {
		t.Fatalf("usage=%v", usage)
	}
	// F14 工具 cwd 遵循指定工作目录
	if b, err := os.ReadFile(filepath.Join(ws, "pwd.txt")); err != nil || !strings.Contains(string(b), ws) {
		t.Fatalf("pwd.txt=%q err=%v", b, err)
	}

	// F02/F03/F04 原始历史与消息定位
	code, msgsResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/messages", env.http.URL, sid), nil)
	if code != 200 {
		t.Fatalf("messages=%d %v", code, msgsResp)
	}
	msgs, _ := msgsResp["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("messages count=%d %v", len(msgs), msgs)
	}
	first, _ := msgs[0].(map[string]any)
	second, _ := msgs[1].(map[string]any)
	third, _ := msgs[2].(map[string]any)
	fourth, _ := msgs[3].(map[string]any)
	if first["role"] != "user" || first["content"] != "hello task" || num(first["id"]) <= 0 {
		t.Fatalf("first=%v", first)
	}
	if second["role"] != "assistant" || len(second["tool_calls"].([]any)) != 1 || num(second["turn_id"]) == 0 || num(second["request_id"]) == 0 {
		t.Fatalf("second=%v", second)
	}
	if third["role"] != "tool" || !strings.Contains(third["content"].(string), "hi") {
		t.Fatalf("third=%v", third)
	}
	if fourth["role"] != "assistant" || fourth["content"] != "done" || num(fourth["turn_id"]) == 0 {
		t.Fatalf("fourth=%v", fourth)
	}
	// 非安全边界（assistant tool_calls 消息）拒绝 Split
	code, _ = doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/split", env.http.URL, sid), map[string]any{"message_id": num(second["id"])})
	if code != http.StatusConflict {
		t.Fatalf("split unsafe status=%d want 409", code)
	}
	code, bounds := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/boundaries", env.http.URL, sid), nil)
	if code != 200 {
		t.Fatalf("boundaries=%d %v", code, bounds)
	}
	kinds := map[string]bool{}
	for _, b := range bounds["boundaries"].([]any) {
		bm := b.(map[string]any)
		kinds[bm["kind"].(string)] = true
	}
	for _, k := range []string{"user", "tool_batch_end", "assistant_final"} {
		if !kinds[k] {
			t.Fatalf("缺少边界类型 %s: %v", k, bounds)
		}
	}

	// F02/F05/F07 请求记录与快照重建
	code, reqResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/requests?run_id=%d", env.http.URL, sid, runID), nil)
	if code != 200 {
		t.Fatalf("requests=%d %v", code, reqResp)
	}
	reqs := reqResp["requests"].([]any)
	if len(reqs) != 2 {
		t.Fatalf("requests=%d %v", len(reqs), reqs)
	}
	firstReq := reqs[len(reqs)-1].(map[string]any)
	reqID := num(firstReq["id"])
	firstUsage, _ := firstReq["usage"].(map[string]any)
	if firstReq["kind"] != "stream" || firstReq["status"] != "done" || num(firstUsage["prompt_tokens"]) != 10 || firstReq["response"] == nil {
		t.Fatalf("first request=%v", firstReq)
	}
	code, ctxResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/context?request_id=%d", env.http.URL, sid, reqID), nil)
	if code != 200 {
		t.Fatalf("context=%d %v", code, ctxResp)
	}
	cmsgs := ctxResp["messages"].([]any)
	if len(cmsgs) < 2 || cmsgs[0].(map[string]any)["role"] != "system" || cmsgs[1].(map[string]any)["content"] != "hello task" {
		t.Fatalf("context messages=%v", cmsgs)
	}
	// 请求记录数不因重建 Context 增加（不重新请求模型）
	if mock.streamCount() != 2 || mock.syncCount() != 0 {
		t.Fatalf("context rebuild triggered model calls: stream=%d sync=%d", mock.streamCount(), mock.syncCount())
	}

	// F15/F20 运行、统计、模型配置、工具记录、轮次终态
	code, runDetail := doJSON(t, "GET", fmt.Sprintf("%s/v1/runs/%d", env.http.URL, runID), nil)
	if code != 200 || runDetail["status"] != "completed" || runDetail["duration_ms"] == nil {
		t.Fatalf("run detail=%d %v", code, runDetail)
	}
	if num(runDetail["pid"]) <= 0 {
		t.Fatalf("expected pid > 0, got %v", runDetail["pid"])
	}
	code, turnsResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/turns?run_id=%d", env.http.URL, sid, runID), nil)
	if code != 200 {
		t.Fatalf("turns=%d %v", code, turnsResp)
	}
	turns := turnsResp["turns"].([]any)
	if len(turns) != 2 {
		t.Fatalf("expected 2 turns, got %d: %v", len(turns), turns)
	}
	turn2 := turns[0].(map[string]any) // 新→旧：iter 2 在前
	turn1 := turns[1].(map[string]any)
	if num(turn2["iteration"]) != 2 || turn2["final"] != true || num(turn2["tool_count"]) != 0 ||
		num(turn2["request_id"]) <= 0 || num(turn2["assistant_message_id"]) <= 0 || turn2["ended_at"] == "" {
		t.Fatalf("turn2 not finalized properly: %v", turn2)
	}
	if num(turn1["iteration"]) != 1 || turn1["final"] != false || num(turn1["tool_count"]) != 1 ||
		num(turn1["request_id"]) <= 0 || num(turn1["assistant_message_id"]) <= 0 || turn1["ended_at"] == "" {
		t.Fatalf("turn1 not finalized properly: %v", turn1)
	}
	cfgObj, ok := runDetail["model_config"].(map[string]any)
	if !ok {
		t.Fatalf("model_config=%T %v", runDetail["model_config"], runDetail["model_config"])
	}
	if cfgObj["model"] != "mock-model" || cfgObj["prompt_name"] != "default" || cfgObj["tool_defs_sha256"] == "" || len(cfgObj["system_prompt"].(string)) == 0 || len(cfgObj["tool_defs"].([]any)) == 0 {
		t.Fatalf("model_config=%v", cfgObj)
	}
	if num(cfgObj["context_window"]) != 256000 || num(cfgObj["max_output_tokens"]) != 8000 {
		t.Fatalf("context meta=%v", cfgObj)
	}
	code, statsResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/stats", env.http.URL, sid), nil)
	if code != 200 {
		t.Fatalf("stats=%d %v", code, statsResp)
	}
	stUsage := statsResp["usage"].(map[string]any)
	if num(statsResp["runs"]) != 1 || num(stUsage["total_tokens"]) != 24 || num(statsResp["messages"]) != 4 || num(statsResp["tool_executions"]) != 1 {
		t.Fatalf("stats=%v", statsResp)
	}
	code, tel := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/tool-executions", env.http.URL, sid), nil)
	if code != 200 {
		t.Fatalf("tool executions=%d %v", code, tel)
	}
	list := tel["tool_executions"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["status"] != "done" || list[0].(map[string]any)["tool_name"] != "bash" {
		t.Fatalf("tool executions=%v", list)
	}
	code, st := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/status", env.http.URL, sid), nil)
	if code != 200 || st["state"] != "completed" || st["active"] != false {
		t.Fatalf("status=%d %v", code, st)
	}
}

func TestPauseResumeStepModeAndEvents(t *testing.T) {
	mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) {
		if call == 0 {
			return toolDelta("call_1", "bash", `{"command":"echo one"}`), false
		}
		return finalDelta("done2"), false
	})
	env := newTestEnv(t, mock, nil)
	code, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{})
	if code != 201 {
		t.Fatalf("session=%d %v", code, sess)
	}
	sid := num(sess["session_id"])
	code, started := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{"text": "go", "pause_policy": "each_turn"})
	if code != http.StatusAccepted {
		t.Fatalf("run start=%d %v", code, started)
	}
	runID := num(started["run_id"])
	waitState(t, env.http.URL, sid, "paused", 5*time.Second)

	// 暂停在安全边界：第一轮工具完成，第二轮请求尚未发出
	if mock.streamCount() != 1 {
		t.Fatalf("paused but stream calls=%d", mock.streamCount())
	}
	code, evResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/events", env.http.URL, sid), nil)
	if code != 200 {
		t.Fatalf("events=%d %v", code, evResp)
	}
	types := eventTypes(evResp)
	if !contains(types, "turn.completed") || !contains(types, "run.paused") {
		t.Fatalf("events missing turn.completed/run.paused: %v", types)
	}
	if idx(types, "turn.completed") > idx(types, "run.paused") {
		t.Fatalf("顺序应为 turn.completed 先于 run.paused: %v", types)
	}
	// 暂停状态下 Context 可查询
	code, reqResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/requests", env.http.URL, sid), nil)
	if code != 200 || len(reqResp["requests"].([]any)) != 1 {
		t.Fatalf("requests=%v", reqResp)
	}
	rid := num(reqResp["requests"].([]any)[0].(map[string]any)["id"])
	if code, _ := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/context?request_id=%d", env.http.URL, sid, rid), nil); code != 200 {
		t.Fatalf("context while paused=%d", code)
	}

	// 未 resume 前不会进入下一轮
	time.Sleep(60 * time.Millisecond)
	if mock.streamCount() != 1 {
		t.Fatalf("resumed unexpectedly")
	}
	code, _ = doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/resume", env.http.URL, sid), nil)
	if code != 200 {
		t.Fatalf("resume=%d", code)
	}
	rec := waitRunFinished(t, env.http.URL, runID, 5*time.Second)
	if rec["status"] != "completed" || rec["answer"] != "done2" {
		t.Fatalf("run=%v", rec)
	}
	if mock.streamCount() != 2 {
		t.Fatalf("stream calls=%d want 2", mock.streamCount())
	}
	// 非活跃运行 pause 返回 409
	code, _ = doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/pause", env.http.URL, sid), nil)
	if code != http.StatusConflict {
		t.Fatalf("pause completed run status=%d", code)
	}
}

func eventTypes(resp map[string]any) []string {
	var out []string
	evs, _ := resp["events"].([]any)
	for _, e := range evs {
		out = append(out, e.(map[string]any)["type"].(string))
	}
	return out
}

func contains(list []string, v string) bool { return idx(list, v) >= 0 }

func idx(list []string, v string) int {
	for i, x := range list {
		if x == v {
			return i
		}
	}
	return -1
}

func TestAutoCompactionEventsContextAndSplit(t *testing.T) {
	mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) {
		switch call {
		case 0, 1:
			return toolDelta(fmt.Sprintf("call_%d", call), "bash", `{"command":"head -c 24000 /dev/zero | tr '\\0' a"}`), false
		default:
			return finalDelta("done-auto"), false
		}
	})
	env := newTestEnv(t, mock, func(cfg *config.Config) {
		cfg.Context.ContextWindow = 8000
		cfg.Context.MaxOutputTokens = 500
		cfg.Context.KeepRecent = 2
	})
	code, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{})
	if code != 201 {
		t.Fatalf("session=%d %v", code, sess)
	}
	sid := num(sess["session_id"])
	code, started := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{"text": "big task", "pause_policy": "before_request"})
	if code != http.StatusAccepted {
		t.Fatalf("run=%d %v", code, started)
	}
	runID := num(started["run_id"])
	deadline := time.Now().Add(10 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatalf("auto run timeout; stream=%d", mock.streamCount())
		}
		_, st := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/status", env.http.URL, sid), nil)
		switch st["state"] {
		case "paused":
			doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/resume", env.http.URL, sid), nil)
		case "completed":
			goto done
		case "failed", "canceled", "timeout", "budget_exhausted":
			t.Fatalf("auto run failed: %v", st)
		}
		time.Sleep(15 * time.Millisecond)
	}
done:
	_, rec := doJSON(t, "GET", fmt.Sprintf("%s/v1/runs/%d", env.http.URL, runID), nil)
	if rec["status"] != "completed" || rec["answer"] != "done-auto" {
		t.Fatalf("run=%v", rec)
	}
	if mock.streamCount() != 3 {
		t.Fatalf("stream calls=%d want 3", mock.streamCount())
	}
	if mock.syncCount() == 0 {
		t.Fatalf("expected summary request")
	}
	_, evResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/events", env.http.URL, sid), nil)
	types := eventTypes(evResp)
	if !contains(types, "auto.started") || !contains(types, "auto.completed") {
		t.Fatalf("missing auto events: %v", types)
	}
	code, comp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/compactions", env.http.URL, sid), nil)
	if code != 200 {
		t.Fatalf("compactions=%d %v", code, comp)
	}
	comps := comp["compactions"].([]any)
	if len(comps) == 0 {
		t.Fatal("expected compaction records")
	}
	firstComp := comps[len(comps)-1].(map[string]any)
	if firstComp["saved"] != true || num(firstComp["tail_start_id"]) <= 0 || firstComp["summary_generated"] != true {
		t.Fatalf("compaction=%v", firstComp)
	}
	// Context 快照应包含 Auto 边界与摘要
	_, reqResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/requests?run_id=%d", env.http.URL, sid, runID), nil)
	reqs := reqResp["requests"].([]any)
	var mainReqs []map[string]any
	for _, rv := range reqs {
		rm := rv.(map[string]any)
		if rm["kind"] == "stream" {
			mainReqs = append(mainReqs, rm)
		}
	}
	if len(mainReqs) != 3 {
		t.Fatalf("stream requests=%d", len(mainReqs))
	}
	lastReq := mainReqs[0] // DESC 顺序，最后一条 stream 请求
	code, ctxResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/context?request_id=%d", env.http.URL, sid, num(lastReq["id"])), nil)
	if code != 200 {
		t.Fatalf("context=%d %v", code, ctxResp)
	}
	foundSummary := false
	for _, mv := range ctxResp["messages"].([]any) {
		mm := mv.(map[string]any)
		if mm["name"] == "compact-summary" && strings.Contains(mm["content"].(string), "FAKE SUMMARY") {
			foundSummary = true
		}
	}
	if !foundSummary {
		t.Fatalf("expected compact-summary in request context: %v", ctxResp["messages"])
	}
	foundBoundary := false
	for _, mv := range ctxResp["messages"].([]any) {
		if mv.(map[string]any)["name"] == "compact-boundary" {
			foundBoundary = true
		}
	}
	if !foundBoundary {
		t.Fatalf("expected compact-boundary in request context")
	}

	// 跨 Auto Split：在 Auto 之后的最终回答处分裂
	_, msgsResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/messages", env.http.URL, sid), nil)
	msgs := msgsResp["messages"].([]any)
	finalID := num(msgs[len(msgs)-1].(map[string]any)["id"])
	streamsBefore := mock.streamCount()
	code, splitResp := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/split", env.http.URL, sid), map[string]any{
		"message_id": finalID, "text": "after split", "wait": true,
	})
	if code != http.StatusOK {
		t.Fatalf("split=%d %v", code, splitResp)
	}
	newSID := num(splitResp["session_id"])
	if newSID == sid || num(splitResp["parent_session_id"]) != sid || num(splitResp["split_from_message_id"]) != finalID {
		t.Fatalf("split provenance=%v", splitResp)
	}
	if num(splitResp["inherited_messages"]) != int64(len(msgs)) {
		t.Fatalf("inherited=%v want %d", splitResp["inherited_messages"], len(msgs))
	}
	splitRun, _ := splitResp["run"].(map[string]any)
	if splitRun == nil || splitRun["status"] != "completed" || splitRun["answer"] != "done-auto" {
		t.Fatalf("split run=%v", splitResp)
	}
	// 新会话首次请求复用摘要与尾部，不重放历史工具
	if mock.streamCount() != streamsBefore+1 {
		t.Fatalf("split run stream calls=%d want %d", mock.streamCount(), streamsBefore+1)
	}
	newReq := mock.streamCall(mock.streamCount() - 1)
	allContent := requestContent(newReq)
	if !strings.Contains(allContent, "FAKE SUMMARY") || !strings.Contains(allContent, "after split") {
		t.Fatalf("new session request missing inherited summary or new input: %s", allContent)
	}
	_, newTel := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/tool-executions", env.http.URL, newSID), nil)
	if list, _ := newTel["tool_executions"].([]any); len(list) != 0 {
		t.Fatalf("split session should not re-execute tools: %v", list)
	}
	// 原会话消息数不变
	_, srcAfter := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/messages", env.http.URL, sid), nil)
	if len(srcAfter["messages"].([]any)) != len(msgs) {
		t.Fatalf("source session mutated: %v", srcAfter)
	}
}

func requestContent(body map[string]any) string {
	if body == nil {
		return ""
	}
	var b strings.Builder
	msgs, _ := body["messages"].([]any)
	for _, mv := range msgs {
		mm, _ := mv.(map[string]any)
		if mm["role"] == "system" {
			continue
		}
		if c, ok := mm["content"].(string); ok {
			b.WriteString(c)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func TestSplitHistoryAndAppendedInput(t *testing.T) {
	mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) {
		return finalDelta(fmt.Sprintf("A%d", call+1)), false
	})
	env := newTestEnv(t, mock, nil)
	_, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{})
	sid := num(sess["session_id"])
	if code, r := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{"text": "first", "wait": true}); code != 200 || r["answer"] != "A1" {
		t.Fatalf("run1=%d %v", code, r)
	}
	if code, r := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{"text": "second", "wait": true}); code != 200 || r["answer"] != "A2" {
		t.Fatalf("run2=%d %v", code, r)
	}
	_, msgsResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/messages", env.http.URL, sid), nil)
	msgs := msgsResp["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("messages=%v", msgs)
	}
	splitID := num(msgs[1].(map[string]any)["id"]) // 第一轮最终回答
	code, splitResp := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/split", env.http.URL, sid), map[string]any{
		"message_id": splitID, "text": "third", "wait": true,
	})
	if code != http.StatusOK {
		t.Fatalf("split=%d %v", code, splitResp)
	}
	newSID := num(splitResp["session_id"])
	if num(splitResp["inherited_messages"]) != 2 {
		t.Fatalf("split=%v", splitResp)
	}
	// 普通历史 Split：新会话首次请求只含 first + A1 + third，不含 second/A2
	last := mock.streamCall(mock.streamCount() - 1)
	content := requestContent(last)
	for _, want := range []string{"first", "A1", "third"} {
		if !strings.Contains(content, want) {
			t.Fatalf("new request missing %q: %s", want, content)
		}
	}
	for _, bad := range []string{"second", "A2"} {
		if strings.Contains(content, bad) {
			t.Fatalf("new request leaked %q: %s", bad, content)
		}
	}
	_, srcMsgs := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/messages", env.http.URL, sid), nil)
	if len(srcMsgs["messages"].([]any)) != 4 {
		t.Fatalf("source changed: %v", srcMsgs)
	}
	_, newMsgs := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/messages", env.http.URL, newSID), nil)
	nm := newMsgs["messages"].([]any)
	if len(nm) != 4 { // first, A1, third, A3
		t.Fatalf("new session messages=%v", nm)
	}
	code, meta := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d", env.http.URL, newSID), nil)
	if code != 200 || num(meta["parent_session_id"]) != sid || num(meta["split_from_message_id"]) != splitID {
		t.Fatalf("meta=%d %v", code, meta)
	}
}

func TestMicroSnapshotRebuildKeepsRaw(t *testing.T) {
	env := newTestEnv(t, nil, nil)
	sess, _ := env.db.CreateSessionEx("micro", "", 0, 0)
	rawLong := strings.Repeat("RAW-OUTPUT-", 200)
	user := llm.Message{Role: llm.RoleUser, Content: "task"}
	if err := env.db.SaveMessageID(sess.ID, &user); err != nil {
		t.Fatal(err)
	}
	tool := llm.Message{Role: llm.RoleTool, Content: rawLong, Name: "bash", ToolCallID: "call_raw"}
	if err := env.db.SaveMessageID(sess.ID, &tool); err != nil {
		t.Fatal(err)
	}
	runID, _ := env.db.CreateRun(sess.ID, "default", "none", 1000, 60)
	reqID, _ := env.db.CreateRequest(runID, sess.ID, 0, 1, "stream", "m", "auto", "hash")
	folded := "[Folded tool output preview]"
	sys := "SYS PROMPT"
	entries, _ := json.Marshal([]infra.SnapshotEntry{
		{ID: 0, Role: "system", Content: &sys},
		{ID: user.ID, Role: "user"},
		{ID: tool.ID, Role: "tool", Name: "bash", Folded: true, Content: &folded},
	})
	if err := env.db.SaveContextSnapshot(reqID, sess.ID, runID, 0, string(entries)); err != nil {
		t.Fatal(err)
	}
	code, ctxResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/context?request_id=%d", env.http.URL, sess.ID, reqID), nil)
	if code != 200 {
		t.Fatalf("context=%d %v", code, ctxResp)
	}
	foldedIDs := ctxResp["micro_folded_ids"].([]any)
	if len(foldedIDs) != 1 || num(foldedIDs[0]) != tool.ID {
		t.Fatalf("folded ids=%v", foldedIDs)
	}
	cmsgs := ctxResp["messages"].([]any)
	if len(cmsgs) != 3 || cmsgs[0].(map[string]any)["content"] != sys || cmsgs[2].(map[string]any)["content"] != folded || cmsgs[2].(map[string]any)["folded"] != true {
		t.Fatalf("context=%v", cmsgs)
	}
	// 原始历史仍是完整原文
	_, rawResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/messages/%d", env.http.URL, sess.ID, tool.ID), nil)
	rawMsg := rawResp["message"].(map[string]any)
	if rawMsg["content"] != rawLong {
		t.Fatalf("raw message lost original content: len=%d", len(rawMsg["content"].(string)))
	}
	// 按消息位置投影
	code, proj := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/context?message_id=%d", env.http.URL, sess.ID, tool.ID), nil)
	if code != 200 || proj["source"] != "message_projection" {
		t.Fatalf("projection=%d %v", code, proj)
	}
}

func TestCancelAndRecovery(t *testing.T) {
	mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) { return "", true })
	env := newTestEnv(t, mock, nil)
	_, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{})
	sid := num(sess["session_id"])
	code, started := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{"text": "slow"})
	if code != http.StatusAccepted {
		t.Fatalf("run=%d %v", code, started)
	}
	runID := num(started["run_id"])
	deadline := time.Now().Add(3 * time.Second)
	for mock.streamCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if mock.streamCount() == 0 {
		t.Fatal("mock didn't receive request")
	}
	code, canc := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/cancel?wait=true", env.http.URL, sid), nil)
	if code != 200 || canc["status"] != "canceled" || canc["stopped"] != true {
		t.Fatalf("cancel=%d %v", code, canc)
	}
	_, rec := doJSON(t, "GET", fmt.Sprintf("%s/v1/runs/%d", env.http.URL, runID), nil)
	if rec["status"] != "canceled" {
		t.Fatalf("run after cancel=%v", rec)
	}
	_, evs := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/events", env.http.URL, sid), nil)
	if !contains(eventTypes(evs), "run.finished") {
		t.Fatalf("missing run.finished: %v", evs)
	}

	// 模拟异常退出遗留：waiting/running run + started 工具 + pending 请求
	staleRun, _ := env.db.CreateRun(sid, "default", "none", 100, 10)
	_, _ = env.db.CreateToolExecution(sid, staleRun, 0, 0, "c_stale", "bash", "{}")
	_, _ = env.db.CreateRequest(staleRun, sid, 0, 0, "stream", "m", "auto", "h")
	// 新建服务触发启动恢复
	srv2, err := New(env.cfg, env.db)
	if err != nil {
		t.Fatal(err)
	}
	defer srv2.Close()
	r1, t1, q1 := srv2.Recovered()
	if r1 < 1 || t1 < 1 || q1 < 1 {
		t.Fatalf("recovered runs=%d tools=%d requests=%d", r1, t1, q1)
	}
	gotRun, _ := env.db.GetRun(staleRun)
	if gotRun.Status != "interrupted" {
		t.Fatalf("stale run status=%s", gotRun.Status)
	}
	tels, _ := env.db.ListToolExecutions(sid, staleRun, 10)
	if len(tels) != 1 || tels[0].Status != "unknown" || !strings.Contains(tels[0].Error, "未知") {
		t.Fatalf("stale tool=%v", tels)
	}
	reqs, _ := env.db.ListRequests(sid, staleRun, 10)
	if len(reqs) != 1 || reqs[0].Status != "unknown" {
		t.Fatalf("stale request=%v", reqs)
	}
	// 历史仍可读
	msgs, err := env.db.LoadMessages(sid)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("history lost after recovery: len=%d err=%v", len(msgs), err)
	}
}

func TestEventsSSEFollow(t *testing.T) {
	mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) { return finalDelta("quick"), false })
	env := newTestEnv(t, mock, nil)
	_, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{})
	sid := num(sess["session_id"])
	if code, _ := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{"text": "hi", "wait": true}); code != 200 {
		t.Fatalf("run=%d", code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/v1/sessions/%d/events?follow=1", env.http.URL, sid), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("content-type=%s", resp.Header.Get("Content-Type"))
	}
	sc := bufio.NewScanner(resp.Body)
	found := false
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, "event: turn.completed") || strings.Contains(line, "event: run.finished") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("SSE did not deliver expected events: %v", sc.Err())
	}
}

func TestInvalidRunAndSplitLeaveNoOrphanSession(t *testing.T) {
	mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) { return finalDelta("ok"), false })
	env := newTestEnv(t, mock, nil)

	before := env.db.SessionCount()
	if code, resp := doJSON(t, "POST", env.http.URL+"/v1/run", map[string]any{"text": ""}); code != 400 {
		t.Fatalf("expected 400 for empty text, got %d %v", code, resp)
	}
	if code, resp := doJSON(t, "POST", env.http.URL+"/v1/run", map[string]any{"text": "hi", "pause_policy": "bogus"}); code != 400 {
		t.Fatalf("expected 400 for invalid pause_policy, got %d %v", code, resp)
	}
	if env.db.SessionCount() != before {
		t.Fatalf("invalid /v1/run created orphan sessions: before=%d after=%d", before, env.db.SessionCount())
	}

	// 创建合法会话并产生一个可 Split 边界
	_, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{})
	sid := num(sess["session_id"])
	if code, resp := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{"text": "seed", "wait": true}); code != 200 {
		t.Fatalf("seed run=%d %v", code, resp)
	}
	_, bResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/boundaries", env.http.URL, sid), nil)
	bounds := bResp["boundaries"].([]any)
	mid := num(bounds[len(bounds)-1].(map[string]any)["message_id"])

	beforeSplit := env.db.SessionCount()
	if code, resp := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/split", env.http.URL, sid), map[string]any{
		"message_id": mid, "text": "go", "pause_policy": "bogus",
	}); code != 400 {
		t.Fatalf("expected 400 for split with invalid pause_policy, got %d %v", code, resp)
	}
	if env.db.SessionCount() != beforeSplit {
		t.Fatalf("invalid /split created orphan session: before=%d after=%d", beforeSplit, env.db.SessionCount())
	}
}

func TestSessionRouteValidation(t *testing.T) {
	env := newTestEnv(t, nil, nil)
	for _, method := range []string{"GET", "POST"} {
		paths := []string{"status", "messages", "boundaries", "context", "stats", "events", "runs", "requests", "turns", "compactions", "tool-executions", "config"}
		if method == "POST" {
			paths = []string{"run", "pause", "resume", "cancel", "split"}
		}
		for _, path := range paths {
			for id, want := range map[string]int{"bad": 400, "999": 404} {
				code, resp := doJSON(t, method, env.http.URL+"/v1/sessions/"+id+"/"+path, nil)
				if code != want || resp["error"] == nil {
					t.Fatalf("%s %s/%s: %d %+v", method, id, path, code, resp)
				}
			}
		}
	}
}
