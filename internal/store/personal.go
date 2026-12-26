package store

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/hadagaga/FinalHalo/internal/prompt"
	"github.com/ncruces/go-sqlite3"
)

var ErrUnlock = errors.New("无法解锁个人库，请核对凭据或检查文件是否损坏")

// OpenPersonal 只接受加密库。口令使用 textkey，空口令使用现有环境原始密钥。
func OpenPersonal(path, passphrase string, create bool) (*Store, error) {
	if path == "" || path == ":memory:" {
		return nil, errors.New("个人库需要文件路径")
	}
	key := os.Getenv("FINALHALO_DB_KEY")
	if strings.IndexByte(passphrase, 0) >= 0 {
		return nil, errors.New("口令不能包含空字节")
	}
	if passphrase != "" && key != "" {
		return nil, errors.New("不能同时使用口令和 FINALHALO_DB_KEY")
	}
	uri, err := databaseURI(path, key)
	if err != nil {
		return nil, err
	}
	if passphrase != "" {
		uri += "&vfs=adiantum&textkey=" + strings.ReplaceAll(url.QueryEscape(passphrase), "+", "%20")
	} else if key == "" {
		return nil, errors.New("请提供解锁口令或 FINALHALO_DB_KEY")
	}
	if create {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		if err = f.Close(); err != nil {
			return nil, err
		}
	}
	db, err := openURI(uri+"&mode=rw", path, true)
	if err != nil {
		switch {
		case errors.Is(err, sqlite3.NOTADB):
			return nil, ErrUnlock
		case errors.Is(err, sqlite3.BUSY), errors.Is(err, sqlite3.LOCKED):
			return nil, errors.New("个人数据库忙，请稍后重试")
		default:
			return nil, errors.New("无法打开或初始化个人库，请检查文件、权限和可用空间")
		}
	}
	return db, nil
}

func (s *Store) hasTable(ctx context.Context, name string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name=? COLLATE NOCASE)", name).Scan(&exists)
	return exists, err
}

// Settings 缺少表或记录表示尚未安装，不能把读取错误当作空配置。
func (s *Store) Settings(ctx context.Context) (string, bool, error) {
	if exists, err := s.hasTable(ctx, "settings"); err != nil || !exists {
		return "", false, err
	}
	var body string
	err := s.db.QueryRowContext(ctx, "SELECT content FROM settings WHERE id=1").Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return body, err == nil, err
}

// InstallSettings 仅首次插入。并发安装由唯一键裁决，不覆盖已有配置。
func (s *Store) InstallSettings(ctx context.Context, body string) error {
	if !s.personal || strings.TrimSpace(body) == "" {
		return errors.New("仅允许向加密个人库安装非空配置")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS settings(id INTEGER PRIMARY KEY CHECK(id=1), content TEXT NOT NULL)"); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO settings(id,content) VALUES(1,?)", body); err != nil {
		return err
	}
	return tx.Commit()
}

// PromptOverrides 批量入口不加载个人提示词。旧个人库无需预填默认值。
func (s *Store) PromptOverrides() (prompt.Overrides, error) {
	if !s.personal {
		return nil, nil
	}

	if exists, err := s.hasTable(context.Background(), "prompts"); err != nil || !exists {
		return nil, err
	}
	rows, err := s.db.Query("SELECT role,content FROM prompts")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	o := prompt.Overrides{}
	for rows.Next() {
		var role, body string
		if err := rows.Scan(&role, &body); err != nil {
			return nil, err
		}
		o[role] = body
	}
	return o, rows.Err()
}

// SavePrompt 保存个人正文，空白或内置原文恢复默认。下次启动生效。
func (s *Store) SavePrompt(ctx context.Context, role, body string) error {
	def := prompt.Builtin(role)
	if !s.personal || def == "" {
		return errors.New("需要个人库和有效的提示词角色")
	}
	body = strings.TrimSpace(body)
	if body == "" || body == def {
		if exists, err := s.hasTable(ctx, "prompts"); err != nil || !exists {
			return err
		}
		_, err := s.db.ExecContext(ctx, "DELETE FROM prompts WHERE role=?", role)
		return err
	}
	if _, err := s.db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS prompts(role TEXT PRIMARY KEY, content TEXT NOT NULL)"); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO prompts(role,content) VALUES(?,?) ON CONFLICT(role) DO UPDATE SET content=excluded.content", role, body)
	return err
}
