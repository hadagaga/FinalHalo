// Package api 提供 FinalHalo 的外部 HTTP 控制接口与运行管理。
// 仅增不改：复用既有 Agent/Store，在其上暴露会话、运行、历史、Context 重建、
// 分裂、事件、暂停/恢复/取消、统计等基础设施能力。
package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hadagaga/FinalHalo/internal/agent"
	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/config"
	"github.com/hadagaga/FinalHalo/internal/infra"
	"github.com/hadagaga/FinalHalo/internal/prompt"
	"github.com/hadagaga/FinalHalo/internal/store"
	"github.com/hadagaga/FinalHalo/internal/tools"
)

// Server 外部调度 HTTP 服务。
type Server struct {
	cfg    config.Config
	db     *store.Store
	ag     *agent.Agent
	eng    *infra.Engine
	mux    *http.ServeMux
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	recoveredRuns     int64
	recoveredTools    int64
	recoveredRequests int64
}

var errBadRequest = errors.New("bad request")

// New 基于已加载配置与数据库创建服务；启动时执行异常中断恢复扫描。
func New(cfg config.Config, db *store.Store) (*Server, error) {
	ag := agent.NewConfigured(cfg, db)
	if err := ag.SetExploration(agent.ExplorationFromConfig(cfg.Exploration)); err != nil {
		return nil, fmt.Errorf("探索预算配置非法: %w", err)
	}
	eng := infra.NewEngine(db)
	runs, toolN, reqN, err := eng.RecoverOnStartup()
	if err != nil {
		return nil, fmt.Errorf("恢复异常运行状态失败: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg: cfg, db: db, ag: ag, eng: eng, mux: http.NewServeMux(), ctx: ctx, cancel: cancel,
		recoveredRuns: runs, recoveredTools: toolN, recoveredRequests: reqN,
	}
	s.routes()
	return s, nil
}

// Handler 返回 HTTP 路由器。
func (s *Server) Handler() http.Handler { return s.mux }

// Close 取消所有活跃运行并等待其收尾（最多约 6 秒）。
func (s *Server) Close() {
	s.cancel()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
	}
}

// Recovered 返回启动恢复扫描的计数。
func (s *Server) Recovered() (runs, tools, requests int64) {
	return s.recoveredRuns, s.recoveredTools, s.recoveredRequests
}

type runOptions struct {
	Text          string `json:"text"`
	Prompt        string `json:"prompt"`
	Workdir       string `json:"workdir"`
	BudgetTokens  *int64 `json:"budget_tokens,omitempty"`
	BudgetSeconds *int   `json:"budget_seconds,omitempty"`
	PausePolicy   string `json:"pause_policy"`
	ClientOpID    string `json:"client_op_id,omitempty"`
	Wait          bool   `json:"wait"`
}

type runResponse struct {
	SessionID        int64           `json:"session_id"`
	RunID            int64           `json:"run_id"`
	Status           string          `json:"status"`
	Answer           string          `json:"answer,omitempty"`
	Usage            *store.RunUsage `json:"usage,omitempty"`
	Error            *string         `json:"error,omitempty"`
	ClientOpID       string          `json:"client_op_id,omitempty"`
	Replayed         bool            `json:"replayed,omitempty"`
	SubagentsSpawned int64           `json:"subagents_spawned"`
	TokenOvershoot   int64           `json:"token_overshoot,omitempty"`
}

func newRunResponse(rec *store.RunRecord) runResponse {
	resp := runResponse{
		SessionID: rec.SessionID, RunID: rec.ID, Status: rec.Status,
		Answer: rec.Answer, Usage: &rec.Usage, ClientOpID: rec.ClientOpID,
		SubagentsSpawned: rec.SubagentsSpawned, TokenOvershoot: rec.TokenOvershoot,
	}
	if rec.Error != "" {
		e := rec.Error
		resp.Error = &e
	}
	return resp
}

func resolveClientOpID(r *http.Request, bodyOpID string) (string, error) {
	hdr := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	body := strings.TrimSpace(bodyOpID)
	if hdr != "" && body != "" && hdr != body {
		return "", fmt.Errorf("%w: client_op_id 与 Idempotency-Key 不一致", errBadRequest)
	}
	if body != "" {
		return body, nil
	}
	return hdr, nil
}

func normalizeWorkdir(dir string) (string, error) {
	d := strings.TrimSpace(dir)
	if d == "" {
		return "", nil
	}
	abs, err := filepath.Abs(d)
	if err != nil {
		return "", fmt.Errorf("%w: 工作目录无效: %v", errBadRequest, err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", fmt.Errorf("%w: 创建工作目录失败: %v", errBadRequest, err)
	}
	return abs, nil
}

func (s *Server) validateRunOptions(opts runOptions) (promptName string, prof prompt.Profile, policy string, bt int64, bs int, ex agent.Exploration, err error) {
	if strings.TrimSpace(opts.Text) == "" {
		return "", prompt.Profile{}, "", 0, 0, agent.Exploration{}, fmt.Errorf("%w: 任务文本为空", errBadRequest)
	}
	policy = strings.TrimSpace(opts.PausePolicy)
	if policy == "" {
		policy = infra.PauseNone
	}
	if !infra.ValidPausePolicy(policy) {
		return "", prompt.Profile{}, "", 0, 0, agent.Exploration{}, fmt.Errorf("%w: 无效 pause_policy %q", errBadRequest, policy)
	}
	if opts.BudgetTokens != nil {
		if *opts.BudgetTokens <= 0 {
			return "", prompt.Profile{}, "", 0, 0, agent.Exploration{}, fmt.Errorf("%w: budget_tokens 必须为正数", errBadRequest)
		}
		bt = *opts.BudgetTokens
	} else {
		bt = s.cfg.Exploration.RootTokens
	}
	if opts.BudgetSeconds != nil {
		if *opts.BudgetSeconds <= 0 {
			return "", prompt.Profile{}, "", 0, 0, agent.Exploration{}, fmt.Errorf("%w: budget_seconds 必须为正数", errBadRequest)
		}
		bs = *opts.BudgetSeconds
	} else {
		bs = s.cfg.Exploration.RootSeconds
	}
	if bt <= 0 || bs <= 0 {
		return "", prompt.Profile{}, "", 0, 0, agent.Exploration{}, fmt.Errorf("%w: budget_tokens/budget_seconds 必须为正数", errBadRequest)
	}
	promptName = strings.TrimSpace(opts.Prompt)
	if promptName == "" {
		promptName = prompt.DefaultName
	}
	var ok bool
	prof, ok = prompt.Lookup(promptName)
	if !ok {
		return "", prompt.Profile{}, "", 0, 0, agent.Exploration{}, fmt.Errorf("%w: 未知运行配置 prompt=%q", errBadRequest, promptName)
	}
	ex = agent.ExplorationFromConfig(s.cfg.Exploration)
	ex.Limits.Tokens = bt
	ex.Limits.Duration = time.Duration(bs) * time.Second
	if ex.Limits.ParentTokenReserve > bt {
		ex.Limits.ParentTokenReserve = bt / 10
	}
	if err := ex.Limits.Validate(); err != nil {
		return "", prompt.Profile{}, "", 0, 0, agent.Exploration{}, fmt.Errorf("%w: 预算配置非法: %v", errBadRequest, err)
	}
	return promptName, prof, policy, bt, bs, ex, nil
}

// startRun 创建运行记录并在后台启动 Agent.Run；命中 client_op_id 时返回既有运行记录（replayed）。
func (s *Server) startRun(sessionID int64, opts runOptions) (*infra.RunHandle, *store.RunRecord, error) {
	if sessionID <= 0 {
		return nil, nil, fmt.Errorf("%w: 需要 session_id", errBadRequest)
	}
	if opID := strings.TrimSpace(opts.ClientOpID); opID != "" {
		if existing, err := s.db.RunByClientOpID(opID); err == nil {
			if existing.SessionID != sessionID {
				return nil, nil, fmt.Errorf("%w: client_op_id=%q 已绑定到会话 #%d", infra.ErrConflict, opID, existing.SessionID)
			}
			return nil, existing, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, err
		}
	}
	promptName, prof, policy, bt, bs, ex, err := s.validateRunOptions(opts)
	if err != nil {
		return nil, nil, err
	}
	meta, err := s.db.GetSessionMeta(sessionID)
	if err != nil {
		return nil, nil, err
	}
	if s.eng.ActiveRun(sessionID) != nil {
		return nil, nil, fmt.Errorf("%w: 会话 #%d 正在运行", infra.ErrSessionBusy, sessionID)
	}
	workdir := strings.TrimSpace(opts.Workdir)
	updateWorkdir := false
	if workdir != "" {
		abs, err := normalizeWorkdir(workdir)
		if err != nil {
			return nil, nil, err
		}
		workdir = abs
		updateWorkdir = true
	} else {
		workdir = meta.Workdir
	}

	h, existingID, err := s.eng.BeginRunOp(sessionID, promptName, policy, bt, bs, opts.ClientOpID)
	if err != nil {
		return nil, nil, err
	}
	if h == nil && existingID > 0 {
		rec, rerr := s.db.GetRun(existingID)
		if rerr != nil {
			return nil, nil, rerr
		}
		if rec.SessionID != sessionID {
			return nil, nil, fmt.Errorf("%w: client_op_id=%q 已绑定到会话 #%d", infra.ErrConflict, opts.ClientOpID, rec.SessionID)
		}
		return nil, rec, nil
	}
	if updateWorkdir {
		if err := s.db.SetSessionWorkdir(sessionID, workdir); err != nil {
			h.Finish("failed", err.Error(), "", store.RunUsage{}, 0)
			return nil, nil, err
		}
	} else if fresh, ferr := s.db.GetSessionMeta(sessionID); ferr != nil {
		h.Finish("failed", ferr.Error(), "", store.RunUsage{}, 0)
		return nil, nil, ferr
	} else {
		// 以取得会话执行权后的最新落盘目录为准，避免并发的上一轮更新产生陈旧快照。
		workdir = fresh.Workdir
	}
	ctx, cancel := context.WithCancel(s.ctx)
	h.SetCancel(cancel)
	runMeta := prof.RuntimeMeta()
	runMeta["context_window"] = s.cfg.Context.ContextWindow
	runMeta["max_output_tokens"] = s.cfg.Context.MaxOutputTokens
	runMeta["keep_recent"] = s.cfg.Context.KeepRecent
	runMeta["workdir"] = workdir
	runMeta["budget_tokens"] = bt
	runMeta["budget_seconds"] = bs
	runMeta["client_op_id"] = h.ClientOpID
	h.SetConfigMeta(runMeta)
	runCtx := h.WithContext(tools.WithSessionWorkdir(ctx, sessionID, workdir))
	h.MarkRunning()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		start := time.Now()
		var snap budget.PoolSnapshot
		answer, runErr := s.ag.RunWithExploration(runCtx, sessionID, opts.Text, promptName, ex, agent.Callbacks{
			OnSettled: func(p budget.PoolSnapshot) {
				snap = p
				h.SetTokenOvershoot(p.TokenOvershoot)
			},
		})
		if runErr == nil && strings.TrimSpace(answer) == "" {
			runErr = errors.New("模型未返回有效内容或工具调用")
		}
		status, errStr := classifyRunError(runCtx, h, runErr, snap)
		h.Finish(status, errStr, answer, infra.RunUsage(snap), time.Since(start).Milliseconds())
	}()
	return h, nil, nil
}

func classifyRunError(ctx context.Context, h *infra.RunHandle, err error, snap budget.PoolSnapshot) (string, string) {
	if err == nil {
		return "completed", ""
	}
	msg := err.Error()
	switch {
	case h.Canceled() || errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		return "canceled", msg
	case errors.Is(err, budget.ErrDenied):
		return "budget_exhausted", msg
	case errors.Is(err, budget.ErrRootDeadline),
		errors.Is(err, context.DeadlineExceeded) && !snap.Deadline.IsZero() && !time.Now().Before(snap.Deadline):
		return "timeout", msg
	default:
		return "failed", msg
	}
}

func (s *Server) waitRun(r *http.Request, h *infra.RunHandle, opts runOptions) (bool, runResponse) {
	if !opts.Wait {
		resp := runResponse{SessionID: h.SessionID, RunID: h.RunID, Status: "running", ClientOpID: h.ClientOpID}
		return false, resp
	}
	select {
	case <-h.Done():
		rec, err := s.db.GetRun(h.RunID)
		if err != nil {
			return false, runResponse{SessionID: h.SessionID, RunID: h.RunID, Status: "failed"}
		}
		return true, newRunResponse(rec)
	case <-r.Context().Done():
		return false, runResponse{SessionID: h.SessionID, RunID: h.RunID, Status: "running"}
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

func (s *Server) handleError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errBadRequest):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, infra.ErrSessionBusy), errors.Is(err, infra.ErrConflict), errors.Is(err, infra.ErrBadState), errors.Is(err, infra.ErrRunFinished):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, store.ErrUnsafeBoundary):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, sql.ErrNoRows):
		writeErr(w, http.StatusNotFound, "session not found")
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

func decodeJSON(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: 请求体不是有效 JSON: %v", errBadRequest, err)
	}
	return nil
}
