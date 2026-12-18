package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/hadagaga/FinalHalo/internal/agent"
	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/store"
)

type usage struct {
	Prompt     int64 `json:"prompt_tokens"`
	Cached     int64 `json:"cached_tokens"`
	Completion int64 `json:"completion_tokens"`
	Total      int64 `json:"total_tokens"`
	Requests   int   `json:"requests"`
	Tools      int   `json:"tool_calls"`
	Unknown    int   `json:"unknown_usage_requests"`
}

type result struct {
	Session  int64   `json:"session_id"`
	Status   string  `json:"status"`
	Answer   string  `json:"answer"`
	Usage    usage   `json:"usage"`
	Duration int64   `json:"duration_ms"`
	Error    *string `json:"error"`
}

func runTask(ctx context.Context, args []string, in io.Reader, out, diag io.Writer) int {
	start := time.Now()
	fs := flag.NewFlagSet("finalhalo run", flag.ContinueOnError)
	fs.SetOutput(diag)
	path := fs.String("config", "", "配置文件路径")
	id := fs.Int64("session", 0, "恢复会话 ID，0 表示新建")
	asJSON := fs.Bool("json", false, "输出单个 JSON 结果")
	fs.Usage = func() {
		fmt.Fprintln(diag, "用法: finalhalo run [选项] [任务文本]（省略文本时从 stdin 读取）")
		fs.PrintDefaults()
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
		var text string
		text, err = taskText(ctx, fs.Args(), in)
		if err == nil {
			err = withAgent(*path, func(a *agent.Agent, db *store.Store) error {
				return r.execute(ctx, a, db, *id, text, &snap)
			})
		}
	}
	r.Duration = time.Since(start).Milliseconds()
	r.Usage = usage{
		Prompt: int64(snap.Usage.PromptTokens), Cached: int64(snap.Usage.CachedTokens),
		Completion: int64(snap.Usage.CompletionTokens), Total: snap.TokenUsed,
		Requests: snap.ReqUsed, Tools: snap.ToolUsed, Unknown: snap.UnknownReqs,
	}
	code := 0
	r.Status = "completed"
	if err != nil {
		msg := err.Error()
		r.Error = &msg
		switch {
		case ctx.Err() != nil:
			code, r.Status = 130, "interrupted"
		case errors.Is(err, errInput):
			code, r.Status = 2, "invalid_input"
		case errors.Is(err, budget.ErrDenied):
			code, r.Status = 3, "budget_exhausted"
		case errors.Is(err, budget.ErrRootDeadline) || (errors.Is(err, context.DeadlineExceeded) && !snap.Deadline.IsZero() && !time.Now().Before(snap.Deadline)):
			code, r.Status = 4, "timeout"
		default:
			code, r.Status = 1, "failed"
		}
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

func (r *result) execute(ctx context.Context, a *agent.Agent, db *store.Store, id int64, text string, snap *budget.PoolSnapshot) error {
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
	var runErr error
	r.Answer, runErr = a.Run(ctx, r.Session, text, "", agent.Callbacks{OnSettled: func(s budget.PoolSnapshot) { *snap = s }})
	return runErr
}
