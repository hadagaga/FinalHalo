package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/infra"
	"github.com/hadagaga/FinalHalo/internal/llm"
)

var errNoSnapshot = errors.New("context snapshot not found for request")

type resolvedMessage struct {
	ID               int64           `json:"id"`
	Role             string          `json:"role"`
	Name             string          `json:"name,omitempty"`
	Content          string          `json:"content"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	ToolCalls        []llm.ToolCall  `json:"tool_calls,omitempty"`
	ToolCallID       string          `json:"tool_call_id,omitempty"`
	Truncated        bool            `json:"truncated,omitempty"`
	Folded           bool            `json:"folded,omitempty"`
	Ephemeral        bool            `json:"ephemeral,omitempty"`
	Images           []llm.ImagePart `json:"images,omitempty"`
}

func resolvedFromLLM(m llm.Message) resolvedMessage {
	return resolvedMessage{
		ID: m.ID, Role: m.Role, Name: m.Name, Content: m.Content,
		ReasoningContent: m.ReasoningContent, ToolCalls: m.ToolCalls,
		ToolCallID: m.ToolCallID, Truncated: m.Truncated, Folded: m.MicroCleared,
		Ephemeral: m.ID == 0, Images: m.Images,
	}
}

func (s *Server) buildContextFromRequest(sessionID, requestID int64) (map[string]any, error) {
	req, err := s.db.GetRequest(requestID)
	if err != nil {
		return nil, err
	}
	if sessionID > 0 && req.SessionID != sessionID {
		return nil, fmt.Errorf("%w: 请求 #%d 不属于会话 #%d", errBadRequest, requestID, sessionID)
	}
	snap, err := s.db.GetContextSnapshot(requestID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: 请求 #%d", errNoSnapshot, requestID)
		}
		return nil, err
	}
	var entries []infra.SnapshotEntry
	if err := json.Unmarshal([]byte(snap.Entries), &entries); err != nil {
		return nil, fmt.Errorf("解析上下文快照失败: %w", err)
	}
	out := make([]resolvedMessage, 0, len(entries))
	folded := make([]int64, 0)
	for _, e := range entries {
		var rm resolvedMessage
		if e.Content != nil || e.ID == 0 {
			rm = resolvedMessage{
				ID: e.ID, Role: e.Role, Name: e.Name, Content: "",
				ToolCalls: e.ToolCalls, ToolCallID: e.ToolCallID,
				Truncated: e.Truncated, Folded: e.Folded, Ephemeral: e.ID == 0, Images: e.Images,
			}
			if e.Content != nil {
				rm.Content = *e.Content
			}
			if e.ReasoningContent != nil {
				rm.ReasoningContent = *e.ReasoningContent
			}
		} else {
			raw, err := s.db.MessageByID(req.SessionID, e.ID)
			if err != nil {
				return nil, fmt.Errorf("读取快照引用的消息 #%d 失败: %w", e.ID, err)
			}
			rm = resolvedFromLLM(raw)
			rm.Folded = e.Folded
		}
		if rm.Folded && rm.ID > 0 {
			folded = append(folded, rm.ID)
		}
		out = append(out, rm)
	}
	return map[string]any{
		"session_id": req.SessionID, "request_id": requestID, "run_id": req.RunID,
		"turn_id": req.TurnID, "iteration": req.Iteration, "kind": req.Kind,
		"started_at": req.StartedAt, "micro_folded_ids": folded,
		"messages": out, "count": len(out),
	}, nil
}

func (s *Server) buildContextAtMessage(ctx context.Context, sessionID, messageID int64) (map[string]any, error) {
	if _, err := s.db.MessageByID(sessionID, messageID); err != nil {
		return nil, err
	}
	msgs, err := s.db.LoadMessagesUpTo(ctx, sessionID, messageID)
	if err != nil {
		return nil, err
	}
	view := compaction.APIView(msgs)
	compaction.BoundUsers(view)
	out := make([]resolvedMessage, 0, len(view))
	folded := make([]int64, 0)
	for _, m := range view {
		rm := resolvedFromLLM(m)
		if rm.Folded && rm.ID > 0 {
			folded = append(folded, rm.ID)
		}
		out = append(out, rm)
	}
	return map[string]any{
		"session_id": sessionID, "message_id": messageID, "source": "message_projection",
		"micro_folded_ids": folded, "messages": out, "count": len(out),
		"note": "该路径按消息位置投影 Auto 归档与长用户输入；逐请求精确 Micro 折叠状态请使用 request_id 快照",
	}, nil
}
