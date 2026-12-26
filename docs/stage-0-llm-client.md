# Stage 0：LLM 客户端与流式通信

本阶段对应的代码在 [../stage0/README.md](../stage0/README.md)。`final/` 里把 `.env` 解析换成了 `godotenv`，限流换成了 `golang.org/x/time/rate`，本文按 stage0 的标准库实现来讲。

## 1. 这一阶段做什么

目标是用 Go 的 `net/http` 实现一个统一、可取消、支持 SSE 流式输出的 LLM 客户端，不依赖任何 Agent 框架。

完成后应该能：

- 用同一套接口完成同步调用 `Generate` 和流式调用 `Stream`。
- 通过配置或新增 Provider 切换不同厂商的 OpenAI 兼容端点。
- 在用户按 Ctrl+C 或传入的 `context` 被取消时，立刻停止读取响应和重试等待。
- 对 `429`、`5xx` 和网络抖动做带抖动的指数退避，对 `400`、`401` 这类错误直接返回。
- 记录模型名、耗时、TTFT、Token 用量和错误信息。

## 2. 接口设计

调用关系大致如下：

```mermaid
sequenceDiagram
    participant App as Caller
    participant Client as llm.Client
    participant Retry as Retry & RateLimit
    participant Prov as OpenAIProvider
    participant API as LLM API

    App->>Client: Stream(ctx, Request)
    Client->>Retry: Execute with timeout
    Retry->>Prov: POST /v1/chat/completions (stream=true)
    Prov->>API: HTTP request
    API-->>Prov: 200 OK (text/event-stream)
    loop 每个 SSE 事件
        API-->>Prov: data: {"choices":[{"delta":...}]}
        Prov-->>App: StreamEvent
    end
    API-->>Prov: data: [DONE]
    Prov-->>Client: 关闭响应并返回统计
```

### 数据结构

1. `Message`
   - `Role`：`system` / `user` / `assistant` / `tool`
   - `Content`：文本内容
   - `ToolCalls` / `ToolCallID`：留给 Stage 2 使用
2. `Request`
   - `Model`、`Messages`、`Temperature`、`MaxTokens`、`Stop`
   - `ResponseFormat`：留给 Stage 1
   - `Tools`、`ToolChoice`：留给 Stage 2
3. `Response`
   - `Message`、`FinishReason`（`stop` / `length` / `tool_calls` / `content_filter`）
   - `Usage`：Prompt、Completion、Total、Cached Token
   - `Latency`、`TTFT`、`RawRequestID`
4. `Provider`
   - `Generate(ctx, req) (Response, error)`
   - `Stream(ctx, req)`，可以返回 `iter.Seq2[StreamEvent, error]`，也可以返回带 `Close()` 的流对象
5. 配置
   - 从环境变量或 `.env` 读取 API Key、Base URL、模型、超时、重试次数和限流参数。
   - API Key 不要写进日志或错误信息。

### SSE 解析

- 按行读取响应。`bufio.Scanner` 默认单行上限是 64KB，遇到很长的工具调用 JSON 可能报 `ErrTooLong`，所以这里用 `bufio.Reader.ReadString('\n')`。
- 空行表示一个事件结束，以 `:` 开头的行是注释或心跳，直接跳过。
- `data: [DONE]` 表示流结束。有些厂商开启 `stream_options.include_usage` 后，会在 `[DONE]` 前多发一条带 `usage`、但 `choices` 为空的事件，需要单独处理。
- 无论正常结束、解析失败还是 `ctx` 取消，都要关闭 `resp.Body`。

### 重试策略

| 错误 | 是否重试 | 做法 |
| :--- | :---: | :--- |
| `400` / `401` / `403` / `404` | 否 | 返回结构化错误 |
| `429` | 是 | 优先按 `Retry-After` 等待，否则指数退避 + Jitter |
| `500` / `502` / `503` / `504` | 是 | 指数退避 + Jitter，限制总次数 |
| 网络超时 / EOF（非 `ctx.Canceled`） | 是 | 同步调用可重试；流式调用只在还没输出任何 chunk 时重试 |
| `context.Canceled` / `DeadlineExceeded` | 否 | 立即返回 |

## 3. 需要了解的基础知识

### LLM API

- Chat Completions 的消息角色、`finish_reason` 的含义，以及流式 `delta` 如何拼成完整消息。
- `temperature`、`top_p`、`max_tokens`、`seed` 对输出的影响。工具调用和结构化输出一般用较低的 `temperature`。
- Token 和字符数不是一一对应，中文大致是 1.5 到 2 个字符一个 Token，具体取决于 tokenizer。输入和输出 Token 的单价可能不同，Prompt Caching 命中时价格也不同。
- TTFT 指首 Token 延迟，TPOT 指每个输出 Token 的平均耗时。前者影响用户感觉“快不快”，后者影响输出是否流畅。

### Go 实现细节

- `context.Context` 要贯穿请求、重试等待和读取响应。等待重试时用 `time.NewTimer` 配合 `select` 监听 `ctx.Done()`，不要直接用 `time.Sleep`。
- 如果 `Stream()` 在后台 goroutine 里向 channel 写数据，发送时也要监听 `ctx.Done()`，否则调用方提前退出会导致 goroutine 泄漏。Go 1.23 之后返回 `iter.Seq2` 会更简单，在调用方 goroutine 里同步拉取即可。
- 用 Functional Options 构建 Client。
- 用 `log/slog` 输出结构化日志，并注意脱敏。
- 按需调整 `http.Transport` 的连接池参数，比如 `MaxIdleConnsPerHost`、`IdleConnTimeout`、`TLSHandshakeTimeout`。

## 4. 常见坑

1. 流式响应中途断开时，HTTP 状态码仍然是 `200`，不会变成 `500`。要检查是否收到了 `finish_reason` 或 `[DONE]`，不能只看状态码。
2. `bufio.Scanner` 默认 64KB 行上限，长 JSON 或长代码片段可能把流截断。
3. `http.DefaultClient` 没有全局超时。流式请求又不能用很短的 `http.Client.Timeout`，否则长输出会被打断。可以分别设置建连超时、响应头超时，再用外部 `ctx` 控制总时长。
4. 大量并发同时收到 `429` 时，固定间隔重试会再次把上游打满，重试间隔需要加随机抖动。

## 5. 参考资料

- OpenAI Chat Completions / Responses API 文档，重点看 Streaming、`finish_reason`、`usage`。
- MDN 的 Server-sent events 文档，了解 `data:`、空行分帧和注释行。
- AWS Architecture Blog 的 *Exponential Backoff And Jitter*。
- Go 官方文档：`net/http`、`context`、`iter` 包，以及 Go Blog 的并发模式相关文章。

## 6. 练习与讨论

### Q1：流式接口和普通 JSON 响应在超时、重试上有什么区别？

普通请求只需要等完整响应，可以设置一个总的请求超时。流式请求收到响应头之后还要持续读 body，一次输出可能持续很久。因此适合用响应头超时发现连接卡住，再配合外部 `ctx` 控制总时长。另外，流一旦开始向调用方输出，就不能安全重试，否则用户会看到重复内容。所以流式重试只发生在产出第一个事件之前。

### Q2：Go 里怎么设计 `Stream` 接口避免 goroutine 泄漏？

优先使用 `iter.Seq2[StreamEvent, error]`，在调用方 goroutine 中拉取事件，退出时用 `defer` 关闭响应。如果使用 channel，后台 goroutine 发送时必须 `select` 监听 `ctx.Done()`，并且提供明确的关闭信号；调用方提前 `break` 时也要取消 context。

### Q3：上线后出现大量 `429`，重试后错误率反而升高，怎么排查？

先看是不是所有请求都在同一时间重试。固定间隔重试会制造重试风暴，应该改成指数退避加随机抖动，并限制重试次数。其次看本地并发和 QPS 是否超过上游限制，有没有利用 `Retry-After`。最后检查有没有把不可重试的请求也拿去重试，例如参数错误或余额不足。

### Q4：`finish_reason` 有哪些常见值，Agent 应该怎么处理？

`stop` 表示正常结束；`length` 表示达到 `max_tokens` 被截断；`tool_calls` 表示模型请求调用工具；`content_filter` 表示内容被过滤。前两种通常作为最终结果处理，`length` 不能当成完整 JSON 去解析；`tool_calls` 要进入下一轮工具执行；`content_filter` 需要给出明确提示。

### Q5：为什么解析 SSE 不建议用 `bufio.Scanner`？

`bufio.Scanner` 默认单行最多 64KB，超过会返回 `ErrTooLong` 并停止读取。改用 `bufio.Reader` 后，要自己处理没有换行符结尾的最后一行、超长行累积、`\r\n` 和注释行，也要注意及时关闭 body。

### Q6：怎样提高 Prompt Cache 命中率？

缓存通常从前缀开始匹配，所以跨请求不变的内容要放前面：系统提示词、工具定义（顺序固定）、公共资料。会变化的内容放后面，比如当前时间、用户 ID、最近的用户消息。另外，工具定义列表要先排序，避免 Go map 遍历顺序随机导致前缀每次都变。

### Q7：流式输出已经吐了 500 个字，突然 EOF，后端应该怎么做？

不能再自动重试，因为前面内容已经发给调用方了。应该把这种情况当作错误或者不完整结果处理，通知上层。如果是内部落库，要标记为未完成，避免把半截回答当成完整答案。只有在还没有向调用方输出任何内容时，才适合重新发起请求。

### Q8：为什么生产环境要调 `http.Client.Transport`？

默认 Transport 的每个主机连接数和空闲连接数比较保守，高并发调用 LLM API 时容易频繁建连、触发 TLS 握手。可以适当提高 `MaxIdleConnsPerHost`，设置 `IdleConnTimeout` 和 `TLSHandshakeTimeout`。同时要避免设置过短的 `http.Client.Timeout` 截断长流式响应。
