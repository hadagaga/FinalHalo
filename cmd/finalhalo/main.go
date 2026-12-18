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
	if len(args) > 0 && args[0] == "run" {
		return runTask(ctx, args[1:], os.Stdin, os.Stdout, os.Stderr)
	}
	session := flag.Int64("session", 0, "启动时恢复的会话 ID，0 表示新建")
	name := flag.String("prompt", "default", "初始提示词名称")
	cfgFlag := flag.String("config", "", "配置文件路径（覆盖默认查找顺序）")
	flag.Parse()
	err := withAgent(*cfgFlag, func(a *agent.Agent, db *store.Store) error {
		if err := tui.Run(ctx, a, db, *name, *session); err != nil && ctx.Err() == nil {
			return fmt.Errorf("终端退出: %w", err)
		}
		return nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

var errInput = errors.New("参数或配置错误")

func withAgent(path string, execute func(*agent.Agent, *store.Store) error) error {
	cfg, err := config.Load(path)
	if err != nil {
		return fmt.Errorf("%w: 加载配置失败: %w", errInput, err)
	}
	_ = logging.Init(logging.Config{
		Level:          cfg.Log.Level,
		Format:         cfg.Log.Format,
		File:           cfg.Log.File,
		DisableConsole: true,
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
		"micro_mode", cfg.Context.MicroMode,
		"max_tool_output", cfg.Tools.MaxToolOutput,
		"exec_timeout_s", cfg.Tools.ExecTimeout,
		"max_subagents", cfg.Subagent.MaxConcurrent,
		"db_file", cfg.Paths.DBFile,
		"log_level", cfg.Log.Level,
		"log_format", cfg.Log.Format,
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

	db, err := store.Open(cfg.Paths.DBFile)
	if err != nil {
		return fmt.Errorf("打开数据库失败: %w", err)
	}
	defer db.Close()

	client := cfg.Client()
	comp := compaction.New(compaction.Config{
		ContextWindow:   cfg.Context.ContextWindow,
		MaxOutputTokens: cfg.Context.MaxOutputTokens,
		KeepRecent:      cfg.Context.KeepRecent,
		CapacityOnly:    cfg.Context.MicroMode == "capacity",
	})
	a := agent.New(client, db, comp)
	xc := cfg.Exploration
	if err := a.SetExploration(agent.ExplorationFromConfig(xc)); err != nil {
		return fmt.Errorf("%w: 探索预算配置非法: %w", errInput, err)
	}
	log.Info("探索配置", "event", "explore.config",
		"root_tokens", xc.RootTokens, "root_seconds", xc.RootSeconds)

	return execute(a, db)
}
