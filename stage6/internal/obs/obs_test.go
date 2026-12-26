package obs

import (
	"context"
	"errors"
	"iter"
	"strings"
	"testing"
	"time"

	"learn-agent-with-go/stage6/internal/llm"
)

type stubProvider struct {
	name string
	err  error
	text string
}

func (s *stubProvider) Name() string { return s.name }
func (s *stubProvider) Generate(_ context.Context, _ llm.Request) (llm.Response, error) {
	if s.err != nil {
		return llm.Response{}, s.err
	}
	return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: s.text}, FinishReason: llm.FinishReasonStop}, nil
}
func (s *stubProvider) Stream(_ context.Context, _ llm.Request) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		if s.err != nil {
			yield(llm.StreamEvent{}, s.err)
			return
		}
		yield(llm.StreamEvent{Type: llm.StreamEventDelta, TextDelta: s.text}, nil)
		yield(llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: llm.FinishReasonStop}, nil)
	}
}

func TestTracerParentChildAndPIIRedaction(t *testing.T) {
	tr := NewTracer()
	ctx, root := tr.StartSpan(context.Background(), "agent.run")
	root.SetAttribute("user_input", "联系我 user@example.com 或 13812345678，key=sk-1234567890abcdef")

	childCtx, child := tr.StartSpan(ctx, "llm.generate")
	child.SetAttribute(AttrGenAIRequestModel, "deepseek-flash")
	if TraceIDFromContext(childCtx) != root.TraceID {
		t.Fatal("child span must inherit root trace id")
	}
	child.End()
	root.End()

	spans := tr.Spans()
	if len(spans) != 2 || spans[0].ParentSpanID != root.SpanID {
		t.Fatalf("unexpected span tree: %+v", spans)
	}
	sanitized := spans[1].Attributes["user_input"].(string)
	if strings.Contains(sanitized, "user@example.com") || strings.Contains(sanitized, "13812345678") || strings.Contains(sanitized, "1234567890") {
		t.Fatalf("PII not redacted: %q", sanitized)
	}
}

func TestCircuitBreakerFallbackAndBudget(t *testing.T) {
	now := time.Now()
	cb := NewCircuitBreaker(2, 10*time.Second)
	cb.nowFn = func() time.Time { return now }

	primary := &stubProvider{name: "primary", err: &llm.APIError{StatusCode: 503, Retryable: true, Message: "down"}}
	backup := &stubProvider{name: "backup", text: "from-backup"}
	metrics := NewMetricsRegistry()
	fp := NewFallbackProvider(primary, backup, cb, metrics)

	for i := 0; i < 2; i++ {
		resp, err := fp.Generate(context.Background(), llm.Request{})
		if err != nil || resp.Message.Content != "from-backup" {
			t.Fatalf("expected fallback response, got resp=%+v err=%v", resp, err)
		}
	}
	if cb.State() != BreakerOpen {
		t.Fatalf("expected breaker open after 2 failures, got %s", cb.State())
	}

	prom := metrics.RenderPrometheus()
	if !strings.Contains(prom, `circuit_breaker_open{provider="primary"} 1`) {
		t.Fatalf("expected open breaker metric, got:\n%s", prom)
	}

	// 成本预算硬熔断
	ct := NewCostTracker(map[string]ModelPrice{
		"deepseek-flash": {InputPer1M: 0.30, CachedInput1M: 0.006, OutputPer1M: 1.20},
	})
	ct.SetBudget("tenant_a", 0.001)
	ct.Record("tenant_a", "deepseek-flash", llm.Usage{PromptTokens: 1000, CompletionTokens: 1000, TotalTokens: 2000})
	if err := ct.CheckBudget("tenant_a"); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded, got %v", err)
	}
}
