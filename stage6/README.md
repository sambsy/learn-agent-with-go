# Stage 6：可观测性、评估与 HTTP 服务

对应学习指南：[../docs/stage-6-prod-eval-otel.md](../docs/stage-6-prod-eval-otel.md)

独立的 Go Module（`learn-agent-with-go/stage6`）。在前一阶段的基础上新增 `obs`、`eval` 和 `server` 三个包，把前面几个阶段的能力组合成一个可以运行的服务。

## 目录结构

```text
stage6/
├── go.mod
├── README.md
├── cmd/agent/main.go               # CLI：eval（评估基线）和 serve（HTTP/SSE 服务）
└── internal/
    ├── config/ llm/ memory/ schema/ tool/ agent/ rag/ longmem/ mcp/ sandbox/ workflow/
    ├── obs/
    │   ├── tracer.go               # Span 追踪和 PII / API Key 脱敏
    │   ├── metrics.go              # Prometheus 文本格式指标
    │   ├── resilience.go           # CircuitBreaker、FallbackProvider、CostTracker
    │   └── obs_test.go
    ├── eval/
    │   ├── eval.go                 # L1 断言 + L2 工具轨迹 + L3 LLM Judge
    │   └── eval_test.go
    └── server/
        ├── server.go               # /healthz、/metrics、/v1/chat/stream
        └── server_test.go
```

## 整体结构

```mermaid
flowchart TB
    Client["Web / CLI / App"] --> GW["server.Server (/v1/chat/stream)"]
    GW --> Auth["鉴权 + panic 恢复 + 租户预算检查"]
    Auth --> Trace["obs.Tracer (Span + RedactPII)"]
    Auth --> CB["FallbackProvider + CircuitBreaker"]
    CB --> LLM["llm.Client.Stream（r.Context() 取消传播）"]
    GW --> Metrics["obs.MetricsRegistry (/metrics)"]
    Eval["eval.Run"] --> Agent["ReAct Agent"]
```

## 实现说明

### Trace 与脱敏

`obs.Tracer` 通过 `context.Context` 传递父子 Span 和 trace ID。属性名参考 OpenTelemetry GenAI 语义约定，比如 `gen_ai.request.model`、`gen_ai.usage.input_tokens`、`gen_ai.usage.output_tokens`，另外记录了 `ttft_ms` 和 `cost_usd`。

写入 Span 属性前，字符串和错误信息会先经过 `RedactPII`，把邮箱、手机号和 `sk-` 开头的密钥替换掉。接口是零依赖的简化实现，接上官方 OTel SDK 时可以保留这层脱敏再做导出。

### 为什么需要业务指标

SSE 一旦写出响应头，后续即使模型超时或工具失败，HTTP 状态码也不会变。所以除了请求数和延迟，还需要看业务指标：

- `agent_termination_reason_total`：`stop`、`max_steps`、`loop_detected`、`budget_exceeded` 等终止原因的数量。
- `llm_tokens_total`、`llm_estimated_cost_usd_total`：Token 和估算成本。
- `tool_calls_total`、`agent_steps_total`：工具调用次数和步数分布。
- `circuit_breaker_open`：熔断状态。

### 熔断、降级和预算

`CircuitBreaker` 有 `closed`、`open`、`half_open` 三个状态。连续失败达到阈值后打开，请求直接失败；冷却时间过后进入 half_open，放行探测请求，成功则回到 closed。

`FallbackProvider` 在主 Provider 失败或熔断时切换到备用 Provider。流式调用只在还没有产出任何 chunk 时切换；一旦开始输出，后续错误直接返回。

`CostTracker` 分别统计普通输入、缓存命中输入和输出的费用，超过租户预算后拦截新请求。

### 三层评估

`eval.Run` 按成本从低到高检查：

1. L1 确定性断言：`MustContain` / `MustNotContain`，不额外调用模型。
2. L2 工具轨迹：检查 `ExpectedTools` 是否被调用，防止 Agent 没查工具却碰巧答对。
3. L3 LLM Judge：可选，按 Rubric 给开放式回答打分。

汇总结果包括 `PassRate`、`AvgSteps` 和 `TotalTokens`，修改 Prompt、模型或工具后可以拿同一套用例做对比。

### HTTP / SSE 服务

`server.Server` 提供：

- `GET /healthz`
- `GET /metrics`
- `POST /v1/chat/stream`

SSE 响应设置了 `Content-Type: text/event-stream`、`Cache-Control: no-cache` 和 `X-Accel-Buffering: no`，并先发送一条 `: keep-alive` 心跳。下游调用使用 `r.Context()`，客户端断开时上游请求也会取消。

服务入口在 `main.go` 里监听 `SIGINT` 和 `SIGTERM`，收到信号后调用 `httpSrv.Shutdown` 等待进行中的请求结束。

## 运行与测试

```bash
cd stage6

go test -race -v ./...

# 运行评估基线，读取 ../.env
go run ./cmd/agent -mode=eval

# 启动 HTTP/SSE 服务
go run ./cmd/agent -mode=serve -addr=:8080 -budget-usd=1.0
```

## 相关知识点

| 主题 | 说明 | 代码位置 |
| :--- | :--- | :--- |
| Trace 与脱敏 | 通过 context 传递 Span，写入属性前替换敏感信息 | `obs/tracer.go` |
| 业务指标 | 终止原因、Token、成本、工具调用和熔断状态 | `obs/metrics.go` |
| 熔断器 | closed -> open -> half_open | `obs/resilience.go` |
| 流式降级 | 仅在首包前允许切换 Provider | `obs/resilience.go` |
| 评估分层 | L1 断言、L2 轨迹、L3 Judge | `eval/eval.go` |
| SSE 服务 | 取消传播、关闭代理缓冲、优雅停机 | `server/server.go` |

完整概念和练习见：[../docs/stage-6-prod-eval-otel.md](../docs/stage-6-prod-eval-otel.md)。
