// Package llm 基于 OpenAI 官方 SDK（github.com/openai/openai-go）的
// Chat Completions 客户端：支持非流式（Chat/ChatMax）与流式（ChatStream，
// delta 回调 + tool_calls 聚合 + usage 上报），适配任意 OpenAI 兼容服务。
// 消息/工具模型保持自有薄类型（string content），SDK 类型只在本包内部转换。
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/packages/param"
	"github.com/openai/openai-go/packages/respjson"
	"github.com/openai/openai-go/packages/ssestream"
	"github.com/openai/openai-go/shared"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/logging"
)

// admitRequest 在真实请求发出前向根账本准入（无预算作用域时放行）。
// 受预算运行中关闭 SDK 自动重试，使每次网络尝试都对应一次准入。
func admitRequest(ctx context.Context) (*budget.Ticket, []option.RequestOption, error) {
	e := budget.FromContext(ctx)
	if e == nil {
		return nil, nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	tk, err := e.AdmitRequest(ctx)
	if err != nil {
		return nil, nil, err
	}
	return tk, []option.RequestOption{option.WithMaxRetries(0)}, nil
}

func settle(tk *budget.Ticket, u budget.Usage) {
	if tk != nil {
		tk.Settle(u)
	}
}

// Role 常量
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"

	// 仅在 user 消息上使用已有的持久化 Name 字段区分宿主标记。
	BoundaryName = "compact-boundary"
	SummaryName  = "compact-summary"
)

// ImagePart 多模态图片内容块（仅内存发送，不落盘 SQLite）。
type ImagePart struct {
	ToolCallID string `json:"-"`
	MIMEType   string `json:"mime_type"`
	DataURL    string `json:"data_url"`
}

// InvalidImage 返回供应商拒绝的消息和图片下标。tool-images 的第 0 项始终是文本。
func InvalidImage(err error) (msg, img int, ok bool) {
	var api *openai.Error
	if !errors.As(err, &api) || api.StatusCode != 400 {
		return 0, 0, false
	}
	s := strings.ToLower(api.Message)
	if !strings.Contains(s, "invalid image") && !(strings.Contains(s, "image") && strings.Contains(s, "could not be decoded")) {
		return 0, 0, false
	}
	for _, field := range []string{api.Param, s} {
		if i := strings.Index(field, "messages["); i >= 0 {
			if n, e := fmt.Sscanf(field[i:], "messages[%d].content[%d]", &msg, &img); n != 2 || e != nil || msg < 0 || img < 1 {
				return 0, 0, false
			}
			return msg, img - 1, true
		}
	}
	return -1, -1, true
}

// Message 一条对话消息。
// ID、CreatedAt 为宿主层元数据（发送给 LLM API 时不序列化）。
type Message struct {
	Pending      bool   `json:"-"` // 当前工具组尚未成功送达模型
	Truncated    bool   `json:"-"` // 工具输出在进入上下文前已缩短
	MicroCleared bool   `json:"-"` // 消息在请求视图中已折叠
	ID           int64  `json:"-"`
	CreatedAt    string `json:"-"`
	Role         string `json:"role"`
	Content      string `json:"content"`
	// ReasoningContent 思考模式返回的思维链；带 tools 的请求必须原样回传。
	ReasoningContent string      `json:"reasoning_content,omitempty"`
	Images           []ImagePart `json:"images,omitempty"`
	ToolCalls        []ToolCall  `json:"tool_calls,omitempty"`
	ToolCallID       string      `json:"tool_call_id,omitempty"`
	Name             string      `json:"name,omitempty"`
}

// ToolCallsValid 检查当前批次内的名称与 ID。
func (m Message) ToolCallsValid() bool {
	seen := make(map[string]bool, len(m.ToolCalls))
	for _, tc := range m.ToolCalls {
		if tc.ID == "" || seen[tc.ID] || tc.Function.Name == "" {
			return false
		}
		seen[tc.ID] = true
	}
	return true
}

func checkedReply(m Message, reason string, tokens int) (Message, int, error) {
	switch reason {
	case "", "stop", "tool_calls":
	default:
		return Message{}, tokens, fmt.Errorf("模型输出未完成 (finish_reason=%s)", reason)
	}
	if !m.ToolCallsValid() || reason == "tool_calls" && len(m.ToolCalls) == 0 {
		return Message{}, tokens, fmt.Errorf("模型工具调用缺少名称、ID 或 ID 重复")
	}
	return m, tokens, nil
}

// ToolCall LLM 发起的工具调用。
type ToolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"` // 恒为 "function"
	Function Function `json:"function"`
}

// Function 工具调用的函数名与参数。
type Function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON 字符串
}

// Tool 传给 LLM 的工具定义。
type Tool struct {
	Type     string       `json:"type"` // "function"
	Function ToolFunction `json:"function"`
}

// ToolFunction 工具的名称、描述与 JSON Schema 参数。
type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// Config 客户端配置。
type Config struct {
	BaseURL string // 如 https://api.openai.com/v1
	APIKey  string
	Model   string
	Timeout int // 秒；0 = 不在此处限制（由调用方 ctx 控制）
}

// Client OpenAI 兼容客户端（官方 SDK 封装）。
type Client struct {
	sdk      openai.Client
	cfg      Config
	thinking atomic.Value // string: "auto", "off", "on", "low", "medium", "high"
}

// NewClient 创建客户端。
func NewClient(cfg Config) *Client {
	opts := []option.RequestOption{
		option.WithAPIKey(cfg.APIKey),
	}
	if cfg.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	}
	if cfg.Timeout > 0 {
		opts = append(opts, option.WithRequestTimeout(time.Duration(cfg.Timeout)*time.Second))
	}
	c := &Client{sdk: openai.NewClient(opts...), cfg: cfg}
	c.thinking.Store("auto")
	return c
}

func (c *Client) isDeepSeekEndpoint() bool {
	endpoint, _ := url.Parse(c.cfg.BaseURL)
	return endpoint != nil && strings.EqualFold(endpoint.Hostname(), "api.deepseek.com")
}

// ThinkingOptions 按请求实际使用的协议展示思考档位。
func (c *Client) ThinkingOptions() []string {
	model := strings.ToLower(c.cfg.Model)
	if c.isDeepSeekEndpoint() {
		return []string{"auto", "off", "on"}
	}
	if strings.HasPrefix(model, "o1") || strings.HasPrefix(model, "o3") || strings.HasPrefix(model, "o4") || strings.HasPrefix(model, "gpt-5") {
		return []string{"auto", "low", "medium", "high"}
	}
	return []string{"auto", "off", "low", "medium", "high"}
}

// Thinking 返回当前思考强度档位。
func (c *Client) Thinking() string {
	if v, ok := c.thinking.Load().(string); ok && v != "" {
		return v
	}
	return "auto"
}

// SetThinking 动态设置思考强度档位（即时生效，线程安全）。
func (c *Client) SetThinking(level string) {
	if level == "" {
		level = "auto"
	}
	c.thinking.Store(level)
}

// --- 自有模型 → SDK 参数 ---

func toSDKMessages(msgs []Message, replayReasoning bool) []openai.ChatCompletionMessageParamUnion {
	out := make([]openai.ChatCompletionMessageParamUnion, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case RoleSystem:
			out = append(out, openai.SystemMessage(m.Content))
		case RoleUser:
			var u openai.ChatCompletionMessageParamUnion
			if len(m.Images) > 0 {
				parts := make([]openai.ChatCompletionContentPartUnionParam, 0, len(m.Images)+1)
				if m.Content != "" {
					parts = append(parts, openai.TextContentPart(m.Content))
				}
				for _, img := range m.Images {
					parts = append(parts, openai.ImageContentPart(openai.ChatCompletionContentPartImageImageURLParam{
						URL: img.DataURL,
					}))
				}
				u = openai.UserMessage(parts)
			} else {
				u = openai.UserMessage(m.Content)
			}
			if m.Name != "" {
				u.OfUser.Name = param.NewOpt(m.Name)
			}
			out = append(out, u)
		case RoleTool:
			out = append(out, openai.ToolMessage(m.Content, m.ToolCallID))
		case RoleAssistant:
			asst := openai.ChatCompletionAssistantMessageParam{
				Content: openai.ChatCompletionAssistantMessageParamContentUnion{
					OfString: param.NewOpt(m.Content),
				},
			}
			if len(m.ToolCalls) > 0 {
				tcs := make([]openai.ChatCompletionMessageToolCallParam, 0, len(m.ToolCalls))
				for _, tc := range m.ToolCalls {
					tcs = append(tcs, openai.ChatCompletionMessageToolCallParam{
						ID: tc.ID,
						Function: openai.ChatCompletionMessageToolCallFunctionParam{
							Name:      tc.Function.Name,
							Arguments: tc.Function.Arguments,
						},
					})
				}
				asst.ToolCalls = tcs
			}
			if replayReasoning {
				asst.SetExtraFields(map[string]any{"reasoning_content": m.ReasoningContent})
			}
			out = append(out, openai.ChatCompletionMessageParamUnion{OfAssistant: &asst})
		default:
			out = append(out, openai.UserMessage(m.Content))
		}
	}
	return out
}

func toSDKTools(tools []Tool) []openai.ChatCompletionToolParam {
	if len(tools) == 0 {
		return nil
	}
	out := make([]openai.ChatCompletionToolParam, 0, len(tools))
	for _, t := range tools {
		var desc param.Opt[string]
		if t.Function.Description != "" {
			desc = param.NewOpt(t.Function.Description)
		}
		out = append(out, openai.ChatCompletionToolParam{
			Function: shared.FunctionDefinitionParam{
				Name:        t.Function.Name,
				Description: desc,
				Parameters:  shared.FunctionParameters(t.Function.Parameters),
			},
		})
	}
	return out
}

// extraString 解码 SDK 未建模字段的 JSON 字符串值（缺失/null 返回空串）。
// 注意：SDK 对未知字段的 Field.Valid() 恒为 false，但 Raw() 仍保留原始 JSON。
func extraString(extra map[string]respjson.Field, key string) string {
	f, ok := extra[key]
	if !ok {
		return ""
	}
	raw := f.Raw()
	if raw == "" || raw == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return ""
	}
	return s
}

// fromSDKMessage SDK 响应消息 → 自有模型。
func fromSDKMessage(m openai.ChatCompletionMessage) Message {
	out := Message{
		Role:             RoleAssistant,
		Content:          m.Content,
		ReasoningContent: extraString(m.JSON.ExtraFields, "reasoning_content"),
	}
	for _, tc := range m.ToolCalls {
		out.ToolCalls = append(out.ToolCalls, ToolCall{
			ID:   tc.ID,
			Type: string(tc.Type),
			Function: Function{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		})
	}
	return out
}

type thinkingCtxKey struct{}

// WithThinking 在单次请求 context 上覆盖思考强度（如 "off"），不修改 Client 共享状态。
func WithThinking(ctx context.Context, level string) context.Context {
	if strings.TrimSpace(level) == "" {
		return ctx
	}
	return context.WithValue(ctx, thinkingCtxKey{}, strings.TrimSpace(level))
}

func thinkingOf(ctx context.Context, fallback string) string {
	if ctx != nil {
		if v, ok := ctx.Value(thinkingCtxKey{}).(string); ok && v != "" {
			return v
		}
	}
	return fallback
}

func (c *Client) newParamsWithLevel(msgs []Message, tools []Tool, maxTokens int, level string) openai.ChatCompletionNewParams {
	isDeepSeek := c.isDeepSeekEndpoint()
	deepSeekTools := len(tools) > 0 && isDeepSeek
	replayReasoning := deepSeekTools && level != "off"
	p := openai.ChatCompletionNewParams{
		Model:    shared.ChatModel(c.cfg.Model),
		Messages: toSDKMessages(msgs, replayReasoning),
		Tools:    toSDKTools(tools),
	}
	if isDeepSeek {
		switch {
		case level == "off":
			p.SetExtraFields(map[string]any{"thinking": map[string]string{"type": "disabled"}})
		case level == "on":
			p.SetExtraFields(map[string]any{"thinking": map[string]string{"type": "enabled"}})
		}
	} else {
		switch level {
		case "low", "medium", "high":
			p.ReasoningEffort = shared.ReasoningEffort(level)
		case "off":
			p.SetExtraFields(map[string]any{"reasoning_effort": "none"})
		}
	}
	if maxTokens > 0 {
		p.MaxCompletionTokens = param.NewOpt(int64(maxTokens))
	}
	return p
}

// --- 非流式 ---

func messageStats(msgs []Message) (n, images, imageBytes int) {
	for _, m := range msgs {
		n += len(m.Content) + len(m.Role)
		for _, img := range m.Images {
			images++
			imageBytes += len(img.DataURL)
		}
		for _, tc := range m.ToolCalls {
			n += len(tc.Function.Name) + len(tc.Function.Arguments)
		}
	}
	return n + imageBytes, images, imageBytes
}

// ChatMax 发起一次对话补全（非流式），可指定 max_tokens（0 表示不限制）。
func (c *Client) ChatMax(ctx context.Context, messages []Message, tools []Tool, maxTokens int) (replyOut Message, ptokOut int, retErr error) {
	log := logging.FromContext(ctx, "llm")
	reqBytes, images, imageBytes := messageStats(messages)
	t0 := time.Now()
	log.Info("发起 LLM 请求", "event", "llm.request_start", "mode", "sync", "model", c.cfg.Model, "msgs", len(messages), "tools", len(tools), "max_tokens", maxTokens, "req_bytes", reqBytes, "image_count", images, "image_data_url_bytes", imageBytes)

	var usage budget.Usage
	var rawOut Message
	info := RequestInfo{Kind: "sync", Model: c.cfg.Model, Thinking: thinkingOf(ctx, c.Thinking()), BaseURL: c.cfg.BaseURL, Messages: messages, Tools: tools}
	if hook := requestHook(ctx); hook != nil {
		ctx = hook.RequestStarted(ctx, info)
		defer func() {
			hook.RequestFinished(ctx, info, RequestResult{Usage: usage, Duration: time.Since(t0), Err: retErr, Response: rawOut})
		}()
	}

	tk, ropts, aerr := admitRequest(ctx)
	if aerr != nil {
		log.Warn("LLM 请求被预算拒绝", "event", "llm.budget_denied", "finish_reason", "NA", "reasoning_tokens", "NA", "mode", "sync", "err", aerr)
		return Message{}, 0, aerr
	}
	resp, err := c.sdk.Chat.Completions.New(ctx, c.newParamsWithLevel(messages, tools, maxTokens, info.Thinking), ropts...)
	dur := time.Since(t0).Milliseconds()
	if err != nil {
		settle(tk, budget.Usage{})
		log.Warn("LLM 请求失败", "event", "llm.request_error", "mode", "sync", "finish_reason", "NA", "reasoning_tokens", "NA", "model", c.cfg.Model, "duration_ms", dur, "canceled", ctx.Err() != nil, "err", err)
		return Message{}, 0, err
	}
	var reasoning any = "NA"
	if resp.JSON.Usage.Valid() {
		updateUsage(&usage, resp.Usage)
		updateReasoning(&reasoning, resp.Usage)
	}
	settle(tk, usage)
	if len(resp.Choices) == 0 {
		err := fmt.Errorf("LLM API 返回空 choices")
		log.Warn("LLM 请求返回空 choices", usageAttributes(usage, "", reasoning,
			"event", "llm.request_error", "mode", "sync", "model", c.cfg.Model,
			"duration_ms", dur, "canceled", false, "err", err)...)
		return Message{}, 0, err
	}
	out := fromSDKMessage(resp.Choices[0].Message)
	rawOut = out
	checked, ptok, checkErr := checkedReply(out, resp.Choices[0].FinishReason, usage.PromptTokens)
	log.Info("LLM 请求完成", usageAttributes(usage, resp.Choices[0].FinishReason, reasoning,
		"event", "llm.request_done", "mode", "sync", "model", c.cfg.Model,
		"duration_ms", dur, "completion_bytes", len(out.Content), "tool_calls", len(out.ToolCalls), "output_valid", checkErr == nil)...)
	return checked, ptok, checkErr
}

// Usage fields are cumulative, and some compatible servers send them in separate chunks.
func updateUsage(u *budget.Usage, usage openai.CompletionUsage) {
	if usage.JSON.PromptTokens.Valid() && usage.PromptTokens >= 0 {
		u.PromptTokens, u.PromptKnown = int(usage.PromptTokens), true
	}
	if usage.JSON.CompletionTokens.Valid() && usage.CompletionTokens >= 0 {
		u.CompletionTokens, u.CompletionKnown = int(usage.CompletionTokens), true
	}
	details := usage.PromptTokensDetails
	if details.JSON.CachedTokens.Valid() && details.CachedTokens >= 0 {
		u.CachedTokens, u.CachedKnown = int(details.CachedTokens), true
	} else if count, err := strconv.Atoi(usage.JSON.ExtraFields["prompt_cache_hit_tokens"].Raw()); err == nil && count >= 0 {
		u.CachedTokens, u.CachedKnown = count, true
	}
	u.Known = u.PromptKnown && u.CompletionKnown && u.CachedKnown
}

func updateReasoning(dst *any, usage openai.CompletionUsage) {
	d := usage.CompletionTokensDetails
	if d.JSON.ReasoningTokens.Valid() && d.ReasoningTokens >= 0 {
		*dst = d.ReasoningTokens
	}
}

func usageAttributes(u budget.Usage, finish string, reasoning any, fields ...any) []any {
	if finish == "" {
		finish = "NA"
	}
	return append(fields, "finish_reason", finish, "reasoning_tokens", reasoning,
		"prompt_tokens", u.PromptTokens, "prompt_tokens_known", u.PromptKnown,
		"cached_tokens", u.CachedTokens, "cached_tokens_known", u.CachedKnown,
		"completion_tokens", u.CompletionTokens, "completion_tokens_known", u.CompletionKnown)
}

// --- 流式 ---

// streamAccum 聚合流式增量：content 文本 + 分片到达的 tool_calls + 思维链。
type streamAccum struct {
	content   strings.Builder
	reasoning strings.Builder
	toolCalls map[int64]*ToolCall
	order     []int64
}

func (a *streamAccum) addDelta(d openai.ChatCompletionChunkChoiceDelta) {
	a.content.WriteString(d.Content)
	a.reasoning.WriteString(extraString(d.JSON.ExtraFields, "reasoning_content"))
	for _, tc := range d.ToolCalls {
		cur, ok := a.toolCalls[tc.Index]
		if !ok {
			cur = &ToolCall{Type: "function"}
			a.toolCalls[tc.Index] = cur
			a.order = append(a.order, tc.Index)
		}
		if tc.ID != "" {
			cur.ID = tc.ID
		}
		if tc.Function.Name != "" {
			cur.Function.Name += tc.Function.Name
		}
		cur.Function.Arguments += tc.Function.Arguments
	}
}

func (a *streamAccum) message() Message {
	m := Message{Role: RoleAssistant, Content: a.content.String(), ReasoningContent: a.reasoning.String()}
	for _, idx := range a.order {
		m.ToolCalls = append(m.ToolCalls, *a.toolCalls[idx])
	}
	return m
}

type auditKey struct{}

// WithRequestAudit 只观察指定会话的主请求结构，不保留正文、图片和推理原文。
func WithRequestAudit(ctx context.Context, sid int64, save func(string)) context.Context {
	return context.WithValue(ctx, auditKey{}, func(id int64, msgs []Message, p openai.ChatCompletionNewParams) {
		if id != sid {
			return
		}
		var b strings.Builder
		for i, m := range msgs {
			fmt.Fprintf(&b, "%d #%d %s %s %dB", i, m.ID, m.Role, m.Name, len(m.Content))
			if m.ToolCallID != "" {
				fmt.Fprintf(&b, " result=%s", m.ToolCallID)
			}
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, " %s(%s)", tc.Function.Name, tc.ID)
			}
			if m.MicroCleared {
				b.WriteString(" folded")
			}
			if len(m.Images) > 0 {
				fmt.Fprintf(&b, " images=%d", len(m.Images))
			}
			if a := p.Messages[i].OfAssistant; a != nil {
				if _, ok := a.ExtraFields()["reasoning_content"]; ok {
					fmt.Fprintf(&b, " reasoning=%dB", len(m.ReasoningContent))
				}
			}
			b.WriteByte('\n')
		}
		save(b.String())
	})
}

// SDK Stream 内部消费 [DONE]，这里在解码器边界记录它，区分正常结束和意外 EOF。
type completionDecoder struct {
	ssestream.Decoder
	done bool
}

func (d *completionDecoder) Next() bool {
	if !d.Decoder.Next() {
		return false
	}
	if bytes.Equal(bytes.TrimSpace(d.Event().Data), []byte("[DONE]")) {
		d.done = true
	}
	return true
}

// ChatStream 流式对话补全：文本增量实时回调 onDelta（可 nil），
// 返回聚合完成的 assistant 消息与 prompt tokens（usage 由流末尾 chunk 上报）。
func (c *Client) ChatStream(ctx context.Context, messages []Message, tools []Tool, onDelta func(text string)) (replyOut Message, ptokOut int, retErr error) {
	log := logging.FromContext(ctx, "llm")
	reqBytes, images, imageBytes := messageStats(messages)
	t0 := time.Now()
	log.Info("发起 LLM 流式请求", "event", "llm.request_start", "mode", "stream", "model", c.cfg.Model, "msgs", len(messages), "tools", len(tools), "max_tokens", 0, "req_bytes", reqBytes, "image_count", images, "image_data_url_bytes", imageBytes)

	var usage budget.Usage
	info := RequestInfo{Kind: "stream", Model: c.cfg.Model, Thinking: thinkingOf(ctx, c.Thinking()), BaseURL: c.cfg.BaseURL, Messages: messages, Tools: tools}
	if hook := requestHook(ctx); hook != nil {
		ctx = hook.RequestStarted(ctx, info)
		defer func() {
			hook.RequestFinished(ctx, info, RequestResult{Usage: usage, Duration: time.Since(t0), Err: retErr, Response: replyOut})
		}()
	}

	tk, ropts, aerr := admitRequest(ctx)
	if aerr != nil {
		log.Warn("LLM 流式请求被预算拒绝", "event", "llm.budget_denied", "finish_reason", "NA", "reasoning_tokens", "NA", "mode", "stream", "err", aerr)
		return Message{}, 0, aerr
	}
	var reasoning any = "NA"
	defer func() { settle(tk, usage) }()
	p := c.newParamsWithLevel(messages, tools, 0, info.Thinking)
	// 在 SDK 投影上核对边界与紧邻摘要，不记录正文。
	for i := len(p.Messages) - 1; i >= 0; i-- {
		u := p.Messages[i].OfUser
		if u == nil || u.Name.Value != BoundaryName {
			continue
		}
		tail := (Message{Role: RoleUser, Name: BoundaryName, Content: u.Content.OfString.Value}).TailStart()
		visible := false
		if i+1 < len(p.Messages) {
			next := p.Messages[i+1].OfUser
			visible = next != nil && next.Name.Value == SummaryName && next.Content.OfString.Value != ""
		}
		log.Info("工作请求归档投影", "event", "compact.projection", "tail_start_id", tail, "summary_present", visible)
		break
	}
	if audit, ok := ctx.Value(auditKey{}).(func(int64, []Message, openai.ChatCompletionNewParams)); ok {
		audit(logging.SessionID(ctx), messages, p)
	}
	p.StreamOptions = openai.ChatCompletionStreamOptionsParam{IncludeUsage: param.NewOpt(true)}

	var resp *http.Response
	err := c.sdk.Post(ctx, "chat/completions", p, &resp, append(ropts, option.WithJSONSet("stream", true))...)
	decoder := &completionDecoder{Decoder: ssestream.NewDecoder(resp)}
	stream := ssestream.NewStream[openai.ChatCompletionChunk](decoder, err)
	if decoder.Decoder != nil {
		defer stream.Close()
	}

	acc := &streamAccum{toolCalls: map[int64]*ToolCall{}}
	var finish string
	chunks := 0
	var ttftMs int64 = -1
	for stream.Next() {
		chunk := stream.Current()
		chunks++
		if chunk.JSON.Usage.Valid() {
			updateUsage(&usage, chunk.Usage)
			updateReasoning(&reasoning, chunk.Usage)
		}
		for _, choice := range chunk.Choices {
			if choice.Index != 0 {
				continue
			}
			if choice.FinishReason != "" {
				finish = choice.FinishReason
			}
			d := choice.Delta
			if ttftMs < 0 && (d.Content != "" || len(d.ToolCalls) > 0) {
				ttftMs = time.Since(t0).Milliseconds()
				log.Debug("收到首个流式数据块", "event", "llm.stream_first_chunk", "model", c.cfg.Model, "ttft_ms", ttftMs)
			}
			if d.Content != "" && onDelta != nil {
				onDelta(d.Content)
			}
			acc.addDelta(d)
		}
	}
	dur := time.Since(t0).Milliseconds()
	err = stream.Err()
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && finish == "" && !decoder.done {
		err = fmt.Errorf("模型响应缺少结束标记，已丢弃未完成的回复: %w", io.ErrUnexpectedEOF)
	}
	if err != nil {
		log.Warn("LLM 流式请求失败", usageAttributes(usage, finish, reasoning,
			"event", "llm.request_error", "mode", "stream", "model", c.cfg.Model,
			"duration_ms", dur, "ttft_ms", ttftMs, "chunks", chunks, "canceled", ctx.Err() != nil, "err", err)...)
		return Message{}, 0, err
	}
	msg := acc.message()
	checked, ptok, checkErr := checkedReply(msg, finish, usage.PromptTokens)
	log.Info("LLM 流式请求完成", usageAttributes(usage, finish, reasoning,
		"event", "llm.request_done", "mode", "stream", "model", c.cfg.Model,
		"duration_ms", dur, "ttft_ms", ttftMs, "completion_bytes", len(msg.Content), "tool_calls", len(msg.ToolCalls), "chunks", chunks, "output_valid", checkErr == nil)...)
	return checked, ptok, checkErr
}

// TailStart 读取宿主归档边界。用户正文即使包含相同文本也不是边界。
func (m Message) TailStart() int64 {
	if m.Role != RoleUser || m.Name != BoundaryName {
		return 0
	}
	var id int64
	if _, err := fmt.Sscanf(m.Content, "[Archived before #%d | history]", &id); err != nil {
		return 0
	}
	return id
}
