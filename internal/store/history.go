package store

import (
	"context"
	"database/sql"
	"math"

	"github.com/hadagaga/FinalHalo/internal/llm"
)

// HistoryGroup 仅用会话内相邻的 A/T 定位，不假设 call_id 全局唯一。
func (s *Store) HistoryGroup(ctx context.Context, sid, id int64) ([]llm.Message, error) {
	group, err := s.queryMessages(ctx, sid, `AND id >= (
 SELECT id FROM messages WHERE session_id=? AND id<=? AND role!='tool' ORDER BY id DESC LIMIT 1)
 AND id < COALESCE((SELECT id FROM messages WHERE session_id=? AND id>? AND role!='tool' ORDER BY id LIMIT 1),?)
 ORDER BY id`, sid, id, sid, id, math.MaxInt64)
	if err != nil {
		return nil, err
	}
	for _, m := range group {
		if m.ID == id && m.Name != llm.BoundaryName && m.Name != llm.SummaryName && m.Name != "history" {
			return group, nil
		}
	}
	return nil, sql.ErrNoRows
}

const archiveFilter = `name NOT IN (?, ?, 'history')
 AND (tool_calls IS NULL OR EXISTS (SELECT 1 FROM json_each(tool_calls) WHERE json_extract(value,'$.function.name')!='history') OR content!='')`

// HistoryPage 每页至多扫描 256 条。即使没有命中也返回继续向前查找的游标。
func (s *Store) HistoryPage(ctx context.Context, sid, before int64, q string, limit int) ([]llm.Message, int64, error) {
	if before <= 0 {
		before = math.MaxInt64
	}
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 50)
	var floor int64
	err := s.db.QueryRowContext(ctx, `SELECT coalesce((SELECT id FROM messages WHERE session_id=? AND id<? ORDER BY id DESC LIMIT 1 OFFSET 255),0)`, sid, before).Scan(&floor)
	if err != nil {
		return nil, 0, err
	}
	page, err := s.queryMessages(ctx, sid, `AND id>=? AND id<? AND `+archiveFilter+`
 AND (?='' OR instr(content,?) OR instr(tool_calls,?)) ORDER BY id DESC LIMIT ?`, floor, before, llm.BoundaryName, llm.SummaryName, q, q, q, limit)
	if len(page) == limit {
		floor = page[len(page)-1].ID
	}
	return page, floor, err
}

// LoadContext 只加载最近边界、真实用户消息及活动尾部。完整记录仍供 TUI 使用。
func (s *Store) LoadContext(ctx context.Context, sid int64) ([]llm.Message, error) {
	latest, err := s.queryMessages(ctx, sid, `AND role='user' AND name IN (?,?) AND id IN (
 SELECT id FROM messages WHERE session_id=? AND id >= (
 SELECT id FROM messages WHERE session_id=? AND role='user' AND name=? ORDER BY id DESC LIMIT 1)
 ORDER BY id LIMIT 2) ORDER BY id`, llm.BoundaryName, llm.SummaryName, sid, sid, llm.BoundaryName)
	if err != nil {
		return nil, err
	}
	var start int64
	if len(latest) > 0 {
		start = latest[0].TailStart()
	}
	msgs, err := s.queryMessages(ctx, sid, `AND name NOT IN (?,?) AND (id>=? OR (role='user' AND name='')) ORDER BY id`, llm.BoundaryName, llm.SummaryName, start)
	if err != nil {
		return nil, err
	}
	return append(msgs, latest...), nil
}

// ArchivePage 按原始 ID 顺序读取新增归档区间，跳过宿主消息和检索回执。
func (s *Store) ArchivePage(ctx context.Context, sid, start, end int64) ([]llm.Message, error) {
	return s.queryMessages(ctx, sid, `AND id>=? AND id<? AND `+archiveFilter+` ORDER BY id LIMIT 32`, start, end, llm.BoundaryName, llm.SummaryName)
}
