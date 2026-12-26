package schema

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"learn-agent-with-go/final/internal/llm"
)

// Schema 定义 JSON Schema 结构，底层校验委托给 github.com/santhosh-tekuri/jsonschema/v5，
// 完整支持 JSON Schema Draft 4/6/7/2019-09/2020-12（含 oneOf/anyOf/$ref/pattern/format 等）。
type Schema struct {
	Type                 string             `json:"type,omitempty"`
	Description          string             `json:"description,omitempty"`
	Properties           map[string]*Schema `json:"properties,omitempty"`
	Required             []string           `json:"required,omitempty"`
	AdditionalProperties *bool              `json:"additionalProperties,omitempty"`
	Enum                 []any              `json:"enum,omitempty"`
	Minimum              *float64           `json:"minimum,omitempty"`
	Maximum              *float64           `json:"maximum,omitempty"`
	MinLength            *int               `json:"minLength,omitempty"`
	MaxLength            *int               `json:"maxLength,omitempty"`
	Pattern              string             `json:"pattern,omitempty"`
	Format               string             `json:"format,omitempty"`
	Items                *Schema            `json:"items,omitempty"`
	MinItems             *int               `json:"minItems,omitempty"`
	MaxItems             *int               `json:"maxItems,omitempty"`
	UniqueItems          *bool              `json:"uniqueItems,omitempty"`
}

// RawJSON 将 Schema 序列化为 json.RawMessage，便于放入 llm.ResponseFormat。
func (s *Schema) RawJSON() (json.RawMessage, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("schema: marshal: %w", err)
	}
	return b, nil
}

// StripCodeFence 兼容剥离 LLM 常见输出的 ```json ... ``` 或 ``` ... ``` 代码围栏。
func StripCodeFence(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	nl := strings.IndexByte(s, '\n')
	if nl == -1 {
		return s
	}
	body := s[nl+1:]
	if idx := strings.LastIndex(body, "```"); idx != -1 {
		body = body[:idx]
	}
	return strings.TrimSpace(body)
}

// Validate 使用 jsonschema/v5 校验原始 JSON 字节是否满足 Schema 约束，同时拒绝尾随垃圾字符。
func (s *Schema) Validate(raw string) error {
	cleaned := StripCodeFence(raw)
	dec := json.NewDecoder(strings.NewReader(cleaned))
	dec.UseNumber()

	var value any
	if err := dec.Decode(&value); err != nil {
		return fmt.Errorf("invalid JSON syntax: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("invalid JSON: unexpected trailing content after JSON value")
	}

	rawSchema, err := s.RawJSON()
	if err != nil {
		return err
	}
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat = true
	if err := compiler.AddResource("schema.json", strings.NewReader(string(rawSchema))); err != nil {
		return fmt.Errorf("schema: add resource: %w", err)
	}
	compiled, err := compiler.Compile("schema.json")
	if err != nil {
		return fmt.Errorf("schema: compile: %w", err)
	}
	if err := compiled.Validate(value); err != nil {
		return err
	}
	return nil
}

// DecodeAndValidate 执行三步严格解析：
// 1. 剥离 Markdown 代码围栏
// 2. 用 jsonschema/v5 校验（捕获 Go struct 零值掩盖必填缺失的问题）
// 3. DisallowUnknownFields + 检查尾随垃圾字符，解码为强类型 T
func DecodeAndValidate[T any](raw string, s *Schema) (T, error) {
	var zero T
	cleaned := StripCodeFence(raw)
	if s != nil {
		if err := s.Validate(cleaned); err != nil {
			return zero, err
		}
	}

	dec := json.NewDecoder(strings.NewReader(cleaned))
	dec.DisallowUnknownFields()

	var out T
	if err := dec.Decode(&out); err != nil {
		return zero, fmt.Errorf("strict decode failed: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return zero, errors.New("strict decode failed: unexpected trailing content")
	}
	return out, nil
}

// StructuredOptions 控制 GenerateStructured 的自修复行为。
type StructuredOptions struct {
	MaxRepairs        int
	UseJSONObjectMode bool
	CustomValidate    func(raw string) error
}

// StructuredResult 返回强类型解析结果及重试元信息。
type StructuredResult[T any] struct {
	Value    T
	Raw      string
	Attempts int
	Usage    llm.Usage
}

// GenerateStructured 发起结构化输出请求并在格式/校验失败时执行有限次数的 Repair Loop。
// 关键护栏：当 finish_reason == length（输出截断）时立刻停止重试，避免无效烧钱。
func GenerateStructured[T any](ctx context.Context, client *llm.Client, req llm.Request, s *Schema, opts StructuredOptions) (StructuredResult[T], error) {
	var zero StructuredResult[T]
	if opts.MaxRepairs < 0 {
		opts.MaxRepairs = 0
	}

	if opts.UseJSONObjectMode && req.ResponseFormat == nil {
		req.ResponseFormat = &llm.ResponseFormat{Type: "json_object"}
	}

	if s != nil {
		rawSchema, err := s.RawJSON()
		if err != nil {
			return zero, err
		}
		msgs := make([]llm.Message, len(req.Messages), len(req.Messages)+1)
		copy(msgs, req.Messages)
		msgs = append(msgs, llm.Message{
			Role:    llm.RoleSystem,
			Content: "请严格输出符合以下 JSON Schema 的合法 JSON 对象，不要包含任何多余解释文字：\n" + string(rawSchema),
		})
		req.Messages = msgs
	}

	var totalUsage llm.Usage
	var lastErr error

	for attempt := 0; attempt <= opts.MaxRepairs; attempt++ {
		resp, err := client.Generate(ctx, req)
		if err != nil {
			return zero, err
		}
		totalUsage.PromptTokens += resp.Usage.PromptTokens
		totalUsage.CompletionTokens += resp.Usage.CompletionTokens
		totalUsage.TotalTokens += resp.Usage.TotalTokens
		totalUsage.CachedTokens += resp.Usage.CachedTokens

		if resp.FinishReason == llm.FinishReasonLength {
			return zero, fmt.Errorf("schema: output truncated (finish_reason=length); increase max_tokens or simplify prompt")
		}

		val, decodeErr := DecodeAndValidate[T](resp.Message.Content, s)
		if decodeErr == nil && opts.CustomValidate != nil {
			decodeErr = opts.CustomValidate(StripCodeFence(resp.Message.Content))
		}
		if decodeErr == nil {
			return StructuredResult[T]{
				Value:    val,
				Raw:      StripCodeFence(resp.Message.Content),
				Attempts: attempt + 1,
				Usage:    totalUsage,
			}, nil
		}

		lastErr = decodeErr
		if attempt == opts.MaxRepairs {
			break
		}

		req.Messages = append(req.Messages,
			llm.Message{Role: llm.RoleAssistant, Content: resp.Message.Content},
			llm.Message{
				Role: llm.RoleUser,
				Content: fmt.Sprintf(
					"你刚才的输出未通过校验，错误信息为：%v。\n请仅修正问题并重新输出严格符合 JSON Schema 的 JSON，不要输出其他说明。",
					decodeErr,
				),
			},
		)
	}

	return zero, fmt.Errorf("schema: failed after %d attempt(s): %w", opts.MaxRepairs+1, lastErr)
}
