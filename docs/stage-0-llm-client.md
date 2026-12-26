# Stage 0：最小 LLM 调用与流式通信

> 📌 **实现对照**：本阶段落地代码与设计取舍见 [../stage0/README.md](../stage0/README.md)。`final/` 整合模块中 `.env` 加载已切换为 `godotenv`、手写限流器已切换为官方 `golang.org/x/time/rate` 令牌桶（见 [../final/THIRD_PARTY_LIBRARIES.md](../final/THIRD_PARTY_LIBRARIES.md)）；本文以 stage0 零依赖手写实现为讲解基准。

## 1. 阶段目标与验收标准

**目标**：不依赖任何第三方 Agent 框架，用 Go 原生 `net/http`（或极薄封装）实现一个统一、可取消、支持流式输出（SSE）、具备重试与 Token 计量的 LLM Client。

**验收标准（Definition of Done）**：
- 通过统一接口可完成同步调用（`Generate`）和流式调用（`Stream`）。
- 切换不同厂商（如 OpenAI 兼容端点、Anthropic 等）只需更换配置和 Adapter，上层无感知。
- 客户端 Ctrl+C 或上游 `context.Cancel` 能**立刻终止**底层 HTTP 流读取与重试等待。
- 对 `429`、`5xx` 与网络抖动执行带抖动的指数退避（Exponential Backoff + Jitter），对 `400`/`401` 等不可重试错误快速失败。
- 每次调用均记录：模型名、耗时、TTFT（首字延迟）、Prompt/Completion/Total Tokens、错误码。

---

## 2. 技术方案与架构设计

```mermaid
sequenceDiagram
    participant App as Caller
    participant Client as LLM Client (Middleware Chain)
    participant Retry as Retry & RateLimit
    participant Prov as OpenAI-Compat Provider
    participant API as Remote LLM API

    App->>Client: Stream(ctx, Request)
    Client->>Retry: Execute with timeout
    Retry->>Prov: POST /v1/chat/completions (stream=true)
    Prov->>API: HTTP/1.1 or HTTP/2 Request
    API-->>Prov: 200 OK (text/event-stream)
    loop Each SSE Event
        API-->>Prov: data: {"choices":[{"delta":...}]}
        Prov-->>App: StreamChunk (text delta / finish / usage)
    end
    API-->>Prov: data: [DONE]
    Prov-->>Client: Close body & emit final metrics
```

### 核心接口契约（设计规格）

1. **`Message`**：统一消息结构
   - `Role`：`system` / `user` / `assistant` / `tool`
   - `Content`：文本（预留多模态 ContentBlock 扩展位）
   - `ToolCalls` / `ToolCallID`：为 Stage 2 预留字段
2. **`Request`**：统一请求结构
   - `Model`、`Messages`、`Temperature`、`MaxTokens`、`Stop`
   - `ResponseFormat`（为 Stage 1 预留）
   - `Tools`、`ToolChoice`（为 Stage 2 预留）
3. **`Response`**：统一响应结构
   - `Message`、`FinishReason`（`stop` / `length` / `tool_calls` / `content_filter`）
   - `Usage`（`PromptTokens`、`CompletionTokens`、`TotalTokens`、`CachedTokens`）
   - `Latency`、`TTFT`、`RawRequestID`
4. **`Provider` 接口**：
   - `Generate(ctx, req) (Response, error)`
   - `Stream(ctx, req) (<-chan StreamEvent, error)` 或基于 Callback / `iter.Seq2` 的流式迭代器（推荐使用迭代器或带 `Close()` 的 Stream 句柄，避免 goroutine 泄漏）
5. **配置与 Option 模式**：
   - 环境变量加载 API Key、Base URL、默认模型、超时、最大重试次数、并发限流 QPS。
   - 严禁把 API Key 打入日志或错误详情。

### SSE 解析要点

- 按行读取 `bufio.Scanner` 或 `bufio.Reader`（注意 `bufio.Scanner` 默认单行上限 **64KB**，长 JSON/ToolCall 分片容易触发 `ErrTooLong`，推荐 `bufio.Reader.ReadString('\n')`）。
- 忽略空行与以 `:` 开头的 SSE 注释/心跳行（keep-alive）。
- 识别 `data: [DONE]` 作为流结束信号；注意部分厂商在 `stream_options.include_usage=true` 时会在 `[DONE]` 前发一条 `choices: []` 但带 `usage` 的事件。
- 确保在所有退出路径（正常结束、解析错误、`ctx.Done()`）都调用 `resp.Body.Close()`。

### 重试与错误处理策略

| 错误类型 | 是否重试 | 策略 |
| :--- | :---: | :--- |
| `400 Bad Request` / `401` / `403` / `404` | 否 | 立即返回结构化错误 |
| `429 Too Many Requests` | 是 | 优先读取 `Retry-After` 响应头，否则指数退避 + Full Jitter |
| `500` / `502` / `503` / `504` | 是 | 指数退避 + Jitter，限制总重试次数 |
| 网络超时 / EOF（非 `ctx.Canceled`） | 是 | 同步调用可重试；流式调用**仅在尚未产出任何 chunk 前**安全重试 |
| `context.Canceled` / `DeadlineExceeded` | 否 | 立即停止重试并向上透传 |

---

## 3. 核心知识点与 Golang 实现要点

### AI / LLM 基础
- **Chat Completions API 协议**：`role` 边界、`finish_reason` 语义、流式 `delta` 拼装规则。
- **采样参数**：`temperature`、`top_p`、`max_tokens`、`seed` 对确定性的影响（Agent 工具调用和结构化输出场景通常使用低 `temperature`）。
- **Token 与计费**：Token 与字符不是 1:1（中文通常约 1.5–2 字符/token，取决于 tokenizer）；`usage.prompt_tokens` 与 `completion_tokens` 计费单价不同，且存在 Prompt Caching 命中。
- **TTFT 与 TPOT**：TTFT（Time To First Token）决定感知延迟，TPOT（Time Per Output Token）决定流式输出流畅度。

### Golang 工程重点
- `context.Context` 贯穿 HTTP 请求、重试睡眠（用 `select` 监听 `ctx.Done()` + `time.NewTimer`，避免 `time.Sleep` 阻塞取消）。
- **防 Goroutine 泄漏**：如果 `Stream()` 启动后台 goroutine 往 `chan` 发数据，必须同时 `select { case ch <- ev: case <-ctx.Done(): return }`，或在 Go 1.23+ 直接用 `iter.Seq2[StreamEvent, error]` 在调用方 goroutine 同步拉取，从根本上消除泄漏。
- Functional Options 模式构建 Client。
- `log/slog` 结构化日志与敏感字段脱敏（Secret Redaction）。
- `net/http.Transport` 连接池参数调优（`MaxIdleConnsPerHost`、`IdleConnTimeout`、`TLSHandshakeTimeout`）。

---

## 4. 重点关注与易踩坑清单

1. **流式响应中途断开**：HTTP 状态码已经是 `200 OK`，中途出错不会再变 `500`，可能直接 EOF 或下发 error JSON。必须检查是否收到明确的终止条件（`finish_reason` 或 `[DONE]`）。
2. **`bufio.Scanner` 爆缓冲区**：模型流式返回一个超大 JSON 或长代码片段时，64KB 行上限会导致流意外中断。
3. **默认 `http.Client` 没有超时**：`http.DefaultClient.Timeout == 0`，一旦远端挂起就会永久阻塞 goroutine。注意：流式请求**不要**设置过短的全局 `http.Client.Timeout`（否则会把长输出截断），应改用 **首字节超时（`ResponseHeaderTimeout`）+ 单次读闲置超时 + 外部 `ctx` 总超时**。
4. **重试放大雪崩（Thundering Herd）**：没有 Jitter 的固定间隔重试会让所有并发请求同时打回上游，加重 `429`。

---

## 5. 推荐学习资料

- **协议规范**：OpenAI Chat Completions & Responses API 官方文档（重点看 Streaming、`finish_reason`、`usage` 字段）。
- **SSE 规范**：MDN Web Docs — Server-sent events（重点理解 `data:`、空行分帧、注释行心跳）。
- **可靠性工程**：AWS Architecture Blog — *Exponential Backoff And Jitter*。
- **Go 官方文档**：Go Blog — *Go Concurrency Patterns: Pipelines and cancellation*；`net/http` 与 `context` 标准库文档；Go 1.23 `iter` 包介绍。

---

## 6. 面试高频问题、场景题与参考答案

### Q1：流式接口（SSE）和普通 JSON 响应相比，在服务端超时和重试策略上有什么区别？
- **参考答案**：
  - **超时**：普通接口可设总请求超时；SSE 响应可能持续数十秒，若把总超时设得太短会截断正常输出。正确做法是分层超时：建连/TLS 超时 + `ResponseHeaderTimeout`（控制 TTFT 上限）+ Chunk 间空闲超时（Read Idle Timeout）+ 合理上限的整体 `ctx` Deadline。
  - **重试**：非流式调用失败直接重试即可；流式调用如果在**尚未向客户端吐出任何 token** 前断连，可以透明重试；一旦**已经吐出部分内容**，不能静默重发（否则用户看到重复或拼错的文本），必须上报错误或触发明确的状态重置。

### Q2：在 Go 中，你如何设计 `Stream` 接口避免 goroutine 泄漏？
- **参考答案**：
  - 方案 A（推荐，Go 1.23+）：使用 `iter.Seq2[StreamEvent, error]`，拉取式（pull/push）在调用方 goroutine 执行，`resp.Body.Close()` 放在迭代器 `defer` 中；调用方 `break` 退出循环时 `yield` 返回 `false`，立刻关闭连接退出，零后台 goroutine。
  - 方案 B（Channel 模式）：必须传入 `ctx`，发送侧用 `select { case ch <- ev: case <-ctx.Done(): return }`，且返回 `close` 回调并确保 `defer close(ch)`；绝不能用无缓冲 channel 直接发送而不监听取消信号。

### Q3：【场景题】上线后突然出现大量 `429 Too Many Requests`，重试后错误率反而飙升到 90%，如何排查和修复？
- **参考答案**：
  - **原因**：典型的“重试风暴（Retry Storm）”——无 Jitter 的固定重试 + 无全局并发限流 + 缺乏熔断，加上上游可能按 TPM（Tokens Per Minute）而非仅按 RPM 限流。
  - **修复**：
    1. 优先遵循服务端 `Retry-After` 头。
    2. 退避策略改为 **Exponential Backoff + Full Jitter**，并限制最大重试次数（如 3 次）。
    3. 引入 **Token-aware 令牌桶限流**（同时控制 RPM 和预估 TPM）。
    4. 对非关键请求启用 **降级路由（Fallback Model）**，例如主模型限流时切到备选区域或轻量模型。
    5. 增加客户端并发信号量，防止上游抖动时堆积海量 goroutine。

### Q4：`finish_reason` 有哪几种常见值？Agent 运行时分别应该怎么处理？
- **参考答案**：
  - `stop`：正常结束，可直接返回文本。
  - `length`：触达 `max_tokens` 被截断。如果是结构化输出或工具调用，说明 JSON 大概率不完整，不能直接反序列化；需触发续写（continuation）或调大 `max_tokens`/压缩输入后重试。
  - `tool_calls`：模型请求执行工具，进入 Stage 2 的工具执行分支。
  - `content_filter`：触发安全过滤，不可盲目重试，需返回合规提示或记录审计事件。

## 7. 前沿规范与厂商参数速查（2026 联网核验）

### 7.1 DeepSeek API 最新模型规格与定价（参考 [Models & Pricing](https://api-docs.deepseek.com/quick_start/pricing/)）

| 维度 | `deepseek-flash`（`DeepSeek-V4.1-Flash-1214`） | `deepseek-v4-pro`（`DeepSeek-V4-Pro-0813`） |
| :--- | :--- | :--- |
| **Base URL（OpenAI 格式）** | `https://api.deepseek.com` | `https://api.deepseek.com` |
| **Base URL（Anthropic 格式）** | `https://api.deepseek.com/anthropic` | `https://api.deepseek.com/anthropic` |
| **思考模式** | 支持非思考模式与思考模式（默认） | 支持非思考模式与思考模式（默认） |
| **上下文窗口 / 最大输出** | `1M` / `384K` | `1M` / `384K` |
| **核心能力** | JSON Output、Tool Calls、Responses API、Anthropic API、Vision、Chat Prefix Completion（Beta） | 同左（不支持 Vision） |
| **输入价格（缓存命中 / 1M）** | Off-Peak `$0.003` / Peak `$0.006` | Off-Peak `$0.022` / Peak `$0.044` |
| **输入价格（未命中 / 1M）** | Off-Peak `$0.15` / Peak `$0.30` | Off-Peak `$0.66` / Peak `$1.32` |
| **输出价格（1M）** | Off-Peak `$0.60` / Peak `$1.20` | Off-Peak `$1.98` / Peak `$3.96` |
| **并发上限** | `2500` | `500` |

### 7.2 DeepSeek 硬盘 Context Caching 命中规则（参考 [Context Caching 文档](https://api-docs.deepseek.com/guides/kv_cache/)）

DeepSeek 默认对所有用户开启硬盘级 Context Caching，无需修改业务代码，但因采用 **Sliding Window Attention** 机制，前缀匹配遵循“完整缓存前缀单元（cache prefix unit）”规则：

1. **三类持久化触发时机**：
   - **请求边界持久化**：每次请求会在用户输入结尾和模型输出结尾生成两个前缀单元；下一轮请求 `A + B + C` 可完整命中 `A + B`。
   - **公共前缀检测持久化**：若先后收到 `A + B` 与 `A + C`，第二轮不会命中，但系统会识别并持久化公共前缀 `A`，使第三轮 `A + D` 成功命中 `A`。
   - **固定 Token 间隔持久化**：对超长输入/输出按固定间隔切分持久化单元，避免长前缀因未到边界而始终无法缓存。
2. **计量字段与注意事项**：
   - 响应 `usage` 中返回 `prompt_cache_hit_tokens` 与 `prompt_cache_miss_tokens`。
   - 缓存构建需要数秒，闲置数小时到数天后自动清理；属于 **best-effort** 机制，不保证 100% 命中；仅缓存输入前缀，输出仍受 `temperature` 等参数影响保持随机性。

## 8. 进阶面试问题与高阶场景题

### Q5：为什么在 Go 里解析 SSE 时不建议直接用 `bufio.Scanner`？改用 `bufio.Reader` 后还有哪些边界要处理？
- **参考答案**：
  - `bufio.Scanner` 默认单行缓冲区上限为 **64KB**，当模型流式吐出超长代码块、表格或大 Tool Call JSON 分片时会触发 `bufio.ErrTooLong` 直接断流。
  - 改用 `bufio.Reader.ReadString('\n')` 无固定行长上限，但仍需处理：① `\r\n` 与 `\n` 行尾兼容（`TrimRight`）；② 遇到 `io.EOF` 时若最后一行非空（无结尾换行），也要先把该行解析处理完再退出；③ 跳过 `:` 开头的心跳注释行；④ 按规范支持多行 `data:` 以 `\n` 拼接并在空行处作为一个完整事件派发。

### Q6：DeepSeek 的 Context Caching 是按“整单元”匹配的，多轮对话和长文档问答中怎样写代码才能把缓存命中率拉满？
- **参考答案**：
  - 核心原则是**只追加、不改写**：把跨请求不变的 System Prompt、工具定义（字典序固定排序）和公共参考资料放在最前面；动态信息（如当前日期、用户 ID、实时状态）放末尾或最近一条 user 消息。
  - 在多文档/同报告重复提问场景（先发 `A+B`，再发 `A+C`），前两轮会触发公共前缀检测并把 `A` 持久化，从第 3 轮（`A+D`）开始命中 `A`。因此可以把共享长文放在用户消息前部、把每次变化的具体问题放后部，并监控 `prompt_cache_hit_tokens` / `prompt_cache_miss_tokens` 比例。

### Q7：【场景题】流式调用 LLM 已经吐了 500 个字，突然网络闪断 EOF，后端应该怎么做？
- **参考答案**：
  - **绝对不能**静默重试重发（会导致前端看到两段重复且可能矛盾的文本拼接），也**不能**把半截回答当正常 `stop` 落库。
  - 正确做法：① 在 `Client.Stream` 维护 `emitted` 状态位，吐出首包后严禁透明重试；② 循环结束若既未收到 `[DONE]` 也未收到 `finish_reason`，显式判定为异常中断并返回错误事件；③ 若业务需要“断点续写”，应由上层显式提示用户点击重试，或发起带已生成前缀的新一轮续写请求。

### Q8：为什么 Go 的 `http.Client` 在生产环境调用 LLM API 时必须调优 `Transport` 连接池参数？
- **参考答案**：
  - Go 默认 `http.DefaultTransport` 的 `MaxIdleConnsPerHost` 仅为 **2**！在高并发请求同一家 LLM 域名（如 `api.deepseek.com`）时，大量 TLS 长连接会被反复关闭重建，显著拉高 TTFT 和 CPU 消耗。
  - 调优建议：增大 `MaxIdleConnsPerHost`（如 32–100）、合理设置 `IdleConnTimeout`（90s）、`DialContext.Timeout`（10s）、`TLSHandshakeTimeout`（10s）与 `ResponseHeaderTimeout`（30s），但**不要**设置过短的全局 `http.Client.Timeout`。
