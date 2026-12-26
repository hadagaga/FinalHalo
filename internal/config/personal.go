package config

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// PersonalPath 只读检查文件头。旧明文库不参与加密安装，也不自动迁移。
func PersonalPath() (path string, fresh bool, err error) {
	explicit := strings.TrimSpace(os.Getenv("FINALHALO_DB"))
	if explicit != "" {
		path, err = filepath.Abs(explicit)
		if err != nil {
			return "", false, err
		}
	} else {
		home, e := os.UserHomeDir()
		if e != nil {
			return "", false, e
		}
		path = filepath.Join(home, ".finalhalo", "finalhalo.db")
	}
	for {
		info, e := os.Stat(path)
		if errors.Is(e, os.ErrNotExist) {
			// 旧库移走后仍应能找到先前创建的个人库。
			if explicit == "" && filepath.Base(path) == "finalhalo.db" {
				alt := filepath.Join(filepath.Dir(path), "personal.db")
				if _, e := os.Lstat(alt); !errors.Is(e, os.ErrNotExist) {
					path = alt
					continue
				}
			}
			return path, true, nil
		}
		if e != nil {
			return "", false, e
		}
		if !info.Mode().IsRegular() || info.Size() < 16 {
			return "", false, fmt.Errorf("个人库不是普通文件或文件过短，请检查 %s 或指定 FINALHALO_DB", path)
		}
		f, e := os.Open(path)
		if e != nil {
			return "", false, e
		}
		var head [16]byte
		_, e = io.ReadFull(f, head[:])
		f.Close()
		if e != nil {
			return "", false, e
		}
		if string(head[:]) != "SQLite format 3\x00" {
			return path, false, nil
		}
		if explicit != "" || filepath.Base(path) == "personal.db" {
			return "", false, fmt.Errorf("%s 是明文 SQLite 库，请用 FINALHALO_DB 指向其他个人库路径", path)
		}
		path = filepath.Join(filepath.Dir(path), "personal.db")
	}
}

// Draft 保留缺项供向导填写，不搜索默认文件，不合并环境变量。
func Draft(file string) (Config, error) {
	var c Config
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return Config{}, err
		}
		if _, err = toml.Decode(string(data), &c); err != nil {
			return Config{}, errors.New("安装文件 TOML 格式错误")
		}
		c.ConfigFile = mustAbs(file)
	}
	return c, nil
}

func (c Config) InstallText(db string) (string, error) {
	if strings.TrimSpace(c.LLM.Model) == "" || strings.TrimSpace(c.LLM.BaseURL) == "" {
		return "", errors.New("安装需要 llm.model 和 llm.base_url")
	}
	base := filepath.Dir(db)
	if c.ConfigFile != "" {
		base = filepath.Dir(c.ConfigFile)
	}
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
		return filepath.Join(base, p)
	}
	if c.Paths.DBFile != "" && abs(c.Paths.DBFile) != db {
		return "", errors.New("paths.db_file 与个人库位置冲突，请删除此字段或指定 FINALHALO_DB")
	}
	applyDefaults(&c)
	c.Paths.DBFile = ""
	c.Paths.DataDir = abs(c.Paths.DataDir)
	c.Paths.MemoryDir = abs(c.Paths.MemoryDir)
	c.Paths.ToolDir = abs(c.Paths.ToolDir)
	c.Paths.SkillsDir = abs(c.Paths.SkillsDir)
	if f := strings.TrimSpace(c.Log.File); f != "" && f != "-" && !strings.EqualFold(f, "none") {
		c.Log.File = abs(f)
	}
	if err := c.validatePersonal(); err != nil {
		return "", err
	}
	var out strings.Builder
	if err := toml.NewEncoder(&out).Encode(c); err != nil {
		return "", errors.New("无法编码个人配置")
	}
	return out.String(), nil
}

func PersonalConfig(body, db string) (Config, error) {
	var c Config
	if _, err := toml.Decode(body, &c); err != nil {
		return Config{}, errors.New("个人配置无法解析")
	}
	if err := c.validatePersonal(); err != nil {
		return Config{}, err
	}
	c = c.Resolved()
	c.Paths.DBFile = db
	return c, c.validatePersonal()
}

func (c Config) validatePersonal() error {
	u, err := url.Parse(c.LLM.BaseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(c.LLM.Model) == "" {
		return errors.New("请检查模型名称及 HTTP(S) 端点，凭据请使用 api_key")
	}
	return nil
}
