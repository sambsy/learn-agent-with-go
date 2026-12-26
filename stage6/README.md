# Stage 6：可观测性、评估体系、安全与生产部署（独立模块）

本目录是一个**完全独立、零跨阶段依赖、零第三方依赖**的 Go Module（`module learn-agent-with-go/stage6`），对应学习指南 [../docs/stage-6-prod-eval-otel.md](../docs/stage-6-prod-eval-otel.md)。

## 1. 目录结构与增量说明

相对 Stage 5，本模块内置独立的 `config`、`llm`、`memory`、`schema`、`tool`、`agent`、`rag`、`longmem`、`mcp`、`sandbox`、`workflow` 副本（零跨目录 `import`），并新增 `internal/obs`、`internal/eval` 与 `internal/server` 三个生产级子包，形成完整的 **learn-agent-with-go 终态独立代码库**：

```text
stage6/
├── go.mod                          # 独立模块 learn-agent-with-go/stage6（go 1.24，零外部依赖）
├── README.md                       # 本文：实现级技术方案、设计原因与核心知识
├── cmd/agent/main.go               # CLI：eval（回归评估基线）与 serve（HTTP/SSE 生产网关）
└── internal/
    ├── config/ llm/ memory/ schema/ tool/ agent/ rag/ longmem/ mcp/ sandbox/ workflow/
    ├── obs/
    │   ├── tracer.go               # OTel GenAI 语义 Span 追踪 + PII/API Key 自动脱敏
    │   ├── metrics.go              # Prometheus 文本格式 MetricsRegistry
    │   ├── resilience.go           # 三态 CircuitBreaker、FallbackProvider、CostTracker 预算硬熔断
    │   └── obs_test.go             # 脱敏、熔断三态转换、Fallback 流式安全边界、预算熔断单测
    ├── eval/
    │   ├── eval.go                 # 三层评估金字塔：L1 断言 + L2 工具轨迹 + L3 LLM-as-a-Judge
    │   └── eval_test.go            # 多用例回归汇总、PassRate / AvgSteps / TotalTokens 单测
    └── server/
        ├── server.go               # HTTP/SSE 网关（/healthz, /metrics, /v1/chat/stream）
        └── server_test.go          # httptest.NewRecorder 验证 SSE 响应头、心跳与 /metrics 输出
```

## 2. 核心架构与数据流

```mermaid
flowchart TB
    Client["Web / CLI / App"] --> GW["server.Server (/v1/chat/stream)"]
    GW --> Auth["Auth + Panic Recover + Tenant Budget Check"]
    Auth --> Trace["obs.Tracer (OTel GenAI Spans + RedactPII)"]
    Auth --> CB["obs.FallbackProvider + CircuitBreaker"]
    CB --> LLM["llm.Client.Stream (r.Context() 取消传播)"]
    GW --> Metrics["obs.MetricsRegistry (/metrics Prometheus)"]
    Eval["eval.Run (L1 + L2 + L3 Judge)"] --> Agent["ReAct Agent"]
```

## 3. 详细技术方案与设计原因

### 3.1 OTel GenAI 语义追踪与 PII 脱敏（`internal/obs/tracer.go`）
- **方案**：通过 `context.Context` 透传父子 `Span` 与 `trace_id`，对齐 OpenTelemetry GenAI 语义属性键（`gen_ai.request.model`、`gen_ai.usage.input_tokens`、`gen_ai.usage.output_tokens`、`learn-agent-with-go.ttft_ms`、`learn-agent-with-go.cost_usd`）；所有字符串属性和错误信息写入前强制经过 `RedactPII`（脱敏邮箱、手机号、`sk-` 密钥）。
- **设计原因**：生产环境中绝不能把用户隐私数据（PII）或凭证原样上报给可观测平台；先用零依赖接口理解 Span 树与上下文传播，上线时可无缝替换为官方 `otel` SDK + Jaeger/Langfuse。

### 3.2 为什么不能只监控 HTTP 200？（`internal/obs/metrics.go`）
- **方案**：暴露 Prometheus 文本格式的业务指标：`agent_termination_reason_total`、`llm_tokens_total`、`llm_estimated_cost_usd_total`、`tool_calls_total`、`agent_steps_total` 与 `circuit_breaker_open`。
- **设计原因**：SSE 流一旦写出响应头，HTTP 状态码永远是 `200 OK`；中途模型超时、触发 `max_steps` 死循环熔断或工具全挂都不会体现在 HTTP 5xx 告警里。必须按**业务终态分布**和步数做 SLI/SLO 监控。

### 3.3 三态熔断、安全降级与预算硬熔断（`internal/obs/resilience.go`）
- **方案**：
  - `CircuitBreaker` 实现 `closed -> open -> half_open` 三态状态机，连续失败达阈值即快速失败，冷却期过后放行探测请求。
  - `FallbackProvider` 在主 Provider 可重试失败或熔断打开时自动切到备用 Provider；流式调用**仅在尚未吐出任何 chunk 前**允许切换。
  - `CostTracker` 按每百万 Token 单价（区分普通输入、`cached_tokens` 命中折扣价与输出）累计租户费用，超过 `budget-usd` 后拦截新请求。
- **设计原因**：避免单一模型厂商故障拖垮整体服务，或死循环/恶意刷量造成云账单失控。

### 3.4 三层评估金字塔（`internal/eval/eval.go`）
- **方案**：按成本从低到高分层：
  1. **L1 确定性断言**：`MustContain` / `MustNotContain`（零额外 LLM 成本，快且稳定）。
  2. **L2 轨迹评估（Trajectory）**：校验 `ExpectedTools` 是否按预期调用，防止 Agent 没查工具却“蒙对答案”。
  3. **L3 可选 `LLMJudge`**：按 Rubric 对开放式回答质量打分。
- **设计原因**：Agent 输出具有非确定性，修改 Prompt、切换模型或增删工具后必须运行 Golden Dataset 回归，同步对比 `PassRate`、`AvgSteps` 和 `TotalTokens`。

### 3.5 HTTP/SSE 生产网关细节（`internal/server/server.go`）
- **方案**：
  - 响应头显式设置 `Content-Type: text/event-stream`、`Cache-Control: no-cache`、`X-Accel-Buffering: no`，并在首帧发送 `: keep-alive\n\n` 心跳。
  - 直接将 `r.Context()` 作为下游 `llm.Client.Stream` 的根 `context`；网关内加 `recover` 防止单个请求 panic 崩溃整个进程；`main.go` 监听 `SIGINT`/`SIGTERM` 调用 `httpSrv.Shutdown` 优雅停机。
- **设计原因**：不加 `X-Accel-Buffering: no` 会让 Nginx/网关把 SSE 攒满缓冲区后一次性吐给前端，彻底破坏流式体验；不传播 `r.Context()` 则在用户关掉浏览器后后端仍会继续消耗上游 Token 计费。

## 4. 相关核心知识速查

| 知识维度 | 核心概念 / 指标 / 实践 | 在本阶段的落地 |
| :--- | :--- | :--- |
| **OTel GenAI 语义约定** | 标准化属性键（`gen_ai.request.model`、`gen_ai.usage.*`）让不同框架的 Trace 可在 Jaeger/Langfuse 互通。 | `internal/obs/tracer.go` 按 GenAI 规范记录 Span。 |
| **SSE 监控盲区** | HTTP 200 只代表建连成功，流式业务健康度需看 `termination_reason`、TTFT、步数和工具错误率。 | `internal/obs/metrics.go` 暴露 Prometheus 文本指标。 |
| **Proxy Buffering** | 反向代理默认会缓冲响应体，必须显式关闭缓冲并定期发 `: keep-alive` 防 idle timeout 断开。 | `server.go` 设置 `X-Accel-Buffering: no` 与 `Flush()`。 |
| **Pass@1 vs Pass^k** | 评估随机性 Agent 时，`Pass@1` 衡量单次成功率，`Pass^k`（连续 k 次全对）衡量生产稳定性。 | `eval.go` 汇总 `PassRate`、`AvgSteps` 与 `TotalTokens` 作为回归基线。 |
| **LLM-as-a-Judge 偏差** | 评委模型存在位置偏差、偏好长文本（Verbosity Bias）与自我偏好（Self-Preference），应优先配合 L1/L2 确定性校验。 | `eval.go` 采用 L1 断言 + L2 轨迹 + L3 Judge 分层结构。 |
| **熔断器三态** | `Closed`（正常）→ `Open`（快速失败，保护下游）→ `Half-Open`（放行探针验证恢复）。 | `internal/obs/resilience.go` 实现 `CircuitBreaker` 与 `FallbackProvider`。 |

## 5. 运行与测试

```bash
cd stage6

# 1. 运行全部单元测试（开启竞态检测）
go test -race -v ./...

# 2. 运行三层评估基线（自动读取 ../.env 中的 DeepSeek 配置）
go run ./cmd/agent -mode=eval

# 3. 启动生产 HTTP/SSE 网关
go run ./cmd/agent -mode=serve -addr=:8080 -budget-usd=1.0
```

**单元测试覆盖**：
- 继承自 Stage 0–5 的全部 42 项单测。
- `internal/obs`：PII/密钥脱敏、三态 `CircuitBreaker` 状态流转、`FallbackProvider` 流式首包前切换与首包后透传、`CostTracker` 缓存折扣与预算熔断。
- `internal/eval`：L1/L2/L3 三层评估与指标汇总。
- `internal/server`：`/healthz`、`/metrics` Prometheus 文本格式、`/v1/chat/stream` SSE 响应头验证（基于 `httptest.NewRecorder`，无需绑定端口）。

完整学习资料与面试题见：[../docs/stage-6-prod-eval-otel.md](../docs/stage-6-prod-eval-otel.md)。
