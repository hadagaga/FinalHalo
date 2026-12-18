// Package config 统一汇聚 FinalHalo 的配置加载：
//   - [llm]      模型端点、密钥、模型名与请求超时
//   - [context]  上下文窗口与压缩参数
//   - [paths]    数据、数据库及全局资源目录
//   - [tools]    内置工具输出上限与超时控制
//   - [subagent] 进程内异步子代理并发控制
//   - [exploration] 资源预算与租约
//   - [log]      统一结构化审计日志级别、控制台格式与落盘路径
//
// 查找顺序：显式路径 → $FINALHALO_CONFIG → ./config.toml → ~/.finalhalo/config.toml
// 优先级：环境变量（FINALHALO_*） > TOML 配置文件 > 内置默认值
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/hadagaga/FinalHalo/internal/llm"
)

// LLMConfig 模型连接与调用参数（[llm]）。
type LLMConfig struct {
	BaseURL string `toml:"base_url"` // env: FINALHALO_BASE_URL
	APIKey  string `toml:"api_key"`  // env: FINALHALO_API_KEY
	Model   string `toml:"model"`    // env: FINALHALO_MODEL
	Timeout int    `toml:"timeout"`  // 单次请求超时秒数，env: FINALHALO_LLM_TIMEOUT
}

// ContextConfig 上下文管理参数（[context]）。
type ContextConfig struct {
	MicroMode       string `toml:"micro_mode"`        // standard 或 capacity
	ContextWindow   int    `toml:"context_window"`    // env: FINALHALO_CONTEXT_WINDOW
	MaxOutputTokens int    `toml:"max_output_tokens"` // env: FINALHALO_MAX_OUTPUT_TOKENS
	KeepRecent      int    `toml:"keep_recent"`       // env: FINALHALO_KEEP_RECENT
}

// PathsConfig 数据与全局资源路径（[paths]）。
type PathsConfig struct {
	DataDir   string `toml:"data_dir"`   // env: FINALHALO_DATA_DIR
	MemoryDir string `toml:"memory_dir"` // env: FINALHALO_MEMORY_DIR
	ToolDir   string `toml:"tool_dir"`   // env: FINALHALO_TOOL_DIR
	SkillsDir string `toml:"skills_dir"` // env: FINALHALO_SKILLS_DIR
	DBFile    string `toml:"db_file"`    // env: FINALHALO_DB
}

// ToolsConfig 内置工具运行限制（[tools]）。
type ToolsConfig struct {
	MaxToolOutput int `toml:"max_tool_output"` // env: FINALHALO_MAX_TOOL_OUTPUT
	ExecTimeout   int `toml:"exec_timeout"`    // 秒，env: FINALHALO_EXEC_TIMEOUT
	MaxReadLines  int `toml:"max_read_lines"`  // env: FINALHALO_MAX_READ_LINES
}

// SubagentConfig 进程内子代理控制参数（[subagent]）。
type SubagentConfig struct {
	MaxConcurrent int `toml:"max_concurrent"` // env: FINALHALO_MAX_SUBAGENTS
}

// ExplorationConfig 动态探索预算（[exploration]）。
// 动态资源预算与租约控制已固化为默认路径：仅对总 Token 消耗量与墙钟时间设硬上限；
// 请求数与工具次数不设硬限制。
type ExplorationConfig struct {
	// 根硬预算（须为正数）
	RootTokens         int64 `toml:"root_tokens"`          // 根总 Token 硬上限（默认 100000000 = 1亿），env: FINALHALO_ROOT_TOKENS
	RootSeconds        int   `toml:"root_seconds"`         // 根墙钟硬截止（秒，默认 7200 = 2h），env: FINALHALO_ROOT_SECONDS
	ParentTokenReserve int64 `toml:"parent_token_reserve"` // 父专属 Token 预留（默认 2000000），env: FINALHALO_PARENT_TOKEN_RESERVE
	MaxLeaseSeconds    int   `toml:"max_lease_seconds"`    // 单次租约秒数上限（默认 900）
	MaxExecs           int   `toml:"max_execs"`            // 每根最多创建的子执行数（默认 16）

	// 初始租约默认值（主 Agent 未指定 lease 时使用）
	DefaultLeaseTokens  int64 `toml:"default_lease_tokens"`  // 默认 2000000，env: FINALHALO_DEFAULT_LEASE_TOKENS
	DefaultLeaseSeconds int   `toml:"default_lease_seconds"` // 默认 120，env: FINALHALO_DEFAULT_LEASE_SECONDS
}

// LogConfig 统一审计日志配置（[log]）。
type LogConfig struct {
	Level  string `toml:"level"`  // debug|info|warn|error，env: FINALHALO_LOG_LEVEL
	Format string `toml:"format"` // text|json（控制台），env: FINALHALO_LOG_FORMAT
	File   string `toml:"file"`   // JSONL 审计文件路径（空=data_dir/finalhalo.log，"none"/"-"=仅控制台），env: FINALHALO_LOG_FILE
}

// Config 运行时完整配置（文件 + 环境变量合并 + 默认值 + 绝对路径解析）。
type Config struct {
	ConfigFile  string            `toml:"-"`
	LLM         LLMConfig         `toml:"llm"`
	Context     ContextConfig     `toml:"context"`
	Paths       PathsConfig       `toml:"paths"`
	Tools       ToolsConfig       `toml:"tools"`
	Subagent    SubagentConfig    `toml:"subagent"`
	Exploration ExplorationConfig `toml:"exploration"`
	Log         LogConfig         `toml:"log"`
}

// resolveConfigPath 按优先级查找 config.toml；显式指定或 $FINALHALO_CONFIG 缺失时报错。
func resolveConfigPath(explicit string) (string, error) {
	if p := strings.TrimSpace(explicit); p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("配置文件不存在 %q: %w", p, err)
		}
		return p, nil
	}
	if p := strings.TrimSpace(os.Getenv("FINALHALO_CONFIG")); p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("FINALHALO_CONFIG 指向的文件不存在 %q: %w", p, err)
		}
		return p, nil
	}
	var candidates []string
	candidates = append(candidates, "config.toml")
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		candidates = append(candidates, filepath.Join(h, ".finalhalo", "config.toml"))
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", nil
}

// Load 加载配置：TOML 文件（可选，若存在且解析失败则报错）→ 环境变量覆盖 → 默认值 → 路径绝对化。
// 不再静默吞掉 TOML 语法错误，也不修改进程全局环境变量。
func Load(explicitPath string) (Config, error) {
	path, err := resolveConfigPath(explicitPath)
	if err != nil {
		return Config{}, err
	}

	var cfg Config
	if path != "" {
		if _, err := toml.DecodeFile(path, &cfg); err != nil {
			return Config{}, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
		}
		cfg.ConfigFile = mustAbs(path)
	}

	applyEnv(&cfg)
	applyDefaults(&cfg)
	if cfg.Context.MicroMode != "standard" && cfg.Context.MicroMode != "capacity" {
		return Config{}, fmt.Errorf("context.micro_mode 仅支持 standard 或 capacity，收到 %q", cfg.Context.MicroMode)
	}
	resolvePaths(&cfg)
	return cfg, nil
}

func applyEnv(c *Config) {
	envStr("FINALHALO_BASE_URL", &c.LLM.BaseURL)
	envStr("FINALHALO_API_KEY", &c.LLM.APIKey)
	envStr("FINALHALO_MODEL", &c.LLM.Model)
	envInt("FINALHALO_LLM_TIMEOUT", &c.LLM.Timeout)

	envInt("FINALHALO_CONTEXT_WINDOW", &c.Context.ContextWindow)
	envInt("FINALHALO_MAX_OUTPUT_TOKENS", &c.Context.MaxOutputTokens)
	envStr("FINALHALO_MICRO_MODE", &c.Context.MicroMode)
	envInt("FINALHALO_KEEP_RECENT", &c.Context.KeepRecent)

	envStr("FINALHALO_DATA_DIR", &c.Paths.DataDir)
	envStr("FINALHALO_MEMORY_DIR", &c.Paths.MemoryDir)
	envStr("FINALHALO_TOOL_DIR", &c.Paths.ToolDir)
	envStr("FINALHALO_SKILLS_DIR", &c.Paths.SkillsDir)
	envStr("FINALHALO_DB", &c.Paths.DBFile)

	envInt("FINALHALO_MAX_TOOL_OUTPUT", &c.Tools.MaxToolOutput)
	envInt("FINALHALO_EXEC_TIMEOUT", &c.Tools.ExecTimeout)
	envInt("FINALHALO_MAX_READ_LINES", &c.Tools.MaxReadLines)

	envInt("FINALHALO_MAX_SUBAGENTS", &c.Subagent.MaxConcurrent)

	envInt64("FINALHALO_ROOT_TOKENS", &c.Exploration.RootTokens)
	envInt("FINALHALO_ROOT_SECONDS", &c.Exploration.RootSeconds)
	envInt64("FINALHALO_PARENT_TOKEN_RESERVE", &c.Exploration.ParentTokenReserve)
	envInt64("FINALHALO_DEFAULT_LEASE_TOKENS", &c.Exploration.DefaultLeaseTokens)
	envInt("FINALHALO_DEFAULT_LEASE_SECONDS", &c.Exploration.DefaultLeaseSeconds)

	envStr("FINALHALO_LOG_LEVEL", &c.Log.Level)
	envStr("FINALHALO_LOG_FORMAT", &c.Log.Format)
	envStr("FINALHALO_LOG_FILE", &c.Log.File)
}

func applyDefaults(c *Config) {
	if c.LLM.BaseURL == "" {
		c.LLM.BaseURL = "https://api.openai.com/v1"
	}
	if c.LLM.Model == "" {
		c.LLM.Model = "gpt-4o-mini"
	}
	if c.LLM.Timeout <= 0 {
		c.LLM.Timeout = 600
	}
	if c.Context.ContextWindow <= 0 {
		c.Context.ContextWindow = 256000
	}
	if c.Context.MaxOutputTokens <= 0 {
		c.Context.MaxOutputTokens = 8000
	}
	if c.Context.MicroMode == "" {
		c.Context.MicroMode = "capacity"
	}
	if c.Context.KeepRecent <= 0 {
		c.Context.KeepRecent = 8
	}
	if c.Paths.DataDir == "" {
		c.Paths.DataDir = "data"
	}
	if c.Paths.MemoryDir == "" {
		c.Paths.MemoryDir = "memory"
	}
	if c.Paths.ToolDir == "" {
		c.Paths.ToolDir = "tool"
	}
	if c.Paths.SkillsDir == "" {
		c.Paths.SkillsDir = "skills"
	}
	if c.Tools.MaxToolOutput <= 0 {
		c.Tools.MaxToolOutput = 30000
	}
	if c.Tools.ExecTimeout <= 0 {
		c.Tools.ExecTimeout = 120
	}
	if c.Tools.MaxReadLines <= 0 {
		c.Tools.MaxReadLines = 2000
	}
	if c.Subagent.MaxConcurrent <= 0 {
		c.Subagent.MaxConcurrent = 2
	}
	c.Exploration = c.Exploration.WithDefaults()
	if c.Log.Level == "" {
		c.Log.Level = "info"
	}
	if c.Log.Format == "" {
		c.Log.Format = "text"
	}
}

// WithDefaults 补齐预算默认值，并将父任务预留限制在总预算内。
func (x ExplorationConfig) WithDefaults() ExplorationConfig {
	if x.RootTokens <= 0 {
		x.RootTokens = 100_000_000
	}
	if x.RootSeconds <= 0 {
		x.RootSeconds = 7200
	}
	if x.MaxLeaseSeconds <= 0 {
		x.MaxLeaseSeconds = 900
	}
	if x.MaxExecs <= 0 {
		x.MaxExecs = 16
	}
	if x.DefaultLeaseTokens <= 0 {
		x.DefaultLeaseTokens = 2_000_000
	}
	if x.DefaultLeaseSeconds <= 0 {
		x.DefaultLeaseSeconds = 120
	}
	if x.ParentTokenReserve <= 0 {
		x.ParentTokenReserve = 2_000_000
	}
	if x.ParentTokenReserve > x.RootTokens {
		x.ParentTokenReserve = x.RootTokens / 10
	}
	return x
}

func resolvePaths(c *Config) {
	c.Paths.DataDir = mustAbs(c.Paths.DataDir)
	c.Paths.MemoryDir = mustAbs(c.Paths.MemoryDir)
	c.Paths.ToolDir = mustAbs(c.Paths.ToolDir)
	c.Paths.SkillsDir = mustAbs(c.Paths.SkillsDir)
	if c.Paths.DBFile == "" {
		c.Paths.DBFile = filepath.Join(c.Paths.DataDir, "finalhalo.db")
	} else {
		c.Paths.DBFile = mustAbs(c.Paths.DBFile)
	}
	lf := strings.TrimSpace(c.Log.File)
	switch {
	case lf == "":
		c.Log.File = filepath.Join(c.Paths.DataDir, "finalhalo.log")
	case strings.EqualFold(lf, "none") || lf == "-":
		c.Log.File = lf
	default:
		c.Log.File = mustAbs(lf)
	}
}

func envStr(key string, dst *string) {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		*dst = v
	}
}

func envInt(key string, dst *int) {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			*dst = n
		}
	}
}

// Client 由配置构造 LLM 客户端。
func (c Config) Client() *llm.Client {
	return llm.NewClient(llm.Config{
		BaseURL: c.LLM.BaseURL,
		APIKey:  c.LLM.APIKey,
		Model:   c.LLM.Model,
		Timeout: c.LLM.Timeout,
	})
}

func mustAbs(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

func envInt64(key string, dst *int64) {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			*dst = n
		}
	}
}
