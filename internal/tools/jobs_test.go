package tools

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hadagaga/FinalHalo/internal/budget"
)

func TestBashJobs(t *testing.T) {
	ctx, jobs := WithJobs(t.Context())
	defer jobs.Close()
	start := func(cmd string) string {
		r := Execute(ctx, 0, Bash, fmt.Sprintf(`{"command":%q,"background":true}`, cmd))
		if r.Error != "" {
			t.Fatal(r)
		}
		return strings.TrimPrefix(strings.Fields(r.Output)[0], "job_id=")
	}
	id := start("printf hello; exit 7")
	other, registry := WithJobs(ctx)
	defer registry.Close()
	if r := Execute(other, 0, Bash, fmt.Sprintf(`{"op":"cancel","job_id":%q}`, id)); r.Error == "" {
		t.Fatal("foreign job")
	}
	if r := Execute(ctx, 0, Bash, fmt.Sprintf(`{"op":"wait","job_id":%q,"wait_sec":5}`, id)); r.Error != "" || strings.Contains(r.Output, "running") {
		t.Fatal(r)
	}
	events := jobs.Drain()
	if len(events) != 1 || !events[0].Pending || !strings.Contains(events[0].Content, "exit_code=7") || !strings.Contains(events[0].Content, "hello") || len(jobs.Drain()) != 0 {
		t.Fatal(events)
	}
	id = start("sleep 30")
	if r := jobs.control(ctx, id, "status", 0); !strings.Contains(r.Output, "running") {
		t.Fatal(r)
	}
	if r := jobs.control(ctx, id, "cancel", 0); r.Error != "" {
		t.Fatal(r)
	}
	if events := jobs.Drain(); len(events) != 1 || !strings.Contains(events[0].Content, "ERROR:") {
		t.Fatal(events)
	}
	for range 4 {
		start("sleep 30")
	}
	if r := jobs.start(ctx, 0, "true"); r.Error == "" {
		t.Fatal("unbounded jobs")
	}
	now := time.Now()
	jobs.Close()
	if time.Since(now) > 4*time.Second || len(jobs.Drain()) != 4 {
		t.Fatal("cleanup")
	}
}

func TestJobTimeout(t *testing.T) {
	t.Setenv("FINALHALO_EXEC_TIMEOUT", "1")
	ctx, jobs := WithJobs(t.Context())
	defer jobs.Close()
	jobs.start(ctx, 0, "sleep 10")
	for id := range jobs.active {
		jobs.control(ctx, id, "wait", 4)
	}
	if e := jobs.Drain(); len(e) != 1 || !strings.Contains(e[0].Content, "超时") {
		t.Fatal(e)
	}
}

func TestGracefulControl(t *testing.T) {
	ctx, _ := dynCtx(t)
	if r := Execute(ctx, 1, Agent, `{"op":"spawn","task":"x"}`); r.Error != "" {
		t.Fatal(r)
	}
	for _, mode := range []string{"bad", "graceful", "force"} {
		version := 1
		if mode == "force" {
			version = 2
		}
		r := Execute(ctx, 1, Agent, fmt.Sprintf(`{"op":"cancel","mode":%q,"session":99,"execution_id":"child-1","lease_version":%d}`, mode, version))
		if (r.Error != "") != (mode == "bad") {
			t.Fatal(mode, r)
		}
	}
}

func TestJobWithdrawal(t *testing.T) {
	ctx, pool := dynCtx(t)
	e, err := pool.Grant(budget.Lease{Tokens: 2000, Seconds: 30}, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	ctx, jobs := WithJobs(budget.WithExec(ctx, e))
	defer jobs.Close()
	if r := jobs.start(ctx, 2, "sleep 20"); r.Error != "" {
		t.Fatal(r)
	}
	if _, err = e.Withdraw(1); err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs.active {
		select {
		case <-j.done:
			if j.result.Error == "" {
				t.Fatal("not canceled")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("lease withdrawal left job running")
		}
	}
}

func TestJobDrainSubmissionOrder(t *testing.T) {
	_, jobs := WithJobs(t.Context())
	for i, id := range []string{"bg_z", "bg_y", "bg_a"} {
		jobs.active[id] = &bashJob{seq: uint64(i + 1), done: make(chan struct{})}
	}
	close(jobs.active["bg_a"].done)
	close(jobs.active["bg_y"].done)
	got := jobs.Drain()
	if len(got) != 2 || !strings.Contains(got[0].Content, "bg_y") || !strings.Contains(got[1].Content, "bg_a") {
		t.Fatal(got)
	}
	if len(jobs.Drain()) != 0 {
		t.Fatal("duplicate batch")
	}
	close(jobs.active["bg_z"].done)
	if got := jobs.Drain(); len(got) != 1 || !strings.Contains(got[0].Content, "bg_z") {
		t.Fatal(got)
	}
}

func TestAnyJobWait(t *testing.T) {
	ctx, jobs := WithJobs(t.Context())
	wait := func() Result { return Execute(ctx, 0, Bash, `{"op":"wait","wait_sec":2}`) }
	if r := wait(); r.Output != "无后台任务" {
		t.Fatal(r)
	}
	defer jobs.Close()
	if r := Execute(ctx, 0, Bash, `{"command":"sleep 5","background":true}`); r.Error != "" {
		t.Fatal(r)
	}
	if r := Execute(ctx, 0, Bash, `{"command":"echo done","background":true}`); r.Error != "" {
		t.Fatal(r)
	}
	for range 2 {
		if r := wait(); !strings.Contains(r.Output, "已结束") {
			t.Fatal(r)
		}
	}
	if len(jobs.Drain()) != 1 || len(jobs.Drain()) != 0 || jobs.Pending() != 1 {
		t.Fatal("delivery")
	}
}
