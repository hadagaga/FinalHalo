package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hadagaga/FinalHalo/internal/agent"
	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/infra"
	"github.com/hadagaga/FinalHalo/internal/prompt"
	"github.com/hadagaga/FinalHalo/internal/store"
	"github.com/hadagaga/FinalHalo/internal/tools"
)

var errEmptyAnswer = errors.New("模型未返回有效内容")

type result struct {
	Session  int64          `json:"session_id"`
	Status   string         `json:"status"`
	Answer   string         `json:"answer"`
	Usage    store.RunUsage `json:"usage"`
	Duration int64          `json:"duration_ms"`
	Error    *string        `json:"error"`
}

func runTask(ctx context.Context, args []string, in io.Reader, out, diag io.Writer) int {
	start := time.Now()
	fs := flag.NewFlagSet("finalhalo run", flag.ContinueOnError)
	fs.SetOutput(diag)
	path := fs.String("config", "", "配置文件路径")
	promptsPath := fs.String("prompts", "", "本次运行覆盖内置提示词的 TOML 文件路径")
	id := fs.Int64("session", 0, "恢复会话 ID，0 表示新建")
	workdir := fs.String("workdir", "", "会话工作目录（覆盖默认 session-<id> 目录）")
	asJSON := fs.Bool("json", false, "输出单个 JSON 结果")
	fs.Usage = func() {
		fmt.Fprintln(diag, "用法: finalhalo run [选项] [任务文本]（省略文本时从 stdin 读取）")
		fmt.Fprintln(diag)
		fmt.Fprintln(diag, "选项:")
		fs.PrintDefaults()
		fmt.Fprintln(diag)
		fmt.Fprintln(diag, "提示词覆盖文件 (--prompts) 为扁平 TOML，支持键: default, subagent, archive, notice。")
		fmt.Fprintln(diag, "未填写或留空的键自动回退至个人库或内置默认提示词，且不写回数据库。")
		fmt.Fprintln(diag)
		fmt.Fprintln(diag, "退出码: 0=成功 1=运行失败 2=参数/配置无效 3=预算耗尽 4=超时 130=中断")
		fmt.Fprintln(diag)
		fmt.Fprintln(diag, "示例:")
		fmt.Fprintln(diag, "  finalhalo run \"列出当前目录中的文件\"")
		fmt.Fprintln(diag, "  finalhalo run --json --config batch.toml --prompts domain.toml < task.txt > result.json")
	}
	var r result
	var snap budget.PoolSnapshot
	err := fs.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		err = fmt.Errorf("%w: %v", errInput, err)
	case *id < 0 || fs.NArg() > 1:
		err = fmt.Errorf("%w: 会话 ID 须非负，任务文本最多一个参数", errInput)
	default:
		var overrides prompt.Overrides
		if *promptsPath != "" {
			overrides, err = prompt.LoadOverridesFile(*promptsPath)
			if err != nil {
				err = fmt.Errorf("%w: %v", errInput, err)
			}
		}
		var text string
		if err == nil {
			text, err = taskText(ctx, fs.Args(), in)
		}
		if err == nil {
			err = withAgent(*path, func(a *agent.Agent, db *store.Store) error {
				a.MergePrompts(overrides)
				return r.execute(ctx, a, db, *id, text, *workdir, &snap)
			})
		}
	}
	r.Duration = time.Since(start).Milliseconds()
	code, status := taskStatus(ctx, err, snap.Deadline)
	r.Status = status
	if err != nil {
		msg := err.Error()
		r.Error = &msg
	}
	if *asJSON {
		err = json.NewEncoder(out).Encode(r)
	} else if err == nil {
		_, err = fmt.Fprintln(out, r.Answer)
	} else {
		fmt.Fprintln(diag, err)
		return code
	}
	if err != nil {
		fmt.Fprintln(diag, err)
		return 1
	}
	return code
}

func taskStatus(ctx context.Context, err error, deadline time.Time) (int, string) {
	switch {
	case err == nil:
		return 0, "completed"
	case ctx.Err() != nil:
		return 130, "interrupted"
	case errors.Is(err, errInput):
		return 2, "invalid_input"
	case errors.Is(err, budget.ErrDenied):
		return 3, "budget_exhausted"
	case errors.Is(err, budget.ErrRootDeadline), errors.Is(err, context.DeadlineExceeded) && !deadline.IsZero() && !time.Now().Before(deadline):
		return 4, "timeout"
	default:
		return 1, "failed"
	}
}

func runConfigMeta(a *agent.Agent, profile prompt.Profile, workdir string, budgetTokens int64, budgetSeconds int, clientOpID string) map[string]any {
	ctxWindow, maxOut, keepRecent := a.ContextSettings()
	meta := profile.RuntimeMeta()
	meta["context_window"] = ctxWindow
	meta["max_output_tokens"] = maxOut
	meta["keep_recent"] = keepRecent
	meta["workdir"] = workdir
	meta["budget_tokens"] = budgetTokens
	meta["budget_seconds"] = budgetSeconds
	meta["client_op_id"] = clientOpID
	return meta
}

func taskText(ctx context.Context, args []string, in io.Reader) (string, error) {
	var text string
	if len(args) == 1 {
		text = args[0]
	} else {
		// stdin 可能来自尚未关闭的管道，取消时无需等待生产者。
		done := make(chan error, 1)
		go func() {
			b, err := io.ReadAll(in)
			text = string(b)
			done <- err
		}()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case err := <-done:
			if err != nil {
				return "", err
			}
		}
	}
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%w: 任务文本为空", errInput)
	}
	return text, nil
}

func (r *result) execute(ctx context.Context, a *agent.Agent, db *store.Store, id int64, text, workdir string, snap *budget.PoolSnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id == 0 {
		s, err := db.NewSession(text)
		if err != nil {
			return err
		}
		r.Session = s.ID
		defer db.DeleteEmptySession(s.ID)
	} else {
		ok, err := db.HasSession(id)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: 会话 #%d 不存在", errInput, id)
		}
		r.Session = id
	}
	wd := strings.TrimSpace(workdir)
	newWorkdir := ""
	if wd != "" {
		abs, err := filepath.Abs(wd)
		if err != nil {
			return fmt.Errorf("%w: 工作目录无效: %v", errInput, err)
		}
		if err := os.MkdirAll(abs, 0o755); err != nil {
			return fmt.Errorf("%w: 创建工作目录失败: %v", errInput, err)
		}
		newWorkdir = abs
		wd = abs
	} else if stored, err := db.GetSessionWorkdir(r.Session); err == nil {
		wd = stored
	}
	profile, ok := prompt.Lookup(prompt.DefaultName)
	if !ok {
		return fmt.Errorf("%w: 默认运行配置缺失", errInput)
	}

	// 运行记录与事件落盘；无引擎上下文时 Agent 行为不变。
	eng := infra.NewEngine(db)
	x := a.Exploration()
	h, err := eng.BeginRun(r.Session, prompt.DefaultName, infra.PauseNone, x.Limits.Tokens, int(x.Limits.Duration/time.Second))
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	h.SetCancel(cancel)
	defer cancel()
	if newWorkdir != "" {
		if err := db.SetSessionWorkdir(r.Session, newWorkdir); err != nil {
			h.Finish("failed", err.Error(), "", store.RunUsage{}, 0)
			return err
		}
	}
	h.SetConfigMeta(runConfigMeta(a, profile, wd, x.Limits.Tokens, int(x.Limits.Duration/time.Second), ""))
	agentCtx := h.WithContext(tools.WithSessionWorkdir(runCtx, r.Session, wd))
	h.MarkRunning()
	start := time.Now()
	var runErr error
	r.Answer, runErr = a.RunWithExploration(agentCtx, r.Session, text, prompt.DefaultName, x, agent.Callbacks{OnSettled: func(s budget.PoolSnapshot) {
		*snap = s
		h.SetTokenOvershoot(s.TokenOvershoot)
	}})
	if runErr == nil && strings.TrimSpace(r.Answer) == "" {
		runErr = errEmptyAnswer
	}
	_, status := taskStatus(ctx, runErr, snap.Deadline)
	var errStr string
	if runErr != nil {
		errStr = runErr.Error()
	}
	r.Usage = infra.RunUsage(*snap)
	h.Finish(status, errStr, r.Answer, r.Usage, time.Since(start).Milliseconds())
	return runErr
}
