package agent

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"learn-agent-with-go/stage2/internal/llm"
	"learn-agent-with-go/stage2/internal/memory"
	"learn-agent-with-go/stage2/internal/tool"
)

// TerminationReason 描述 ReAct 运行终态，直接对应 Stage 6 的业务级监控指标。
type TerminationReason string

const (
	TermStop           TerminationReason = "stop"
	TermMaxSteps       TerminationReason = "max_steps"
	TermLoopDetected   TerminationReason = "loop_detected"
	TermBudgetExceeded TerminationReason = "budget_exceeded"
	TermTimeout        TerminationReason = "timeout"
)

// EventKind 表示执行过程中的可观测事件类型。
type EventKind string

const (
	EventStepStart  EventKind = "step_start"
	EventToolStart  EventKind = "tool_start"
	EventToolDone   EventKind = "tool_done"
	EventLoopWarn   EventKind = "loop_warn"
	EventFinalReply EventKind = "final_reply"
)

// Event 用于向 CLI / UI / 日志推送 ReAct 中间过程，区分“思考与工具调用”与“最终答案”。
type Event struct {
	Kind       EventKind
	Step       int
	ToolCall   *llm.ToolCall
	ToolResult *tool.ExecutionResult
	Message    string
}

// Config 控制 ReAct 运行时的护栏参数。
type Config struct {
	Model          string
	SystemPrompt   string
	MaxSteps       int
	MaxTotalTokens int
	Timeout        time.Duration
	Temperature    *float64
	MaxContext     int
	OutputReserve  int
	OnEvent        func(Event)
}

// RunResult 返回最终回答与完整的执行元信息。
type RunResult struct {
	FinalAnswer       string
	Steps             int
	TotalUsage        llm.Usage
	TerminationReason TerminationReason
	Messages          []llm.Message
	Duration          time.Duration
}

// Agent 实现带护栏、并发工具执行与优雅收尾的 ReAct 运行时。
type Agent struct {
	client    *llm.Client
	registry  *tool.Registry
	executor  *tool.Executor
	assembler *memory.ContextAssembler
	cfg       Config
}

// New 创建 ReAct Agent 实例。
func New(client *llm.Client, reg *tool.Registry, executor *tool.Executor, cfg Config) *Agent {
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 8
	}
	if cfg.MaxTotalTokens <= 0 {
		cfg.MaxTotalTokens = 64000
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 120 * time.Second
	}
	if cfg.MaxContext <= 0 {
		cfg.MaxContext = 16384
	}
	if cfg.OutputReserve <= 0 {
		cfg.OutputReserve = 2048
	}
	if executor == nil {
		executor = tool.NewExecutor(reg, 4)
	}
	asm := memory.NewContextAssembler(memory.DefaultBudgetConfig(cfg.MaxContext, cfg.OutputReserve), nil)
	return &Agent{
		client:    client,
		registry:  reg,
		executor:  executor,
		assembler: asm,
		cfg:       cfg,
	}
}

func (a *Agent) emit(ev Event) {
	if a.cfg.OnEvent != nil {
		a.cfg.OnEvent(ev)
	}
}

// Run 执行完整的 ReAct 循环：Reason -> Act (parallel tools) -> Observe -> Repeat。
func (a *Agent) Run(ctx context.Context, userGoal string, priorHistory ...llm.Message) (RunResult, error) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()

	history := make([]llm.Message, 0, len(priorHistory)+1)
	history = append(history, priorHistory...)
	history = append(history, llm.Message{Role: llm.RoleUser, Content: userGoal})

	defs := a.registry.Definitions()
	toolDefTokens := estimateToolDefTokens(defs)
	detector := NewLoopDetector(8)
	loopWarned := false

	var (
		totalUsage llm.Usage
		steps      int
	)

	for step := 1; step <= a.cfg.MaxSteps; step++ {
		if err := ctx.Err(); err != nil {
			summary := a.gracefulWrapUp(ctx, history, totalUsage, "已达时间上限，请基于已有观察结果输出阶段性结论。")
			return RunResult{
				FinalAnswer:       summary,
				Steps:             steps,
				TotalUsage:        totalUsage,
				TerminationReason: TermTimeout,
				Messages:          history,
				Duration:          time.Since(start),
			}, nil
		}

		steps = step
		a.emit(Event{Kind: EventStepStart, Step: step, Message: fmt.Sprintf("Step %d/%d", step, a.cfg.MaxSteps)})

		assembled := a.assembler.Assemble(memory.AssembleInput{
			SystemPrompt:  a.cfg.SystemPrompt,
			History:       history,
			ToolDefTokens: toolDefTokens,
		})

		resp, err := a.client.Generate(ctx, llm.Request{
			Model:       a.cfg.Model,
			Messages:    assembled.Messages,
			Tools:       defs,
			Temperature: a.cfg.Temperature,
		})
		if err != nil {
			return RunResult{
				Steps:             steps,
				TotalUsage:        totalUsage,
				TerminationReason: TermTimeout,
				Messages:          history,
				Duration:          time.Since(start),
			}, err
		}

		addUsage(&totalUsage, resp.Usage)

		// 无工具调用：进入最终回答分支
		if resp.FinishReason != llm.FinishReasonToolCalls && len(resp.Message.ToolCalls) == 0 {
			history = append(history, resp.Message)
			a.emit(Event{Kind: EventFinalReply, Step: step, Message: resp.Message.Content})
			return RunResult{
				FinalAnswer:       resp.Message.Content,
				Steps:             steps,
				TotalUsage:        totalUsage,
				TerminationReason: TermStop,
				Messages:          history,
				Duration:          time.Since(start),
			}, nil
		}

		// 检查 Token 预算是否超限
		if totalUsage.TotalTokens >= a.cfg.MaxTotalTokens {
			history = append(history, resp.Message)
			summary := a.gracefulWrapUp(ctx, history, totalUsage, "Token 预算即将耗尽，请立刻停止调用工具并总结目前已知信息。")
			return RunResult{
				FinalAnswer:       summary,
				Steps:             steps,
				TotalUsage:        totalUsage,
				TerminationReason: TermBudgetExceeded,
				Messages:          history,
				Duration:          time.Since(start),
			}, nil
		}

		// 循环检测：首次命中注入警告给模型自纠；二次命中强制收尾熔断。
		hitLoop := false
		loopReason := ""
		for _, tc := range resp.Message.ToolCalls {
			if looped, rsn := detector.Record(tc.Function.Name, tc.Function.Arguments); looped {
				hitLoop = true
				loopReason = rsn
			}
		}

		if hitLoop {
			if loopWarned {
				a.emit(Event{Kind: EventLoopWarn, Step: step, Message: "二次检测到循环调用，触发熔断收尾：" + loopReason})
				summary := a.gracefulWrapUp(ctx, history, totalUsage, "检测到重复工具调用死循环，请立刻基于已有信息给出最佳总结，不要再请求工具。")
				return RunResult{
					FinalAnswer:       summary,
					Steps:             steps,
					TotalUsage:        totalUsage,
					TerminationReason: TermLoopDetected,
					Messages:          history,
					Duration:          time.Since(start),
				}, nil
			}
			loopWarned = true
			a.emit(Event{Kind: EventLoopWarn, Step: step, Message: "检测到循环调用，注入提示引导模型换思路：" + loopReason})
			history = append(history, resp.Message)
			for _, tc := range resp.Message.ToolCalls {
				history = append(history, llm.Message{
					Role:       llm.RoleTool,
					ToolCallID: tc.ID,
					Name:       tc.Function.Name,
					Content:    fmt.Sprintf("系统警告：%s。请勿重复完全相同的工具调用，请换用其他参数/思路，或直接基于已有结果回答用户。", loopReason),
				})
			}
			continue
		}

		// 正常记录 assistant(tool_calls) 并并发执行本轮所有 tool_calls
		history = append(history, resp.Message)
		for i := range resp.Message.ToolCalls {
			tc := resp.Message.ToolCalls[i]
			a.emit(Event{Kind: EventToolStart, Step: step, ToolCall: &tc})
		}

		execResults := a.executor.ExecuteBatch(ctx, resp.Message.ToolCalls)
		for i := range execResults {
			er := execResults[i]
			a.emit(Event{Kind: EventToolDone, Step: step, ToolResult: &er})
			history = append(history, llm.Message{
				Role:       llm.RoleTool,
				ToolCallID: er.ToolCallID,
				Name:       er.ToolName,
				Content:    er.Result.Content,
			})
		}
	}

	// 触达 max_steps：去掉 tools 定义做一次优雅总结收尾，而不是直接抛错。
	summary := a.gracefulWrapUp(ctx, history, totalUsage, "已达到最大执行步数上限，请勿再尝试调用工具，直接基于已有结果总结当前进展并回答用户。")
	return RunResult{
		FinalAnswer:       summary,
		Steps:             steps,
		TotalUsage:        totalUsage,
		TerminationReason: TermMaxSteps,
		Messages:          history,
		Duration:          time.Since(start),
	}, nil
}

// gracefulWrapUp 在触发步数/预算/循环熔断时，去掉 tools 再调用一次模型生成阶段性总结。
func (a *Agent) gracefulWrapUp(ctx context.Context, history []llm.Message, _ llm.Usage, hint string) string {
	// 若历史末尾有未配对的 assistant(tool_calls)，先补齐占位响应防止上游报 400。
	msgs := make([]llm.Message, len(history), len(history)+2)
	copy(msgs, history)
	if len(msgs) > 0 && msgs[len(msgs)-1].Role == llm.RoleAssistant && len(msgs[len(msgs)-1].ToolCalls) > 0 {
		for _, tc := range msgs[len(msgs)-1].ToolCalls {
			msgs = append(msgs, llm.Message{
				Role:       llm.RoleTool,
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
				Content:    "已熔断，未继续执行。",
			})
		}
	}
	msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: hint})

	wrapCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()

	assembled := a.assembler.Assemble(memory.AssembleInput{
		SystemPrompt: a.cfg.SystemPrompt,
		History:      msgs,
	})
	resp, err := a.client.Generate(wrapCtx, llm.Request{
		Model:    a.cfg.Model,
		Messages: assembled.Messages,
		// 刻意不传 Tools，强制模型直接生成文本收尾。
	})
	if err != nil {
		return "（执行已达到安全护栏上限，且生成总结时出错：" + err.Error() + "）"
	}
	return resp.Message.Content
}

func addUsage(dst *llm.Usage, src llm.Usage) {
	dst.PromptTokens += src.PromptTokens
	dst.CompletionTokens += src.CompletionTokens
	dst.TotalTokens += src.TotalTokens
	dst.CachedTokens += src.CachedTokens
}

func estimateToolDefTokens(defs []llm.ToolDefinition) int {
	if len(defs) == 0 {
		return 0
	}
	tc := memory.NewHeuristicTokenCounter()
	total := 0
	for _, d := range defs {
		total += 12 + tc.CountText(d.Function.Name) + tc.CountText(d.Function.Description) + tc.CountText(string(d.Function.Parameters))
	}
	return total
}

// ToolCallAccumulator 用于在 SSE 流式场景下按 index 拼接分片的 tool_calls delta。
type ToolCallAccumulator struct {
	slots map[int]*llm.ToolCall
}

// NewToolCallAccumulator 创建流式 ToolCall 拼接器。
func NewToolCallAccumulator() *ToolCallAccumulator {
	return &ToolCallAccumulator{slots: make(map[int]*llm.ToolCall)}
}

// Add 合并一条 delta 分片中的 ToolCalls。
func (a *ToolCallAccumulator) Add(deltas []llm.ToolCall) {
	for _, d := range deltas {
		slot, ok := a.slots[d.Index]
		if !ok {
			slot = &llm.ToolCall{Index: d.Index}
			a.slots[d.Index] = slot
		}
		if d.ID != "" {
			slot.ID = d.ID
		}
		if d.Type != "" {
			slot.Type = d.Type
		}
		if d.Function.Name != "" {
			slot.Function.Name += d.Function.Name
		}
		if d.Function.Arguments != "" {
			slot.Function.Arguments += d.Function.Arguments
		}
	}
}

// Build 按 index 升序返回拼接完成的 ToolCall 切片。
func (a *ToolCallAccumulator) Build() []llm.ToolCall {
	if len(a.slots) == 0 {
		return nil
	}
	indices := make([]int, 0, len(a.slots))
	for idx := range a.slots {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	out := make([]llm.ToolCall, 0, len(indices))
	for _, idx := range indices {
		out = append(out, *a.slots[idx])
	}
	return out
}

// FormatTraceLine 仅用于 CLI 演示的可读摘要。
func FormatTraceLine(ev Event) string {
	switch ev.Kind {
	case EventStepStart:
		return fmt.Sprintf("[%s]", ev.Message)
	case EventToolStart:
		return fmt.Sprintf("  -> 调用工具 %s(%s)", ev.ToolCall.Function.Name, strings.TrimSpace(ev.ToolCall.Function.Arguments))
	case EventToolDone:
		status := "OK"
		if ev.ToolResult.Result.IsError {
			status = "ERR"
		}
		return fmt.Sprintf("  <- [%s] %s: %s", status, ev.ToolResult.ToolName, ev.ToolResult.Result.Content)
	case EventLoopWarn:
		return fmt.Sprintf("  !! %s", ev.Message)
	default:
		return ev.Message
	}
}
