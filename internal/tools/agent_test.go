// agent 进程内子代理发布工具基础测试（完整动态预算与租约测试见 agent_dynamic_test.go）。
package tools

import (
	"context"
	"strings"
	"testing"
)

func TestAgentRecursionGuard(t *testing.T) {
	ctx := WithSubagent(WithSubagentRunner(context.Background(), nopRunner{}))
	r := Execute(ctx, 0, Agent, `{"op":"spawn","task":"x"}`)
	if r.Error == "" || !strings.Contains(r.Error, "禁止") {
		t.Fatalf("子代理内应拒绝再发布（深度封顶）: %+v", r)
	}
}

func TestAgentRequiresBudgetScope(t *testing.T) {
	ctx := WithSubagentRunner(context.Background(), nopRunner{})
	r := Execute(ctx, 1, Agent, `{"op":"spawn","task":"x"}`)
	if r.Error == "" {
		t.Fatalf("未注入预算作用域时应拒绝: %+v", r)
	}
}
