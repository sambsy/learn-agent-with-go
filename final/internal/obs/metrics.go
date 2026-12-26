package obs

import (
	"bytes"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/expfmt"
)

// MetricsRegistry 基于官方 prometheus/client_golang 维护 AI Agent 核心业务指标。
// 使用独立 Registry 避免全局默认 Registry 在并发测试中重复注册 panic。
type MetricsRegistry struct {
	registry         *prometheus.Registry
	tokensTotal      *prometheus.CounterVec
	estimatedCostUSD *prometheus.CounterVec
	terminationTotal *prometheus.CounterVec
	toolCallsTotal   *prometheus.CounterVec
	agentRunsTotal   prometheus.Counter
	agentStepsTotal  prometheus.Counter
	breakerOpen      *prometheus.GaugeVec
}

// NewMetricsRegistry 创建官方 Prometheus 指标注册表。
func NewMetricsRegistry() *MetricsRegistry {
	reg := prometheus.NewRegistry()

	tokensTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "llm_tokens_total",
		Help: "Total LLM tokens consumed.",
	}, []string{"model", "type", "tenant"})

	estimatedCostUSD := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "llm_estimated_cost_usd_total",
		Help: "Estimated LLM cost in USD.",
	}, []string{"model", "tenant"})

	terminationTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "agent_termination_reason_total",
		Help: "Agent runs by business termination reason.",
	}, []string{"reason"})

	toolCallsTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tool_calls_total",
		Help: "Tool calls by name and status.",
	}, []string{"name", "status"})

	agentRunsTotal := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_runs_total",
		Help: "Total completed agent runs.",
	})

	agentStepsTotal := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "agent_steps_total",
		Help: "Total ReAct steps executed across runs.",
	})

	breakerOpen := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "circuit_breaker_open",
		Help: "1 if provider circuit breaker is open, 0 otherwise.",
	}, []string{"provider"})

	reg.MustRegister(
		tokensTotal,
		estimatedCostUSD,
		terminationTotal,
		toolCallsTotal,
		agentRunsTotal,
		agentStepsTotal,
		breakerOpen,
	)

	return &MetricsRegistry{
		registry:         reg,
		tokensTotal:      tokensTotal,
		estimatedCostUSD: estimatedCostUSD,
		terminationTotal: terminationTotal,
		toolCallsTotal:   toolCallsTotal,
		agentRunsTotal:   agentRunsTotal,
		agentStepsTotal:  agentStepsTotal,
		breakerOpen:      breakerOpen,
	}
}

func (m *MetricsRegistry) RecordTokens(model, tokenType, tenant string, count int) {
	if count <= 0 {
		return
	}
	m.tokensTotal.WithLabelValues(model, tokenType, tenant).Add(float64(count))
}

func (m *MetricsRegistry) RecordCost(model, tenant string, usd float64) {
	if usd <= 0 {
		return
	}
	m.estimatedCostUSD.WithLabelValues(model, tenant).Add(usd)
}

func (m *MetricsRegistry) RecordAgentRun(reason string, steps int) {
	m.agentRunsTotal.Inc()
	if steps > 0 {
		m.agentStepsTotal.Add(float64(steps))
	}
	m.terminationTotal.WithLabelValues(reason).Inc()
}

func (m *MetricsRegistry) RecordToolCall(toolName, status string) {
	m.toolCallsTotal.WithLabelValues(toolName, status).Inc()
}

func (m *MetricsRegistry) SetBreakerState(provider string, isOpen int) {
	m.breakerOpen.WithLabelValues(provider).Set(float64(isOpen))
}

// Handler 返回标准 promhttp.HandlerFor 处理器，支持内容协商与 OpenMetrics 格式。
func (m *MetricsRegistry) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// RenderPrometheus 使用 prometheus/common/expfmt 导出标准文本 exposition 格式。
func (m *MetricsRegistry) RenderPrometheus() string {
	mfs, err := m.registry.Gather()
	if err != nil {
		return ""
	}
	var buf bytes.Buffer
	enc := expfmt.NewEncoder(&buf, expfmt.NewFormat(expfmt.TypeTextPlain))
	for _, mf := range mfs {
		_ = enc.Encode(mf)
	}
	return buf.String()
}
