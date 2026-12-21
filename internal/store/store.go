// Package store 基于 SQLite 持久化会话与消息。
package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"
	_ "github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/vfs/adiantum"

	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/logging"
)

// Store SQLite 存储句柄。
type Store struct {
	db       *sql.DB
	personal bool
}

// Open 打开或创建由配置层指定的数据库。
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("数据库路径不能为空")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	uri, err := databaseURI(path, os.Getenv("FINALHALO_DB_KEY"))
	if err != nil {
		return nil, err
	}
	return openURI(uri, path, false)
}

func openURI(uri, path string, personal bool) (*Store, error) {
	db, err := sql.Open("sqlite3", uri+"&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	// 单连接串行写 + WAL/busy_timeout，消除进程内多协程与外部读查询的 SQLITE_BUSY。
	db.SetMaxOpenConns(1)
	if personal {
		var count int
		if err := db.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&count); err != nil {
			db.Close()
			return nil, errors.New("个人数据库不可读，请检查解锁凭据、文件及权限")
		}
	}
	if _, err := db.Exec(`PRAGMA journal_mode=WAL;`); err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &Store{db: db, personal: personal}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		logging.L("store").Error("数据库迁移失败", "event", "store.error", "op", "migrate", "db_path", path, "err", err)
		return nil, err
	}
	logging.L("store").Info("数据库已打开", "event", "store.opened", "db_path", path)
	return s, nil
}

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS sessions (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  title TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL DEFAULT (datetime('now', 'localtime'))
);
CREATE TABLE IF NOT EXISTS messages (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id INTEGER NOT NULL REFERENCES sessions(id),
  role TEXT NOT NULL,
  content TEXT NOT NULL DEFAULT '',
  reasoning_content TEXT NOT NULL DEFAULT '',
  tool_calls TEXT,
  tool_call_id TEXT,
  name TEXT,
  truncated INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL DEFAULT (datetime('now', 'localtime'))
);
CREATE INDEX IF NOT EXISTS idx_messages_session_id ON messages(session_id, id);`)
	if err != nil {
		return err
	}
	var exists bool
	for _, col := range []struct{ name, ddl string }{
		{"truncated", "ALTER TABLE messages ADD COLUMN truncated INTEGER NOT NULL DEFAULT 0"},
		{"reasoning_content", "ALTER TABLE messages ADD COLUMN reasoning_content TEXT NOT NULL DEFAULT ''"},
	} {
		if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('messages') WHERE name=?)", col.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := s.db.Exec(col.ddl); err != nil {
				return err
			}
		}
	}
	return nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

// Session 一次会话。
type Session struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
}

// NewSession 创建会话，标题取首条消息前 30 字。
func (s *Store) NewSession(firstUserText string) (Session, error) {
	title := normalizeTitle(firstUserText)
	res, err := s.db.Exec(`INSERT INTO sessions (title) VALUES (?)`, title)
	if err != nil {
		return Session{}, err
	}
	id, _ := res.LastInsertId()
	return Session{ID: id, Title: title}, nil
}

// DeleteEmptySession 仅当会话无任何消息时删除，避免 WS 建连即切走或空断开留下垃圾记录。
func (s *Store) DeleteEmptySession(id int64) error {
	if id <= 0 {
		return nil
	}
	_, err := s.db.Exec(
		`DELETE FROM sessions WHERE id = ? AND NOT EXISTS (SELECT 1 FROM messages WHERE session_id = ?)`,
		id, id)
	return err
}

// DeleteSession 删除指定会话及其全部消息。
func (s *Store) DeleteSession(id int64) error {
	if id <= 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM messages WHERE session_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// RenameSession 更新指定会话标题。
func (s *Store) RenameSession(id int64, title string) error {
	if id <= 0 {
		return nil
	}
	_, err := s.db.Exec(`UPDATE sessions SET title = ? WHERE id = ?`, normalizeTitle(title), id)
	return err
}

func normalizeTitle(raw string) string {
	title := strings.ReplaceAll(raw, "\r\n", " ")
	title = strings.ReplaceAll(title, "\n", " ")
	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}
	n := 0
	for i := range title {
		if n == 30 {
			return title[:i] + "…"
		}
		n++
	}
	return title
}

type sqlExecer interface {
	QueryRow(string, ...any) *sql.Row
	Exec(query string, args ...any) (sql.Result, error)
}

func ensureSessionTitleExec(exec sqlExecer, sessionID int64, firstUserText string) error {
	title := normalizeTitle(firstUserText)
	if title == "" {
		return nil
	}
	_, err := exec.Exec(`UPDATE sessions SET title = ? WHERE id = ? AND title = ''`, title, sessionID)
	return err
}

func insertMessage(exec sqlExecer, sessionID int64, m *llm.Message) error {
	var tc any
	if len(m.ToolCalls) > 0 {
		b, err := json.Marshal(m.ToolCalls)
		if err != nil {
			return err
		}
		tc = string(b)
	}
	err := exec.QueryRow(
		`INSERT INTO messages (session_id, role, content, reasoning_content, tool_calls, tool_call_id, name, truncated)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?) RETURNING id,created_at`,
		sessionID, m.Role, m.Content, m.ReasoningContent, tc, m.ToolCallID, m.Name, m.Truncated).Scan(&m.ID, &m.CreatedAt)
	if err != nil {
		return err
	}

	if m.Role == llm.RoleUser && m.Name == "" {
		_ = ensureSessionTitleExec(exec, sessionID, m.Content)
	}
	return nil
}

// SaveMessage 保存一条消息。
func (s *Store) SaveMessage(sessionID int64, m llm.Message) error {
	return s.SaveMessageID(sessionID, &m)
}

// SaveMessageID 保存一条消息并回填数据库分配的自增 ID。
func (s *Store) SaveMessageID(sessionID int64, m *llm.Message) error {
	if m == nil {
		return nil
	}
	err := insertMessage(s.db, sessionID, m)
	if err != nil {
		logging.L("store").Error("保存消息失败", "event", "store.error", "op", "save_message", "session", sessionID, "role", m.Role, "err", err)
		return err
	}
	return nil
}

// SaveMessages 在单个 SQLite 事务中原子写入多条消息，并在提交成功后回填每条消息的数据库 ID。
func (s *Store) SaveMessages(sessionID int64, msgs []llm.Message) error {
	if len(msgs) == 0 {
		return nil
	}
	t0 := time.Now()
	tx, err := s.db.Begin()
	if err != nil {
		logging.L("store").Error("开启事务失败", "event", "store.error", "op", "save_messages_begin", "session", sessionID, "err", err)
		return err
	}
	defer func() { _ = tx.Rollback() }()
	totalBytes := 0
	saved := append([]llm.Message(nil), msgs...)
	for i, m := range msgs {
		totalBytes += len(m.Content)
		err := insertMessage(tx, sessionID, &saved[i])
		if err != nil {
			logging.L("store").Error("批量写入消息失败", "event", "store.error", "op", "save_messages_insert", "session", sessionID, "err", err)
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		logging.L("store").Error("提交消息事务失败", "event", "store.error", "op", "save_messages_commit", "session", sessionID, "err", err)
		return err
	}
	copy(msgs, saved)
	dur := time.Since(t0).Milliseconds()
	if dur > 100 {
		logging.L("store").Warn("批量落盘较慢", "event", "store.save_batch", "session", sessionID, "count", len(msgs), "bytes", totalBytes, "duration_ms", dur)
	} else if totalBytes > 32768 {
		logging.L("store").Debug("批量落盘完成", "event", "store.save_batch", "session", sessionID, "count", len(msgs), "bytes", totalBytes, "duration_ms", dur)
	}
	return nil
}

// LoadMessages 加载某会话全部消息（按持久化 ID 顺序），同时填充每条消息的稳定 ID 与 CreatedAt。
func (s *Store) LoadMessages(sessionID int64) ([]llm.Message, error) {
	return s.queryMessages(context.Background(), sessionID, "ORDER BY id")
}

// DisplayPage 只分页显示历史，按相邻 A/T 组对齐起点，不改变模型上下文。
func (s *Store) DisplayPage(ctx context.Context, sid, before int64) ([]llm.Message, int64, error) {
	if before == 0 {
		before = math.MaxInt64
	}
	const page = 128
	rows, err := s.queryMessages(ctx, sid, `AND id<? AND id>=COALESCE((
 SELECT id FROM messages WHERE session_id=? AND role!='tool' AND id<=(
 SELECT id FROM messages WHERE session_id=? AND id<? ORDER BY id DESC LIMIT 1 OFFSET ?)
 ORDER BY id DESC LIMIT 1),0) ORDER BY id`, before, sid, sid, before, page-1)
	if err == nil && len(rows) >= page {
		return rows, rows[0].ID, nil
	}
	return rows, 0, err
}

// LastResult 仅用于子任务失败时的最后一条可用预览。
func (s *Store) LastResult(sessionID int64) (llm.Message, error) {
	rows, err := s.queryMessages(context.Background(), sessionID, "AND role IN ('assistant','tool') AND trim(content, char(9,10,13,32)) != '' ORDER BY id DESC LIMIT 1")
	if err != nil || len(rows) == 0 {
		return llm.Message{}, err
	}
	return rows[0], nil
}

func (s *Store) queryMessages(ctx context.Context, sessionID int64, clause string, args ...any) ([]llm.Message, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,role,content,reasoning_content,tool_calls,tool_call_id,name,created_at,truncated FROM messages WHERE session_id=? `+clause, append([]any{sessionID}, args...)...)
	if err != nil {
		logging.L("store").Error("读取会话历史失败", "event", "store.error", "op", "load_messages", "session", sessionID, "err", err)
		return nil, err
	}
	defer rows.Close()

	var out []llm.Message
	for rows.Next() {
		var id int64
		var role, content, reasoning, name string
		var tc, tcID, createdAt sql.NullString
		var truncated bool
		if err := rows.Scan(&id, &role, &content, &reasoning, &tc, &tcID, &name, &createdAt, &truncated); err != nil {
			logging.L("store").Error("扫描消息行失败", "event", "store.error", "op", "load_messages_scan", "session", sessionID, "err", err)
			return nil, err
		}
		m := llm.Message{
			ID:               id,
			CreatedAt:        createdAt.String,
			Truncated:        truncated,
			Role:             role,
			Content:          content,
			ReasoningContent: reasoning,
			ToolCallID:       tcID.String,
			Name:             name,
		}
		if tc.Valid && tc.String != "" {
			if err := json.Unmarshal([]byte(tc.String), &m.ToolCalls); err != nil {
				logging.L("store").Error("反序列化 tool_calls 失败", "event", "store.error", "op", "load_messages_json", "session", sessionID, "err", err)
				return nil, err
			}
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		logging.L("store").Error("遍历历史结果集失败", "event", "store.error", "op", "load_messages_rows", "session", sessionID, "err", err)
		return nil, err
	}
	return out, nil
}

// SessionInfo 会话列表条目（恢复旧会话用）。
type SessionInfo struct {
	ID        int64  `json:"id"`
	Title     string `json:"title"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	Messages  int64  `json:"messages"`
}

// ListSessions 最近会话列表（按最近消息时间倒序）。
func (s *Store) ListSessions(limit int) ([]SessionInfo, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`
		SELECT m.id, m.title, m.created_at,
		       COALESCE(MAX(msg.created_at), m.created_at) AS updated,
		       COUNT(msg.id) AS cnt
		FROM sessions m
		LEFT JOIN messages msg ON msg.session_id = m.id
		GROUP BY m.id
		ORDER BY updated DESC, m.id DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SessionInfo
	for rows.Next() {
		var si SessionInfo
		if err := rows.Scan(&si.ID, &si.Title, &si.CreatedAt, &si.UpdatedAt, &si.Messages); err != nil {
			return nil, err
		}
		out = append(out, si)
	}
	return out, rows.Err()
}

// HasSession 会话是否存在（恢复前校验）。
func (s *Store) HasSession(id int64) (bool, error) {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM sessions WHERE id = ?`, id).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

func databaseURI(path, key string) (string, error) {
	if path == ":memory:" {
		return "file::memory:?mode=memory", nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	uri := (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}).String() + "?cache=private"
	if key != "" {
		if len(key) != 64 {
			return "", errDBKey
		}
		if _, err := hex.DecodeString(key); err != nil {
			return "", errDBKey
		}
		uri += "&vfs=adiantum&hexkey=" + key
	}
	return uri, nil
}

var errDBKey = errors.New("FINALHALO_DB_KEY 必须是 64 位十六进制字符串")

// Export 通过 SQLite 快照导出明文，不执行迁移，也不覆盖已有文件。
func Export(ctx context.Context, src, dst string) (err error) {
	uri, err := databaseURI(src, os.Getenv("FINALHALO_DB_KEY"))
	if err != nil {
		return err
	}
	db, err := sqlite3.OpenFlags(uri, sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetInterrupt(ctx)
	// 检查和备份使用同一个读快照，禁止先导出再删除敏感表。
	if err := db.Exec("BEGIN"); err != nil {
		return err
	}
	defer db.Exec("ROLLBACK")
	stmt, _, err := db.Prepare("SELECT 1 FROM sqlite_schema WHERE name COLLATE NOCASE IN ('settings','prompts')")
	if err != nil {
		return err
	}
	private := stmt.Step()
	scanErr := stmt.Err()
	stmt.Close()
	if scanErr != nil {
		return scanErr
	}
	if private {
		return errors.New("个人数据库包含配置，禁止整库明文导出")
	}
	if err := db.Exec("SELECT 1 FROM messages LIMIT 1"); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(dst), ".finalhalo-export-*")
	if err != nil {
		return err
	}
	defer func() { err = cleanupExport(f.Name(), err) }()
	if err := f.Close(); err != nil {
		return err
	}
	abs, err := filepath.Abs(f.Name())
	if err != nil {
		return err
	}
	if err := db.Backup("main", abs); err != nil {
		return err
	}
	return os.Link(abs, dst)
}

func cleanupExport(path string, exportErr error) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.Join(exportErr, fmt.Errorf("明文导出临时文件清理失败，请检查残留文件: %w", err))
	}
	return exportErr
}
