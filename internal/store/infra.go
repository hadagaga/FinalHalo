package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/hadagaga/FinalHalo/internal/llm"
)

// migrateInfra 只做增量迁移：新增列与基础设施表，不修改既有表语义与既有数据。
func (s *Store) migrateInfra() error {
	for _, col := range []struct{ name, ddl string }{
		{"parent_session_id", "ALTER TABLE sessions ADD COLUMN parent_session_id INTEGER NOT NULL DEFAULT 0"},
		{"split_from_message_id", "ALTER TABLE sessions ADD COLUMN split_from_message_id INTEGER NOT NULL DEFAULT 0"},
		{"workdir", "ALTER TABLE sessions ADD COLUMN workdir TEXT NOT NULL DEFAULT ''"},
		{"bootstrap_snapshot", "ALTER TABLE sessions ADD COLUMN bootstrap_snapshot TEXT NOT NULL DEFAULT ''"},
		{"client_op_id", "ALTER TABLE sessions ADD COLUMN client_op_id TEXT NOT NULL DEFAULT ''"},
	} {
		var exists bool
		if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('sessions') WHERE name=?)", col.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := s.db.Exec(col.ddl); err != nil {
				return err
			}
		}
	}
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id INTEGER NOT NULL,
  prompt_name TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'waiting',
  error TEXT NOT NULL DEFAULT '',
  answer TEXT NOT NULL DEFAULT '',
  started_at TEXT NOT NULL DEFAULT (datetime('now', 'localtime')),
  ended_at TEXT,
  duration_ms INTEGER NOT NULL DEFAULT 0,
  pid INTEGER NOT NULL DEFAULT 0,
  budget_tokens INTEGER NOT NULL DEFAULT 0,
  budget_seconds INTEGER NOT NULL DEFAULT 0,
  usage_prompt_tokens INTEGER NOT NULL DEFAULT 0,
  usage_cached_tokens INTEGER NOT NULL DEFAULT 0,
  usage_completion_tokens INTEGER NOT NULL DEFAULT 0,
  usage_total_tokens INTEGER NOT NULL DEFAULT 0,
  requests INTEGER NOT NULL DEFAULT 0,
  tool_calls INTEGER NOT NULL DEFAULT 0,
  unknown_usage_requests INTEGER NOT NULL DEFAULT 0,
  model_config TEXT NOT NULL DEFAULT '',
  pause_policy TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_runs_session ON runs(session_id, id);

CREATE TABLE IF NOT EXISTS requests (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id INTEGER NOT NULL,
  session_id INTEGER NOT NULL,
  turn_id INTEGER NOT NULL DEFAULT 0,
  iteration INTEGER NOT NULL DEFAULT 0,
  kind TEXT NOT NULL DEFAULT 'stream',
  model TEXT NOT NULL DEFAULT '',
  thinking TEXT NOT NULL DEFAULT '',
  tool_defs_sha256 TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'pending',
  error TEXT NOT NULL DEFAULT '',
  started_at TEXT NOT NULL DEFAULT (datetime('now', 'localtime')),
  duration_ms INTEGER NOT NULL DEFAULT 0,
  prompt_tokens INTEGER NOT NULL DEFAULT 0,
  cached_tokens INTEGER NOT NULL DEFAULT 0,
  completion_tokens INTEGER NOT NULL DEFAULT 0,
  total_tokens INTEGER NOT NULL DEFAULT 0,
  prompt_tokens_known INTEGER NOT NULL DEFAULT 0,
  cached_tokens_known INTEGER NOT NULL DEFAULT 0,
  completion_tokens_known INTEGER NOT NULL DEFAULT 0,
  usage_known INTEGER NOT NULL DEFAULT 0,
  response TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_requests_session ON requests(session_id, id);
CREATE INDEX IF NOT EXISTS idx_requests_run ON requests(run_id, id);

CREATE TABLE IF NOT EXISTS context_snapshots (
  request_id INTEGER PRIMARY KEY,
  session_id INTEGER NOT NULL,
  run_id INTEGER NOT NULL,
  turn_id INTEGER NOT NULL DEFAULT 0,
  entries TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now', 'localtime'))
);

CREATE TABLE IF NOT EXISTS turns (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id INTEGER NOT NULL,
  session_id INTEGER NOT NULL,
  iteration INTEGER NOT NULL,
  request_id INTEGER NOT NULL DEFAULT 0,
  assistant_message_id INTEGER NOT NULL DEFAULT 0,
  tool_count INTEGER NOT NULL DEFAULT 0,
  final INTEGER NOT NULL DEFAULT 0,
  started_at TEXT NOT NULL DEFAULT (datetime('now', 'localtime')),
  ended_at TEXT,
  duration_ms INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_turns_run ON turns(run_id, id);

CREATE TABLE IF NOT EXISTS message_turns (
  message_id INTEGER PRIMARY KEY,
  session_id INTEGER NOT NULL,
  turn_id INTEGER NOT NULL,
  request_id INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_message_turns_session ON message_turns(session_id, turn_id);

CREATE TABLE IF NOT EXISTS tool_executions (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id INTEGER NOT NULL,
  run_id INTEGER NOT NULL,
  turn_id INTEGER NOT NULL DEFAULT 0,
  request_id INTEGER NOT NULL DEFAULT 0,
  tool_call_id TEXT NOT NULL DEFAULT '',
  tool_name TEXT NOT NULL DEFAULT '',
  arguments TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'started',
  result TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  started_at TEXT NOT NULL DEFAULT (datetime('now', 'localtime')),
  ended_at TEXT,
  duration_ms INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_tool_exec_session ON tool_executions(session_id, id);
CREATE INDEX IF NOT EXISTS idx_tool_exec_run ON tool_executions(run_id, id);

CREATE TABLE IF NOT EXISTS compaction_events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id INTEGER NOT NULL,
  run_id INTEGER NOT NULL DEFAULT 0,
  trigger TEXT NOT NULL DEFAULT '',
  range_start INTEGER NOT NULL DEFAULT 0,
  range_end INTEGER NOT NULL DEFAULT 0,
  tail_start_id INTEGER NOT NULL DEFAULT 0,
  summarized INTEGER NOT NULL DEFAULT 0,
  summary_generated INTEGER NOT NULL DEFAULT 0,
  summary_adopted INTEGER NOT NULL DEFAULT 0,
  reason TEXT NOT NULL DEFAULT '',
  saved INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL DEFAULT (datetime('now', 'localtime'))
);
CREATE INDEX IF NOT EXISTS idx_compaction_session ON compaction_events(session_id, id);

CREATE TABLE IF NOT EXISTS events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id INTEGER NOT NULL DEFAULT 0,
  run_id INTEGER NOT NULL DEFAULT 0,
  type TEXT NOT NULL,
  data TEXT NOT NULL DEFAULT '{}',
  created_at TEXT NOT NULL DEFAULT (datetime('now', 'localtime'))
);
CREATE INDEX IF NOT EXISTS idx_events_session ON events(session_id, id);
`)
	if err != nil {
		return err
	}
	for _, col := range []struct{ name, ddl string }{
		{"client_op_id", "ALTER TABLE runs ADD COLUMN client_op_id TEXT NOT NULL DEFAULT ''"},
		{"subagents_spawned", "ALTER TABLE runs ADD COLUMN subagents_spawned INTEGER NOT NULL DEFAULT 0"},
		{"token_overshoot", "ALTER TABLE runs ADD COLUMN token_overshoot INTEGER NOT NULL DEFAULT 0"},
	} {
		var exists bool
		if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('runs') WHERE name=?)", col.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := s.db.Exec(col.ddl); err != nil {
				return err
			}
		}
	}
	_, err = s.db.Exec(`
CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_client_op_id ON sessions(client_op_id) WHERE client_op_id != '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_runs_client_op_id ON runs(client_op_id) WHERE client_op_id != '';
`)
	return err
}

// --- Session 扩展 ---

// SessionMeta 会话元数据（含工作目录与分裂溯源）。
type SessionMeta struct {
	ID                 int64  `json:"id"`
	Title              string `json:"title"`
	Workdir            string `json:"workdir"`
	ParentSessionID    int64  `json:"parent_session_id"`
	SplitFromMessageID int64  `json:"split_from_message_id"`
	ClientOpID         string `json:"client_op_id,omitempty"`
	CreatedAt          string `json:"created_at"`
}

// CreateSessionEx 创建带工作目录与溯源信息的会话。
func (s *Store) CreateSessionEx(title, workdir string, parentSessionID, splitFromMessageID int64) (Session, error) {
	sess, _, err := s.CreateSessionOp(title, workdir, parentSessionID, splitFromMessageID, "")
	return sess, err
}

// CreateSessionOp 按可选 client_op_id 幂等创建会话。
func (s *Store) CreateSessionOp(title, workdir string, parentSessionID, splitFromMessageID int64, clientOpID string) (Session, bool, error) {
	clientOpID = strings.TrimSpace(clientOpID)
	if clientOpID != "" {
		if existing, err := s.SessionByClientOpID(clientOpID); err == nil {
			return Session{ID: existing.ID, Title: existing.Title}, true, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return Session{}, false, err
		}
	}
	title = normalizeTitle(title)
	res, err := s.db.Exec(`INSERT INTO sessions (title, workdir, parent_session_id, split_from_message_id, client_op_id) VALUES (?, ?, ?, ?, ?)`,
		title, workdir, parentSessionID, splitFromMessageID, clientOpID)
	if err != nil {
		if clientOpID != "" && isUniqueConstraint(err) {
			if existing, lerr := s.SessionByClientOpID(clientOpID); lerr == nil {
				return Session{ID: existing.ID, Title: existing.Title}, true, nil
			}
		}
		return Session{}, false, err
	}
	id, _ := res.LastInsertId()
	return Session{ID: id, Title: title}, false, nil
}

// SessionByClientOpID 按调用方操作标识查询会话。
func (s *Store) SessionByClientOpID(opID string) (SessionMeta, error) {
	var m SessionMeta
	opID = strings.TrimSpace(opID)
	if opID == "" {
		return m, sql.ErrNoRows
	}
	err := s.db.QueryRow(`SELECT id, title, workdir, parent_session_id, split_from_message_id, client_op_id, created_at FROM sessions WHERE client_op_id=?`, opID).
		Scan(&m.ID, &m.Title, &m.Workdir, &m.ParentSessionID, &m.SplitFromMessageID, &m.ClientOpID, &m.CreatedAt)
	return m, err
}

// GetSessionMeta 返回会话元数据。
func (s *Store) GetSessionMeta(id int64) (SessionMeta, error) {
	var m SessionMeta
	err := s.db.QueryRow(`SELECT id, title, workdir, parent_session_id, split_from_message_id, client_op_id, created_at FROM sessions WHERE id=?`, id).
		Scan(&m.ID, &m.Title, &m.Workdir, &m.ParentSessionID, &m.SplitFromMessageID, &m.ClientOpID, &m.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return m, sql.ErrNoRows
	}
	return m, err
}

func isUniqueConstraint(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "constraint failed")
}

// SetSessionWorkdir 更新会话工作目录。
func (s *Store) SetSessionWorkdir(id int64, workdir string) error {
	if id <= 0 {
		return sql.ErrNoRows
	}
	_, err := s.db.Exec(`UPDATE sessions SET workdir=? WHERE id=?`, workdir, id)
	return err
}

// GetSessionWorkdir 读取会话工作目录。
func (s *Store) GetSessionWorkdir(id int64) (string, error) {
	var dir string
	err := s.db.QueryRow(`SELECT workdir FROM sessions WHERE id=?`, id).Scan(&dir)
	return dir, err
}

// GetSessionBootstrap 读取会话冻结的 Turn-0 启动快照（空串表示尚未采集）。
func (s *Store) GetSessionBootstrap(id int64) (string, error) {
	var snap string
	err := s.db.QueryRow(`SELECT bootstrap_snapshot FROM sessions WHERE id=?`, id).Scan(&snap)
	return snap, err
}

// SetSessionBootstrap 持久化会话的 Turn-0 启动快照（仅首次写入生效，保证续跑 KV-Cache 稳定）。
func (s *Store) SetSessionBootstrap(id int64, snapshot string) error {
	if id <= 0 {
		return sql.ErrNoRows
	}
	_, err := s.db.Exec(`UPDATE sessions SET bootstrap_snapshot=? WHERE id=? AND bootstrap_snapshot=''`, snapshot, id)
	return err
}

// MessageByID 读取会话内指定消息。
func (s *Store) MessageByID(sessionID, messageID int64) (llm.Message, error) {
	msgs, err := s.queryMessages(context.Background(), sessionID, `AND id=?`, messageID)
	if err != nil {
		return llm.Message{}, err
	}
	if len(msgs) == 0 {
		return llm.Message{}, sql.ErrNoRows
	}
	return msgs[0], nil
}

// MessagesRange 按消息 ID 区间读取原始历史。afterID 为排他下界（> afterID），beforeID 为排他上界（< beforeID），<=0 表示不限制。
func (s *Store) MessagesRange(ctx context.Context, sessionID, afterID, beforeID int64, limit int) ([]llm.Message, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	if beforeID <= 0 {
		beforeID = int64(^uint64(0) >> 1)
	}
	return s.queryMessages(ctx, sessionID, `AND id>? AND id<? ORDER BY id LIMIT ?`, afterID, beforeID, limit)
}

// BoundaryInfo 安全执行边界（可作为 Split 位置）。
type BoundaryInfo struct {
	MessageID int64  `json:"message_id"`
	Kind      string `json:"kind"` // user | assistant_final | tool_batch_end
}

func computeBoundaries(msgs []llm.Message) []BoundaryInfo {
	var out []BoundaryInfo
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		switch {
		case m.Role == llm.RoleUser && (m.Name == "" || m.Name == "controller-input"):
			out = append(out, BoundaryInfo{MessageID: m.ID, Kind: "user"})
		case m.Role == llm.RoleAssistant && len(m.ToolCalls) == 0:
			out = append(out, BoundaryInfo{MessageID: m.ID, Kind: "assistant_final"})
		case m.Role == llm.RoleAssistant && len(m.ToolCalls) > 0:
			need := make(map[string]bool, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				need[tc.ID] = true
			}
			j := i + 1
			matched := 0
			var lastToolID int64
			for j < len(msgs) && msgs[j].Role == llm.RoleTool {
				if need[msgs[j].ToolCallID] {
					delete(need, msgs[j].ToolCallID)
					matched++
				}
				lastToolID = msgs[j].ID
				j++
			}
			if j > i+1 && len(need) == 0 && matched == len(m.ToolCalls) {
				out = append(out, BoundaryInfo{MessageID: lastToolID, Kind: "tool_batch_end"})
			}
			i = j - 1
		}
	}
	return out
}

// SafeBoundaries 返回会话中可作为安全执行边界/分裂位置的完整消息组末尾。
func (s *Store) SafeBoundaries(ctx context.Context, sessionID int64) ([]BoundaryInfo, error) {
	msgs, err := s.LoadMessages(sessionID)
	if err != nil {
		return nil, err
	}
	_ = ctx
	return computeBoundaries(msgs), nil
}

// SplitSession 按历史位置创建独立新会话：复制 <= fromMessageID 的原始消息并重映射边界 ID，原会话不变。
func (s *Store) SplitSession(ctx context.Context, srcID, fromMessageID int64, workdir string) (Session, []llm.Message, error) {
	sess, copied, _, err := s.SplitSessionOp(ctx, srcID, fromMessageID, workdir, "")
	return sess, copied, err
}

// SplitSessionOp 按可选 client_op_id 幂等分裂会话。重放时返回既有子会话及消息（replayed=true）。
func (s *Store) SplitSessionOp(ctx context.Context, srcID, fromMessageID int64, workdir, clientOpID string) (Session, []llm.Message, bool, error) {
	clientOpID = strings.TrimSpace(clientOpID)
	if clientOpID != "" {
		if existing, err := s.SessionByClientOpID(clientOpID); err == nil {
			msgs, merr := s.LoadMessages(existing.ID)
			if merr != nil {
				return Session{}, nil, true, merr
			}
			return Session{ID: existing.ID, Title: existing.Title}, msgs, true, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return Session{}, nil, false, err
		}
	}
	src, err := s.GetSessionMeta(srcID)
	if err != nil {
		return Session{}, nil, false, err
	}
	msgs, err := s.LoadMessages(srcID)
	if err != nil {
		return Session{}, nil, false, err
	}
	boundaries := computeBoundaries(msgs)
	kind := ""
	for _, b := range boundaries {
		if b.MessageID == fromMessageID {
			kind = b.Kind
			break
		}
	}
	if kind == "" {
		return Session{}, nil, false, fmt.Errorf("%w: 消息 #%d 不是安全的执行边界（需为完整工具组末尾、用户输入或最终助手回复）", ErrUnsafeBoundary, fromMessageID)
	}
	title := normalizeTitle(fmt.Sprintf("split #%d@#%d", srcID, fromMessageID))
	inheritedBootstrap := ""
	if workdir == "" || workdir == src.Workdir {
		inheritedBootstrap, _ = s.GetSessionBootstrap(srcID)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Session{}, nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(`INSERT INTO sessions (title, workdir, parent_session_id, split_from_message_id, bootstrap_snapshot, client_op_id) VALUES (?, ?, ?, ?, ?, ?)`,
		title, workdir, srcID, fromMessageID, inheritedBootstrap, clientOpID)
	if err != nil {
		if clientOpID != "" && isUniqueConstraint(err) {
			if existing, lerr := s.SessionByClientOpID(clientOpID); lerr == nil {
				emsgs, merr := s.LoadMessages(existing.ID)
				return Session{ID: existing.ID, Title: existing.Title}, emsgs, true, merr
			}
		}
		return Session{}, nil, false, err
	}
	newID, _ := res.LastInsertId()
	mapping := make(map[int64]int64)
	var copied []llm.Message
	for _, m := range msgs {
		if m.ID > fromMessageID {
			break
		}
		content := m.Content
		if m.Role == llm.RoleUser && m.Name == llm.BoundaryName {
			if tail := m.TailStart(); tail > 0 {
				if nt, ok := mapping[tail]; ok {
					content = fmt.Sprintf("[Archived before #%d | history]", nt)
				}
			}
		} else if m.Role == llm.RoleUser && m.Name == llm.SummaryName {
			content = summaryIDPattern.ReplaceAllStringFunc(content, func(tok string) string {
				n, err := strconv.ParseInt(tok[len("[history:#"):len(tok)-1], 10, 64)
				if err != nil {
					return tok
				}
				if nn, ok := mapping[n]; ok {
					return fmt.Sprintf("[history:#%d]", nn)
				}
				return tok
			})
		}
		var tc any
		if len(m.ToolCalls) > 0 {
			b, err := json.Marshal(m.ToolCalls)
			if err != nil {
				return Session{}, nil, false, err
			}
			tc = string(b)
		}
		var newMsgID int64
		var newCreated string
		if err := tx.QueryRow(`INSERT INTO messages (session_id, role, content, reasoning_content, tool_calls, tool_call_id, name, truncated)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?) RETURNING id, created_at`,
			newID, m.Role, content, m.ReasoningContent, tc, m.ToolCallID, m.Name, m.Truncated).Scan(&newMsgID, &newCreated); err != nil {
			return Session{}, nil, false, err
		}
		mapping[m.ID] = newMsgID
		nm := m
		nm.ID = newMsgID
		nm.Content = content
		nm.CreatedAt = newCreated
		copied = append(copied, nm)
	}
	if err := tx.Commit(); err != nil {
		return Session{}, nil, false, err
	}
	_ = ctx
	_ = src
	return Session{ID: newID, Title: title}, copied, false, nil
}

// ErrUnsafeBoundary 分裂位置不在安全执行边界。
var ErrUnsafeBoundary = errors.New("unsafe split boundary")

// 旧摘要的裸 #数字 也可能是工单或颜色，无法可靠区分，保留原文。
var summaryIDPattern = regexp.MustCompile(`\[history:#[1-9][0-9]*\]`)

// --- Runs ---

// RunUsage 一次运行结算用量。
type RunUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CachedTokens     int64 `json:"cached_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
	Requests         int   `json:"requests"`
	ToolCalls        int   `json:"tool_calls"`
	UnknownReqs      int   `json:"unknown_usage_requests"`
}

// RunRecord 运行记录。
type RunRecord struct {
	ID               int64    `json:"id"`
	SessionID        int64    `json:"session_id"`
	PromptName       string   `json:"prompt_name"`
	Status           string   `json:"status"`
	Error            string   `json:"error"`
	Answer           string   `json:"answer"`
	StartedAt        string   `json:"started_at"`
	EndedAt          string   `json:"ended_at"`
	DurationMS       int64    `json:"duration_ms"`
	PID              int      `json:"pid"`
	BudgetTokens     int64    `json:"budget_tokens"`
	BudgetSeconds    int      `json:"budget_seconds"`
	Usage            RunUsage `json:"usage"`
	ModelConfig      string   `json:"model_config"`
	PausePolicy      string   `json:"pause_policy"`
	ClientOpID       string   `json:"client_op_id,omitempty"`
	SubagentsSpawned int64    `json:"subagents_spawned"`
	TokenOvershoot   int64    `json:"token_overshoot"`
}

// CreateRun 创建运行记录（初始 waiting）。
func (s *Store) CreateRun(sessionID int64, promptName, pausePolicy string, budgetTokens int64, budgetSeconds int) (int64, error) {
	id, _, err := s.CreateRunOp(sessionID, promptName, pausePolicy, budgetTokens, budgetSeconds, "")
	return id, err
}

// CreateRunOp 按可选 client_op_id 幂等创建运行记录。
func (s *Store) CreateRunOp(sessionID int64, promptName, pausePolicy string, budgetTokens int64, budgetSeconds int, clientOpID string) (int64, bool, error) {
	clientOpID = strings.TrimSpace(clientOpID)
	if clientOpID != "" {
		if existing, err := s.RunByClientOpID(clientOpID); err == nil {
			return existing.ID, true, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
	}
	res, err := s.db.Exec(`INSERT INTO runs (session_id, prompt_name, status, pause_policy, budget_tokens, budget_seconds, pid, client_op_id)
		VALUES (?, ?, 'waiting', ?, ?, ?, ?, ?)`, sessionID, promptName, pausePolicy, budgetTokens, budgetSeconds, os.Getpid(), clientOpID)
	if err != nil {
		if clientOpID != "" && isUniqueConstraint(err) {
			if existing, lerr := s.RunByClientOpID(clientOpID); lerr == nil {
				return existing.ID, true, nil
			}
		}
		return 0, false, err
	}
	id, err := res.LastInsertId()
	return id, false, err
}

// SetRunExtras 写入运行的超额用量与子代理创建次数。
func (s *Store) SetRunExtras(runID, tokenOvershoot, subagentsSpawned int64) error {
	_, err := s.db.Exec(`UPDATE runs SET token_overshoot=?, subagents_spawned=? WHERE id=?`, tokenOvershoot, subagentsSpawned, runID)
	return err
}

// RunByClientOpID 按调用方操作标识查询运行记录。
func (s *Store) RunByClientOpID(opID string) (*RunRecord, error) {
	opID = strings.TrimSpace(opID)
	if opID == "" {
		return nil, sql.ErrNoRows
	}
	row := s.db.QueryRow(`SELECT `+runColumns+` FROM runs WHERE client_op_id=?`, opID)
	r, err := scanRun(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// SetRunStarted 标记运行进入 running 并记录进程号。
func (s *Store) SetRunStarted(runID int64) error {
	_, err := s.db.Exec(`UPDATE runs SET status='running', pid=? WHERE id=?`, os.Getpid(), runID)
	return err
}

// SetRunStatus 更新运行状态（waiting/running/paused 等中间态）。
func (s *Store) SetRunStatus(runID int64, status string) error {
	_, err := s.db.Exec(`UPDATE runs SET status=? WHERE id=? AND ended_at IS NULL`, status, runID)
	return err
}

// FinishRun 写入运行终态、答案、用量与耗时。
func (s *Store) FinishRun(runID int64, status, errStr, answer string, usage RunUsage, durationMS int64) error {
	_, err := s.db.Exec(`UPDATE runs SET status=?, error=?, answer=?, ended_at=datetime('now','localtime'), duration_ms=?,
		usage_prompt_tokens=?, usage_cached_tokens=?, usage_completion_tokens=?, usage_total_tokens=?,
		requests=?, tool_calls=?, unknown_usage_requests=? WHERE id=?`,
		status, errStr, answer, durationMS,
		usage.PromptTokens, usage.CachedTokens, usage.CompletionTokens, usage.TotalTokens,
		usage.Requests, usage.ToolCalls, usage.UnknownReqs, runID)
	return err
}

// SetRunModelConfig 保存运行模型配置快照 JSON。仅首次写入生效。
func (s *Store) SetRunModelConfig(runID int64, configJSON string) error {
	_, err := s.db.Exec(`UPDATE runs SET model_config=? WHERE id=? AND model_config=''`, configJSON, runID)
	return err
}

const runColumns = `id, session_id, prompt_name, status, COALESCE(error,''), COALESCE(answer,''), started_at, COALESCE(ended_at,''), duration_ms, pid,
	budget_tokens, budget_seconds, usage_prompt_tokens, usage_cached_tokens, usage_completion_tokens, usage_total_tokens,
	requests, tool_calls, unknown_usage_requests, model_config, pause_policy, client_op_id, subagents_spawned, token_overshoot`

func scanRun(scan func(...any) error) (RunRecord, error) {
	var r RunRecord
	err := scan(&r.ID, &r.SessionID, &r.PromptName, &r.Status, &r.Error, &r.Answer, &r.StartedAt, &r.EndedAt, &r.DurationMS, &r.PID,
		&r.BudgetTokens, &r.BudgetSeconds, &r.Usage.PromptTokens, &r.Usage.CachedTokens, &r.Usage.CompletionTokens, &r.Usage.TotalTokens,
		&r.Usage.Requests, &r.Usage.ToolCalls, &r.Usage.UnknownReqs, &r.ModelConfig, &r.PausePolicy,
		&r.ClientOpID, &r.SubagentsSpawned, &r.TokenOvershoot)
	return r, err
}

// GetRun 按 ID 查询运行记录。
func (s *Store) GetRun(id int64) (*RunRecord, error) {
	row := s.db.QueryRow(`SELECT `+runColumns+` FROM runs WHERE id=?`, id)
	r, err := scanRun(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// LatestRun 返回会话最近一次运行。
func (s *Store) LatestRun(sessionID int64) (*RunRecord, error) {
	row := s.db.QueryRow(`SELECT `+runColumns+` FROM runs WHERE session_id=? ORDER BY id DESC LIMIT 1`, sessionID)
	r, err := scanRun(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ListRuns 返回会话运行记录（新→旧）。
func (s *Store) ListRuns(sessionID int64, limit int) ([]RunRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT `+runColumns+` FROM runs WHERE session_id=? ORDER BY id DESC LIMIT ?`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunRecord
	for rows.Next() {
		r, err := scanRun(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecoverInterruptedRuns 将遗留的未结束运行标记为 interrupted，未结束请求/工具执行标记为 unknown。返回受影响行数。
func (s *Store) RecoverInterruptedRuns() (runs, tools, requests int64, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(`UPDATE runs SET status='interrupted', ended_at=datetime('now','localtime'),
		error=CASE WHEN error='' THEN '进程异常退出，运行未正常结束' ELSE error || '; 进程异常退出，运行未正常结束' END
		WHERE ended_at IS NULL AND status IN ('waiting','running','paused')`)
	if err != nil {
		return 0, 0, 0, err
	}
	runs, _ = res.RowsAffected()
	res, err = tx.Exec(`UPDATE tool_executions SET status='unknown', ended_at=datetime('now','localtime'),
		error=CASE WHEN error='' THEN '进程异常退出，工具执行结果未知' ELSE error || '; 进程异常退出，工具执行结果未知' END
		WHERE status='started'`)
	if err != nil {
		return 0, 0, 0, err
	}
	tools, _ = res.RowsAffected()
	res, err = tx.Exec(`UPDATE requests SET status='unknown', error=CASE WHEN error='' THEN '进程异常退出，请求响应未知' ELSE error || '; 进程异常退出，请求响应未知' END
		WHERE status='pending'`)
	if err != nil {
		return 0, 0, 0, err
	}
	requests, _ = res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, 0, 0, err
	}
	return runs, tools, requests, nil
}

// --- Requests & Context Snapshots ---

// RequestRecord 单次模型请求记录。
type RequestRecord struct {
	ID                int64  `json:"id"`
	RunID             int64  `json:"run_id"`
	SessionID         int64  `json:"session_id"`
	TurnID            int64  `json:"turn_id"`
	Iteration         int    `json:"iteration"`
	Kind              string `json:"kind"`
	Model             string `json:"model"`
	Thinking          string `json:"thinking"`
	ToolDefsSHA256    string `json:"tool_defs_sha256"`
	Status            string `json:"status"`
	Error             string `json:"error"`
	StartedAt         string `json:"started_at"`
	DurationMS        int64  `json:"duration_ms"`
	PromptTokens      int    `json:"prompt_tokens"`
	CachedTokens      int    `json:"cached_tokens"`
	CompletionTokens  int    `json:"completion_tokens"`
	TotalTokens       int    `json:"total_tokens"`
	UsageKnown        bool   `json:"usage_known"`
	PromptTokensKnown bool   `json:"prompt_tokens_known"`
	CachedTokensKnown bool   `json:"cached_tokens_known"`
	CompletionKnown   bool   `json:"completion_tokens_known"`
	Response          string `json:"response"`
}

// CreateRequest 写入进行中的请求记录，返回自增请求 ID。
func (s *Store) CreateRequest(runID, sessionID, turnID int64, iteration int, kind, model, thinking, toolDefsSHA string) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO requests (run_id, session_id, turn_id, iteration, kind, model, thinking, tool_defs_sha256, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending')`, runID, sessionID, turnID, iteration, kind, model, thinking, toolDefsSHA)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishRequest 写入请求完成状态、用量、响应原文。
func (s *Store) FinishRequest(id int64, status, errStr string, durationMS int64, prompt, cached, completion, total int, usageKnown, promptKnown, cachedKnown, completionKnown bool, response string) error {
	b := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	_, err := s.db.Exec(`UPDATE requests SET status=?, error=?, duration_ms=?, prompt_tokens=?, cached_tokens=?, completion_tokens=?, total_tokens=?,
		usage_known=?, prompt_tokens_known=?, cached_tokens_known=?, completion_tokens_known=?, response=? WHERE id=?`,
		status, errStr, durationMS, prompt, cached, completion, total,
		b(usageKnown), b(promptKnown), b(cachedKnown), b(completionKnown), response, id)
	return err
}

// SaveContextSnapshot 保存某次请求实际发送的上下文视图快照（含折叠/临时消息内容）。
func (s *Store) SaveContextSnapshot(requestID, sessionID, runID, turnID int64, entriesJSON string) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO context_snapshots (request_id, session_id, run_id, turn_id, entries) VALUES (?, ?, ?, ?, ?)`,
		requestID, sessionID, runID, turnID, entriesJSON)
	return err
}

// ContextSnapshotRecord 上下文快照记录。
type ContextSnapshotRecord struct {
	RequestID int64  `json:"request_id"`
	SessionID int64  `json:"session_id"`
	RunID     int64  `json:"run_id"`
	TurnID    int64  `json:"turn_id"`
	Entries   string `json:"entries"`
	CreatedAt string `json:"created_at"`
}

// GetContextSnapshot 读取请求上下文快照。
func (s *Store) GetContextSnapshot(requestID int64) (*ContextSnapshotRecord, error) {
	var r ContextSnapshotRecord
	err := s.db.QueryRow(`SELECT request_id, session_id, run_id, turn_id, entries, created_at FROM context_snapshots WHERE request_id=?`, requestID).
		Scan(&r.RequestID, &r.SessionID, &r.RunID, &r.TurnID, &r.Entries, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// RequestWithSnapshot 请求记录 + 是否存在快照。
type RequestWithSnapshot struct {
	RequestRecord
	HasSnapshot bool `json:"has_snapshot"`
}

// ListRequests 按会话或运行查询请求记录（新→旧）。
func (s *Store) ListRequests(sessionID, runID int64, limit int) ([]RequestRecord, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	where := "1=1"
	var args []any
	if sessionID > 0 {
		where += " AND r.session_id=?"
		args = append(args, sessionID)
	}
	if runID > 0 {
		where += " AND r.run_id=?"
		args = append(args, runID)
	}
	args = append(args, limit)
	rows, err := s.db.Query(`SELECT r.id, r.run_id, r.session_id, r.turn_id, r.iteration, r.kind, r.model, r.thinking, r.tool_defs_sha256,
		r.status, r.error, r.started_at, r.duration_ms, r.prompt_tokens, r.cached_tokens, r.completion_tokens, r.total_tokens,
		r.usage_known, r.prompt_tokens_known, r.cached_tokens_known, r.completion_tokens_known, r.response
		FROM requests r WHERE `+where+` ORDER BY r.id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RequestRecord
	for rows.Next() {
		var r RequestRecord
		var uk, pk, ck, compk int
		if err := rows.Scan(&r.ID, &r.RunID, &r.SessionID, &r.TurnID, &r.Iteration, &r.Kind, &r.Model, &r.Thinking, &r.ToolDefsSHA256,
			&r.Status, &r.Error, &r.StartedAt, &r.DurationMS, &r.PromptTokens, &r.CachedTokens, &r.CompletionTokens, &r.TotalTokens,
			&uk, &pk, &ck, &compk, &r.Response); err != nil {
			return nil, err
		}
		r.UsageKnown, r.PromptTokensKnown, r.CachedTokensKnown, r.CompletionKnown = uk != 0, pk != 0, ck != 0, compk != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// RequestStatusCounts 统计指定会话或运行下未结算（pending）和结果未知（unknown）的请求数。
func (s *Store) RequestStatusCounts(sessionID, runID int64) (pending, unknownStatus int, err error) {
	where := "1=1"
	var args []any
	if sessionID > 0 {
		where += " AND session_id=?"
		args = append(args, sessionID)
	}
	if runID > 0 {
		where += " AND run_id=?"
		args = append(args, runID)
	}
	err = s.db.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN status='pending' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status='unknown' THEN 1 ELSE 0 END), 0)
		FROM requests WHERE `+where, args...).Scan(&pending, &unknownStatus)
	return pending, unknownStatus, err
}

// GetRequest 按 ID 查询请求记录。
func (s *Store) GetRequest(id int64) (*RequestRecord, error) {
	var r RequestRecord
	var uk, pk, ck, compk int
	err := s.db.QueryRow(`SELECT id, run_id, session_id, turn_id, iteration, kind, model, thinking, tool_defs_sha256,
		status, error, started_at, duration_ms, prompt_tokens, cached_tokens, completion_tokens, total_tokens,
		usage_known, prompt_tokens_known, cached_tokens_known, completion_tokens_known, response FROM requests WHERE id=?`, id).
		Scan(&r.ID, &r.RunID, &r.SessionID, &r.TurnID, &r.Iteration, &r.Kind, &r.Model, &r.Thinking, &r.ToolDefsSHA256,
			&r.Status, &r.Error, &r.StartedAt, &r.DurationMS, &r.PromptTokens, &r.CachedTokens, &r.CompletionTokens, &r.TotalTokens,
			&uk, &pk, &ck, &compk, &r.Response)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	r.UsageKnown, r.PromptTokensKnown, r.CachedTokensKnown, r.CompletionKnown = uk != 0, pk != 0, ck != 0, compk != 0
	return &r, nil
}

// --- Turns & 消息定位 ---

// TurnRecord 一轮迭代（一次模型请求及随后的工具执行/最终回复）。
type TurnRecord struct {
	ID                 int64  `json:"id"`
	RunID              int64  `json:"run_id"`
	SessionID          int64  `json:"session_id"`
	Iteration          int    `json:"iteration"`
	RequestID          int64  `json:"request_id"`
	AssistantMessageID int64  `json:"assistant_message_id"`
	ToolCount          int    `json:"tool_count"`
	Final              bool   `json:"final"`
	StartedAt          string `json:"started_at"`
	EndedAt            string `json:"ended_at"`
	DurationMS         int64  `json:"duration_ms"`
}

// CreateTurn 创建轮次记录。
func (s *Store) CreateTurn(runID, sessionID int64, iteration int) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO turns (run_id, session_id, iteration) VALUES (?, ?, ?)`, runID, sessionID, iteration)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishTurn 更新轮次结果。
func (s *Store) FinishTurn(turnID, requestID, assistantMessageID int64, toolCount int, final bool, durationMS int64) error {
	f := 0
	if final {
		f = 1
	}
	_, err := s.db.Exec(`UPDATE turns SET request_id=?, assistant_message_id=?, tool_count=?, final=?, ended_at=datetime('now','localtime'), duration_ms=? WHERE id=?`, requestID, assistantMessageID, toolCount, f, durationMS, turnID)
	return err
}

// MapMessageTurn 记录消息所属轮次与请求。
func (s *Store) MapMessageTurn(messageID, sessionID, turnID, requestID int64) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO message_turns (message_id, session_id, turn_id, request_id) VALUES (?, ?, ?, ?)`, messageID, sessionID, turnID, requestID)
	return err
}

// MessageTurn 查询消息所属轮次与请求。
func (s *Store) MessageTurn(messageID int64) (turnID, requestID int64, err error) {
	err = s.db.QueryRow(`SELECT turn_id, request_id FROM message_turns WHERE message_id=?`, messageID).Scan(&turnID, &requestID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	return turnID, requestID, err
}

// ListTurns 查询运行或会话轮次（新→旧）。
func (s *Store) ListTurns(sessionID, runID int64, limit int) ([]TurnRecord, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	where := "1=1"
	var args []any
	if sessionID > 0 {
		where += " AND session_id=?"
		args = append(args, sessionID)
	}
	if runID > 0 {
		where += " AND run_id=?"
		args = append(args, runID)
	}
	args = append(args, limit)
	rows, err := s.db.Query(`SELECT id, run_id, session_id, iteration, request_id, assistant_message_id, tool_count, final, started_at, COALESCE(ended_at,''), duration_ms FROM turns WHERE `+where+` ORDER BY id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TurnRecord
	for rows.Next() {
		var t TurnRecord
		if err := rows.Scan(&t.ID, &t.RunID, &t.SessionID, &t.Iteration, &t.RequestID, &t.AssistantMessageID, &t.ToolCount, &t.Final, &t.StartedAt, &t.EndedAt, &t.DurationMS); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// --- Tool Executions ---

// ToolExecution 工具调用执行记录。
type ToolExecution struct {
	ID         int64  `json:"id"`
	SessionID  int64  `json:"session_id"`
	RunID      int64  `json:"run_id"`
	TurnID     int64  `json:"turn_id"`
	RequestID  int64  `json:"request_id"`
	ToolCallID string `json:"tool_call_id"`
	ToolName   string `json:"tool_name"`
	Arguments  string `json:"arguments"`
	Status     string `json:"status"` // started | done | failed | denied | unknown
	Result     string `json:"result"`
	Error      string `json:"error"`
	StartedAt  string `json:"started_at"`
	EndedAt    string `json:"ended_at"`
	DurationMS int64  `json:"duration_ms"`
}

// CreateToolExecution 记录工具调用开始（落盘意图）。
func (s *Store) CreateToolExecution(sessionID, runID, turnID, requestID int64, callID, name, args string) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO tool_executions (session_id, run_id, turn_id, request_id, tool_call_id, tool_name, arguments, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'started')`, sessionID, runID, turnID, requestID, callID, name, args)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishToolExecution 记录工具调用结果状态。
func (s *Store) FinishToolExecution(id int64, status, result, errStr string, durationMS int64) error {
	_, err := s.db.Exec(`UPDATE tool_executions SET status=?, result=?, error=?, ended_at=datetime('now','localtime'), duration_ms=? WHERE id=?`,
		status, result, errStr, durationMS, id)
	return err
}

// ListToolExecutions 查询工具执行记录（新→旧）。
func (s *Store) ListToolExecutions(sessionID, runID int64, limit int) ([]ToolExecution, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	where := "1=1"
	var args []any
	if sessionID > 0 {
		where += " AND session_id=?"
		args = append(args, sessionID)
	}
	if runID > 0 {
		where += " AND run_id=?"
		args = append(args, runID)
	}
	args = append(args, limit)
	rows, err := s.db.Query(`SELECT id, session_id, run_id, turn_id, request_id, tool_call_id, tool_name, arguments, status, result, error, started_at, COALESCE(ended_at,''), duration_ms
		FROM tool_executions WHERE `+where+` ORDER BY id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ToolExecution
	for rows.Next() {
		var t ToolExecution
		if err := rows.Scan(&t.ID, &t.SessionID, &t.RunID, &t.TurnID, &t.RequestID, &t.ToolCallID, &t.ToolName, &t.Arguments, &t.Status, &t.Result, &t.Error, &t.StartedAt, &t.EndedAt, &t.DurationMS); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// --- Compaction Events ---

// CompactionEvent Auto/Reactive 归档记录。
type CompactionEvent struct {
	ID               int64  `json:"id"`
	SessionID        int64  `json:"session_id"`
	RunID            int64  `json:"run_id"`
	Trigger          string `json:"trigger"`
	RangeStart       int64  `json:"range_start"`
	RangeEnd         int64  `json:"range_end"`
	TailStartID      int64  `json:"tail_start_id"`
	Summarized       int    `json:"summarized"`
	SummaryGenerated bool   `json:"summary_generated"`
	SummaryAdopted   bool   `json:"summary_adopted"`
	Reason           string `json:"reason"`
	Saved            bool   `json:"saved"`
	CreatedAt        string `json:"created_at"`
}

// InsertCompactionEvent 保存一次归档记录并返回 ID。
func (s *Store) InsertCompactionEvent(e CompactionEvent) (int64, error) {
	b := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	res, err := s.db.Exec(`INSERT INTO compaction_events (session_id, run_id, trigger, range_start, range_end, tail_start_id, summarized, summary_generated, summary_adopted, reason, saved)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.SessionID, e.RunID, e.Trigger, e.RangeStart, e.RangeEnd, e.TailStartID, e.Summarized, b(e.SummaryGenerated), b(e.SummaryAdopted), e.Reason, b(e.Saved))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListCompactions 查询会话归档记录（新→旧）。
func (s *Store) ListCompactions(sessionID int64, limit int) ([]CompactionEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT id, session_id, run_id, trigger, range_start, range_end, tail_start_id, summarized, summary_generated, summary_adopted, reason, saved, created_at
		FROM compaction_events WHERE session_id=? ORDER BY id DESC LIMIT ?`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CompactionEvent
	for rows.Next() {
		var e CompactionEvent
		var gen, adopted, saved int
		if err := rows.Scan(&e.ID, &e.SessionID, &e.RunID, &e.Trigger, &e.RangeStart, &e.RangeEnd, &e.TailStartID, &e.Summarized, &gen, &adopted, &e.Reason, &saved, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.SummaryGenerated, e.SummaryAdopted, e.Saved = gen != 0, adopted != 0, saved != 0
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- Events ---

// Event 外部可观察事件。
type Event struct {
	ID        int64  `json:"id"`
	SessionID int64  `json:"session_id"`
	RunID     int64  `json:"run_id"`
	Type      string `json:"type"`
	Data      string `json:"data"`
	CreatedAt string `json:"created_at"`
}

// InsertEvent 持久化事件，返回自增事件 ID。
func (s *Store) InsertEvent(sessionID, runID int64, typ, data string) (int64, error) {
	if strings.TrimSpace(data) == "" {
		data = "{}"
	}
	res, err := s.db.Exec(`INSERT INTO events (session_id, run_id, type, data) VALUES (?, ?, ?, ?)`, sessionID, runID, typ, data)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// EventsAfter 按事件 ID 游标读取事件；sessionID<=0 表示所有会话。
func (s *Store) EventsAfter(sessionID, afterID int64, limit int) ([]Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	query := `SELECT id, session_id, run_id, type, data, created_at FROM events WHERE id>?`
	args := []any{afterID}
	if sessionID > 0 {
		query += ` AND (session_id=? OR session_id=0)`
		args = append(args, sessionID)
	}
	query += ` ORDER BY id LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.SessionID, &e.RunID, &e.Type, &e.Data, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- Stats ---

// SessionStats 按会话聚合的运行统计。
type SessionStats struct {
	SessionID      int64    `json:"session_id"`
	Runs           int      `json:"runs"`
	Usage          RunUsage `json:"usage"`
	DurationMS     int64    `json:"duration_ms"`
	Messages       int64    `json:"messages"`
	ToolExecutions int64    `json:"tool_executions"`
	Compactions    int64    `json:"compactions"`
}

// GetSessionStats 聚合会话全部运行记录。
func (s *Store) GetSessionStats(sessionID int64) (SessionStats, error) {
	st := SessionStats{SessionID: sessionID}
	err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(usage_prompt_tokens),0), COALESCE(SUM(usage_cached_tokens),0),
		COALESCE(SUM(usage_completion_tokens),0), COALESCE(SUM(usage_total_tokens),0), COALESCE(SUM(requests),0),
		COALESCE(SUM(tool_calls),0), COALESCE(SUM(unknown_usage_requests),0), COALESCE(SUM(duration_ms),0)
		FROM runs WHERE session_id=?`, sessionID).Scan(&st.Runs, &st.Usage.PromptTokens, &st.Usage.CachedTokens,
		&st.Usage.CompletionTokens, &st.Usage.TotalTokens, &st.Usage.Requests, &st.Usage.ToolCalls,
		&st.Usage.UnknownReqs, &st.DurationMS)
	if err != nil {
		return st, err
	}
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id=?`, sessionID).Scan(&st.Messages)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM tool_executions WHERE session_id=?`, sessionID).Scan(&st.ToolExecutions)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM compaction_events WHERE session_id=?`, sessionID).Scan(&st.Compactions)
	return st, nil
}

// SessionCount 返回会话总数（测试与状态用）。
func (s *Store) SessionCount() int64 {
	var n int64
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&n)
	return n
}

// LoadMessagesUpTo 读取会话内 ID <= maxID 的全部消息（按 ID 升序）。
func (s *Store) LoadMessagesUpTo(ctx context.Context, sessionID, maxID int64) ([]llm.Message, error) {
	if maxID <= 0 {
		return nil, nil
	}
	return s.queryMessages(ctx, sessionID, `AND id<=? ORDER BY id`, maxID)
}
