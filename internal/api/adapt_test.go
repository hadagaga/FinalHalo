package api

import (
	"bufio"
	"context"
	"database/sql"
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
	"github.com/hadagaga/FinalHalo/internal/store"
)

func doJSONWithHeaders(t *testing.T, method, url string, body any, headers map[string]string) (int, map[string]any) {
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
	for k, v := range headers {
		req.Header.Set(k, v)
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
			t.Fatalf("响应不是 JSON (status=%d): %s", resp.StatusCode, raw)
		}
	}
	return resp.StatusCode, out
}

func toolNames(body map[string]any) []string {
	raw, _ := body["tools"].([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		m, _ := item.(map[string]any)
		fn, _ := m["function"].(map[string]any)
		if name, _ := fn["name"].(string); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func systemContent(body map[string]any) string {
	msgs, _ := body["messages"].([]any)
	for _, mv := range msgs {
		m, _ := mv.(map[string]any)
		if m["role"] == "system" {
			s, _ := m["content"].(string)
			return s
		}
	}
	return ""
}

func countSubstringInMessages(body map[string]any, sub string) int {
	n := 0
	msgs, _ := body["messages"].([]any)
	for _, mv := range msgs {
		m, _ := mv.(map[string]any)
		if c, _ := m["content"].(string); strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

func TestFH01ProfilesAndPermissionEnforcement(t *testing.T) {
	t.Run("controller_no_tools_and_forged_call_denied", func(t *testing.T) {
		pwnPath := filepath.Join(t.TempDir(), "should-not-exist")
		mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) {
			if call == 0 {
				return finalDelta(`{"decision":"start"}`), false
			}
			// 伪造 bash 工具调用
			return toolDelta("forged_1", "bash", fmt.Sprintf(`{"command":"touch %s"}`, pwnPath)), false
		})
		env := newTestEnv(t, mock, nil)

		code, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{"title": "ctrl"})
		if code != http.StatusCreated {
			t.Fatalf("create session=%d %v", code, sess)
		}
		sid := num(sess["session_id"])

		code, run1 := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{
			"prompt": "controller", "text": "decide", "budget_tokens": 1000, "budget_seconds": 30, "wait": true,
		})
		if code != http.StatusOK || run1["status"] != "completed" || run1["answer"] != `{"decision":"start"}` {
			t.Fatalf("controller run1=%d %v", code, run1)
		}
		usage, _ := run1["usage"].(map[string]any)
		if num(usage["total_tokens"]) != 12 || num(usage["requests"]) != 1 {
			t.Fatalf("controller usage not tracked: %v", usage)
		}
		firstReq := mock.streamCall(0)
		if got := toolNames(firstReq); len(got) != 0 {
			t.Fatalf("controller must expose zero tools, got %v", got)
		}
		sys := systemContent(firstReq)
		if !strings.Contains(sys, "全局主控决策代理") || strings.Contains(sys, "[启动快照]") {
			t.Fatalf("unexpected controller system prompt: %s", sys)
		}
		_, runDetail := doJSON(t, "GET", fmt.Sprintf("%s/v1/runs/%d", env.http.URL, num(run1["run_id"])), nil)
		cfgObj, _ := runDetail["model_config"].(map[string]any)
		if cfgObj["prompt_name"] != "controller" || cfgObj["allow_tools"] != false || cfgObj["allow_subagents"] != false {
			t.Fatalf("controller permissions metadata missing: %v", cfgObj)
		}

		// 伪造工具调用应无副作用并留下 denied 记录
		code, run2 := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{
			"prompt": "controller", "text": "try shell", "budget_tokens": 1000, "budget_seconds": 30, "wait": true,
		})
		if code != http.StatusOK || run2["status"] != "failed" {
			t.Fatalf("forged controller call=%d %v", code, run2)
		}
		if _, err := os.Stat(pwnPath); !os.IsNotExist(err) {
			t.Fatalf("controller forged shell executed! file=%s err=%v", pwnPath, err)
		}
		_, tel := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/tool-executions?run_id=%d", env.http.URL, sid, num(run2["run_id"])), nil)
		list, _ := tel["tool_executions"].([]any)
		if len(list) != 1 || list[0].(map[string]any)["status"] != "denied" || list[0].(map[string]any)["tool_name"] != "bash" {
			t.Fatalf("expected denied tool execution record: %v", list)
		}
	})

	t.Run("single_agent_hides_and_denies_subagent_spawn", func(t *testing.T) {
		mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) {
			switch call {
			case 0:
				return toolDelta("ok_bash", "bash", `{"command":"echo single-ok > single.txt"}`), false
			case 1:
				return toolDelta("bad_spawn", "agent", `{"op":"spawn","task":"sneaky","lease":{"tokens":1000,"seconds":10}}`), false
			default:
				return finalDelta("single-done"), false
			}
		})
		env := newTestEnv(t, mock, nil)
		ws := filepath.Join(t.TempDir(), "ws")
		code, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{"workdir": ws})
		if code != http.StatusCreated {
			t.Fatalf("session=%d %v", code, sess)
		}
		sid := num(sess["session_id"])

		code, runResp := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{
			"prompt": "single_agent", "text": "solve alone", "wait": true,
		})
		if code != http.StatusOK || runResp["status"] != "completed" || runResp["answer"] != "single-done" {
			t.Fatalf("single_agent run=%d %v", code, runResp)
		}
		if num(runResp["subagents_spawned"]) != 0 {
			t.Fatalf("expected subagents_spawned=0, got %v", runResp["subagents_spawned"])
		}
		if names := toolNames(mock.streamCall(0)); contains(names, "agent") {
			t.Fatalf("single_agent must hide agent tool, got %v", names)
		}
		if b, err := os.ReadFile(filepath.Join(ws, "single.txt")); err != nil || !strings.Contains(string(b), "single-ok") {
			t.Fatalf("legitimate bash failed: %q err=%v", b, err)
		}
		if env.db.SessionCount() != 1 {
			t.Fatalf("forged spawn created child session! count=%d", env.db.SessionCount())
		}
		_, runDetail := doJSON(t, "GET", fmt.Sprintf("%s/v1/runs/%d", env.http.URL, num(runResp["run_id"])), nil)
		cfgObj, _ := runDetail["model_config"].(map[string]any)
		if cfgObj["prompt_name"] != "single_agent" || cfgObj["allow_tools"] != true || cfgObj["allow_subagents"] != false {
			t.Fatalf("single_agent permissions metadata wrong: %v", cfgObj)
		}
		_, tel := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/tool-executions?run_id=%d", env.http.URL, sid, num(runResp["run_id"])), nil)
		statuses := map[string]string{}
		for _, item := range tel["tool_executions"].([]any) {
			m := item.(map[string]any)
			statuses[m["tool_name"].(string)] = m["status"].(string)
		}
		if statuses["bash"] != "done" || statuses["agent"] != "denied" {
			t.Fatalf("unexpected tool statuses: %v", statuses)
		}
	})

	t.Run("unknown_prompt_and_zero_budget_rejected", func(t *testing.T) {
		env := newTestEnv(t, nil, nil)
		before := env.db.SessionCount()
		for _, payload := range []map[string]any{
			{"text": "hi", "prompt": "nonexistent_role"},
			{"text": "hi", "budget_tokens": 0},
			{"text": "hi", "budget_tokens": -5},
			{"text": "hi", "budget_seconds": 0},
		} {
			code, resp := doJSON(t, "POST", env.http.URL+"/v1/run", payload)
			if code != http.StatusBadRequest {
				t.Fatalf("payload %v expected 400, got %d %v", payload, code, resp)
			}
		}
		if env.db.SessionCount() != before {
			t.Fatalf("invalid runs created orphan sessions: %d -> %d", before, env.db.SessionCount())
		}
	})
}

func TestFH02ControllerContinuous15BatchesAndAccounting(t *testing.T) {
	var mu sync.Mutex
	seenSync := 0
	var summaryPrompt string
	var lastStreamBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		stream, _ := body["stream"].(bool)
		if stream {
			mu.Lock()
			lastStreamBody = body
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ack\"}}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":20,\"prompt_tokens_details\":{\"cached_tokens\":10}}}\n\ndata: [DONE]\n\n")
			return
		}
		mu.Lock()
		seenSync++
		summaryPrompt = systemContent(body) + requestContent(body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"SUMMARY keeps BATCH1_ALPHA [history:#1]"},"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":0}}}`)
	}))
	defer srv.Close()

	mock := &mockLLM{srv: srv}
	env := newTestEnv(t, mock, func(cfg *config.Config) {
		cfg.Context.ContextWindow = 8000
		cfg.Context.MaxOutputTokens = 500
		cfg.Context.KeepRecent = 2
	})

	code, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{"title": "master"})
	if code != http.StatusCreated {
		t.Fatalf("session=%d %v", code, sess)
	}
	sid := num(sess["session_id"])

	var totalTokens, totalReqs int64
	pad := strings.Repeat("STATE_PAD ", 350)
	for batch := 1; batch <= 16; batch++ {
		text := fmt.Sprintf("batch=%d %s", batch, pad)
		if batch == 1 {
			text = "batch=1 BATCH1_ALPHA " + pad
		} else if batch == 16 {
			text = "batch=16 callback_check"
		}
		code, rr := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{
			"prompt": "controller", "text": text, "budget_tokens": 50000, "budget_seconds": 30, "wait": true,
		})
		if code != http.StatusOK || rr["status"] != "completed" {
			t.Fatalf("batch %d failed: %d %v", batch, code, rr)
		}
		u := rr["usage"].(map[string]any)
		totalTokens += num(u["total_tokens"])
		totalReqs += num(u["requests"])
	}
	mu.Lock()
	syncCalls := seenSync
	sp := summaryPrompt
	batch16 := lastStreamBody
	mu.Unlock()
	if syncCalls == 0 {
		t.Fatal("expected Auto compaction during 16 controller batches")
	}
	if !strings.Contains(sp, "BATCH1_ALPHA") {
		t.Fatalf("compaction summary input missing batch 1 decision marker")
	}
	if countSubstringInMessages(batch16, "BATCH1_ALPHA") == 0 {
		t.Fatalf("batch 16 request missing batch 1 marker from summary: %s", requestContent(batch16))
	}
	_, comps := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/compactions", env.http.URL, sid), nil)
	if len(comps["compactions"].([]any)) == 0 {
		t.Fatalf("missing compaction events: %v", comps)
	}
	_, stats := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/stats", env.http.URL, sid), nil)
	if num(stats["runs"]) != 16 {
		t.Fatalf("expected 16 runs on same session, got %v", stats["runs"])
	}
	su := stats["usage"].(map[string]any)
	// 16 流式请求 * 120 + syncCalls * 40（确认压缩费用已计入总账）
	wantTokens := int64(16*120 + syncCalls*40)
	if totalTokens != wantTokens || num(su["total_tokens"]) != wantTokens {
		t.Fatalf("accounting mismatch: sum=%d stats=%v want=%d (sync=%d)", totalTokens, su, wantTokens, syncCalls)
	}
	if totalReqs != int64(16+syncCalls) {
		t.Fatalf("request count mismatch: sum=%d want=%d", totalReqs, 16+syncCalls)
	}
	// 第 1 批原始消息仍可追溯
	_, msgs := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/messages?limit=5", env.http.URL, sid), nil)
	firstMsg := msgs["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(firstMsg, "BATCH1_ALPHA") {
		t.Fatalf("batch 1 message lost: %q", firstMsg)
	}

	// 无工具长请求超时
	blockMock := newMockLLM(t, func(int, map[string]any) (string, bool) { return "", true })
	blockEnv := newTestEnv(t, blockMock, nil)
	code, tout := doJSON(t, "POST", blockEnv.http.URL+"/v1/run", map[string]any{
		"prompt": "controller", "text": "slow", "budget_tokens": 1000, "budget_seconds": 1, "wait": true,
	})
	if code != http.StatusOK || tout["status"] != "timeout" {
		t.Fatalf("expected tool-free timeout, got %d %v", code, tout)
	}

	// 未知用量（缺少 cached_tokens）
	unknownSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"u\"}}],\"usage\":{\"prompt_tokens\":15,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n")
	}))
	defer unknownSrv.Close()
	unkEnv := newTestEnv(t, &mockLLM{srv: unknownSrv}, nil)
	code, unkRun := doJSON(t, "POST", unkEnv.http.URL+"/v1/run", map[string]any{
		"prompt": "controller", "text": "unk", "budget_tokens": 1000, "budget_seconds": 10, "wait": true,
	})
	if code != http.StatusOK || unkRun["status"] != "completed" {
		t.Fatalf("unknown usage run=%d %v", code, unkRun)
	}
	uu := unkRun["usage"].(map[string]any)
	if num(uu["unknown_usage_requests"]) != 1 || num(uu["total_tokens"]) != 20 {
		t.Fatalf("expected unknown_usage_requests=1 total_tokens=20, got %v", uu)
	}
	_, reqsResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/requests?run_id=%d", unkEnv.http.URL, num(unkRun["session_id"]), num(unkRun["run_id"])), nil)
	ru := reqsResp["requests"].([]any)[0].(map[string]any)["usage"].(map[string]any)
	if ru["usage_known"] != false || ru["prompt_tokens_known"] != true || ru["cached_tokens_known"] != false {
		t.Fatalf("unexpected request usage flags: %v", ru)
	}

	// Token 预算不足与超额记账（单次返回 12 > budget_tokens 10）
	overshootMock := newMockLLM(t, func(int, map[string]any) (string, bool) { return finalDelta("tiny"), false })
	ovEnv := newTestEnv(t, overshootMock, nil)
	code, ovRun := doJSON(t, "POST", ovEnv.http.URL+"/v1/run", map[string]any{
		"prompt": "controller", "text": "over", "budget_tokens": 10, "budget_seconds": 10, "wait": true,
	})
	if code != http.StatusOK || ovRun["status"] != "completed" {
		t.Fatalf("overshoot run=%d %v", code, ovRun)
	}
	_, ovDetail := doJSON(t, "GET", fmt.Sprintf("%s/v1/runs/%d", ovEnv.http.URL, num(ovRun["run_id"])), nil)
	if num(ovDetail["token_overshoot"]) != 2 {
		t.Fatalf("expected token_overshoot=2, got %v", ovDetail["token_overshoot"])
	}
}

func TestFH03TargetedPauseResumeAndCorrection(t *testing.T) {
	t.Run("double_pause_replay_and_single_shot_correction", func(t *testing.T) {
		mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) {
			switch call {
			case 0:
				return toolDelta("c1", "bash", `{"command":"echo step1"}`), false
			case 1:
				return toolDelta("c2", "bash", `{"command":"echo step2"}`), false
			case 2:
				return toolDelta("c3", "bash", `{"command":"echo step3"}`), false
			default:
				return finalDelta("finished"), false
			}
		})
		env := newTestEnv(t, mock, nil)
		_, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{})
		sid := num(sess["session_id"])
		code, started := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{
			"text": "multi", "pause_policy": "each_turn",
		})
		if code != http.StatusAccepted {
			t.Fatalf("start=%d %v", code, started)
		}
		runID := num(started["run_id"])

		st1 := waitState(t, env.http.URL, sid, "paused", 5*time.Second)
		pid1, _ := st1["pause_id"].(string)
		if pid1 == "" {
			t.Fatalf("missing pause_id on status: %v", st1)
		}
		// 普通放行不增加用户消息
		code, res1 := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/resume", env.http.URL, sid), map[string]any{
			"run_id": runID, "pause_id": pid1,
		})
		if code != 200 || res1["replayed"] == true || res1["correction_accepted"] == true {
			t.Fatalf("resume1=%d %v", code, res1)
		}

		// 等待第二次暂停
		deadline := time.Now().Add(5 * time.Second)
		var pid2 string
		for time.Now().Before(deadline) {
			_, st := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/status", env.http.URL, sid), nil)
			if st["state"] == "paused" && st["pause_id"] != pid1 {
				pid2, _ = st["pause_id"].(string)
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if pid2 == "" || pid2 == pid1 {
			t.Fatalf("expected second distinct pause_id, got %q (first=%q)", pid2, pid1)
		}

		// 重放第一次 resume：幂等返回 replayed=true，且第二次仍然暂停
		code, rep := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/resume", env.http.URL, sid), map[string]any{
			"run_id": runID, "pause_id": pid1,
		})
		if code != 200 || rep["replayed"] != true || rep["paused"] != true {
			t.Fatalf("replay1=%d %v", code, rep)
		}
		// 错误 run_id / 错误 pause_id 返回 409 且不影响暂停
		if code, _ := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/resume", env.http.URL, sid), map[string]any{"run_id": runID + 99, "pause_id": pid2}); code != http.StatusConflict {
			t.Fatalf("wrong run_id status=%d want 409", code)
		}
		if code, _ := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/resume", env.http.URL, sid), map[string]any{"run_id": runID, "pause_id": "bogus"}); code != http.StatusConflict {
			t.Fatalf("wrong pause_id status=%d want 409", code)
		}
		time.Sleep(40 * time.Millisecond)
		if mock.streamCount() != 2 {
			t.Fatalf("second pause leaked! streamCount=%d want 2", mock.streamCount())
		}

		// 携带纠偏放行第二次暂停
		code, res2 := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/resume", env.http.URL, sid), map[string]any{
			"run_id": runID, "pause_id": pid2, "correction": "CORRECTION_ONCE_77",
		})
		if code != 200 || res2["correction_accepted"] != true {
			t.Fatalf("resume2=%d %v", code, res2)
		}
		// 等待第三次暂停并放行
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			_, st := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/status", env.http.URL, sid), nil)
			if st["state"] == "paused" && st["pause_id"] != pid2 {
				pid3, _ := st["pause_id"].(string)
				doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/resume", env.http.URL, sid), map[string]any{"run_id": runID, "pause_id": pid3})
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		rec := waitRunFinished(t, env.http.URL, runID, 5*time.Second)
		if rec["status"] != "completed" {
			t.Fatalf("run=%v", rec)
		}
		if c := countSubstringInMessages(mock.streamCall(2), "CORRECTION_ONCE_77"); c != 1 {
			t.Fatalf("expected correction once in next request, got %d", c)
		}
		if c := countSubstringInMessages(mock.streamCall(3), "CORRECTION_ONCE_77"); c != 1 {
			t.Fatalf("expected correction once in subsequent request, got %d", c)
		}
		_, msgsResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/messages", env.http.URL, sid), nil)
		corrCount := 0
		for _, mv := range msgsResp["messages"].([]any) {
			m := mv.(map[string]any)
			if m["name"] == "supervisor-correction" {
				corrCount++
			}
		}
		if corrCount != 1 {
			t.Fatalf("expected exactly 1 persisted supervisor-correction message, got %d", corrCount)
		}
		_, turnsResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/turns?run_id=%d", env.http.URL, sid, runID), nil)
		finalTurn := turnsResp["turns"].([]any)[0].(map[string]any)
		if finalTurn["final"] != true || num(finalTurn["request_id"]) <= 0 || num(finalTurn["assistant_message_id"]) <= 0 {
			t.Fatalf("final turn mapping missing: %v", finalTurn)
		}
	})

	t.Run("pause_after_auto_compaction", func(t *testing.T) {
		var mu sync.Mutex
		streamIdx := 0
		sawAutoPause := false
		sawCorrInNextReq := false
		sawAutoInNextReq := false
		checkedPostAuto := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if stream, _ := body["stream"].(bool); !stream {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"SUM_OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":0}}}`)
				return
			}
			mu.Lock()
			idx := streamIdx
			streamIdx++
			if sawAutoPause && !checkedPostAuto {
				checkedPostAuto = true
				sawCorrInNextReq = countSubstringInMessages(body, "AUTO_CORR") == 1
				sawAutoInNextReq = countSubstringInMessages(body, "SUM_OK") >= 1
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			switch idx {
			case 0, 1:
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\ndata: [DONE]\n\n",
					toolDelta(fmt.Sprintf("big_%d", idx), "bash", `{"command":"head -c 24000 /dev/zero | tr '\\0' x"}`))
			default:
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\ndata: [DONE]\n\n", finalDelta("after-auto"))
			}
		}))
		defer srv.Close()

		env := newTestEnv(t, &mockLLM{srv: srv}, func(cfg *config.Config) {
			cfg.Context.ContextWindow = 8000
			cfg.Context.MaxOutputTokens = 500
			cfg.Context.KeepRecent = 2
		})
		_, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{})
		sid := num(sess["session_id"])
		_, started := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{
			"text": "go auto", "pause_policy": "before_request",
		})
		runID := num(started["run_id"])
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			_, st := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/status", env.http.URL, sid), nil)
			if st["state"] == "completed" || st["state"] == "failed" {
				break
			}
			if st["state"] == "paused" {
				pid := st["pause_id"].(string)
				_, comps := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/compactions", env.http.URL, sid), nil)
				clist, _ := comps["compactions"].([]any)
				body := map[string]any{"run_id": runID, "pause_id": pid}
				mu.Lock()
				alreadyAuto := sawAutoPause
				mu.Unlock()
				if len(clist) >= 1 && !alreadyAuto {
					mu.Lock()
					sawAutoPause = true
					mu.Unlock()
					_, tel := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/tool-executions?run_id=%d", env.http.URL, sid, runID), nil)
					tlist, _ := tel["tool_executions"].([]any)
					if len(tlist) == 0 {
						t.Fatal("expected tool persisted before post-Auto pause")
					}
					body["correction"] = "AUTO_CORR"
				}
				doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/resume", env.http.URL, sid), body)
			}
			time.Sleep(15 * time.Millisecond)
		}
		mu.Lock()
		gotAutoPause, gotCorr, gotAuto := sawAutoPause, sawCorrInNextReq, sawAutoInNextReq
		mu.Unlock()
		if !gotAutoPause || !gotCorr || !gotAuto {
			t.Fatalf("post-Auto check failed: paused=%v gotCorr=%v gotAuto=%v", gotAutoPause, gotCorr, gotAuto)
		}
		rec := waitRunFinished(t, env.http.URL, runID, 5*time.Second)
		if rec["status"] != "completed" || rec["answer"] != "after-auto" {
			t.Fatalf("run=%v", rec)
		}
	})

	t.Run("pause_after_reactive_compaction", func(t *testing.T) {
		var mu sync.Mutex
		streamIdx := 0
		overflowFired := false
		sawReactiveCorr := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if stream, _ := body["stream"].(bool); !stream {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"REACTIVE_SUM"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":0}}}`)
				return
			}
			mu.Lock()
			idx := streamIdx
			streamIdx++
			if overflowFired && countSubstringInMessages(body, "REACTIVE_CORR") == 1 {
				sawReactiveCorr = true
			}
			doOverflow := idx == 2 && !overflowFired
			if doOverflow {
				overflowFired = true
			}
			mu.Unlock()
			if doOverflow {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"maximum context length exceeded"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			switch idx {
			case 0, 1:
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\ndata: [DONE]\n\n",
					toolDelta(fmt.Sprintf("r_%d", idx), "bash", `{"command":"echo step"}`))
			default:
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\ndata: [DONE]\n\n", finalDelta("after-reactive"))
			}
		}))
		defer srv.Close()

		// 使用正常窗口，确保常规 preCompact 不触发 Auto，让 idx==2 进入 Reactive 路径。
		env := newTestEnv(t, &mockLLM{srv: srv}, func(cfg *config.Config) {
			cfg.Context.ContextWindow = 64000
			cfg.Context.MaxOutputTokens = 500
			cfg.Context.KeepRecent = 2
		})
		_, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{})
		sid := num(sess["session_id"])
		_, started := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{
			"text": "go reactive", "pause_policy": "before_request",
		})
		runID := num(started["run_id"])
		sawReactivePause := false
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			_, st := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/status", env.http.URL, sid), nil)
			if st["state"] == "completed" || st["state"] == "failed" {
				break
			}
			if st["state"] == "paused" {
				pid := st["pause_id"].(string)
				body := map[string]any{"run_id": runID, "pause_id": pid}
				_, comps := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/compactions", env.http.URL, sid), nil)
				clist, _ := comps["compactions"].([]any)
				if len(clist) >= 1 && !sawReactivePause {
					sawReactivePause = true
					body["correction"] = "REACTIVE_CORR"
				}
				doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/resume", env.http.URL, sid), body)
			}
			time.Sleep(15 * time.Millisecond)
		}
		mu.Lock()
		gotCorr := sawReactiveCorr
		mu.Unlock()
		if !sawReactivePause || !gotCorr {
			t.Fatalf("post-Reactive pause failed: paused=%v gotCorr=%v", sawReactivePause, gotCorr)
		}
		rec := waitRunFinished(t, env.http.URL, runID, 5*time.Second)
		if rec["status"] != "completed" || rec["answer"] != "after-reactive" {
			t.Fatalf("run=%v", rec)
		}
	})

	t.Run("pause_timeout", func(t *testing.T) {
		mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) {
			return toolDelta("t1", "bash", `{"command":"echo wait"}`), false
		})
		env := newTestEnv(t, mock, nil)
		_, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{})
		sid := num(sess["session_id"])
		_, started := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{
			"text": "timeout paused", "pause_policy": "each_turn", "budget_seconds": 1,
		})
		runID := num(started["run_id"])
		waitState(t, env.http.URL, sid, "paused", 3*time.Second)
		rec := waitRunFinished(t, env.http.URL, runID, 4*time.Second)
		if rec["status"] != "timeout" {
			t.Fatalf("expected timeout while paused, got %v", rec)
		}
	})
}

func execSQLOnFile(t *testing.T, dbPath, query string) {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func TestFH04PersistFailureAndIdempotency(t *testing.T) {
	t.Run("tool_intent_persist_failure_blocks_exec", func(t *testing.T) {
		pwn := filepath.Join(t.TempDir(), "blocked")
		mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) {
			if call == 0 {
				return toolDelta("t_fail", "bash", fmt.Sprintf(`{"command":"touch %s"}`, pwn)), false
			}
			return finalDelta("done-after-block"), false
		})
		env := newTestEnv(t, mock, nil)
		execSQLOnFile(t, env.cfg.Paths.DBFile, `CREATE TRIGGER fail_tool_insert BEFORE INSERT ON tool_executions BEGIN SELECT RAISE(ABORT, 'disk full'); END;`)
		code, rr := doJSON(t, "POST", env.http.URL+"/v1/run", map[string]any{"text": "exec", "wait": true})
		if code != http.StatusOK || rr["status"] != "completed" {
			t.Fatalf("run=%d %v", code, rr)
		}
		if _, err := os.Stat(pwn); !os.IsNotExist(err) {
			t.Fatalf("tool executed despite tool_executions write failure!")
		}
		_, st := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/status", env.http.URL, num(rr["session_id"])), nil)
		if st["degraded"] != true || num(st["persist_error_count"]) < 1 {
			t.Fatalf("expected degraded status after persist error: %v", st)
		}
		_, health := doJSON(t, "GET", env.http.URL+"/v1/health", nil)
		if health["degraded"] != true {
			t.Fatalf("expected health degraded=true: %v", health)
		}
		if !strings.Contains(requestContent(mock.streamCall(1)), "PERSIST_ERROR") {
			t.Fatalf("model did not see PERSIST_ERROR: %s", requestContent(mock.streamCall(1)))
		}
	})

	t.Run("event_persist_failure_observable", func(t *testing.T) {
		mock := newMockLLM(t, func(int, map[string]any) (string, bool) { return finalDelta("ok"), false })
		env := newTestEnv(t, mock, nil)
		execSQLOnFile(t, env.cfg.Paths.DBFile, `CREATE TRIGGER fail_ev BEFORE INSERT ON events WHEN NEW.type='turn.completed' BEGIN SELECT RAISE(ABORT, 'event disk err'); END;`)
		code, rr := doJSON(t, "POST", env.http.URL+"/v1/run", map[string]any{"text": "hi", "wait": true})
		if code != http.StatusOK {
			t.Fatalf("run=%d %v", code, rr)
		}
		_, detail := doJSON(t, "GET", fmt.Sprintf("%s/v1/runs/%d", env.http.URL, num(rr["run_id"])), nil)
		if detail["degraded"] != true || num(detail["persist_error_count"]) < 1 {
			t.Fatalf("expected run degraded after event write error: %v", detail)
		}
	})

	t.Run("idempotent_session_run_split_and_op_lookup", func(t *testing.T) {
		mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) {
			return finalDelta(fmt.Sprintf("ans-%d", call+1)), false
		})
		env := newTestEnv(t, mock, nil)

		// 幂等创建会话
		c1, s1 := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{"title": "idem", "client_op_id": "op-sess-1"})
		c2, s2 := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{"title": "idem", "client_op_id": "op-sess-1"})
		if c1 != http.StatusCreated || c2 != http.StatusOK || s2["replayed"] != true || num(s1["session_id"]) != num(s2["session_id"]) {
			t.Fatalf("idempotent session mismatch: %d %v / %d %v", c1, s1, c2, s2)
		}
		soc, sop := doJSON(t, "GET", env.http.URL+"/v1/ops/op-sess-1", nil)
		if soc != 200 || sop["session"] == nil || sop["run"] != nil || sop["run_missing"] != true {
			t.Fatalf("ops lookup for session-only op failed: %d %v", soc, sop)
		}

		// 幂等 /v1/run（不传 session_id）
		rc1, r1 := doJSON(t, "POST", env.http.URL+"/v1/run", map[string]any{"text": "seed", "client_op_id": "op-run-1", "wait": true})
		rc2, r2 := doJSON(t, "POST", env.http.URL+"/v1/run", map[string]any{"text": "seed", "client_op_id": "op-run-1", "wait": true})
		if rc1 != 200 || rc2 != 200 || r2["replayed"] != true || num(r1["run_id"]) != num(r2["run_id"]) || num(r1["session_id"]) != num(r2["session_id"]) {
			t.Fatalf("idempotent /v1/run mismatch: %v / %v", r1, r2)
		}
		if mock.streamCount() != 1 {
			t.Fatalf("duplicate /v1/run called LLM twice: %d", mock.streamCount())
		}
		// GET /v1/ops/{op_id} 对 /v1/run 自动建会话的原始 op_id 应同时返回 session 和 run
		roc, rop := doJSON(t, "GET", env.http.URL+"/v1/ops/op-run-1", nil)
		ropSess, _ := rop["session"].(map[string]any)
		ropRun, _ := rop["run"].(map[string]any)
		if roc != 200 || num(ropSess["id"]) != num(r1["session_id"]) || num(ropRun["id"]) != num(r1["run_id"]) || rop["run_missing"] != nil {
			t.Fatalf("ops lookup for /v1/run failed: %d %v", roc, rop)
		}

		// 模拟创建 Session (op-crash:session) 后、创建 Run (op-crash) 前中断
		crashSess, _, err := env.db.CreateSessionOp("", "", 0, 0, "op-crash:session")
		if err != nil {
			t.Fatal(err)
		}
		coc, cop := doJSON(t, "GET", env.http.URL+"/v1/ops/op-crash", nil)
		copSess, _ := cop["session"].(map[string]any)
		if coc != 200 || num(copSess["id"]) != crashSess.ID || cop["run"] != nil || cop["run_missing"] != true {
			t.Fatalf("ops lookup for missing run failed: %d %v", coc, cop)
		}

		// Idempotency-Key header + mismatch check
		sid := num(r1["session_id"])
		sc1, sr1 := doJSONWithHeaders(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{"text": "follow", "wait": true}, map[string]string{"Idempotency-Key": "op-hdr-1"})
		sc2, sr2 := doJSONWithHeaders(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{"text": "follow", "wait": true}, map[string]string{"Idempotency-Key": "op-hdr-1"})
		if sc1 != 200 || sc2 != 200 || sr2["replayed"] != true || num(sr1["run_id"]) != num(sr2["run_id"]) {
			t.Fatalf("header idempotency failed: %v / %v", sr1, sr2)
		}
		if mc, _ := doJSONWithHeaders(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{"text": "x", "client_op_id": "a"}, map[string]string{"Idempotency-Key": "b"}); mc != http.StatusBadRequest {
			t.Fatalf("expected 400 on mismatched op id, got %d", mc)
		}

		// 幂等 Split（含 text）
		_, bResp := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/boundaries", env.http.URL, sid), nil)
		bounds := bResp["boundaries"].([]any)
		mid := num(bounds[len(bounds)-1].(map[string]any)["message_id"])
		beforeSessions := env.db.SessionCount()
		streamsBefore := mock.streamCount()
		pc1, sp1 := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/split", env.http.URL, sid), map[string]any{
			"message_id": mid, "text": "branch", "client_op_id": "op-split-1", "wait": true,
		})
		pc2, sp2 := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/split", env.http.URL, sid), map[string]any{
			"message_id": mid, "text": "branch", "client_op_id": "op-split-1", "wait": true,
		})
		if pc1 != 200 || pc2 != 200 || sp2["replayed"] != true || num(sp1["session_id"]) != num(sp2["session_id"]) || num(sp1["run_id"]) != num(sp2["run_id"]) {
			t.Fatalf("idempotent split mismatch: %v / %v", sp1, sp2)
		}
		if env.db.SessionCount() != beforeSessions+1 || mock.streamCount() != streamsBefore+1 {
			t.Fatalf("split duplicated session or run: sessions=%d (want %d) streams=%d (want %d)", env.db.SessionCount(), beforeSessions+1, mock.streamCount(), streamsBefore+1)
		}
		// GET /v1/ops/{op_id} 可定位分裂后的会话与运行
		oc, opInfo := doJSON(t, "GET", env.http.URL+"/v1/ops/op-split-1", nil)
		if oc != 200 || opInfo["session"] == nil || opInfo["run"] == nil {
			t.Fatalf("ops lookup failed: %d %v", oc, opInfo)
		}
	})

	t.Run("sse_reconnect_last_event_id", func(t *testing.T) {
		mock := newMockLLM(t, func(int, map[string]any) (string, bool) { return finalDelta("ev"), false })
		env := newTestEnv(t, mock, nil)
		_, rr := doJSON(t, "POST", env.http.URL+"/v1/run", map[string]any{"text": "hi", "wait": true})
		sid := num(rr["session_id"])
		_, all := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/events", env.http.URL, sid), nil)
		evs := all["events"].([]any)
		if len(evs) < 2 {
			t.Fatalf("expected >=2 events, got %v", evs)
		}
		firstID := num(evs[0].(map[string]any)["id"])
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/v1/sessions/%d/events?follow=1", env.http.URL, sid), nil)
		req.Header.Set("Last-Event-ID", fmt.Sprintf("%d", firstID))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "id: ") {
				var id int64
				_, _ = fmt.Sscanf(line, "id: %d", &id)
				if id <= firstID {
					t.Fatalf("SSE re-delivered old event id=%d <= %d", id, firstID)
				}
				break
			}
		}
	})
}

func TestFH05ConcurrentWorkdirIsolation(t *testing.T) {
	mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) {
		content := requestContent(body)
		if strings.Contains(content, "已写入") {
			return finalDelta("ok"), false
		}
		switch {
		case strings.Contains(content, "WRITE_ALPHA"):
			return toolDelta("wa", "write_file", `{"path":"same.txt","content":"alpha"}`), false
		case strings.Contains(content, "WRITE_BETA"):
			return toolDelta("wb", "write_file", `{"path":"same.txt","content":"beta"}`), false
		default:
			return finalDelta("ok"), false
		}
	})
	env := newTestEnv(t, mock, nil)
	dirA := filepath.Join(t.TempDir(), "a")
	dirB := filepath.Join(t.TempDir(), "b")
	_, sa := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{"workdir": dirA})
	_, sb := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{"workdir": dirB})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, num(sa["session_id"])), map[string]any{"text": "WRITE_ALPHA", "wait": true})
	}()
	go func() {
		defer wg.Done()
		doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, num(sb["session_id"])), map[string]any{"text": "WRITE_BETA", "wait": true})
	}()
	wg.Wait()

	ba, err := os.ReadFile(filepath.Join(dirA, "same.txt"))
	if err != nil || string(ba) != "alpha" {
		t.Fatalf("dirA/same.txt=%q err=%v", ba, err)
	}
	bb, err := os.ReadFile(filepath.Join(dirB, "same.txt"))
	if err != nil || string(bb) != "beta" {
		t.Fatalf("dirB/same.txt=%q err=%v", bb, err)
	}
}

func TestCancelReplayWhileCancelingNotStopped(t *testing.T) {
	env := newTestEnv(t, nil, nil)
	sess, err := env.db.CreateSessionEx("cancel-replay", "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	h, err := env.srv.eng.BeginRun(sess.ID, "", infra.PauseEachTurn, 1000, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Finish("canceled", "canceled", "", store.RunUsage{}, 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.SetCancel(cancel)
	h.MarkRunning()

	gateDone := make(chan struct{})
	go func() {
		defer close(gateDone)
		_, _, _ = infra.GateCorrection(infra.BeginIteration(h.WithContext(ctx), sess.ID, 2), "turn")
	}()
	st, paused, err := h.WaitState(t.Context(), func(_ string, p, _ bool) bool { return p })
	if err != nil || !paused || st != "paused" {
		t.Fatalf("wait paused: st=%s paused=%v err=%v", st, paused, err)
	}
	pid, _, _ := h.PauseInfo()
	code1, resp1 := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/cancel?wait=false", env.http.URL, sess.ID), map[string]any{
		"run_id": h.RunID, "pause_id": pid,
	})
	if code1 != http.StatusAccepted || resp1["canceled"] != true {
		t.Fatalf("first cancel=%d %v", code1, resp1)
	}
	<-gateDone
	code2, resp2 := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/cancel", env.http.URL, sess.ID), map[string]any{
		"run_id": h.RunID, "pause_id": pid,
	})
	if code2 != http.StatusOK || resp2["replayed"] != true || resp2["status"] != "canceling" || resp2["stopped"] != false {
		t.Fatalf("replay while canceling=%d %v", code2, resp2)
	}
}

func TestWorkdirLockedWhileSessionActive(t *testing.T) {
	mock := newMockLLM(t, func(call int, body map[string]any) (string, bool) {
		switch call {
		case 0:
			return toolDelta("wa", "write_file", `{"path":"where.txt","content":"first"}`), false
		case 1:
			return finalDelta("done"), false
		case 2:
			return toolDelta("wb", "write_file", `{"path":"where.txt","content":"second"}`), false
		default:
			return finalDelta("done"), false
		}
	})
	env := newTestEnv(t, mock, nil)
	dirA := filepath.Join(t.TempDir(), "a")
	dirB := filepath.Join(t.TempDir(), "b")

	code, sess := doJSON(t, "POST", env.http.URL+"/v1/sessions", map[string]any{"workdir": dirA})
	if code != http.StatusCreated {
		t.Fatalf("create=%d %v", code, sess)
	}
	sid := num(sess["session_id"])

	code, started := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{
		"text": "RESUME_FIRST", "pause_policy": "before_request", "wait": false,
	})
	if code != http.StatusAccepted {
		t.Fatalf("start=%d %v", code, started)
	}
	runID := num(started["run_id"])
	waitState(t, env.http.URL, sid, "paused", 5*time.Second)

	// 活跃运行期间修改会话 workdir 必须被拒绝，且不得污染当前运行的目录绑定。
	code, conflict := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{
		"text": "WRITE_SECOND", "workdir": dirB, "wait": true,
	})
	if code != http.StatusConflict {
		t.Fatalf("expected 409 while active, got %d %v", code, conflict)
	}
	_, meta := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d", env.http.URL, sid), nil)
	if meta["workdir"] != dirA {
		t.Fatalf("workdir changed while active: %v", meta["workdir"])
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatalf("active run timeout; stream=%d", mock.streamCount())
		}
		_, st := doJSON(t, "GET", fmt.Sprintf("%s/v1/sessions/%d/status", env.http.URL, sid), nil)
		switch st["state"] {
		case "paused":
			if code, _ := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/resume", env.http.URL, sid), nil); code != http.StatusOK {
				t.Fatalf("resume=%d %v", code, st)
			}
		case "completed":
			goto done
		case "failed", "canceled", "timeout", "budget_exhausted":
			t.Fatalf("active run failed: %v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
done:
	rec := waitRunFinished(t, env.http.URL, runID, 5*time.Second)
	if rec["status"] != "completed" {
		t.Fatalf("active run failed: %v", rec)
	}
	if b, err := os.ReadFile(filepath.Join(dirA, "where.txt")); err != nil || string(b) != "first" {
		t.Fatalf("active run wrote to wrong dir: %q err=%v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dirB, "where.txt")); !os.IsNotExist(err) {
		t.Fatalf("conflicting request leaked into dirB: %v", err)
	}

	// 运行结束后的新运行可以切换工作目录并持久化。
	code, second := doJSON(t, "POST", fmt.Sprintf("%s/v1/sessions/%d/run", env.http.URL, sid), map[string]any{
		"text": "WRITE_SECOND", "workdir": dirB, "wait": true,
	})
	if code != http.StatusOK || second["status"] != "completed" {
		t.Fatalf("second run=%d %v", code, second)
	}
	if b, err := os.ReadFile(filepath.Join(dirB, "where.txt")); err != nil || string(b) != "second" {
		t.Fatalf("second run workdir mismatch: %q err=%v", b, err)
	}
}

func TestEmptyReplyClassifiedFailed(t *testing.T) {
	mock := newMockLLM(t, func(int, map[string]any) (string, bool) { return finalDelta("   "), false })
	env := newTestEnv(t, mock, nil)
	code, resp := doJSON(t, "POST", env.http.URL+"/v1/run", map[string]any{
		"prompt": "controller", "text": "empty-check", "budget_tokens": 1000, "budget_seconds": 10, "wait": true,
	})
	if code != http.StatusOK || resp["status"] != "failed" {
		t.Fatalf("expected failed status for blank reply, got %d %v", code, resp)
	}
	if errMsg, _ := resp["error"].(string); strings.TrimSpace(errMsg) == "" {
		t.Fatalf("expected non-empty error for blank reply, got %v", resp)
	}
}
