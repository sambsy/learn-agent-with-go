package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"learn-agent-with-go/stage4/internal/llm"
)

// RiskLevel 定义工具的风险等级，用于审批（HITL）与权限策略分级。
type RiskLevel string

const (
	RiskRead        RiskLevel = "read"        // 只读、无副作用
	RiskWrite       RiskLevel = "write"       // 会产生外部/状态写入副作用，建议审批或幂等键保护
	RiskDestructive RiskLevel = "destructive" // 删除/转账等高危操作，必须强审批
)

// Result 是工具返回给 Agent 运行时的标准化结果。
// 业务错误应设为 IsError=true 并给出可纠错的提示文案，而不是直接中断整个 ReAct 循环。
type Result struct {
	Content   string
	IsError   bool
	Truncated bool
}

// Tool 定义所有本地工具与后续 MCP 工具适配器必须实现的统一契约。
type Tool interface {
	Name() string
	Description() string
	InputSchema() json.RawMessage
	RiskLevel() RiskLevel
	Execute(ctx context.Context, rawArgs json.RawMessage) Result
}

// FuncTool 是用闭包快速构建确定性工具的便捷封装。
type FuncTool struct {
	name        string
	description string
	schema      json.RawMessage
	risk        RiskLevel
	fn          func(ctx context.Context, rawArgs json.RawMessage) Result
}

// NewFuncTool 创建一个函数式 Tool。
func NewFuncTool(name, description string, inputSchema json.RawMessage, risk RiskLevel, fn func(ctx context.Context, rawArgs json.RawMessage) Result) *FuncTool {
	if risk == "" {
		risk = RiskRead
	}
	return &FuncTool{
		name:        name,
		description: description,
		schema:      inputSchema,
		risk:        risk,
		fn:          fn,
	}
}

func (f *FuncTool) Name() string                 { return f.name }
func (f *FuncTool) Description() string          { return f.description }
func (f *FuncTool) InputSchema() json.RawMessage { return f.schema }
func (f *FuncTool) RiskLevel() RiskLevel         { return f.risk }
func (f *FuncTool) Execute(ctx context.Context, rawArgs json.RawMessage) Result {
	return f.fn(ctx, rawArgs)
}

// Registry 维护已注册工具集合。
// Definitions() 始终按工具名字典序排序，保持请求前缀字节级稳定，利于 Prefix Caching 命中。
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

// NewRegistry 创建空工具注册表。
func NewRegistry() *Registry {
	return &Registry{
		tools: make(map[string]Tool),
	}
}

// Register 注册一个工具；重名时返回错误防止静默覆盖。
func (r *Registry) Register(t Tool) error {
	if t == nil {
		return fmt.Errorf("tool: cannot register nil tool")
	}
	if t.Name() == "" {
		return fmt.Errorf("tool: name cannot be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.tools[t.Name()]; exists {
		return fmt.Errorf("tool: duplicate tool name %q", t.Name())
	}
	r.tools[t.Name()] = t
	return nil
}

// MustRegister 注册工具，失败时 panic（适合程序启动期静态注册）。
func (r *Registry) MustRegister(t Tool) {
	if err := r.Register(t); err != nil {
		panic(err)
	}
}

// Get 按名称查找工具。
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// Definitions 导出确定性排序的工具定义列表，供 llm.Request.Tools 使用。
func (r *Registry) Definitions() []llm.ToolDefinition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		names = append(names, name)
	}
	sort.Strings(names)

	defs := make([]llm.ToolDefinition, 0, len(names))
	for _, name := range names {
		t := r.tools[name]
		params := t.InputSchema()
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		defs = append(defs, llm.ToolDefinition{
			Type: "function",
			Function: llm.FunctionSpec{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  params,
			},
		})
	}
	return defs
}
