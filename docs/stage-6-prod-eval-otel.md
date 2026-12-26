# Stage 6：可观测性、评估体系、安全与生产部署

> 📌 **实现对照**：本阶段落地代码与设计取舍见 [../stage6/README.md](../stage6/README.md)。stage6 为零依赖手写 Span/指标模拟；`final/` 整合模块已切换为官方 `go.opentelemetry.io/otel` SDK 与 `prometheus/client_golang`（见 [../final/THIRD_PARTY_LIBRARIES.md](../final/THIRD_PARTY_LIBRARIES.md)），服务入口为 `final/cmd/server -mode=serve|eval`。

## 1. 阶段目标与验收标准

**目标**：将 learn-agent-with-go 从“本地能跑通的 Demo”升级为“**可观测、可评估、可控成本、可灰度上线**”的生产级服务。

**验收标准（Definition of Done）**：
- **链路追踪（Tracing）**：接入 OpenTelemetry，遵循 GenAI Semantic Conventions；一次 Agent 请求生成完整 Span 树（`HTTP -> Graph/Agent -> LLM Call / RAG Search / Tool Call / MCP`），记录模型、Token、TTFT、延迟、成本与错误属性。
- **监控与预算治理**：暴露 Prometheus 指标（QPS、P50/P95/P99 延迟、TTFT、Token 消耗速率、工具失败率、Cache 命中率），支持单会话/单租户成本预算熔断与模型降级（Fallback）。
- **自动化评估（Eval Harness）**：建立 Golden Dataset 与评估运行器（实际入口：stage6 `cmd/agent -mode=eval`；final `cmd/server -mode=eval`），支持**确定性断言** + **Trajectory（执行轨迹）评估** + **LLM-as-a-Judge** 评分，并在 Prompt/模型/工具变更时输出对比报告。
- **服务化部署**：提供 HTTP/SSE 网关、鉴权、限流、CORS、健康检查、优雅停机（Graceful Shutdown）。

---

## 2. 技术方案与架构设计

```mermaid
flowchart TB
    Client["Web / CLI / App"] --> GW["HTTP / SSE API Gateway"]
    GW --> Mid["Auth / RateLimit / CostQuota / RequestID"]
    Mid --> Svc["Agent Service (Stage 5 Graph & Stage 2 Runtime)"]
    Svc --> OTel["OTel SDK (Traces + Metrics)"]
    Svc --> Log["slog JSON Structured Logs (含 trace_id, session_id)"]
    OTel --> Collector["OTel Collector"]
    Collector --> TraceUI["Jaeger / Langfuse / Phoenix"]
    Collector --> Prom["Prometheus + Grafana Alerting"]

    subgraph EvalLoop["离线与 CI 评估闭环"]
        DS["Golden Dataset (输入 / 期望工具 / 期望结论)"] --> Runner["Eval Runner"]
        Runner --> Svc
        Runner --> Det["确定性校验 (JSON / 关键词 / 工具序列)"]
        Runner --> Judge["LLM-as-a-Judge (忠实度 / 相关性 / 安全性)"]
        Det --> Report["回归对比报告 (Pass@1, Pass@k, 成本, 延迟)"]
        Judge --> Report
    end
```

### 可观测性三支柱（面向 Agent 定制）

1. **Traces（链路追踪）**
   - 根 Span：`agent.run`（`thread_id`, `tenant_id`, `agent_version`, `prompt_version`）
   - 子 Span：
     - `llm.generate` / `llm.stream`（`gen_ai.request.model`, `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens`, `ttft_ms`, `cost_usd`, `finish_reason`）
     - `tool.execute`（`tool.name`, `tool.status`, `latency_ms`, 脱敏后的入参/出参摘要）
     - `rag.retrieve`（`query`, `top_k`, `hit_count`, `rerank_latency_ms`）
   - **隐私红线**：线上默认开启 Prompt/Completion 内容脱敏或采样，防止用户 PII 泄漏进追踪平台。
2. **Metrics（聚合指标）**
   - 延迟类：`ttft_seconds`、`llm_request_duration_seconds`、`agent_e2e_duration_seconds`
   - 成本类：`llm_tokens_total{model, type, tenant}`、`llm_estimated_cost_usd_total`
   - 质量与可靠性类：`tool_calls_total{name, status}`、`agent_steps_per_run`（直方图，监控步数异常上涨）、`agent_termination_reason_total`（`stop` / `max_steps` / `loop_detected` / `budget_exceeded` / `error`）
3. **Structured Logs（日志）**
   - 每条日志必须关联 `trace_id`、`span_id`、`session_id`，方便从报警指标直接下钻到单次 Trace。

### 评估体系（Eval）三层金字塔

| 层级 | 方法 | 成本/速度 | 关注点 |
| :--- | :--- | :--- | :--- |
| **L1 确定性单测** | 正则、JSON Schema、工具调用断言、Mock LLM | 极快 / 免费 | 运行时逻辑、边界条件、裁剪不破配对 |
| **L2 轨迹评估（Trajectory）** | 检查调用了哪些工具、顺序/参数是否正确、步数是否合理 | 快 / 低 | Agent **过程**是否靠谱（即使碰巧蒙对结果也要扣分） |
| **L3 LLM-as-a-Judge** | 独立裁判模型 + 明确 Rubric（1–5 分或 Pass/Fail） | 较慢 / 中 | 语义忠实度、完整性、语气、安全性、无标准唯一解的开放任务 |

### 生产级成本与稳定性优化

- **模型分层路由（Model Routing）**：简单分类/路由/记忆提取用便宜快速的轻量模型（Mini/Flash），复杂规划与最终推理才用旗舰模型。
- **语义缓存（Semantic Cache）**：对高频 FAQ 或确定性只读查询缓存结果（**务必带上 `tenant_id` 与权限隔离、版本失效策略**）。
- **熔断与降级（Circuit Breaker + Fallback）**：主模型连续超时或 `5xx` 触发熔断器，自动切换到备选供应商/模型。
- **Prompt 版本化与灰度**：将 Prompt 从代码硬编码抽离为带版本号的模板，支持按比例 A/B 实验与一键回滚。

---

## 3. 核心知识点与 Golang 实现要点

### AI / MLOps 基础
- **非确定性测试思维**：Agent 不会像传统函数那样“输入相同输出一定相同”，因此上线前要看 **统计分布**（`Pass@1`、`Pass^k` 稳定性、P95 步数与成本），而不是“我手动测了 3 次好像对了”。
- **LLM-as-a-Judge 常见偏差**：位置偏差（偏好选项 A）、长度偏差（偏好更长的回答）、自我偏好（偏好同家族模型答案）。缓解措施：成对比较时随机互换 A/B 顺序、明确扣分细则（Rubric）、使用异构强模型做裁判并定期和人工标注校准。
- **飞轮效应（Data Flywheel）**：把线上用户点踩（Thumbs Down）、`max_steps` 截断、人工接管（HITL 拒绝）的 Trace 自动脱敏沉淀进 Golden Dataset，持续驱动 Prompt 和工具迭代。

### Golang 工程重点
- **OpenTelemetry Go SDK**：`otel.Tracer(...)` 创建 Span，通过 `ctx` 隐式透传跨 goroutine（记得并发 Tool 调用时把带 Span 的 `ctx` 传进 goroutine）。
- **HTTP/SSE 网关细节**：
  - 设置 `Content-Type: text/event-stream`、`Cache-Control: no-cache`、`X-Accel-Buffering: no`（防 Nginx 缓冲流式响应）。
  - 定期发送 SSE 心跳注释（如 `: keep-alive\n\n`），防止中间负载均衡空闲断连。
- **Graceful Shutdown**：监听 `SIGINT`/`SIGTERM`，停止接受新请求 -> 等待在飞 Agent 请求收尾或到达 Drain Timeout -> 把进行中长任务标记并 Flush Checkpoint -> `tp.Shutdown(ctx)` 刷出最后一批 OTel Trace。
- **限流与熔断**：`golang.org/x/time/rate` 做令牌桶限流，`singleflight` 防并发重复击穿相同缓存查询。

---

## 4. 重点关注与易踩坑清单

1. **没有“评估基线”就盲目改 Prompt**：改好 A Case 悄悄改坏 B/C Case（Whack-a-mole）。任何 Prompt/模型/Chunking 调整都必须跑一遍 Golden Dataset。
2. **线上 SSE 被 Nginx / Cloud LB 缓冲**：本地流式很丝滑，上线后变成“卡 10 秒一次性全吐出来”。排查 `proxy_buffering off` / `X-Accel-Buffering: no`。
3. **只监控 HTTP 200 状态码**：SSE 一旦开始推流状态码就是 `200`，中途 LLM 报错或工具全挂都不会反映在 HTTP 5xx 监控上。必须监控业务级 `agent_termination_reason` 和 Span Error Rate。
4. **Trace/Eval 泄漏生产密钥与 PII**：未脱敏就把包含手机号、身份证号、Cookie 的 Prompt 写进日志或第三方追踪平台。

---

## 5. 推荐学习资料

- **评估必读**：Hamel Husain & Shreya Shankar 的 AI Evals 工程实践文章；Anthropic Engineering Blog — *Demystifying evals for AI agents*。
- **可观测标准**：OpenTelemetry *Semantic Conventions for Generative AI*（GenAI Trace/Metrics 规范）。
- **生产部署**：12-Factor Agents 设计理念；Go 官方 `net/http` Graceful Shutdown 与 OTel Go SDK 文档。

---

## 6. 面试高频问题、场景题与参考答案

### Q1：Agent 的输出是非确定性的，你怎么在上线前做测试和评估？如何判断新版本比旧版本更好？
- **参考答案**：
  - 建立三层 Eval 体系：**L1 确定性单测**（Mock LLM 测运行时/裁剪/并发/护栏）-> **L2 轨迹评估**（检查真实模型是否选对工具、传对关键参数、没走弯路）-> **L3 LLM-as-a-Judge**（按明确 Rubric 评分忠实度、完整性、安全性）。
  - 用 **Golden Dataset**（覆盖常见主路径、边界条件、诱导幻觉与提示注入对抗样本）做回归对比：同时关注质量指标（`Pass@1`、多次运行的稳定性 `Pass^k`）、效率指标（P95 步数、TTFT、端到端耗时）和成本指标（单任务平均 Token 与费用）。
  - 定期用人工抽检校准 LLM 裁判，并把线上真实失败案例持续回流进评测集。

### Q2：【场景题】线上监控显示 HTTP 200 成功率 99.9%，但大量用户投诉“Agent 经常卡一半不动或答非所问”，你会怎么排查？
- **参考答案**：
  - 首先指出盲区：SSE 流式接口一旦建连吐出 header 就是 `200`，业务失败和流中断不会体现在 HTTP 状态码里；而且 Nginx/网关缓冲也会导致前端“看起来卡死”。
  - 排查步骤：
    1. 查业务指标 `agent_termination_reason_total`：是否大量落入 `max_steps`、`length`、`loop_detected` 或 `error`。
    2. 查 `tool_calls_total` 失败率与延迟分布：是否某个下游工具慢/返回空导致 Agent 盲目重试。
    3. 按 `trace_id` 拉取异常会话完整 Span 树：看 TTFT、Chunk 间隔、Prompt Token 数量是否暴涨（触发 Lost in the Middle 或截断）。
    4. 核对网关层是否开启了 `proxy_buffering` 或空闲超时过短导致无心跳 SSE 被切断。

### Q3：如果线上 LLM API 费用突然一周内涨了 3 倍，你会从哪些维度快速定位并止血？
- **参考答案**：
  - **定位**（按维度拆解 `llm_tokens_total`）：
    1. 是请求量（QPS）涨了，还是单次请求平均 Token（`input/output`）涨了？
    2. `input` 暴涨：检查 Prompt Cache 命中率是否骤降、历史窗口裁剪是否失效、工具返回的大 JSON 是否未截断、RAG Top-K 是否被调大。
    3. 调用次数暴涨：检查 `agent_steps_per_run` 直方图——是否出现工具故障引发的重试/死循环，或恶意用户刷接口。
  - **止血**：开启单用户/单会话 Token 与步数硬熔断、恢复稳定前缀提升 Cache 命中、对简单任务切轻量模型（Model Routing）、对大工具输出启用截断折叠。

### Q4：Go 实现 SSE 服务端时，怎么保证用户关闭浏览器页面后后台 Agent 立刻停止计费？
- **参考答案**：
  - 使用 `r.Context()` 作为整个 Agent 运行时和下游 LLM/Tool 调用的根 `context`。当客户端断开 TCP 连接时，Go `net/http` 会取消 `r.Context()`，沿调用链自动终止正在读取的 HTTP SSE 流、跳过后续重试、停止未启动的 ReAct 下一步（但要注意：**已经在执行的不可逆写操作**不应盲目半途杀掉，应使用独立的受控收尾 context 保证事务一致性并记录状态）。

## 7. 最新可观测标准与可靠性评估指标（2026 联网核验）

### 7.1 OpenTelemetry GenAI Semantic Conventions（2026-12 最新状态）

参考 [OTel GenAI Semantic Conventions 官方仓库](https://github.com/open-telemetry/semantic-conventions-genai/blob/main/docs/gen-ai/gen-ai-spans.md) 与 [Dash0 指南](https://www.dash0.com/knowledge/opentelemetry-genai-semantic-conventions-explained)：

- **稳定性状态提醒**：截至 2026 年，全部 `gen_ai.*` Span、Metric 与 Attribute 仍处于 **`Development`** 阶段（仅继承自核心规范的 `error.type`、`server.address`、`server.port` 为 `Stable`）。**工程建议：把所有属性名字符串集中定义在单个常量文件中**（如本项目 `internal/obs/tracer.go`），便于规范改名时一处修改。
- **必选与最新属性键**：
  - 每个推理 Span（`SpanKind = CLIENT`）建议命名为 `{gen_ai.operation.name} {gen_ai.request.model}`（如 `chat gpt-4`）。
  - 必选属性：**`gen_ai.operation.name`** 与 **`gen_ai.provider.name`**（新规范已用于替代早期 `gen_ai.system`，例如 `openai`、`anthropic`、`aws.bedrock`）。
  - 缓存与多模态 Token 细粒度属性：`gen_ai.usage.input_tokens`、`gen_ai.usage.cache_read.input_tokens`、`gen_ai.usage.text.input_tokens`、`gen_ai.usage.image.input_tokens`（注意：`input_tokens` 为含缓存与多模态的总输入量）。
- **操作分类独立成 Span**：Inference、Embeddings、Retrievals、Memory、`execute_tool` 应各自创建独立子 Span，便于快速定位到底是“检索召回烂”、“工具报错”还是“模型推理解错”。
- **内容采集隐私原则**：`gen_ai.input.messages` / `gen_ai.output.messages` 易含 PII 且受 Span 属性大小限制，线上默认先采元数据（模型、操作、耗时、Token、`error.type`），仅对需要排查的 Trace 按需采样采集脱敏内容。

### 7.2 `pass@k` vs `pass^k`（τ-bench 可靠性评估）

参考 [τ-bench 评估指南](https://qaskills.sh/blog/tau-bench-agent-evaluation-guide-2026) 与 [HoneyHive Agent 指标](https://www.honeyhive.ai/learn/agent-evaluation-metrics)：

- **`pass@k`**：独立运行 `k` 次，**至少成功 1 次**的概率——适合探索型/创意型任务（人类能从多个候选中挑出正确答案）。
- **`pass^k`（pass-hat-k）**：独立运行 `k` 次，**全部 `k` 次都成功**的概率——衡量生产环境的**一致性与可靠性**（如客服退款、代码发布等面向真实用户的自动执行 Agent，往往 `pass@1` 很高但 `pass^5` 暴跌）。
- **终态数据库比对**：τ-bench 的关键思想是不只看对话文本，而是直接比对任务结束后的**数据库/环境最终状态**是否与预期一致。

## 8. 进阶面试问题与高阶场景题

### Q5：面向真实用户的客服/操作型 Agent，为什么必须同时看 `pass@1` 和 `pass^k`（而不能只看 `pass@k`）？
- **参考答案**：
  - `pass@k` 衡量“试 k 次只要有 1 次对就行”，适合代码补全/创意生成等**人类从多选一**的场景。
  - 但自动执行类 Agent（如退票、改签、发版）在生产中只跑 1 次且没有人类兜底。若某任务单次成功率 `p = 0.8`，连续 5 次独立运行全对的概率 **`pass^5 = 0.8^5 ≈ 32.8%`**！只看 `pass@k` 会严重高估可靠性，`pass^k` 才能暴露 Prompt/工具抖动引发的“偶尔翻车”。

### Q6：OpenTelemetry 的 `gen_ai.*` 属性规范目前处于什么稳定性阶段？在 Go 工程里应该怎么做兼容性封装？
- **参考答案**：
  - 截至 2026 年，全部 `gen_ai.*` Span、Metric 与 Attribute 仍处于 **`Development`** 阶段（如早期 `gen_ai.system` 已演进为 `gen_ai.provider.name`，缓存命中属性为 `gen_ai.usage.cache_read.input_tokens`）；只有继承自核心规范的 `error.type`、`server.address`、`server.port` 属于 `Stable`。
  - 工程封装：① 所有属性键集中在单个常量文件（如 `internal/obs/tracer.go`），规范更名时一处修改；② 保留 PII/API Key 脱敏中间层（`RedactPII`），避免敏感内容直接进 OTel 属性；③ 推理/嵌入/检索/工具拆分为独立子 Span，便于精准归因。

### Q7：【场景题】使用 `prometheus/client_golang` 暴露 LLM 监控指标时，有哪些高基数（High Cardinality）标签绝对不能加？
- **参考答案**：
  - **严禁**把 `trace_id`、`session_id`、`user_id`、`prompt_text`、原始 `tool_args` 或完整错误字符串放进 Prometheus Label。每个唯一标签组合都会创建一条新的时间序列（Time Series），高并发下会迅速打爆 Prometheus 内存导致 OOM。
  - 正确划分：低基数维度（`model`、`provider`、`reason`、`tool_name`、`status`、`token_type`）放 **Prometheus Metrics**；高基数/明细维度（`trace_id`、`session_id`、单次请求参数）放 **OpenTelemetry Traces** 和结构化日志（`slog`），并通过 `trace_id` 关联下钻。

### Q8：为什么 Agent 的熔断降级（FallbackProvider）在流式场景下也必须遵守“吐出首包后不切换”？
- **参考答案**：
  - 和重试同理：一旦主模型已经向用户吐出部分文字（`emitted == true`），此时主模型报错再透明切换到备用模型，备用模型会从头重新生成另一段风格/措辞不同的文本，前端会直接拼出一篇语义错乱的“缝合怪”。因此 `FallbackProvider.Stream` 仅在 `emitted == false`（连接失败、熔断器 `Open`、首包 `429`/`5xx`）时无缝切到备用模型。
