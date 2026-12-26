package obs

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// OpenTelemetry GenAI Semantic Conventions（2026-12 Development 规范）常用属性键。
const (
	AttrGenAIOperationName        = "gen_ai.operation.name"
	AttrGenAIProviderName         = "gen_ai.provider.name"
	AttrGenAIRequestModel         = "gen_ai.request.model"
	AttrGenAIInputTokens          = "gen_ai.usage.input_tokens"
	AttrGenAIOutputTokens         = "gen_ai.usage.output_tokens"
	AttrGenAICacheReadInputTokens = "gen_ai.usage.cache_read.input_tokens"
	AttrGenAIFinishReason         = "gen_ai.response.finish_reasons"
	AttrTTFTMs                    = "learn-agent-with-go.ttft_ms"
	AttrCostUSD                   = "learn-agent-with-go.cost_usd"
	AttrToolName                  = "tool.name"
	AttrTenantID                  = "tenant.id"

	// Deprecated: 请使用 AttrGenAIProviderName（gen_ai.provider.name）。
	AttrGenAISystem = AttrGenAIProviderName
	// Deprecated: 请使用 AttrGenAICacheReadInputTokens（gen_ai.usage.cache_read.input_tokens）。
	AttrGenAICachedTokens = AttrGenAICacheReadInputTokens
)

// Span 封装官方 OpenTelemetry trace.Span，自动对字符串属性与错误执行 PII 脱敏。
type Span struct {
	TraceID      string         `json:"trace_id"`
	SpanID       string         `json:"span_id"`
	ParentSpanID string         `json:"parent_span_id,omitempty"`
	Name         string         `json:"name"`
	StartTime    time.Time      `json:"start_time"`
	EndTime      time.Time      `json:"end_time"`
	DurationMs   int64          `json:"duration_ms"`
	Attributes   map[string]any `json:"attributes,omitempty"`
	Error        string         `json:"error,omitempty"`

	otelSpan trace.Span
	tracer   *Tracer
	once     *sync.Once
}

// SetAttribute 写入 Span 属性（字符串自动经过 PII 脱敏，同步写入底层 OTel Span）。
func (s *Span) SetAttribute(key string, val any) {
	if s == nil {
		return
	}
	if str, ok := val.(string); ok {
		val = RedactPII(str)
	}
	s.Attributes[key] = val
	if s.otelSpan != nil {
		s.otelSpan.SetAttributes(toOTelAttr(key, val))
	}
}

// RecordError 记录脱敏后的错误信息并标记 OTel Span 状态为 Error。
func (s *Span) RecordError(err error) {
	if s == nil || err == nil {
		return
	}
	msg := RedactPII(err.Error())
	s.Error = msg
	if s.otelSpan != nil {
		s.otelSpan.SetStatus(codes.Error, msg)
		s.otelSpan.RecordError(fmt.Errorf("%s", msg))
	}
}

// End 结束底层 OTel Span 并保存本地快照（幂等，只执行一次）。
func (s *Span) End() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		if s.otelSpan != nil {
			s.otelSpan.End()
		}
		s.EndTime = time.Now()
		s.DurationMs = s.EndTime.Sub(s.StartTime).Milliseconds()
		if s.tracer != nil {
			s.tracer.record(*s)
		}
	})
}

// Tracer 基于官方 OpenTelemetry Go SDK（sdktrace.TracerProvider）构建，支持 W3C Context 传播与 OTLP 扩展。
type Tracer struct {
	provider   *sdktrace.TracerProvider
	otelTracer trace.Tracer

	mu    sync.RWMutex
	spans []Span
}

// NewTracer 创建内置官方 OTel TracerProvider 的 Tracer。
func NewTracer(opts ...sdktrace.TracerProviderOption) *Tracer {
	tp := sdktrace.NewTracerProvider(opts...)
	return &Tracer{
		provider:   tp,
		otelTracer: tp.Tracer("learn-agent-with-go-final"),
	}
}

// Provider 返回底层官方 sdktrace.TracerProvider，便于挂载 OTLP Exporter 或优雅 Shutdown。
func (t *Tracer) Provider() *sdktrace.TracerProvider {
	return t.provider
}

// StartSpan 开启一个子 Span（自动复用/创建 W3C TraceID 与 SpanID）。
func (t *Tracer) StartSpan(ctx context.Context, name string) (context.Context, *Span) {
	parentSC := trace.SpanContextFromContext(ctx)
	var parentID string
	if parentSC.IsValid() {
		parentID = parentSC.SpanID().String()
	}

	ctx, otelSpan := t.otelTracer.Start(ctx, name)
	sc := otelSpan.SpanContext()

	sp := &Span{
		TraceID:      sc.TraceID().String(),
		SpanID:       sc.SpanID().String(),
		ParentSpanID: parentID,
		Name:         name,
		StartTime:    time.Now(),
		Attributes:   make(map[string]any),
		otelSpan:     otelSpan,
		tracer:       t,
		once:         &sync.Once{},
	}
	return ctx, sp
}

// TraceIDFromContext 从 context 的官方 OTel SpanContext 获取 TraceID，便于 slog 关联日志。
func TraceIDFromContext(ctx context.Context) string {
	sc := trace.SpanContextFromContext(ctx)
	if sc.IsValid() {
		return sc.TraceID().String()
	}
	return ""
}

func (t *Tracer) record(sp Span) {
	t.mu.Lock()
	defer t.mu.Unlock()
	cp := sp
	cp.Attributes = make(map[string]any, len(sp.Attributes))
	maps.Copy(cp.Attributes, sp.Attributes)
	cp.otelSpan = nil
	cp.tracer = nil
	t.spans = append(t.spans, cp)
}

// Spans 返回已结束 Span 的快照拷贝。
func (t *Tracer) Spans() []Span {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]Span, len(t.spans))
	copy(out, t.spans)
	return out
}

func toOTelAttr(key string, val any) attribute.KeyValue {
	switch v := val.(type) {
	case string:
		return attribute.String(key, v)
	case int:
		return attribute.Int(key, v)
	case int64:
		return attribute.Int64(key, v)
	case float64:
		return attribute.Float64(key, v)
	case bool:
		return attribute.Bool(key, v)
	default:
		return attribute.String(key, RedactPII(fmt.Sprint(v)))
	}
}

var (
	reEmail = regexp.MustCompile(`[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}`)
	rePhone = regexp.MustCompile(`\b1[3-9]\d{9}\b`)
	reKey   = regexp.MustCompile(`sk-[a-zA-Z0-9]{8,}`)
)

// RedactPII 脱敏常见的邮箱、手机号与 sk- API Key，防止敏感信息进入追踪平台或评估数据集。
func RedactPII(s string) string {
	s = reKey.ReplaceAllString(s, "sk-[REDACTED]")
	s = reEmail.ReplaceAllString(s, "[EMAIL_REDACTED]")
	s = rePhone.ReplaceAllString(s, "[PHONE_REDACTED]")
	return s
}
