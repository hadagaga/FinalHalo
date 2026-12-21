// FinalHalo 本地终端入口。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hadagaga/FinalHalo/internal/agent"
	"github.com/hadagaga/FinalHalo/internal/compaction"
	"github.com/hadagaga/FinalHalo/internal/config"
	"github.com/hadagaga/FinalHalo/internal/logging"
	"github.com/hadagaga/FinalHalo/internal/store"
	"github.com/hadagaga/FinalHalo/internal/tools"
	"github.com/hadagaga/FinalHalo/tui"
)

var (
	version = "dev"
	commit  = "unknown"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string) int {
	if len(args) == 1 && args[0] == "--version" {
		fmt.Printf("FinalHalo %s (%s)\n", version, commit)
		return 0
	}
	if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		printMainHelp(os.Stdout)
		return 0
	}
	if len(args) > 0 && args[0] == "db" {
		if len(args) != 4 || args[1] != "export" {
			fmt.Fprintln(os.Stderr, "用法: finalhalo db export SOURCE DEST")
			return 2
		}
		if err := store.Export(ctx, args[2], args[3]); err != nil {
			fmt.Fprintln(os.Stderr, "导出失败:", err)
			return 1
		}
		return 0
	}
	if len(args) > 0 && args[0] == "run" {
		return runTask(ctx, args[1:], os.Stdin, os.Stdout, os.Stderr)
	}
	fs := flag.NewFlagSet("finalhalo", flag.ContinueOnError)
	fs.Usage = func() { printMainHelp(os.Stderr) }
	session := fs.Int64("session", 0, "启动时恢复的会话 ID，0 表示新建")
	name := fs.String("prompt", "default", "初始提示词名称")
	cfgFlag := fs.String("config", "", "首次安装的 TOML 文件")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	explicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			explicit = true
		}
	})
	if fs.NArg() != 0 || (explicit && *cfgFlag == "") {
		fmt.Fprintln(os.Stderr, "请使用 --config 文件路径")
		return 2
	}
	err := runPersonalUI(ctx, *cfgFlag, func(a *agent.Agent, db *store.Store) error {
		if err := tui.Run(ctx, a, db, *name, *session); err != nil && ctx.Err() == nil {
			return fmt.Errorf("终端退出: %w", err)
		}
		return nil
	})
	if errors.Is(err, context.Canceled) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

var errInput = errors.New("参数或配置错误")

func printMainHelp(w *os.File) {
	fmt.Fprint(w, `FinalHalo — 通用长程工程 Agent Harness

用法:
  finalhalo [交互选项]                      启动终端交互界面 (TUI)
  finalhalo run [运行选项] [任务文本]        非交互式执行单次任务（省略文本时从 stdin 读取）
  finalhalo db export SOURCE DEST           导出加密数据库的明文 SQLite 快照
  finalhalo help | --help | -h              显示本使用手册
  finalhalo --version                       显示版本信息

交互模式选项:
  --config PATH     首次安装时导入的 TOML 配置文件
  --session ID      启动时恢复的会话 ID（0 表示新建）
  --prompt NAME     初始内置提示词模式（默认 default）

非交互模式 (finalhalo run) 常用选项:
  --config PATH     指定 TOML 配置文件路径
  --prompts PATH    指定本次运行覆盖内置提示词的 TOML 文件（仅生效于本次运行，不写库）
                    支持键: default / subagent / archive / notice
  --session ID      恢复已有会话 ID（0 表示新建）
  --json            以单个结构化 JSON 对象输出结果
  -h, --help        查看 run 子命令详细说明

常用环境变量:
  FINALHALO_CONFIG / FINALHALO_BASE_URL / FINALHALO_API_KEY / FINALHALO_MODEL
  FINALHALO_DATA_DIR / FINALHALO_DB / FINALHALO_DB_KEY / FINALHALO_LOG_FILE
  FINALHALO_ROOT_TOKENS / FINALHALO_ROOT_SECONDS / FINALHALO_MAX_SUBAGENTS

示例:
  finalhalo --config config.toml
  finalhalo run "总结当前仓库的目录结构"
  finalhalo run --json --config batch.toml --prompts domain.toml < task.txt > result.json
  finalhalo run --json --session 21 "继续上次的任务"
  finalhalo db export /path/to/finalhalo.db /path/to/analysis.db
`)
}

func withAgent(path string, execute func(*agent.Agent, *store.Store) error) error {
	cfg, err := config.Load(path)
	if err != nil {
		return fmt.Errorf("%w: 加载配置失败: %w", errInput, err)
	}
	db, err := store.Open(cfg.Paths.DBFile)
	if err != nil {
		return fmt.Errorf("打开数据库失败: %w", err)
	}
	defer db.Close()

	return startAgent(cfg, db, execute)
}

func startAgent(cfg config.Config, db *store.Store, execute func(*agent.Agent, *store.Store) error) error {
	_ = logging.Init(logging.Config{
		Level: cfg.Log.Level,
		File:  cfg.Log.File,
	})
	defer func() { _ = logging.Close() }()

	log := logging.L("main")
	log.Info("启动配置已加载",
		"event", "app.config_loaded",
		"config_file", cfg.ConfigFile,
		"model", cfg.LLM.Model,
		"base_url", cfg.LLM.BaseURL,
		"llm_timeout_s", cfg.LLM.Timeout,
		"context_window", cfg.Context.ContextWindow,
		"max_output_tokens", cfg.Context.MaxOutputTokens,
		"keep_recent", cfg.Context.KeepRecent,
		"max_tool_output", cfg.Tools.MaxToolOutput,
		"exec_timeout_s", cfg.Tools.ExecTimeout,
		"max_subagents", cfg.Subagent.MaxConcurrent,
		"db_file", cfg.Paths.DBFile,
		"log_level", cfg.Log.Level,
		"log_file", cfg.Log.File,
	)

	tools.SetConfig(tools.Config{
		DataDir:       cfg.Paths.DataDir,
		MemoryDir:     cfg.Paths.MemoryDir,
		ToolDir:       cfg.Paths.ToolDir,
		SkillsDir:     cfg.Paths.SkillsDir,
		MaxToolOutput: cfg.Tools.MaxToolOutput,
		ExecTimeout:   time.Duration(cfg.Tools.ExecTimeout) * time.Second,
		MaxReadLines:  cfg.Tools.MaxReadLines,
		MaxSubagents:  cfg.Subagent.MaxConcurrent,
	})

	client := cfg.Client()
	comp := compaction.New(compaction.Config{
		ContextWindow:   cfg.Context.ContextWindow,
		MaxOutputTokens: cfg.Context.MaxOutputTokens,
		KeepRecent:      cfg.Context.KeepRecent,
	})
	a := agent.New(client, db, comp)
	if err := a.LoadPrompts(); err != nil {
		return fmt.Errorf("读取个人提示词失败: %w", err)
	}
	xc := cfg.Exploration
	if err := a.SetExploration(agent.ExplorationFromConfig(xc)); err != nil {
		return fmt.Errorf("%w: 探索预算配置非法: %w", errInput, err)
	}
	log.Info("探索配置", "event", "explore.config",
		"root_tokens", xc.RootTokens, "root_seconds", xc.RootSeconds)

	return execute(a, db)
}
