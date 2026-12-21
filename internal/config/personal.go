package config

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

func PersonalPath() (string, error) {
	if path := strings.TrimSpace(os.Getenv("FINALHALO_DB")); path != "" {
		return filepath.Abs(path)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".finalhalo", "finalhalo.db"), nil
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
	applyEnv(&c)
	applyDefaults(&c)
	resolvePaths(&c)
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
