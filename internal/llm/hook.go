package llm

import (
	"context"
	"time"

	"github.com/hadagaga/FinalHalo/internal/budget"
)

// RequestInfo 一次模型请求的输入元数据（供外部观测/落盘，不参与请求语义）。
type RequestInfo struct {
	Kind     string // "stream"（Agent 循环）或 "sync"（摘要等辅助请求）
	Model    string
	Thinking string
	BaseURL  string
	Messages []Message
	Tools    []Tool
}

// RequestResult 一次模型请求的结果元数据。
type RequestResult struct {
	Usage    budget.Usage
	Duration time.Duration
	Err      error
	Response Message
}

// RequestHook 可选观测钩子。未注入时客户端行为与原先完全一致。
// RequestStarted 可返回携带请求记录 ID 的派生 context，供 RequestFinished 更新同一条记录。
type RequestHook interface {
	RequestStarted(ctx context.Context, info RequestInfo) context.Context
	RequestFinished(ctx context.Context, info RequestInfo, res RequestResult)
}

type requestHookKey struct{}

// WithRequestHook 在 context 上注入模型请求观察钩子。
func WithRequestHook(ctx context.Context, h RequestHook) context.Context {
	if h == nil {
		return ctx
	}
	return context.WithValue(ctx, requestHookKey{}, h)
}

func requestHook(ctx context.Context) RequestHook {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(requestHookKey{}).(RequestHook)
	return h
}
