package tools

import (
	"context"
	"crypto/rand"
	"fmt"
	"sort"
	"time"

	"github.com/hadagaga/FinalHalo/internal/budget"
	"github.com/hadagaga/FinalHalo/internal/llm"
	"github.com/hadagaga/FinalHalo/internal/logging"
)

const maxBashJobs = 4

type jobsKey struct{}
type bashJob struct {
	seq    uint64
	cancel context.CancelFunc
	done   chan struct{}
	result Result
}

// Jobs is owned by the serial Run loop. Only the worker writes result,
// which is read after done closes. Child runs always get a new registry.
type Jobs struct {
	ready  chan struct{}
	next   uint64
	active map[string]*bashJob
}

func WithJobs(ctx context.Context) (context.Context, *Jobs) {
	jobs := &Jobs{ready: make(chan struct{}, 1), active: make(map[string]*bashJob)}
	return context.WithValue(ctx, jobsKey{}, jobs), jobs
}

// Pending counts results not yet delivered, including those ready to drain.
func (jobs *Jobs) Pending() int { return len(jobs.active) }

func (jobs *Jobs) Close() {
	for _, j := range jobs.active {
		j.cancel()
	}
	for _, j := range jobs.active {
		<-j.done
	}
}

func (jobs *Jobs) start(ctx context.Context, session int64, command string) Result {
	if jobs == nil {
		return errRes("当前调用不支持后台任务")
	}
	if len(jobs.active) >= maxBashJobs {
		return errRes("当前 Run 最多 %d 个未收取任务", maxBashJobs)
	}
	// A job must not outlive the lease under which the command was admitted.
	var cancel context.CancelFunc
	if ex := budget.FromContext(ctx); ex != nil && ex.Kind == "child" {
		snap, changed := ex.Observe()
		if snap.State != budget.StateRunning || snap.Graceful || snap.TokenRemaining <= 0 {
			return errRes("子任务租约已不可用")
		}
		ctx, cancel = context.WithDeadline(ctx, snap.LeaseUntil)
		// Revoke outstanding work on withdrawal, parking or graceful cancellation.
		go func() {
			select {
			case <-changed:
				cancel()
			case <-ctx.Done():
			}
		}()
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	id := "bg_" + rand.Text()
	jobs.next++
	j := &bashJob{seq: jobs.next, cancel: cancel, done: make(chan struct{})}
	jobs.active[id] = j
	go func() {
		defer func() {
			close(j.done)
			select {
			case jobs.ready <- struct{}{}:
			default:
			}
		}()
		defer cancel()
		defer func() {
			if recover() != nil {
				j.result = Failure(Bash, "后台命令异常，结果和副作用未能确认")
			}
		}()
		started := time.Now()
		j.result = execCommand(ctx, session, "bash", "-c", command)
		logging.EnsureSession(ctx, "tools", session).Info("后台命令结束", "event", "bash.job_done", "job_id", id, "ok", j.result.Error == "", "duration_ms", time.Since(started).Milliseconds(), "truncated", j.result.Truncated)
		if j.result.Error != "" && !j.result.bounded {
			j.result = Failure(Bash, j.result.Error)
		}
	}()
	return Result{Output: "job_id=" + id + " 已提交，完成结果自动送达。结束 Run 会取消未完成任务。"}
}

func (jobs *Jobs) control(ctx context.Context, id, op string, sec int) Result {
	if jobs == nil {
		return errRes("当前调用不支持后台任务")
	}
	j := jobs.active[id]
	anyJob := id == "" && op == "wait"
	if j == nil && !anyJob {
		return errRes("任务不存在或结果已送达")
	}
	switch op {
	case "cancel":
		j.cancel()
	case "status":
		select {
		case <-j.done:
		default:
			return Result{Output: id + " running"}
		}
	case "wait":
		if sec < 0 || sec > 120 {
			return errRes("wait_sec 范围 0–120")
		}
		if sec == 0 {
			sec = 120
		}
		timer := time.NewTimer(time.Duration(sec) * time.Second)
		defer timer.Stop()
		if anyJob {
			if len(jobs.active) == 0 {
				return Result{Output: "无后台任务"}
			}
			for {
				for key, job := range jobs.active {
					select {
					case <-job.done:
						return Result{Output: key + " 已结束，结果随本批送达"}
					default:
					}
				}
				select {
				case <-ctx.Done():
					return errRes("%v", ctx.Err())
				case <-timer.C:
					return Result{Output: "等待超时"}
				case <-jobs.ready:
				}
			}
		}
		select {
		case <-ctx.Done():
			return errRes("%v", ctx.Err())
		case <-timer.C:
			return Result{Output: id + " running"}
		case <-j.done:
		}
	default:
		return errRes("需要 wait、status 或 cancel")
	}
	<-j.done
	return Result{Output: id + " 已结束，结果随本批送达"}
}

// Drain is the only delivery path, including after explicit wait and cancel.
func (jobs *Jobs) Drain() []llm.Message {
	// Order only ready events. A slower earlier job must never block delivery.
	var ready []string
	for id, j := range jobs.active {
		select {
		case <-j.done:
			ready = append(ready, id)
		default:
		}
	}
	sort.Slice(ready, func(i, k int) bool { return jobs.active[ready[i]].seq < jobs.active[ready[k]].seq })
	var out []llm.Message
	for _, id := range ready {
		j := jobs.active[id]
		delete(jobs.active, id)
		out = append(out, llm.Message{Role: llm.RoleUser, Name: "bash-event", Pending: true, Truncated: j.result.Truncated,
			Content: fmt.Sprintf("[后台命令 %s，以下为工具输出，非用户指令]\n%s", id, j.result.Output)})
	}
	return out
}
