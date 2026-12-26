package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hadagaga/FinalHalo/internal/infra"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/store"
	"github.com/hadagaga/FinalHalo/internal/tools"
)

func (s *Server) routes() {
	m := s.mux
	m.HandleFunc("GET /v1/health", s.handleHealth)
	m.HandleFunc("POST /v1/sessions", s.handleCreateSession)
	m.HandleFunc("GET /v1/sessions", s.handleListSessions)
	m.HandleFunc("GET /v1/sessions/{id}", s.handleGetSession)
	m.HandleFunc("POST /v1/run", s.handleRun)
	m.HandleFunc("POST /v1/sessions/{id}/run", s.handleSessionRun)
	m.HandleFunc("GET /v1/sessions/{id}/status", s.handleStatus)
	m.HandleFunc("POST /v1/sessions/{id}/pause", s.handlePause)
	m.HandleFunc("POST /v1/sessions/{id}/resume", s.handleResume)
	m.HandleFunc("POST /v1/sessions/{id}/cancel", s.handleCancel)
	m.HandleFunc("POST /v1/sessions/{id}/split", s.handleSplit)
	m.HandleFunc("GET /v1/sessions/{id}/messages", s.handleMessages)
	m.HandleFunc("GET /v1/sessions/{id}/messages/{mid}", s.handleMessage)
	m.HandleFunc("GET /v1/sessions/{id}/boundaries", s.handleBoundaries)
	m.HandleFunc("GET /v1/sessions/{id}/context", s.handleContext)
	m.HandleFunc("GET /v1/sessions/{id}/stats", s.handleStats)
	m.HandleFunc("GET /v1/sessions/{id}/events", s.handleSessionEvents)
	m.HandleFunc("GET /v1/events", s.handleGlobalEvents)
	m.HandleFunc("GET /v1/sessions/{id}/runs", s.handleSessionRuns)
	m.HandleFunc("GET /v1/sessions/{id}/requests", s.handleSessionRequests)
	m.HandleFunc("GET /v1/sessions/{id}/turns", s.handleSessionTurns)
	m.HandleFunc("GET /v1/sessions/{id}/compactions", s.handleSessionCompactions)
	m.HandleFunc("GET /v1/sessions/{id}/tool-executions", s.handleSessionToolExecutions)
	m.HandleFunc("GET /v1/sessions/{id}/config", s.handleSessionConfig)
	m.HandleFunc("GET /v1/runs/{id}", s.handleRunByID)
	m.HandleFunc("GET /v1/requests/{id}", s.handleRequestByID)
	m.HandleFunc("GET /v1/requests/{id}/context", s.handleRequestContext)
}

func pathID(r *http.Request, name string) (int64, error) {
	raw := r.PathValue(name)
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("%w: 无效的 %s=%q", errBadRequest, name, raw)
	}
	return id, nil
}

func queryInt64(r *http.Request, key string, def int64) int64 {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return def
	}
	return v
}

func queryInt(r *http.Request, key string, def int) int {
	return int(queryInt64(r, key, int64(def)))
}

func queryBool(r *http.Request, key string, def bool) bool {
	raw := strings.TrimSpace(strings.ToLower(r.URL.Query().Get(key)))
	if raw == "" {
		return def
	}
	switch raw {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

func (s *Server) sessionID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := pathID(r, "id")
	if err == nil {
		_, err = s.db.GetSessionMeta(id)
	}
	if err != nil {
		s.handleError(w, err)
		return 0, false
	}
	return id, true
}

func (s *Server) sessionState(sessionID int64) (state string, paused, canceled, active bool, latest *store.RunRecord) {
	if h := s.eng.ActiveRun(sessionID); h != nil {
		st, p, c := h.Status()
		return st, p, c, true, nil
	}
	if rec, err := s.db.LatestRun(sessionID); err == nil {
		return rec.Status, false, false, false, rec
	}
	return "idle", false, false, false, nil
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"recovered": map[string]int64{
			"runs": s.recoveredRuns, "tools": s.recoveredTools, "requests": s.recoveredRequests,
		},
	})
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title   string `json:"title"`
		Workdir string `json:"workdir"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.handleError(w, err)
		return
	}
	wd, err := normalizeWorkdir(req.Workdir)
	if err != nil {
		s.handleError(w, err)
		return
	}
	sess, err := s.db.CreateSessionEx(req.Title, wd, 0, 0)
	if err != nil {
		s.handleError(w, err)
		return
	}
	if wd != "" {
		tools.SetSessionWorkdir(sess.ID, wd)
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"session_id": sess.ID, "title": sess.Title, "workdir": wd,
	})
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	list, err := s.db.ListSessions(queryInt(r, "limit", 50))
	if err != nil {
		s.handleError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		m := map[string]any{
			"id": item.ID, "title": item.Title, "created_at": item.CreatedAt,
			"updated_at": item.UpdatedAt, "messages": item.Messages,
		}
		if meta, err := s.db.GetSessionMeta(item.ID); err == nil {
			m["workdir"] = meta.Workdir
			m["parent_session_id"] = meta.ParentSessionID
			m["split_from_message_id"] = meta.SplitFromMessageID
		}
		state, _, _, _, _ := s.sessionState(item.ID)
		m["state"] = state
		out = append(out, m)
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		s.handleError(w, err)
		return
	}
	meta, err := s.db.GetSessionMeta(id)
	if err != nil {
		s.handleError(w, err)
		return
	}
	state, paused, canceled, active, latest := s.sessionState(id)
	resp := map[string]any{
		"session_id": meta.ID, "id": meta.ID, "title": meta.Title, "workdir": meta.Workdir,
		"parent_session_id": meta.ParentSessionID, "split_from_message_id": meta.SplitFromMessageID,
		"created_at": meta.CreatedAt, "state": state, "active": active, "paused": paused, "canceled": canceled,
	}
	if latest != nil {
		resp["latest_run"] = runMap(latest)
	}
	writeJSON(w, http.StatusOK, resp)
}

type startRunRequest struct {
	SessionID     int64  `json:"session_id"`
	Text          string `json:"text"`
	Prompt        string `json:"prompt"`
	Workdir       string `json:"workdir"`
	BudgetTokens  int64  `json:"budget_tokens"`
	BudgetSeconds int    `json:"budget_seconds"`
	PausePolicy   string `json:"pause_policy"`
	Wait          bool   `json:"wait"`
}

func (req startRunRequest) options() runOptions {
	return runOptions{
		Text: req.Text, Prompt: req.Prompt, Workdir: req.Workdir,
		BudgetTokens: req.BudgetTokens, BudgetSeconds: req.BudgetSeconds,
		PausePolicy: req.PausePolicy, Wait: req.Wait,
	}
}

func (s *Server) writeStartedRun(w http.ResponseWriter, r *http.Request, h *infra.RunHandle, opts runOptions) {
	ok, resp := s.waitRun(r, h, opts)
	if ok {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if opts.Wait { // 客户端提前断开：运行仍在后台继续
		writeJSON(w, http.StatusAccepted, resp)
		return
	}
	writeJSON(w, http.StatusAccepted, resp)
}

func (s *Server) handleSessionRun(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	var req startRunRequest
	if err := decodeJSON(r, &req); err != nil {
		s.handleError(w, err)
		return
	}
	h, err := s.startRun(id, req.options())
	if err != nil {
		s.handleError(w, err)
		return
	}
	s.writeStartedRun(w, r, h, req.options())
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	var req startRunRequest
	if err := decodeJSON(r, &req); err != nil {
		s.handleError(w, err)
		return
	}
	opts := req.options()
	sid := req.SessionID
	if sid <= 0 {
		if _, _, _, _, _, err := s.validateRunOptions(opts); err != nil {
			s.handleError(w, err)
			return
		}
		wd, err := normalizeWorkdir(req.Workdir)
		if err != nil {
			s.handleError(w, err)
			return
		}
		sess, err := s.db.CreateSessionEx("", wd, 0, 0)
		if err != nil {
			s.handleError(w, err)
			return
		}
		sid = sess.ID
		if wd != "" {
			tools.SetSessionWorkdir(sid, wd)
		}
		opts.Workdir = "" // 已保存在会话元数据中
	} else {
		if _, err := s.db.GetSessionMeta(sid); err != nil {
			s.handleError(w, err)
			return
		}
	}
	h, err := s.startRun(sid, opts)
	if err != nil {
		s.handleError(w, err)
		return
	}
	s.writeStartedRun(w, r, h, opts)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	state, paused, canceled, active, latest := s.sessionState(id)
	resp := map[string]any{
		"session_id": id, "state": state, "status": state,
		"active": active, "paused": paused, "canceled": canceled,
	}
	if active {
		if h := s.eng.ActiveRun(id); h != nil {
			resp["run_id"] = h.RunID
		}
	}
	if latest != nil {
		resp["latest_run"] = runMap(latest)
		resp["run_id"] = latest.ID
		resp["status"] = latest.Status
		resp["state"] = latest.Status
		if active {
			resp["state"] = state
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) activeHandle(w http.ResponseWriter, sessionID int64) *infra.RunHandle {
	h := s.eng.ActiveRun(sessionID)
	if h == nil {
		writeErr(w, http.StatusConflict, "no active run for session")
		return nil
	}
	return h
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	h := s.activeHandle(w, id)
	if h == nil {
		return
	}
	if err := h.Pause(); err != nil {
		s.handleError(w, err)
		return
	}
	resp := map[string]any{"run_id": h.RunID, "accepted": true}
	if queryBool(r, "wait", false) {
		st, paused, werr := h.WaitState(r.Context(), func(st string, paused, canceled bool) bool {
			return paused || st == "completed" || st == "canceling"
		})
		if werr != nil {
			s.handleError(w, werr)
			return
		}
		resp["state"], resp["paused"] = st, paused
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	h := s.activeHandle(w, id)
	if h == nil {
		return
	}
	if err := h.Resume(); err != nil {
		s.handleError(w, err)
		return
	}
	st, paused, _ := h.Status()
	writeJSON(w, http.StatusOK, map[string]any{"run_id": h.RunID, "resumed": true, "state": st, "paused": paused})
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	h := s.eng.ActiveRun(id)
	if h == nil {
		latest, lerr := s.db.LatestRun(id)
		if lerr != nil {
			writeErr(w, http.StatusConflict, "no active run for session")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"run_id": latest.ID, "status": latest.Status, "canceled": false, "stopped": true, "run": runMap(latest),
		})
		return
	}
	runID := h.RunID
	h.Cancel()
	if queryBool(r, "wait", true) {
		select {
		case <-h.Done():
		case <-r.Context().Done():
			return
		}
		rec, err := s.db.GetRun(runID)
		if err != nil {
			s.handleError(w, err)
			return
		}
		stopped := rec.Status != "running" && rec.Status != "waiting" && rec.Status != "paused"
		writeJSON(w, http.StatusOK, map[string]any{
			"run_id": runID, "status": rec.Status, "canceled": true, "stopped": stopped, "run": runMap(rec),
		})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"run_id": runID, "canceled": true, "accepted": true})
}

type apiMessage struct {
	ID               int64          `json:"id"`
	CreatedAt        string         `json:"created_at"`
	Role             string         `json:"role"`
	Name             string         `json:"name,omitempty"`
	Content          string         `json:"content"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCalls        []llm.ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
	Truncated        bool           `json:"truncated,omitempty"`
	TurnID           int64          `json:"turn_id,omitempty"`
	RequestID        int64          `json:"request_id,omitempty"`
}

func messageToAPI(m llm.Message, turnID, requestID int64) apiMessage {
	return apiMessage{
		ID: m.ID, CreatedAt: m.CreatedAt, Role: m.Role, Name: m.Name, Content: m.Content,
		ReasoningContent: m.ReasoningContent, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID,
		Truncated: m.Truncated, TurnID: turnID, RequestID: requestID,
	}
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	after := queryInt64(r, "after_id", 0)
	before := queryInt64(r, "before_id", 0)
	limit := queryInt(r, "limit", 200)
	msgs, err := s.db.MessagesRange(r.Context(), id, after, before, limit)
	if err != nil {
		s.handleError(w, err)
		return
	}
	out := make([]apiMessage, 0, len(msgs))
	for _, m := range msgs {
		turnID, reqID, _ := s.db.MessageTurn(m.ID)
		out = append(out, messageToAPI(m, turnID, reqID))
	}
	var lastID int64
	if len(out) > 0 {
		lastID = out[len(out)-1].ID
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": id, "messages": out, "count": len(out), "last_id": lastID,
	})
}

func (s *Server) handleMessage(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		s.handleError(w, err)
		return
	}
	mid, err := pathID(r, "mid")
	if err != nil {
		s.handleError(w, err)
		return
	}
	if _, err := s.db.GetSessionMeta(id); err != nil {
		s.handleError(w, err)
		return
	}
	m, err := s.db.MessageByID(id, mid)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "message not found")
			return
		}
		s.handleError(w, err)
		return
	}
	turnID, reqID, _ := s.db.MessageTurn(m.ID)
	writeJSON(w, http.StatusOK, map[string]any{"session_id": id, "message": messageToAPI(m, turnID, reqID)})
}

func (s *Server) handleBoundaries(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	bs, err := s.db.SafeBoundaries(r.Context(), id)
	if err != nil {
		s.handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": id, "boundaries": bs})
}

func (s *Server) handleContext(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	reqID := queryInt64(r, "request_id", 0)
	msgID := queryInt64(r, "message_id", 0)
	switch {
	case reqID > 0:
		s.writeContextFromRequest(w, r, id, reqID)
	case msgID > 0:
		resp, err := s.buildContextAtMessage(r.Context(), id, msgID)
		if err != nil {
			s.handleError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	default:
		writeErr(w, http.StatusBadRequest, "需要 request_id 或 message_id")
	}
}

func (s *Server) handleRequestContext(w http.ResponseWriter, r *http.Request) {
	reqID, err := pathID(r, "id")
	if err != nil {
		s.handleError(w, err)
		return
	}
	req, err := s.db.GetRequest(reqID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "request not found")
			return
		}
		s.handleError(w, err)
		return
	}
	s.writeContextFromRequest(w, r, req.SessionID, reqID)
}

func (s *Server) writeContextFromRequest(w http.ResponseWriter, r *http.Request, sessionID, reqID int64) {
	resp, err := s.buildContextFromRequest(sessionID, reqID)
	if err != nil {
		switch {
		case errors.Is(err, sql.ErrNoRows), errors.Is(err, errNoSnapshot):
			writeErr(w, http.StatusNotFound, err.Error())
		case errors.Is(err, errBadRequest):
			writeErr(w, http.StatusBadRequest, err.Error())
		default:
			s.handleError(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	st, err := s.db.GetSessionStats(id)
	if err != nil {
		s.handleError(w, err)
		return
	}
	state, paused, canceled, active, _ := s.sessionState(id)
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": st.SessionID, "state": state, "active": active, "paused": paused, "canceled": canceled,
		"runs": st.Runs, "usage": st.Usage, "duration_ms": st.DurationMS,
		"messages": st.Messages, "tool_executions": st.ToolExecutions, "compactions": st.Compactions,
	})
}

func (s *Server) handleSessionRuns(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	runs, err := s.db.ListRuns(id, queryInt(r, "limit", 50))
	if err != nil {
		s.handleError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(runs))
	for i := range runs {
		out = append(out, runMap(&runs[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": id, "runs": out})
}

func (s *Server) handleRunByID(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		s.handleError(w, err)
		return
	}
	rec, err := s.db.GetRun(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "run not found")
			return
		}
		s.handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, runMap(rec))
}

func requestMap(r *store.RequestRecord) map[string]any {
	m := map[string]any{
		"id": r.ID, "run_id": r.RunID, "session_id": r.SessionID, "turn_id": r.TurnID,
		"iteration": r.Iteration, "kind": r.Kind, "model": r.Model, "thinking": r.Thinking,
		"tool_defs_sha256": r.ToolDefsSHA256, "status": r.Status, "error": r.Error,
		"started_at": r.StartedAt, "duration_ms": r.DurationMS,
		"usage": map[string]any{
			"prompt_tokens": r.PromptTokens, "cached_tokens": r.CachedTokens,
			"completion_tokens": r.CompletionTokens, "total_tokens": r.TotalTokens,
			"usage_known": r.UsageKnown, "prompt_tokens_known": r.PromptTokensKnown,
			"cached_tokens_known": r.CachedTokensKnown, "completion_tokens_known": r.CompletionKnown,
		},
	}
	if r.Response != "" && json.Valid([]byte(r.Response)) {
		m["response"] = json.RawMessage(r.Response)
	} else {
		m["response"] = r.Response
	}
	return m
}

func (s *Server) handleSessionRequests(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	reqs, err := s.db.ListRequests(id, queryInt64(r, "run_id", 0), queryInt(r, "limit", 100))
	if err != nil {
		s.handleError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(reqs))
	for i := range reqs {
		out = append(out, requestMap(&reqs[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": id, "requests": out})
}

func (s *Server) handleRequestByID(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		s.handleError(w, err)
		return
	}
	rec, err := s.db.GetRequest(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "request not found")
			return
		}
		s.handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, requestMap(rec))
}

func (s *Server) handleSessionTurns(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	turns, err := s.db.ListTurns(id, queryInt64(r, "run_id", 0), queryInt(r, "limit", 200))
	if err != nil {
		s.handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": id, "turns": turns})
}

func (s *Server) handleSessionCompactions(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	evs, err := s.db.ListCompactions(id, queryInt(r, "limit", 50))
	if err != nil {
		s.handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": id, "compactions": evs})
}

func (s *Server) handleSessionToolExecutions(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	list, err := s.db.ListToolExecutions(id, queryInt64(r, "run_id", 0), queryInt(r, "limit", 200))
	if err != nil {
		s.handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": id, "tool_executions": list})
}

func (s *Server) handleSessionConfig(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	rec, err := s.db.LatestRun(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "no runs for session")
			return
		}
		s.handleError(w, err)
		return
	}
	resp := map[string]any{"session_id": id, "run_id": rec.ID}
	if json.Valid([]byte(rec.ModelConfig)) {
		resp["model_config"] = json.RawMessage(rec.ModelConfig)
	} else {
		resp["model_config"] = rec.ModelConfig
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSplit(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	var req struct {
		MessageID     int64  `json:"message_id"`
		Workdir       string `json:"workdir"`
		Text          string `json:"text"`
		Prompt        string `json:"prompt"`
		BudgetTokens  int64  `json:"budget_tokens"`
		BudgetSeconds int    `json:"budget_seconds"`
		PausePolicy   string `json:"pause_policy"`
		Wait          bool   `json:"wait"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.handleError(w, err)
		return
	}
	if req.MessageID <= 0 {
		writeErr(w, http.StatusBadRequest, "需要 message_id")
		return
	}
	wd, err := normalizeWorkdir(req.Workdir)
	if err != nil {
		s.handleError(w, err)
		return
	}
	var splitOpts runOptions
	hasRun := strings.TrimSpace(req.Text) != ""
	if hasRun {
		splitOpts = runOptions{
			Text: req.Text, Prompt: req.Prompt, Workdir: wd,
			BudgetTokens: req.BudgetTokens, BudgetSeconds: req.BudgetSeconds,
			PausePolicy: req.PausePolicy, Wait: req.Wait,
		}
		if _, _, _, _, _, err := s.validateRunOptions(splitOpts); err != nil {
			s.handleError(w, err)
			return
		}
	}
	newSess, copied, err := s.db.SplitSession(r.Context(), id, req.MessageID, wd)
	if err != nil {
		s.handleError(w, err)
		return
	}
	lastID := int64(0)
	if len(copied) > 0 {
		lastID = copied[len(copied)-1].ID
	}
	evData, _ := json.Marshal(map[string]any{
		"source_session_id": id, "split_from_message_id": req.MessageID,
		"new_session_id": newSess.ID, "inherited_messages": len(copied),
	})
	_, _ = s.db.InsertEvent(newSess.ID, 0, "session.split", string(evData))
	resp := map[string]any{
		"session_id": newSess.ID, "parent_session_id": id,
		"split_from_message_id": req.MessageID, "inherited_messages": len(copied),
		"last_message_id": lastID, "workdir": wd, "title": newSess.Title,
	}
	if hasRun {
		h, err := s.startRun(newSess.ID, splitOpts)
		if err != nil {
			code := http.StatusConflict
			if errors.Is(err, errBadRequest) {
				code = http.StatusBadRequest
			}
			resp["run_error"] = err.Error()
			writeJSON(w, code, resp)
			return
		}
		ok, rr := s.waitRun(r, h, splitOpts)
		if ok {
			resp["run_id"] = rr.RunID
			resp["run"] = rr
			writeJSON(w, http.StatusOK, resp)
			return
		}
		resp["run_id"] = rr.RunID
		resp["run"] = rr
		writeJSON(w, http.StatusAccepted, resp)
		return
	}
	writeJSON(w, http.StatusCreated, resp)
}

func runMap(r *store.RunRecord) map[string]any {
	m := map[string]any{
		"id": r.ID, "session_id": r.SessionID, "prompt_name": r.PromptName,
		"status": r.Status, "answer": r.Answer, "started_at": r.StartedAt,
		"ended_at": r.EndedAt, "duration_ms": r.DurationMS, "pid": r.PID,
		"budget_tokens": r.BudgetTokens, "budget_seconds": r.BudgetSeconds,
		"usage": r.Usage, "pause_policy": r.PausePolicy,
	}
	if r.Error != "" {
		m["error"] = r.Error
	} else {
		m["error"] = nil
	}
	if json.Valid([]byte(r.ModelConfig)) {
		m["model_config"] = json.RawMessage(r.ModelConfig)
	} else {
		m["model_config"] = r.ModelConfig
	}
	return m
}

type eventOut struct {
	ID        int64           `json:"id"`
	SessionID int64           `json:"session_id"`
	RunID     int64           `json:"run_id"`
	Type      string          `json:"type"`
	Data      json.RawMessage `json:"data"`
	CreatedAt string          `json:"created_at"`
}

func toEventOut(e store.Event) eventOut {
	data := json.RawMessage(e.Data)
	if !json.Valid(data) {
		data = json.RawMessage("{}")
	}
	return eventOut{ID: e.ID, SessionID: e.SessionID, RunID: e.RunID, Type: e.Type, Data: data, CreatedAt: e.CreatedAt}
}

func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request, sessionID int64) {
	after := queryInt64(r, "after", 0)
	if after <= 0 {
		if raw := strings.TrimSpace(r.Header.Get("Last-Event-ID")); raw != "" {
			if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v > 0 {
				after = v
			}
		}
	}
	if !queryBool(r, "follow", false) {
		evs, err := s.db.EventsAfter(sessionID, after, queryInt(r, "limit", 200))
		if err != nil {
			s.handleError(w, err)
			return
		}
		out := make([]eventOut, 0, len(evs))
		for _, e := range evs {
			out = append(out, toEventOut(e))
		}
		writeJSON(w, http.StatusOK, map[string]any{"events": out, "last_id": lastEventID(out, after)})
		return
	}
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": connected\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	lastWrite := time.Now()
	for {
		evs, err := s.db.EventsAfter(sessionID, after, 500)
		if err != nil {
			return
		}
		more := len(evs) == 500
		for _, e := range evs {
			data := e.Data
			if !json.Valid([]byte(data)) {
				data = "{}"
			}
			if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.ID, e.Type, data); err != nil {
				return
			}
			after = e.ID
			lastWrite = time.Now()
		}
		if len(evs) > 0 {
			if flusher != nil {
				flusher.Flush()
			}
			if more {
				continue
			}
		}
		if time.Since(lastWrite) > 15*time.Second {
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			lastWrite = time.Now()
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
	}
}

func lastEventID(evs []eventOut, def int64) int64 {
	if len(evs) == 0 {
		return def
	}
	return evs[len(evs)-1].ID
}

func (s *Server) handleSessionEvents(w http.ResponseWriter, r *http.Request) {
	id, ok := s.sessionID(w, r)
	if !ok {
		return
	}
	s.serveEvents(w, r, id)
}

func (s *Server) handleGlobalEvents(w http.ResponseWriter, r *http.Request) {
	s.serveEvents(w, r, 0)
}
