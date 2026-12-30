// Package tools 提供 FinalHalo 的 5 个内置基础工具（bash/python3/read_file/write_file/agent），
// 直接在 Go 进程内执行，统一解析绝对路径并隔离会话工作目录。
package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	_ "golang.org/x/image/webp"

	"github.com/hadagaga/FinalHalo/internal/config"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/logging"
)

// Result 工具执行结果。
type Result struct {
	Truncated bool `json:"-"`
	bounded   bool
	rawBytes  int
	Output    string          `json:"output"`
	Images    []llm.ImagePart `json:"images,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// 基础工具名。
const (
	Bash      = "bash"
	Python    = "python3"
	ReadFile  = "read_file"
	WriteFile = "write_file"
	Agent     = "agent"
)

const defaultMaxImageBytes = 5 * 1024 * 1024

type toolConfig struct {
	paths  config.PathsConfig
	limits config.ToolsConfig
	slots  int
}

var (
	runtimeCfg atomic.Pointer[toolConfig]

	workdirMu      sync.RWMutex
	sessionWorkdir = map[int64]string{}
)

type workdirKey struct{}

// workdirEntry 以不可变链保存运行期工作目录覆盖，避免并发会话共享可变全局状态。
type workdirEntry struct {
	prev      *workdirEntry
	sessionID int64
	dir       string
}

// WithSessionWorkdir 将指定会话的工作目录绑定到 context，仅对该 sessionID 的工具调用生效。
// 不改写进程级映射；子会话使用不同 sessionID 时不会继承父会话覆盖。
func WithSessionWorkdir(ctx context.Context, sessionID int64, dir string) context.Context {
	dir = strings.TrimSpace(dir)
	if ctx == nil || sessionID <= 0 || dir == "" {
		return ctx
	}
	prev, _ := ctx.Value(workdirKey{}).(*workdirEntry)
	return context.WithValue(ctx, workdirKey{}, &workdirEntry{prev: prev, sessionID: sessionID, dir: dir})
}

// WorkdirFromContext 返回 context 上显式绑定的会话工作目录。
func WorkdirFromContext(ctx context.Context, sessionID int64) (string, bool) {
	if ctx == nil || sessionID <= 0 {
		return "", false
	}
	for e, _ := ctx.Value(workdirKey{}).(*workdirEntry); e != nil; e = e.prev {
		if e.sessionID == sessionID {
			return e.dir, true
		}
	}
	return "", false
}

// SetSessionWorkdir 为指定会话登记外部指定的工作目录（空串清除，恢复默认 <Data>/session-<id>）。
// 仅保留给直接调用工具/测试的兼容路径；运行入口应使用 WithSessionWorkdir 绑定到 context。
func SetSessionWorkdir(sessionID int64, dir string) {
	if sessionID <= 0 {
		return
	}
	workdirMu.Lock()
	if strings.TrimSpace(dir) == "" {
		delete(sessionWorkdir, sessionID)
	} else {
		sessionWorkdir[sessionID] = dir
	}
	workdirMu.Unlock()
}

// ClearSessionWorkdir 清除会话工作目录覆盖。
func ClearSessionWorkdir(sessionID int64) { SetSessionWorkdir(sessionID, "") }

// SessionWorkdir 返回会话当前登记的工作目录（未登记返回空）。
func SessionWorkdir(sessionID int64) string {
	workdirMu.RLock()
	defer workdirMu.RUnlock()
	return sessionWorkdir[sessionID]
}

// SetConfig 仅保存已解析的工具配置，不保留模型凭据。
func SetConfig(c config.Config) {
	runtimeCfg.Store(&toolConfig{c.Paths, c.Tools, c.Subagent.MaxConcurrent})
}

func getConfig() toolConfig {
	if c := runtimeCfg.Load(); c != nil {
		return *c
	}
	// 未经过应用入口的独立调用沿用环境与默认值，不加载用户文件。
	c := config.Config{}.Resolved()
	return toolConfig{c.Paths, c.Tools, c.Subagent.MaxConcurrent}
}

// Paths 运行时目录（全部解析为绝对路径，消除相对路径嵌套或 cwd 漂移）。
type Paths struct {
	Data    string // 全局数据根目录（默认 data）
	Memory  string // 全局文档/记忆目录（默认 memory）
	Tool    string // 全局自定义工具脚本目录（默认 tool）
	Skills  string // 全局技能库目录（默认 skills）
	Session string // 当前会话工作目录（sessionID > 0 时为 <Data>/session-<id>）
}

// ResolvePathsCtx 按运行上下文解析全部运行时目录；context 覆盖优先于兼容全局表。
func ResolvePathsCtx(ctx context.Context, sessionID int64) Paths {
	c := getConfig().paths
	p := Paths{Data: c.DataDir, Memory: c.MemoryDir, Tool: c.ToolDir, Skills: c.SkillsDir}
	if sessionID > 0 {
		p.Session = filepath.Join(p.Data, "session-"+strconv.FormatInt(sessionID, 10))
		if override, ok := WorkdirFromContext(ctx, sessionID); ok {
			p.Session = override
		} else if override := SessionWorkdir(sessionID); override != "" {
			p.Session = override
		}
	}
	return p
}

// ResolvePaths 解析全部运行时目录为绝对路径。sessionID <= 0 时 Session 为空。
func ResolvePaths(sessionID int64) Paths { return ResolvePathsCtx(context.Background(), sessionID) }

func mustAbs(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

// DefinitionsFor 按运行上下文返回可见工具集：子代理仅可通过 agent 查询自身预算。
func DefinitionsFor(isSubagent bool) []llm.Tool {
	return DefinitionsWithOptions(isSubagent, true)
}

// DefinitionsWithOptions 按运行上下文与子代理授权返回可见工具集。
// 当 !isSubagent && !allowSubagents 时，完全隐藏 agent 工具。
func DefinitionsWithOptions(isSubagent, allowSubagents bool) []llm.Tool {
	defs := []llm.Tool{
		{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        Bash,
				Description: "执行 shell 命令，返回 exit_code 及独立的非空 stdout、stderr（超长保留首尾，按提示用 read_file 查阅归档）。默认同步。background=true 异步执行，最多 4 个，完成自动通知。管理时仅传 job_id 和 op（wait 可省略 job_id 等待任一任务，可传 wait_sec，默认 120 秒）。Run 退出取消剩余任务。默认工作目录为当前会话目录。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command":    map[string]any{"type": "string", "description": "启动命令，不能与管理参数同用"},
						"background": map[string]any{"type": "boolean"},
						"job_id":     map[string]any{"type": "string"},
						"op":         map[string]any{"type": "string", "enum": []string{"wait", "status", "cancel"}},
						"wait_sec":   map[string]any{"type": "integer", "minimum": 0, "maximum": 120},
					},
				},
			},
		},
		{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        Python,
				Description: "执行一段 Python 代码（写入临时文件运行，返回 exit_code 及独立的非空 stdout、stderr，超长保留首尾，按提示用 read_file 查阅归档），适合纯计算、解包与算法迭代。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"code": map[string]any{"type": "string", "description": "完整的 Python 代码"},
					},
					"required": []string{"code"},
				},
			},
		},
		{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        ReadFile,
				Description: "读取文本（带行号，默认最多 2000 行，长行按提示用同一 offset 和下一 char_offset 续读）或图片（PNG/JPEG/GIF/WebP）。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":        map[string]any{"type": "string", "description": "文件路径（绝对路径、会话相对路径，或 doc/ src/ skill/ 前缀）"},
						"offset":      map[string]any{"type": "integer", "description": "起始行号（从 1 开始，可选）"},
						"char_offset": map[string]any{"type": "integer", "minimum": 1, "description": "仅起始行的起始字符位置，从 1 开始，按 Unicode 码点计数"},
						"limit":       map[string]any{"type": "integer", "description": "读取行数（可选）"},
					},
					"required": []string{"path"},
				},
			},
		},
		{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        WriteFile,
				Description: "写入文本文件（覆盖，自动创建父目录）。支持绝对路径、会话相对路径，兼容 skill/、src/、doc/ 前缀。",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":    map[string]any{"type": "string", "description": "文件路径"},
						"content": map[string]any{"type": "string", "description": "完整文件内容"},
					},
					"required": []string{"path", "content"},
				},
			},
		},
	}
	if isSubagent || allowSubagents {
		defs = append(defs, agentTool(isSubagent))
	}
	return defs
}

// Execute 内置工具统一分发入口：分页和进程流已在源头限长，其余结果在此限长。
// sessionID > 0 时启用会话工作目录隔离（<Data>/session-<id>/）；<= 0 时不隔离。
func Execute(ctx context.Context, sessionID int64, name, args string) Result {
	done := BeginToolLog(ctx, sessionID, name, args)
	var r Result
	switch name {
	case Bash:
		r = runBash(ctx, sessionID, args)
	case Python:
		r = runPython(ctx, sessionID, args)
	case ReadFile:
		r = runReadFile(ctx, sessionID, args)
	case WriteFile:
		r = runWriteFileCtx(ctx, sessionID, args)
	case Agent:
		r = runAgent(ctx, sessionID, args)
	default:
		r = Result{Error: "未知工具: " + name}
	}
	rawBytes := r.rawBytes
	if rawBytes == 0 {
		rawBytes = len(r.Output)
	}
	if !r.bounded {
		if r.Error != "" && (name == Bash || name == Python) {
			r = Failure(name, r.Error)
		} else {
			r = r.LimitOutput()
		}
	}
	done(r, rawBytes)
	return r
}

// BeginToolLog 统一记录分发层和代理本地工具。历史和技能仅记录统计量。
func BeginToolLog(ctx context.Context, sessionID int64, name, args string) func(Result, int) {
	private := name == "history" || name == "skill"
	preview := func(text string) string {
		if private {
			return ""
		}
		return logging.Preview(text, 120)
	}
	log := logging.EnsureSession(ctx, "tools", sessionID)
	t0 := time.Now()
	log.Info("工具执行开始",
		"event", "tool.exec_start",
		"tool", name,
		"args_bytes", len(args),
		"args_preview", preview(args),
	)

	return func(r Result, rawBytes int) {
		outBytes, lines, maxLineBytes := logging.TextStats(r.Output)
		dur := time.Since(t0).Milliseconds()

		attrs := []any{
			"event", "tool.exec_done",
			"tool", name,
			"ok", r.Error == "",
			"duration_ms", dur,
			"raw_bytes", rawBytes,
			"output_bytes", outBytes,
			"lines", lines,
			"max_line_bytes", maxLineBytes,
			"truncated", r.Truncated,
			"output_preview", preview(r.Output),
		}
		if !private && r.Error != "" {
			attrs = append(attrs, "err", r.Error)
		}
		if r.Error != "" || maxLineBytes >= 4000 {
			log.Warn("工具执行结束(异常或超长单行)", attrs...)
		} else {
			log.Info("工具执行完成", attrs...)
		}
	}
}

func parseArgs[T any](raw string) (T, error) {
	var in T
	if strings.TrimSpace(raw) == "" {
		return in, nil
	}
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return in, fmt.Errorf("参数解析失败: %w", err)
	}
	return in, nil
}

// resolvePath 统一解析文件路径：
// 1. 兼容 doc/、src/、skill/ 逻辑前缀；
// 2. 绝对路径直接使用；
// 3. 相对路径在会话隔离下锚定到会话目录，否则按当前进程 cwd 解析。
func resolvePath(p string, sessionID int64) string {
	return resolvePathCtx(context.Background(), p, sessionID)
}

func resolvePathCtx(ctx context.Context, p string, sessionID int64) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	ps := ResolvePathsCtx(ctx, sessionID)
	prefixes := []struct {
		prefix string
		root   string
	}{
		{"doc/", ps.Memory},
		{"src/", ps.Tool},
		{"skill/", ps.Skills},
	}
	for _, item := range prefixes {
		if strings.HasPrefix(p, item.prefix) {
			return filepath.Join(item.root, strings.TrimPrefix(p, item.prefix))
		}
	}
	if filepath.IsAbs(p) {
		return p
	}
	if ps.Session != "" {
		return filepath.Join(ps.Session, p)
	}
	return p
}

// applyExecEnv 为子进程注入统一绝对路径环境变量，并在有会话时切换 cwd。
func applyExecEnv(cmd *exec.Cmd, sessionID int64) {
	applyExecEnvCtx(cmd, context.Background(), sessionID)
}

func applyExecEnvCtx(cmd *exec.Cmd, ctx context.Context, sessionID int64) {
	ps := ResolvePathsCtx(ctx, sessionID)
	kv := []string{
		"FINALHALO_DATA_DIR=" + ps.Data,
		"FINALHALO_MEMORY_DIR=" + ps.Memory,
		"FINALHALO_TOOL_DIR=" + ps.Tool,
		"FINALHALO_SKILLS_DIR=" + ps.Skills,
	}
	if _, ok := os.LookupEnv("PYTHONUNBUFFERED"); !ok {
		kv = append(kv, "PYTHONUNBUFFERED=1")
	}
	if _, ok := os.LookupEnv("OMP_THREAD_LIMIT"); !ok {
		kv = append(kv, "OMP_THREAD_LIMIT=1")
	}
	if ps.Session != "" {
		if err := os.MkdirAll(ps.Session, 0o755); err == nil {
			cmd.Dir = ps.Session
		}
		kv = append(kv,
			"FINALHALO_SESSION_DIR="+ps.Session,
			"FINALHALO_SESSION_ID="+strconv.FormatInt(sessionID, 10),
		)
	}
	cmd.Env = mergeEnv(os.Environ(), kv...)
}

// mergeEnv 替换或追加环境变量，避免重复 key 导致 getenv 取到旧相对路径。
func mergeEnv(base []string, overrides ...string) []string {
	idx := make(map[string]int, len(base)+len(overrides))
	out := make([]string, 0, len(base)+len(overrides))
	apply := func(items []string) {
		for _, item := range items {
			k, _, ok := strings.Cut(item, "=")
			if !ok || k == "FINALHALO_API_KEY" || k == "OPENAI_API_KEY" || k == "FINALHALO_DB_KEY" || k == "FINALHALO_DB" || k == "FINALHALO_LOG_FILE" {
				continue
			}
			if pos, exists := idx[k]; exists {
				out[pos] = item
			} else {
				idx[k] = len(out)
				out = append(out, item)
			}
		}
	}
	apply(base)
	apply(overrides)
	return out
}

func execTimeout() time.Duration {
	return time.Duration(getConfig().limits.ExecTimeout) * time.Second
}

// execCommand 在独立进程组内运行外部命令，超时或外部中断时先 SIGTERM 宽限冲刷输出，再强杀整棵进程树防孙进程逃逸。
func execCommand(ctx context.Context, sessionID int64, name string, args ...string) Result {
	timeout := execTimeout()
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, name, args...)
	applyExecEnvCtx(cmd, ctx, sessionID)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pgid := -cmd.Process.Pid
		if err := syscall.Kill(pgid, syscall.SIGTERM); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			return err
		}
		deadline := time.Now().Add(200 * time.Millisecond)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(pgid, 0); errors.Is(err, syscall.ESRCH) {
				return nil
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err := syscall.Kill(pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second

	limit := maxOutputChars()
	stdout := processOutput{ctx: ctx, sessionID: sessionID, limit: limit, diskLeft: maxArchiveBytes}
	stderr := processOutput{ctx: ctx, sessionID: sessionID, limit: limit, diskLeft: maxArchiveBytes}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if cmd.ProcessState == nil {
		return Result{Error: err.Error()}
	}
	reason := ""
	if err != nil {
		reason = err.Error()
		if ctx.Err() != nil {
			reason = ctx.Err().Error() + ": " + reason
		} else if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			reason = fmt.Sprintf("执行超时（%s），请拆分批次、缩小单次范围或将中间结果实时落盘后再继续: %s", timeout, reason)
		}
	}
	res := formatExecResult(cmd.ProcessState.ExitCode(), capture(reason, limit), stdout.finish(), stderr.finish())
	res.Truncated = res.Truncated || res.Error != reason
	res.Error = reason
	return res
}

func runBash(ctx context.Context, sessionID int64, rawArgs string) Result {
	in, err := parseArgs[struct {
		Command    string `json:"command"`
		Background bool   `json:"background"`
		JobID      string `json:"job_id"`
		Op         string `json:"op"`
		WaitSec    int    `json:"wait_sec"`
	}](rawArgs)
	if err != nil {
		return Result{Error: err.Error()}
	}
	jobs, _ := ctx.Value(jobsKey{}).(*Jobs)
	if in.Op != "" || in.JobID != "" || in.WaitSec != 0 {
		if in.Command != "" || in.Background || (in.WaitSec != 0 && in.Op != "wait") {
			return errRes("管理参数不能与执行参数混用")
		}
		return jobs.control(ctx, in.JobID, in.Op, in.WaitSec)
	}
	if strings.TrimSpace(in.Command) == "" {
		return Result{Error: "命令为空"}
	}

	if in.Background {
		return jobs.start(ctx, sessionID, in.Command)
	}
	return execCommand(ctx, sessionID, "bash", "-c", in.Command)
}

func runPython(ctx context.Context, sessionID int64, rawArgs string) Result {
	in, err := parseArgs[struct {
		Code string `json:"code"`
	}](rawArgs)
	if err != nil {
		return Result{Error: err.Error()}
	}
	if strings.TrimSpace(in.Code) == "" {
		return Result{Error: "code 为空"}
	}

	tmp, err := os.CreateTemp("", "halo-exec-*.py")
	if err != nil {
		return Result{Error: "创建临时脚本失败: " + err.Error()}
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if _, err := tmp.WriteString(in.Code); err != nil {
		_ = tmp.Close()
		return Result{Error: "写入临时脚本失败: " + err.Error()}
	}
	if err := tmp.Close(); err != nil {
		return Result{Error: "关闭临时脚本失败: " + err.Error()}
	}

	return execCommand(ctx, sessionID, "python3", tmpPath)
}

func maxReadLines() int {
	return getConfig().limits.MaxReadLines
}

// 先以非阻塞方式打开，避免 FIFO 等待另一端。只在已验证的描述符上读写。
func openRegular(path string, flags int) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, flags|syscall.O_NONBLOCK, 0o644)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("仅支持普通文件: %s", path)
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func runReadFile(ctx context.Context, sessionID int64, rawArgs string) Result {
	in, err := parseArgs[struct {
		Path       string `json:"path"`
		Offset     int    `json:"offset"`
		CharOffset *int   `json:"char_offset"`
		Limit      int    `json:"limit"`
	}](rawArgs)
	if err != nil {
		return Result{Error: err.Error()}
	}
	resolved := resolvePathCtx(ctx, in.Path, sessionID)
	if resolved == "" {
		return Result{Error: "path 为空"}
	}
	if isCrossSessionHistoryPathCtx(ctx, resolved, sessionID) {
		return Result{Error: "禁止跨会话读取其他会话的历史归档目录 history/"}
	}

	f, info, err := openRegular(resolved, os.O_RDONLY)
	if err != nil {
		return Result{Error: err.Error()}
	}
	defer f.Close()
	if isImageExt(resolved) {
		if info.Size() > defaultMaxImageBytes {
			return imageTooLarge(info.Size())
		}
		raw, err := io.ReadAll(io.LimitReader(f, defaultMaxImageBytes+1))
		if err != nil {
			return Result{Error: err.Error()}
		}
		return readImageFile(resolved, raw)
	}
	limit := maxReadLines()
	if in.Limit > 0 {
		limit = min(limit, in.Limit)
	}
	pos := 1
	if in.CharOffset != nil {
		pos = *in.CharOffset
	}
	result := readText(ctx, f, max(1, in.Offset), pos, limit, maxOutputChars())
	result.bounded = result.Error == ""
	return result
}

func isImageExt(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	default:
		return false
	}
}

func imageTooLarge(size int64) Result {
	return Result{Error: fmt.Sprintf("图片文件过大（%d 字节，上限 %d 字节）；请保留原图并缩放或裁剪局部后再读取", size, defaultMaxImageBytes)}
}

func readImageFile(resolved string, raw []byte) Result {
	if len(raw) == 0 {
		return Result{Error: "图片文件为空"}
	}
	if len(raw) > defaultMaxImageBytes {
		return imageTooLarge(int64(len(raw)))
	}
	mimeType := http.DetectContentType(raw)
	if !strings.HasPrefix(mimeType, "image/") {
		return Result{Error: fmt.Sprintf("文件内容不是有效图片（检测到 %s）", mimeType)}
	}

	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return Result{Error: "无法确认有效图片尺寸"}
	}
	if cfg.Width > 4096 || cfg.Height > 4096 || cfg.Width*cfg.Height > 16777216 {
		return Result{Error: fmt.Sprintf("图片尺寸过大（%dx%d，上限 4096x4096，16777216 像素）", cfg.Width, cfg.Height)}
	}
	if _, _, err := image.Decode(bytes.NewReader(raw)); err != nil {
		return Result{Error: "图片数据损坏、不完整或格式不受支持，请重新提取或转换格式后读取"}
	}
	dimText := fmt.Sprintf(" 尺寸=%dx%d", cfg.Width, cfg.Height)
	dataURL := "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(raw)
	return Result{
		Output: fmt.Sprintf("[图片文件] %s (%s, %d 字节%s)", resolved, mimeType, len(raw), dimText),
		Images: []llm.ImagePart{{
			MIMEType: mimeType,
			DataURL:  dataURL,
		}},
	}
}

func runWriteFile(sessionID int64, rawArgs string) Result {
	return runWriteFileCtx(context.Background(), sessionID, rawArgs)
}

func runWriteFileCtx(ctx context.Context, sessionID int64, rawArgs string) Result {
	in, err := parseArgs[struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}](rawArgs)
	if err != nil {
		return Result{Error: err.Error()}
	}
	if in.Content == nil {
		return Result{Error: "write_file 需要字符串参数 content，清空文件请显式传入空字符串"}
	}
	resolved := resolvePathCtx(ctx, in.Path, sessionID)
	if resolved == "" {
		return Result{Error: "path 为空"}
	}
	if isProtectedHistoryPathCtx(ctx, resolved, sessionID) {
		return Result{Error: "禁止写入只读历史归档目录 history/"}
	}
	if dir := filepath.Dir(resolved); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return Result{Error: err.Error()}
		}
	}
	if isProtectedHistoryPathCtx(ctx, resolved, sessionID) {
		return Result{Error: "禁止写入只读历史归档目录 history/"}
	}
	if err := replaceText(canonicalForGuard(resolved), *in.Content); err != nil {
		return Result{Error: err.Error()}
	}
	return Result{Output: fmt.Sprintf("已写入 %s (%d 字节)", resolved, len(*in.Content))}
}

// 同目录暂存并关闭成功后才替换。拒绝拆散硬链接，不覆盖失效的符号链接。
func replaceText(path, content string) error {
	mode := os.FileMode(0644)
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("仅支持普通文件: %s", path)
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
			return errors.New("目标有多个硬链接，无法安全替换，请另存为新文件")
		}
		// 保留原有写权限检查，不能只依赖父目录允许重命名。
		f, _, err := openRegular(path, os.O_WRONLY)
		if err != nil {
			return err
		}
		if err = f.Close(); err != nil {
			return err
		}
		mode = 0600
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.OpenFile(filepath.Join(filepath.Dir(path), ".halo-"+rand.Text()), os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(content)
	if err == nil && info != nil {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// isProtectedHistoryPath 阻止 write_file 修改或覆盖当前会话及同数据目录下其他会话的只读历史归档（history/）。
func isProtectedHistoryPath(target string, sessionID int64) bool {
	return isProtectedHistoryPathCtx(context.Background(), target, sessionID)
}

func isProtectedHistoryPathCtx(ctx context.Context, target string, sessionID int64) bool {
	inHist, _ := classifySessionHistoryPathCtx(ctx, target, sessionID)
	return inHist
}

// isCrossSessionHistoryPath 阻止 sessionID > 0 的会话通过 read_file 读取其他会话的 history/ 归档。
func isCrossSessionHistoryPath(target string, sessionID int64) bool {
	return isCrossSessionHistoryPathCtx(context.Background(), target, sessionID)
}

func isCrossSessionHistoryPathCtx(ctx context.Context, target string, sessionID int64) bool {
	if sessionID <= 0 {
		return false
	}
	inHist, ownSess := classifySessionHistoryPathCtx(ctx, target, sessionID)
	return inHist && !ownSess
}

func classifySessionHistoryPathCtx(ctx context.Context, target string, sessionID int64) (inHistory, isOwn bool) {
	ps := ResolvePathsCtx(ctx, sessionID)
	cleanTarget := canonicalForGuard(target)
	if ps.Session != "" {
		cleanOwnHist := canonicalForGuard(filepath.Join(ps.Session, "history"))
		if rel, err := filepath.Rel(cleanOwnHist, cleanTarget); err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
			return true, true
		}
	}
	if ps.Data != "" {
		cleanData := canonicalForGuard(ps.Data)
		if rel, err := filepath.Rel(cleanData, cleanTarget); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			parts := strings.Split(filepath.ToSlash(rel), "/")
			if len(parts) >= 2 && strings.HasPrefix(parts[0], "session-") && parts[1] == "history" {
				ownSessDir := "session-" + strconv.FormatInt(sessionID, 10)
				return true, sessionID > 0 && parts[0] == ownSessDir
			}
		}
	}
	return false, false
}

func canonicalForGuard(p string) string {
	abs := mustAbs(p)
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	// 目标尚不存在时解析已存在的最近祖先目录，防止通过符号链接绕过保护。
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		if real, err := filepath.EvalSymlinks(parent); err == nil {
			parts := append([]string{real}, tail...)
			return filepath.Join(parts...)
		}
		cur = parent
	}
}

// --- 工具输出上下文内管理 ---

func maxOutputChars() int {
	return getConfig().limits.MaxToolOutput
}

// Failure 用于未执行或未取得进程退出状态的调用。
func Failure(name, reason string) Result {
	r := Result{Error: reason}
	if name == Bash || name == Python {
		detail := capture(reason, maxOutputChars())
		r.Output = "ERROR: [exit_code=unavailable] " + detail
		r.Truncated = detail != reason
		return r
	}
	return r.LimitOutput()
}

func (r Result) LimitOutput() Result {
	limit := maxOutputChars()
	text := r.Output
	if r.Error != "" {
		text = "ERROR: " + r.Error + "\n" + text
	}
	r.Output = capture(text, limit)
	r.Truncated = r.Output != text
	return r
}

func capture(s string, maxLen int) string {
	return FoldText(s, maxLen, "\n[字符已截断]\n")
}

// OutputLimit 是文件分段和用户长文本视图共享的字符预算。
func OutputLimit() int { return maxOutputChars() }

// FoldText 只转换首尾所需的字符，避免为整个超长输入分配 rune 数组。
func FoldText(s string, limit int, marker string) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit || utf8.RuneCountInString(s) <= limit {
		return s
	}
	head, tail := 0, len(s)
	for i := 0; i < limit; i++ {
		_, n := utf8.DecodeRuneInString(s[head:])
		head += n
		_, n = utf8.DecodeLastRuneInString(s[:tail])
		tail -= n
	}
	return headTail([]rune(s[:head]), []rune(s[tail:]), limit, marker)
}
