package obs

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// MetricsRegistry 收集面向 AI Agent 的核心业务指标并导出 Prometheus 文本格式。
type MetricsRegistry struct {
	mu                sync.RWMutex
	tokensTotal       map[string]int64
	terminationTotal  map[string]int64
	toolCallsTotal    map[string]int64
	estimatedCostUSD  map[string]float64
	totalRuns         int64
	totalSteps        int64
	breakerOpenStates map[string]int64
}

// NewMetricsRegistry 创建指标注册表。
func NewMetricsRegistry() *MetricsRegistry {
	return &MetricsRegistry{
		tokensTotal:       make(map[string]int64),
		terminationTotal:  make(map[string]int64),
		toolCallsTotal:    make(map[string]int64),
		estimatedCostUSD:  make(map[string]float64),
		breakerOpenStates: make(map[string]int64),
	}
}

func (m *MetricsRegistry) RecordTokens(model, tokenType, tenant string, count int) {
	if count <= 0 {
		return
	}
	key := fmt.Sprintf(`model=%q,type=%q,tenant=%q`, model, tokenType, tenant)
	m.mu.Lock()
	m.tokensTotal[key] += int64(count)
	m.mu.Unlock()
}

func (m *MetricsRegistry) RecordCost(model, tenant string, usd float64) {
	if usd <= 0 {
		return
	}
	key := fmt.Sprintf(`model=%q,tenant=%q`, model, tenant)
	m.mu.Lock()
	m.estimatedCostUSD[key] += usd
	m.mu.Unlock()
}

func (m *MetricsRegistry) RecordAgentRun(reason string, steps int) {
	m.mu.Lock()
	m.totalRuns++
	m.totalSteps += int64(steps)
	m.terminationTotal[fmt.Sprintf(`reason=%q`, reason)]++
	m.mu.Unlock()
}

func (m *MetricsRegistry) RecordToolCall(toolName, status string) {
	key := fmt.Sprintf(`name=%q,status=%q`, toolName, status)
	m.mu.Lock()
	m.toolCallsTotal[key]++
	m.mu.Unlock()
}

func (m *MetricsRegistry) SetBreakerState(provider string, isOpen int) {
	m.mu.Lock()
	m.breakerOpenStates[fmt.Sprintf(`provider=%q`, provider)] = int64(isOpen)
	m.mu.Unlock()
}

// RenderPrometheus 输出标准 Prometheus 文本 exposition 格式（供 GET /metrics 直接返回）。
func (m *MetricsRegistry) RenderPrometheus() string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var b strings.Builder
	b.WriteString("# HELP llm_tokens_total Total LLM tokens consumed.\n# TYPE llm_tokens_total counter\n")
	writeSortedInt(&b, "llm_tokens_total", m.tokensTotal)

	b.WriteString("# HELP llm_estimated_cost_usd_total Estimated LLM cost in USD.\n# TYPE llm_estimated_cost_usd_total counter\n")
	writeSortedFloat(&b, "llm_estimated_cost_usd_total", m.estimatedCostUSD)

	b.WriteString("# HELP agent_termination_reason_total Agent runs by business termination reason.\n# TYPE agent_termination_reason_total counter\n")
	writeSortedInt(&b, "agent_termination_reason_total", m.terminationTotal)

	b.WriteString("# HELP tool_calls_total Tool calls by name and status.\n# TYPE tool_calls_total counter\n")
	writeSortedInt(&b, "tool_calls_total", m.toolCallsTotal)

	b.WriteString("# HELP agent_runs_total Total completed agent runs.\n# TYPE agent_runs_total counter\n")
	fmt.Fprintf(&b, "agent_runs_total %d\n", m.totalRuns)

	b.WriteString("# HELP agent_steps_total Total ReAct steps executed across runs.\n# TYPE agent_steps_total counter\n")
	fmt.Fprintf(&b, "agent_steps_total %d\n", m.totalSteps)

	b.WriteString("# HELP circuit_breaker_open 1 if provider circuit breaker is open, 0 otherwise.\n# TYPE circuit_breaker_open gauge\n")
	writeSortedInt(&b, "circuit_breaker_open", m.breakerOpenStates)

	return b.String()
}

func writeSortedInt(b *strings.Builder, metric string, data map[string]int64) {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(b, "%s{%s} %d\n", metric, k, data[k])
	}
}

func writeSortedFloat(b *strings.Builder, metric string, data map[string]float64) {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(b, "%s{%s} %.6f\n", metric, k, data[k])
	}
}
