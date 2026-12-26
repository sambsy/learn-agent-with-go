package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"learn-agent-with-go/stage4/internal/llm"
)

// ExecutionResult 保留每个 ToolCallID 与执行结果的一一对应关系。
type ExecutionResult struct {
	ToolCallID string
	ToolName   string
	Result     Result
}

// Executor 负责受控并发执行一轮模型返回的多个 tool_calls。
// 关键设计：故意不使用 errgroup 的 fail-fast 取消语义。
// 某个工具查无结果或报错，只把 IsError=true 的结果回喂给模型，绝不连带杀死同一轮其他正常工具。
type Executor struct {
	registry       *Registry
	handler        Handler
	maxConcurrency int
}

// NewExecutor 创建并发工具执行器。
func NewExecutor(reg *Registry, maxConcurrency int, mws ...Middleware) *Executor {
	if maxConcurrency <= 0 {
		maxConcurrency = 4
	}
	base := func(ctx context.Context, req CallRequest) Result {
		if len(req.Arguments) > 0 && !json.Valid(req.Arguments) {
			return Result{
				Content: fmt.Sprintf("工具 %s 的参数不是合法 JSON：%s。请修正 JSON 格式后重试。", req.Tool.Name(), string(req.Arguments)),
				IsError: true,
			}
		}
		return req.Tool.Execute(ctx, req.Arguments)
	}
	return &Executor{
		registry:       reg,
		handler:        Chain(base, mws...),
		maxConcurrency: maxConcurrency,
	}
}

// ExecuteBatch 并行执行 calls，并按原始调用顺序返回结果切片。
func (e *Executor) ExecuteBatch(ctx context.Context, calls []llm.ToolCall) []ExecutionResult {
	results := make([]ExecutionResult, len(calls))
	if len(calls) == 0 {
		return results
	}

	sem := make(chan struct{}, e.maxConcurrency)
	var wg sync.WaitGroup

	for i, tc := range calls {
		wg.Add(1)
		go func(idx int, call llm.ToolCall) {
			defer wg.Done()

			// 固定槽位写入 results[idx]，无需加锁且天然保序。
			results[idx] = ExecutionResult{
				ToolCallID: call.ID,
				ToolName:   call.Function.Name,
			}

			t, ok := e.registry.Get(call.Function.Name)
			if !ok {
				results[idx].Result = Result{
					Content: fmt.Sprintf("未找到名为 %q 的工具。请检查可用工具列表后重试。", call.Function.Name),
					IsError: true,
				}
				return
			}

			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx].Result = Result{
					Content: fmt.Sprintf("工具 %s 因上下文取消未执行: %v", call.Function.Name, ctx.Err()),
					IsError: true,
				}
				return
			}

			rawArgs := json.RawMessage(call.Function.Arguments)
			if len(rawArgs) == 0 {
				rawArgs = json.RawMessage(`{}`)
			}
			results[idx].Result = e.handler(ctx, CallRequest{
				CallID:    call.ID,
				Tool:      t,
				Arguments: rawArgs,
			})
		}(i, tc)
	}

	wg.Wait()
	return results
}
