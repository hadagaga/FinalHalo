package tools

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/logging"
)

const (
	defaultMaxSubagents = 2
	maxSubagentWaitSec  = 120
)

// SubagentRunner 由 Agent 实现并经 context 注入，避免 tools ↔ agent 循环依赖。
type SubagentRunner interface {
	DiscardEmptySession(int64) error
	PrepareSubagent(sessionID int64) (int64, error)
	RunSubagent(ctx context.Context, sessionID int64, task string) (string, error)
}

// SubagentEvent 子代理终态通知事件，供父会话在下一轮 LLM 决策前消费。
type SubagentEvent struct {
	SubSession    int64
	ParentSession int64
	Status        string // "done" | "timeout" | "failed" | "panic" | "canceled" | "hard_timeout" | "budget_wait"
	LogPath       string
	Err           string

	// 根任务、执行者与租约标识。
	RootID       string
	ExecutionID  string
	LeaseVersion int
	EventID      string
}

type ctxKey int

const (
	runnerKey ctxKey = iota + 1
	isSubagentKey
	progressKey
)

// WithSubagentRunner 将子代理执行器注入 context。
func WithSubagentRunner(ctx context.Context, r SubagentRunner) context.Context {
	return context.WithValue(ctx, runnerKey, r)
}

// WithSubagent 标记当前 context 处于子代理执行上下文中（用于限制嵌套深度为 1）。
func WithSubagent(ctx context.Context) context.Context {
	return context.WithValue(ctx, isSubagentKey, true)
}

// IsSubagent 判断当前是否运行在子代理内。
func IsSubagent(ctx context.Context) bool {
	v, _ := ctx.Value(isSubagentKey).(bool)
	return v
}

// WithSubagentProgress 注入子代理运行期进度增量回调。
func WithSubagentProgress(ctx context.Context, fn func(string)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, progressKey, fn)
}

// SubagentProgress 从 context 提取子代理进度回调（未注入则返回 nil）。
func SubagentProgress(ctx context.Context) func(string) {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(progressKey).(func(string))
	return fn
}

func subagentRunnerOf(ctx context.Context) SubagentRunner {
	r, _ := ctx.Value(runnerKey).(SubagentRunner)
	return r
}

type subagentRecord struct {
	mu                sync.Mutex
	logMu             sync.Mutex
	event             SubagentEvent
	doneCh            chan struct{}
	doneOnce          sync.Once
	progress          atomic.Int64
	started, finished time.Time

	// 动态探索模式：所属根、执行者、槽位所有权。
	rootID   string
	exec     *budget.Exec
	slotMu   sync.Mutex
	slotHeld bool
	retired  bool // 根已结束，受 subagentMu 保护
}

func newSubagentRecord(parentSID, subSID int64, logPath string) *subagentRecord {
	return &subagentRecord{started: time.Now(),
		event: SubagentEvent{
			SubSession:    subSID,
			ParentSession: parentSID,
			Status:        "running",
			LogPath:       logPath,
		},
		doneCh: make(chan struct{}),
	}
}

func (r *subagentRecord) appendLog(text string) {
	r.logMu.Lock()
	appendSubagentLog(r.event.LogPath, text)
	r.logMu.Unlock()
}

func (r *subagentRecord) recordProgress(line string) {
	if strings.TrimSpace(line) == "" {
		return
	}
	r.progress.Add(1)
	r.appendLog(line + "\n")
}

func (r *subagentRecord) finish(status, errMsg string) {
	r.doneOnce.Do(func() {
		r.mu.Lock()
		r.finished = time.Now()
		r.event.Status = status
		r.event.Err = logging.Redact(errMsg)
		ev := r.event
		r.mu.Unlock()
		if r.exec != nil {
			ev.RootID, ev.ExecutionID = r.rootID, r.exec.ID
			ev.LeaseVersion = r.exec.Snapshot().Version
			ev.EventID = fmt.Sprintf("%s/%s/final", r.rootID, r.exec.ID)
		}
		r.pushEvent(ev)
		r.releaseSlot()
		subagentMu.Lock()
		close(r.doneCh)
		if r.retired && subagentByID[ev.SubSession] == r {
			delete(subagentByID, ev.SubSession)
		}
		subagentMu.Unlock()
	})
}

// finishRun publishes the ledger's winning terminal decision and the real output.
func (r *subagentRecord) finishRun(out string, err error, status string) {
	if r.exec != nil {
		terminal := budget.StateFailed
		switch status {
		case "done":
			terminal = budget.StateDone
		case "canceled":
			terminal = budget.StateCanceled
		}
		if r.exec.Finish(terminal).State == budget.StateCanceled {
			status = "canceled"
			if err == nil {
				err = budget.ErrCanceled
			}
		}
	}
	if status == "done" {
		r.appendLog(fmt.Sprintf("\nRUN_RESULT\n%s\n", out))
		r.finish(status, "")
		return
	}
	label, code := strings.ToUpper(status), 1
	switch status {
	case "timeout", "hard_timeout":
		code = 124
	case "canceled":
		code = 130
	}
	var b strings.Builder
	if out != "" || r.progress.Load() > 0 {
		fmt.Fprintf(&b, "\n[PARTIAL / %s]\n", label)
		if out == "" {
			out = "(详见上方实时增量进度记录)"
		}
		b.WriteString(out + "\n")
	} else {
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "[FAILED exit=%d] %v\n", code, err)
	r.appendLog(b.String())
	r.finish(status, err.Error())
}

func (r *subagentRecord) snapshot() SubagentEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.event
}

var (
	subagentMu      sync.Mutex
	activeSubagents int
	subagentByID    = map[int64]*subagentRecord{}
)

func maxSubagentSlots() int {
	return intOrEnv("FINALHALO_MAX_SUBAGENTS", getConfig().MaxSubagents, defaultMaxSubagents)
}

func acquireSubagentSlot() (int, int, bool) {
	limit := maxSubagentSlots()
	subagentMu.Lock()
	defer subagentMu.Unlock()
	if activeSubagents >= limit {
		return activeSubagents, limit, false
	}
	activeSubagents++
	return activeSubagents, limit, true
}

func releaseSubagentSlot() {
	subagentMu.Lock()
	if activeSubagents > 0 {
		activeSubagents--
	}
	subagentMu.Unlock()
}

func appendSubagentLog(path, text string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(logging.Redact(text))
	_ = f.Close()
}

func registerSubagent(subSID int64, rec *subagentRecord) bool {
	subagentMu.Lock()
	defer subagentMu.Unlock()
	if current := subagentByID[subSID]; current != nil {
		select {
		case <-current.doneCh:
		default:
			return false
		}
	}
	subagentByID[subSID] = rec
	return true
}
