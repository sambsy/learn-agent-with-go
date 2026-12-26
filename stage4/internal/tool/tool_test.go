package tool

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"learn-agent-with-go/stage4/internal/llm"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestRegistrySortedDefinitionsAndDuplicateCheck(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(NewFuncTool("zeta", "z", nil, RiskRead, nil)); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(NewFuncTool("alpha", "a", nil, RiskRead, nil)); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(NewFuncTool("alpha", "dup", nil, RiskRead, nil)); err == nil {
		t.Fatal("expected duplicate registration error")
	}

	defs := reg.Definitions()
	if len(defs) != 2 || defs[0].Function.Name != "alpha" || defs[1].Function.Name != "zeta" {
		t.Fatalf("expected sorted definitions for prefix caching, got: %+v", defs)
	}
}

func TestExecutorParallelWithoutFailFast(t *testing.T) {
	reg := NewRegistry()
	reg.MustRegister(NewFuncTool("slow_ok", "ok", nil, RiskRead, func(ctx context.Context, _ json.RawMessage) Result {
		time.Sleep(20 * time.Millisecond)
		if ctx.Err() != nil {
			return Result{Content: "cancelled unexpectedly", IsError: true}
		}
		return Result{Content: "slow-done"}
	}))
	reg.MustRegister(NewFuncTool("fast_err", "err", nil, RiskRead, func(_ context.Context, _ json.RawMessage) Result {
		return Result{Content: "business failure", IsError: true}
	}))
	reg.MustRegister(NewFuncTool("panic_tool", "panic", nil, RiskRead, func(_ context.Context, _ json.RawMessage) Result {
		panic("boom")
	}))

	exec := NewExecutor(reg, 3, WithPanicRecover(quietLogger()), WithTimeout(2*time.Second))
	results := exec.ExecuteBatch(context.Background(), []llm.ToolCall{
		{ID: "c1", Function: llm.FunctionCall{Name: "slow_ok", Arguments: "{}"}},
		{ID: "c2", Function: llm.FunctionCall{Name: "fast_err", Arguments: "{}"}},
		{ID: "c3", Function: llm.FunctionCall{Name: "panic_tool", Arguments: "{}"}},
	})

	if len(results) != 3 {
		t.Fatalf("expected 3 results, got %d", len(results))
	}
	if results[0].ToolCallID != "c1" || results[0].Result.IsError || results[0].Result.Content != "slow-done" {
		t.Fatalf("sibling tool should succeed without fail-fast cancel, got: %+v", results[0])
	}
	if results[1].ToolCallID != "c2" || !results[1].Result.IsError {
		t.Fatalf("expected business error in slot 1, got: %+v", results[1])
	}
	if results[2].ToolCallID != "c3" || !results[2].Result.IsError || !strings.Contains(results[2].Result.Content, "boom") {
		t.Fatalf("expected recovered panic error in slot 2, got: %+v", results[2])
	}
}

func TestMiddlewareApprovalAndTruncation(t *testing.T) {
	reg := NewRegistry()
	RegisterBuiltinDemoTools(reg)

	// 拒绝 write 操作
	execDeny := NewExecutor(reg, 2,
		WithApproval(func(_ context.Context, req CallRequest) (bool, string) {
			return false, "未经经理批准"
		}),
		WithTruncation(20),
	)
	res := execDeny.ExecuteBatch(context.Background(), []llm.ToolCall{
		{ID: "e1", Function: llm.FunctionCall{Name: "send_email_mock", Arguments: `{"to":"a@b.com","subject":"hi","body":"test","idempotency_key":"k1"}`}},
	})
	if !res[0].Result.IsError || !strings.Contains(res[0].Result.Content, "未获人工批准") {
		t.Fatalf("expected approval denial, got: %+v", res[0])
	}

	// 允许 write 操作 + 幂等去重
	execAllow := NewExecutor(reg, 2, WithApproval(func(_ context.Context, _ CallRequest) (bool, string) { return true, "" }))
	args := `{"to":"a@b.com","subject":"hi","body":"test","idempotency_key":"idem-1"}`
	r1 := execAllow.ExecuteBatch(context.Background(), []llm.ToolCall{{ID: "1", Function: llm.FunctionCall{Name: "send_email_mock", Arguments: args}}})
	r2 := execAllow.ExecuteBatch(context.Background(), []llm.ToolCall{{ID: "2", Function: llm.FunctionCall{Name: "send_email_mock", Arguments: args}}})
	if !strings.Contains(r1[0].Result.Content, `"sent"`) || !strings.Contains(r2[0].Result.Content, `"deduplicated"`) {
		t.Fatalf("expected sent then deduplicated, got r1=%+v r2=%+v", r1[0], r2[0])
	}

	// 截断测试
	execTrunc := NewExecutor(reg, 1, WithTruncation(10))
	reg.MustRegister(NewFuncTool("big", "big", nil, RiskRead, func(_ context.Context, _ json.RawMessage) Result {
		return Result{Content: strings.Repeat("中文字符", 20)}
	}))
	rt := execTrunc.ExecuteBatch(context.Background(), []llm.ToolCall{{ID: "t", Function: llm.FunctionCall{Name: "big", Arguments: "{}"}}})
	if !rt[0].Result.Truncated || !strings.Contains(rt[0].Result.Content, "已截断") {
		t.Fatalf("expected truncated output, got: %+v", rt[0])
	}
}

func TestBuiltinCalculator(t *testing.T) {
	v, err := evalArithmetic("(12.5 + 3) * 4 - 2")
	if err != nil || v != 60 {
		t.Fatalf("expected 60, got %v (err=%v)", v, err)
	}
	if _, err := evalArithmetic("1 / 0"); err == nil {
		t.Fatal("expected division by zero error")
	}
}
