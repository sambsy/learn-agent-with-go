package schema

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"learn-agent-with-go/stage6/internal/llm"
)

// Schema 是面向 Stage 1 的轻量级 JSON Schema（无第三方依赖），
// 覆盖核心约束关键字：type / properties / required / additionalProperties /
// enum / minimum / maximum / minLength / maxLength / items / minItems / maxItems。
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
	Items                *Schema            `json:"items,omitempty"`
	MinItems             *int               `json:"minItems,omitempty"`
	MaxItems             *int               `json:"maxItems,omitempty"`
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
	// 跳过首行语言标记（如 ```json）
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

// Validate 校验原始 JSON 字节是否满足 Schema 约束，同时拒绝尾随垃圾字符。
func (s *Schema) Validate(raw string) error {
	cleaned := StripCodeFence(raw)
	dec := json.NewDecoder(strings.NewReader(cleaned))
	dec.UseNumber()

	var value any
	if err := dec.Decode(&value); err != nil {
		return fmt.Errorf("invalid JSON syntax: %w", err)
	}
	// 确保 JSON 之后没有夹带多余解释文本（trailing garbage）。
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("invalid JSON: unexpected trailing content after JSON value")
	}
	return validateValue("$", value, s)
}

func validateValue(path string, val any, s *Schema) error {
	if s == nil {
		return nil
	}

	if len(s.Enum) > 0 {
		matched := false
		for _, allowed := range s.Enum {
			if jsonEqual(val, allowed) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s: value %v is not in enum %v", path, val, s.Enum)
		}
	}

	switch s.Type {
	case "":
		return nil
	case "object":
		obj, ok := val.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: expected object, got %T", path, val)
		}
		for _, reqKey := range s.Required {
			if _, exists := obj[reqKey]; !exists {
				return fmt.Errorf("%s: missing required field %q", path, reqKey)
			}
		}
		allowAdditional := true
		if s.AdditionalProperties != nil {
			allowAdditional = *s.AdditionalProperties
		}
		for k, v := range obj {
			propSchema, defined := s.Properties[k]
			if !defined {
				if !allowAdditional {
					return fmt.Errorf("%s: unexpected additional field %q", path, k)
				}
				continue
			}
			if err := validateValue(path+"."+k, v, propSchema); err != nil {
				return err
			}
		}
	case "array":
		arr, ok := val.([]any)
		if !ok {
			return fmt.Errorf("%s: expected array, got %T", path, val)
		}
		if s.MinItems != nil && len(arr) < *s.MinItems {
			return fmt.Errorf("%s: array length %d < minItems %d", path, len(arr), *s.MinItems)
		}
		if s.MaxItems != nil && len(arr) > *s.MaxItems {
			return fmt.Errorf("%s: array length %d > maxItems %d", path, len(arr), *s.MaxItems)
		}
		for i, item := range arr {
			if err := validateValue(fmt.Sprintf("%s[%d]", path, i), item, s.Items); err != nil {
				return err
			}
		}
	case "string":
		str, ok := val.(string)
		if !ok {
			return fmt.Errorf("%s: expected string, got %T", path, val)
		}
		runeLen := len([]rune(str))
		if s.MinLength != nil && runeLen < *s.MinLength {
			return fmt.Errorf("%s: string length %d < minLength %d", path, runeLen, *s.MinLength)
		}
		if s.MaxLength != nil && runeLen > *s.MaxLength {
			return fmt.Errorf("%s: string length %d > maxLength %d", path, runeLen, *s.MaxLength)
		}
	case "number", "integer":
		f, isInt, ok := parseNumber(val)
		if !ok {
			return fmt.Errorf("%s: expected %s, got %T", path, s.Type, val)
		}
		if s.Type == "integer" && !isInt {
			return fmt.Errorf("%s: expected integer, got %v", path, val)
		}
		if s.Minimum != nil && f < *s.Minimum {
			return fmt.Errorf("%s: value %v < minimum %v", path, f, *s.Minimum)
		}
		if s.Maximum != nil && f > *s.Maximum {
			return fmt.Errorf("%s: value %v > maximum %v", path, f, *s.Maximum)
		}
	case "boolean":
		if _, ok := val.(bool); !ok {
			return fmt.Errorf("%s: expected boolean, got %T", path, val)
		}
	case "null":
		if val != nil {
			return fmt.Errorf("%s: expected null, got %T", path, val)
		}
	default:
		return fmt.Errorf("%s: unsupported schema type %q", path, s.Type)
	}
	return nil
}

func parseNumber(v any) (float64, bool, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		if err != nil {
			return 0, false, false
		}
		_, errInt := n.Int64()
		isInt := errInt == nil && !strings.ContainsAny(n.String(), ".eE")
		if !isInt {
			isInt = math.Trunc(f) == f
		}
		return f, isInt, true
	case float64:
		return n, math.Trunc(n) == n, true
	default:
		return 0, false, false
	}
}

func jsonEqual(a, b any) bool {
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ab, bb)
}

// DecodeAndValidate 执行三步严格解析：
// 1. 剥离 Markdown 代码围栏
// 2. 用 JSON Schema 校验（捕获 Go struct 零值掩盖必填缺失的问题）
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
	// MaxRepairs 最大自修复重试次数（不含首次调用；建议 1–2）。
	MaxRepairs int
	// UseJSONObjectMode 开启后请求设置 response_format: {"type":"json_object"}，兼容 DeepSeek / OpenAI 等。
	UseJSONObjectMode bool
	// CustomValidate 可选的业务语义校验（如“结束时间必须大于开始时间”）。
	CustomValidate func(raw string) error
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

	// 将 Schema 描述附在末尾，引导模型一次输出合规结构。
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

		// 输出因 max_tokens 被截断时，不能进入语法修复重试循环。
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

		// 将失败输出与精确报错回喂模型，触发自修复。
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
