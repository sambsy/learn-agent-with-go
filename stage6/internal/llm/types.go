package llm

import (
	"context"
	"encoding/json"
	"iter"
	"time"
)

// Role 定义统一对话角色。
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// FinishReason 表示模型生成结束的原因。
type FinishReason string

const (
	FinishReasonStop          FinishReason = "stop"
	FinishReasonLength        FinishReason = "length"
	FinishReasonToolCalls     FinishReason = "tool_calls"
	FinishReasonContentFilter FinishReason = "content_filter"
)

// Message 是跨 Provider 的统一消息结构。
// ToolCalls / ToolCallID / Name 为 Stage 2 Tool Calling 预留。
type Message struct {
	Role       Role       `json:"role"`
	Content    string     `json:"content,omitempty"`
	Name       string     `json:"name,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// ToolCall 表示模型发起的一次工具调用意图（Stage 2 使用）。
type ToolCall struct {
	Index    int          `json:"index,omitempty"`
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function FunctionCall `json:"function"`
}

// FunctionCall 描述工具名与 JSON 参数字符串。
type FunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// ToolDefinition 描述向模型暴露的工具 Schema（Stage 2 使用）。
type ToolDefinition struct {
	Type     string       `json:"type"` // 通常为 "function"
	Function FunctionSpec `json:"function"`
}

// FunctionSpec 描述单个函数的元信息与参数 JSON Schema。
type FunctionSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ResponseFormat 为 Stage 1 结构化输出预留。
type ResponseFormat struct {
	Type       string          `json:"type"` // "text" | "json_object" | "json_schema"
	JSONSchema json.RawMessage `json:"json_schema,omitempty"`
}

// Request 是统一 LLM 请求结构。
type Request struct {
	Model          string           `json:"model,omitempty"`
	Messages       []Message        `json:"messages"`
	Temperature    *float64         `json:"temperature,omitempty"`
	TopP           *float64         `json:"top_p,omitempty"`
	MaxTokens      *int             `json:"max_tokens,omitempty"`
	Seed           *int             `json:"seed,omitempty"`
	Stop           []string         `json:"stop,omitempty"`
	ResponseFormat *ResponseFormat  `json:"response_format,omitempty"`
	Tools          []ToolDefinition `json:"tools,omitempty"`
	ToolChoice     any              `json:"tool_choice,omitempty"`
}

// Usage 记录单次调用的 Token 消耗。
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	CachedTokens     int `json:"cached_tokens,omitempty"`
}

// Response 是统一同步响应结构。
type Response struct {
	Message      Message       `json:"message"`
	FinishReason FinishReason  `json:"finish_reason,omitempty"`
	Usage        Usage         `json:"usage"`
	Model        string        `json:"model,omitempty"`
	Latency      time.Duration `json:"latency"`
	TTFT         time.Duration `json:"ttft,omitempty"`
	RawRequestID string        `json:"raw_request_id,omitempty"`
}

// StreamEventType 区分流式事件类型。
type StreamEventType string

const (
	StreamEventDelta    StreamEventType = "delta"
	StreamEventToolCall StreamEventType = "tool_call"
	StreamEventUsage    StreamEventType = "usage"
	StreamEventDone     StreamEventType = "done"
)

// StreamEvent 表示 SSE 流解析出的单个标准化事件。
type StreamEvent struct {
	Type           StreamEventType
	TextDelta      string
	ToolCallDeltas []ToolCall
	FinishReason   FinishReason
	Usage          *Usage
	Model          string
	RawRequestID   string
	TTFT           time.Duration
	Latency        time.Duration
}

// Provider 定义底层模型厂商适配器必须实现的最小接口。
// Stream 使用 Go 1.23+ iter.Seq2：在调用方 goroutine 同步拉取，
// 调用方 break 或 ctx 取消时立即关闭响应体，避免 goroutine 泄漏。
type Provider interface {
	Name() string
	Generate(ctx context.Context, req Request) (Response, error)
	Stream(ctx context.Context, req Request) iter.Seq2[StreamEvent, error]
}
