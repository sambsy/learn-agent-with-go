package obs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"maps"
	"regexp"
	"sync"
	"time"
)

// OpenTelemetry GenAI Semantic Conventions 常用属性键。
const (
	AttrGenAISystem       = "gen_ai.system"
	AttrGenAIRequestModel = "gen_ai.request.model"
	AttrGenAIInputTokens  = "gen_ai.usage.input_tokens"
	AttrGenAIOutputTokens = "gen_ai.usage.output_tokens"
	AttrGenAICachedTokens = "gen_ai.usage.cached_tokens"
	AttrGenAIFinishReason = "gen_ai.response.finish_reasons"
	AttrTTFTMs            = "learn-agent-with-go.ttft_ms"
	AttrCostUSD           = "learn-agent-with-go.cost_usd"
	AttrToolName          = "tool.name"
	AttrTenantID          = "tenant.id"
)

// Span 记录单次操作的链路追踪跨度，支持父子 Span 透传与 PII 脱敏。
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

	tracer *Tracer
	once   *sync.Once
}

type spanCtxKey struct{}

// SetAttribute 写入 Span 属性（字符串自动经过 PII 脱敏）。
func (s *Span) SetAttribute(key string, val any) {
	if s == nil {
		return
	}
	if str, ok := val.(string); ok {
		val = RedactPII(str)
	}
	s.Attributes[key] = val
}

// RecordError 记录错误信息。
func (s *Span) RecordError(err error) {
	if s == nil || err == nil {
		return
	}
	s.Error = RedactPII(err.Error())
}

// End 结束 Span 并上报给 Tracer（幂等，只上报一次）。
func (s *Span) End() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		s.EndTime = time.Now()
		s.DurationMs = s.EndTime.Sub(s.StartTime).Milliseconds()
		if s.tracer != nil {
			s.tracer.record(*s)
		}
	})
}

// Tracer 是零依赖的 OTel 风格内存链路追踪器。
type Tracer struct {
	mu    sync.RWMutex
	spans []Span
}

// NewTracer 创建 Tracer。
func NewTracer() *Tracer {
	return &Tracer{}
}

// StartSpan 开启一个子 Span（若 ctx 中无父 Span 则生成新 TraceID）。
func (t *Tracer) StartSpan(ctx context.Context, name string) (context.Context, *Span) {
	var traceID, parentID string
	if parent, ok := ctx.Value(spanCtxKey{}).(*Span); ok && parent != nil {
		traceID = parent.TraceID
		parentID = parent.SpanID
	} else {
		traceID = randomHex(16)
	}
	sp := &Span{
		TraceID:      traceID,
		SpanID:       randomHex(8),
		ParentSpanID: parentID,
		Name:         name,
		StartTime:    time.Now(),
		Attributes:   make(map[string]any),
		tracer:       t,
		once:         &sync.Once{},
	}
	return context.WithValue(ctx, spanCtxKey{}, sp), sp
}

// TraceIDFromContext 从 context 获取当前 TraceID，便于 slog 关联日志。
func TraceIDFromContext(ctx context.Context) string {
	if sp, ok := ctx.Value(spanCtxKey{}).(*Span); ok && sp != nil {
		return sp.TraceID
	}
	return ""
}

func (t *Tracer) record(sp Span) {
	t.mu.Lock()
	defer t.mu.Unlock()
	cp := sp
	cp.Attributes = make(map[string]any, len(sp.Attributes))
	maps.Copy(cp.Attributes, sp.Attributes)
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

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
