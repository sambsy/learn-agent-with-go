# Stage 6：可观测性、评估与部署

本阶段代码见 [../stage6/README.md](../stage6/README.md)。stage6 使用零依赖的手写 Span 和指标；`final/` 换成了官方 `go.opentelemetry.io/otel` 与 `prometheus/client_golang`，入口是 `final/cmd/server`。

## 1. 这一阶段做什么

把前面几个阶段的组件组合成一个可以部署的服务，并补上运行中需要的观测、评估和成本控制。

完成后应该能：

- 为一次 Agent 请求记录完整 Span，包含模型、Token、TTFT、耗时、成本和错误信息。
- 暴露 Prometheus 指标，观察终态分布、Token、成本、工具调用和熔断状态。
- 对故障做三态熔断和 Fallback；对流式调用遵守首包后不切换的限制。
- 按租户统计成本，并在超过预算时拦截新请求。
- 用 L1 断言、L2 工具轨迹和 L3 LLM Judge 做回归评估。
- 启动 HTTP/SSE 服务，并支持取消传播和优雅停机。

## 2. 系统结构

```mermaid
flowchart TB
    Client["Web / CLI / App"] --> GW["HTTP / SSE Gateway"]
    GW --> Mid["Auth / RateLimit / CostQuota / RequestID"]
    Mid --> Svc["Agent Service"]
    Svc --> OTel["OTel Traces & Metrics"]
    Svc --> Log["slog JSON 日志（含 trace_id）"]
    OTel --> Collector["OTel Collector"]
    Collector --> TraceUI["Jaeger / Langfuse / Phoenix"]
    Collector --> Prom["Prometheus + Grafana"]

    subgraph Eval["评估"]
        DS["评测数据集"] --> Runner["Eval Runner"]
        Runner --> Svc
        Runner --> Det["确定性断言"]
        Runner --> Judge["LLM-as-a-Judge"]
        Det --> Report["回归报告"]
        Judge --> Report
    end
```

### 三部分观测数据

1. Traces
   - 根 Span 记录一次 Agent 运行，带 `thread_id`、`tenant_id`、版本号等属性。
   - 子 Span 包括 `llm.generate` / `llm.stream`、`tool.execute`、`rag.retrieve` 等。
   - 模型相关的属性可以按 GenAI Semantic Conventions 命名，比如 `gen_ai.request.model`、`gen_ai.usage.input_tokens`、`gen_ai.usage.output_tokens`。
   - Prompt 和 Completion 内容可能包含用户隐私，线上一般需要脱敏或采样后再上报。

2. Metrics
   - 延迟：TTFT、LLM 请求耗时、端到端耗时。
   - 成本：Token 用量、估算费用。
   - 质量和可靠性：工具调用次数和失败率、Agent 步数、终止原因。
   - 终止原因常用 `stop`、`max_steps`、`loop_detected`、`budget_exceeded`、`error` 等。

3. 结构化日志
   - 每条日志尽量带 `trace_id`、`span_id`、`session_id`，方便从指标跳到具体请求。

### 评估分层

| 层级 | 方法 | 成本 | 关注点 |
| :--- | :--- | :--- | :--- |
| L1 | 正则、JSON Schema、关键词断言 | 低 | 输出格式和关键内容 |
| L2 | 检查调用了哪些工具、顺序和参数 | 中 | 防止没查工具却猜对答案 |
| L3 | LLM-as-a-Judge 按 Rubric 打分 | 高 | 开放式回答质量 |

LLM Judge 可能有位置偏差、偏好长答案、偏好同家族模型等问题。可以用成对比较时随机交换顺序、明确评分细则、定期和人工标注对照来减轻。

### 可靠性

- `CircuitBreaker`：`closed -> open -> half_open`。连续失败达到阈值后打开，冷却期过后放行少量探测请求。
- `FallbackProvider`：主 Provider 失败或熔断时切换到备用。流式调用只有在还没有向调用方输出任何 chunk 时才能切换，已经开始输出后不能再换模型。
- `CostTracker`：按输入、缓存命中和输出分别计价，超过租户预算后拒绝新请求。
- 流式接口：响应头设置 `Content-Type: text/event-stream`、`Cache-Control: no-cache`、`X-Accel-Buffering: no`。开始后发 `: keep-alive` 心跳，下游使用 `r.Context()`，客户端断开时停止上游调用。

## 3. 评估指标

- `Pass@1`：单次执行的成功率。
- `Pass@k`：执行 k 次至少成功一次的比例。
- `Pass^k`：连续 k 次全部成功的比例，通常比 Pass@k 低很多，可以反映稳定性。
- 除了通过率，还要看平均步数、Token 成本和延迟，避免为了提升通过率无限增加调用。

## 4. 常见坑

1. 只看 HTTP 200。SSE 开始响应后状态码一直是 200，模型超时、步数超限、工具失败都不会体现在 5xx 里。
2. 没有关闭反向代理缓冲，Nginx 会把 SSE 攒满再一次吐出，前端看起来像卡住。
3. 客户端断开后不取消上游请求，后端继续消耗 Token。
4. 流式输出首包后触发重试或 Fallback，用户会看到两段不连贯的内容。
5. 指标标签里放用户 ID、session ID 等高基数字段，导致 Prometheus 存储膨胀。
6. Trace 属性里直接写原始 Prompt、邮箱、手机号和 API Key。

## 5. 延伸阅读

- OpenTelemetry GenAI Semantic Conventions 文档。
- Prometheus 指标命名和标签设计指南。
- τ-bench 等 Agent 评估基准。
- LLM-as-a-Judge 的偏差分析和校准方法。

## 6. 练习与讨论

### Q1：Agent 输出不确定，上线前怎么做测试和评估？

先建立固定评测集，覆盖典型任务、边界情况和安全问题。评估分三层：确定性断言、工具调用轨迹、必要的 LLM Judge。每次修改 Prompt、模型或工具后跑同一套评测，记录通过率、平均步数、Token 和延迟，和上一版对比。关键路径再补充人工抽查。

### Q2：HTTP 200 成功率 99.9%，但用户投诉 Agent 经常卡住或答非所问，怎么排查？

HTTP 200 只说明连接建立了。需要看业务指标：终止原因分布、TTFT、总耗时、平均步数、工具失败率，以及是否有大量 `max_steps` 或 `budget_exceeded`。再结合 trace 查具体请求，看是模型超时、SSE 被代理缓冲，还是工具一直失败导致循环。

### Q3：LLM API 费用一周内涨了 3 倍，从哪些维度定位和止血？

先按租户、模型、会话、功能拆成本，确认是某类请求变多、某些会话循环、还是换了更贵的模型。检查平均步数、重试次数、输入长度和缓存命中率。止血可以设置租户预算和单请求上限、限制最大步数、开启缓存、故障时降级到便宜模型，并为异常增长配置报警。

### Q4：Go 写 SSE 服务时，怎么保证用户关掉页面后后台停止计费？

把 `r.Context()` 传给下游的 LLM 调用和工具执行，并在所有阻塞操作里监听 `ctx.Done()`。服务端发送写入失败时也要及时退出。这样浏览器断开连接后，请求 context 会被取消，上游 HTTP 请求和等待都能停止。

### Q5：为什么不能只看 Pass@k？

Pass@k 表示尝试多次至少成功一次，更接近“多试几次总能做出来”。但生产环境通常每次都要成功，用户不会接受反复重试。Pass^k 衡量连续 k 次全部成功，更能反映稳定性。两个指标一起看，才能知道系统是偶尔失败还是经常不稳定。

### Q6：OpenTelemetry 的 `gen_ai.*` 属性目前稳定吗？Go 里应该怎么封装？

GenAI 语义约定还在发展中，属性名可能调整。建议把属性名集中定义在一个常量文件或一层封装里，业务代码不要直接散落字符串。升级 SDK 或规范时只需要改一处。`final/` 里就是这样做的。

### Q7：用 `prometheus/client_golang` 时，哪些标签不适合作为标签？

用户 ID、session ID、trace ID、完整 URL、原始输入内容这类高基数字段不应该作为标签，会让时间序列数量快速膨胀。它们适合放在日志或 Trace 里。

### Q8：为什么流式场景下 Fallback 也要遵守“首包后不切换”？

已经开始向前端发送内容后再切换到备用模型，会把两个模型的不同回答拼在一起，用户看到的内容前后矛盾，而且无法撤回已经发送的部分。所以只能在尚未输出任何内容时切换；已经开始输出后出错，只能结束流并上报错误。
