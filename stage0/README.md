# Stage 0：LLM 客户端与流式调用

对应学习指南：[../docs/stage-0-llm-client.md](../docs/stage-0-llm-client.md)

这是一个独立的 Go Module（`learn-agent-with-go/stage0`），只使用标准库，不依赖其他 stage。

## 目录结构

```text
stage0/
├── go.mod                      # module learn-agent-with-go/stage0（go 1.27.5）
├── README.md
├── cmd/agent/main.go           # CLI：流式/同步调用、Ctrl+C 取消、slog 日志
└── internal/
    ├── config/
    │   ├── config.go           # 读取环境变量与 .env，校验配置，脱敏 API Key
    │   └── config_test.go
    └── llm/
        ├── types.go            # Message / Request / Response / StreamEvent / Provider
        ├── errors.go           # APIError、可重试判断、Retry-After 解析
        ├── retry.go            # 指数退避 + Full Jitter、可取消等待、并发和 QPS 限流
        ├── sse.go              # 基于 bufio.Reader 的 SSE 解析
        ├── openai.go           # OpenAI / DeepSeek 兼容的 HTTP 和 SSE 实现
        ├── client.go           # Client、Functional Options、日志、安全重试
        └── llm_test.go         # 用 RoundTripper + io.Pipe 做离线测试
```

## 调用流程

```mermaid
sequenceDiagram
    participant CLI as cmd/agent
    participant Client as llm.Client
    participant Limiter as rateLimiter
    participant Retry as RetryPolicy
    participant Prov as OpenAIProvider
    participant SSE as sseReader
    participant API as LLM API

    CLI->>Client: Stream(ctx, req) / Generate(ctx, req)
    Client->>Limiter: Acquire(ctx)
    loop 最多 MaxRetries+1 次
        Client->>Prov: 调用 Provider
        Prov->>API: POST /chat/completions
        API-->>Prov: 200 OK (text/event-stream)
        Prov->>SSE: 按空行分帧，跳过注释行
        SSE-->>Prov: data JSON / [DONE]
        Prov-->>Client: StreamEvent
        Client-->>CLI: yield(ev, nil)
    end
    Client->>Limiter: release()
```

## 实现说明

### 统一的 Provider 接口

`internal/llm/types.go` 定义了与厂商无关的 `Message`、`Request`、`Response`、`Usage`、`StreamEvent` 和 `Provider` 接口，并保留了 `ResponseFormat`、`ToolCalls`、`ToolCallID`、`Tools`、`ToolChoice`、`CachedTokens` 等字段。上层业务不需要直接依赖某个厂商 SDK；后面几个阶段也可以直接复用这些类型。

### Stream 返回迭代器

`Provider.Stream` 和 `Client.Stream` 返回 `iter.Seq2[StreamEvent, error]`。事件在调用方 goroutine 中同步产生，调用方 `break` 退出时，迭代器会返回 `false`，随后 `defer` 关闭响应体。相比后台 goroutine 加 channel 的写法，不容易出现忘记监听 `ctx.Done()` 导致的泄漏。

### SSE 解析

`sse.go` 用 `bufio.NewReaderSize(r, 64*1024)` 和 `ReadString('\n')` 读取。之所以不用 `bufio.Scanner`，是因为它默认单行上限 64KB，遇到长代码块或大的工具调用 JSON 可能报 `ErrTooLong`。

解析时处理了这些情况：空行分帧、以 `:` 开头的心跳注释、多行 `data:` 拼接、最后一个没有换行符的事件。测试里用 80KB 的单行数据验证过。

### 分层超时

`OpenAIProvider` 自己配置了 `http.Transport`：

- `DialContext.Timeout`：10s
- `TLSHandshakeTimeout`：10s
- `ResponseHeaderTimeout`：默认 30s
- `MaxIdleConnsPerHost`：32

这里没有设置 `http.Client.Timeout`，因为它会把读 body 的时间也算进去，长流式输出会被中途截断。整个调用的时间上限由 `Client` 层的 `context.WithTimeout` 控制，默认 120s。

### 流式响应处理

- 请求自动带上 `stream_options: {"include_usage": true}`。
- 有些厂商会在 `[DONE]` 前发一条 `choices` 为空但带 `usage` 的事件，代码会单独记录。
- 会检查每个 chunk 里的 `error` 字段。即使 HTTP 状态码是 200，中途返回的错误也会转成 `*APIError`。
- 如果既没收到 `[DONE]`，也没收到 `finish_reason`，就认为流被异常中断并返回错误。

### 错误分类与重试

`*APIError` 包含状态码、错误码、类型、消息、请求 ID、`RetryAfter` 和是否可重试。`429`、`5xx` 以及非取消类的网络错误可以重试；`400`、`401`、`403`、`404` 直接返回。`Retry-After` 支持秒数和 HTTP-date 两种格式。

重试间隔采用 Full Jitter：

```text
delay = random(0, min(MaxDelay, BaseDelay * 2^attempt))
```

计算指数时把 `attempt` 限制在 30 以内，避免溢出。等待用 `time.NewTimer` 加 `select` 监听 `ctx.Done()`，取消时能立刻返回。

### 流式重试边界

`Client.Stream` 用 `emitted` 记录是否已经向调用方输出过事件。只有还没输出任何内容时，连接失败、首包 `429` 或 `503` 才允许自动重试。一旦已经开始输出，后续错误直接向上返回，避免前端看到重复拼接的内容。

### 并发与 QPS 限流

并发上限用带缓冲的 channel 做信号量。如果配置了 `RateLimitRPS`，再用互斥锁和 `nextTime` 做间隔限流。两者都会响应 `ctx.Done()`；等待期间取消时会归还已经占用的并发槽位。

### 配置加载

`LoadDotEnv` 逐行解析简单的 `KEY=VALUE`，只写入尚未存在的环境变量，所以系统环境变量优先于 `.env`。CLI 会依次查找 `./.env` 和 `../.env`，方便在仓库根目录统一放配置。

`Config.MaskedAPIKey()` 只保留前 4 位和后 4 位，避免日志里出现完整密钥。

### 测试方式

测试通过 `WithHTTPClient` 注入一个实现了 `RoundTrip` 的 mock，不访问网络。SSE 分片和取消场景用 `io.Pipe` 模拟，可以测试首包前失败重试、首包后不重试、`429` 退避、心跳注释、超长行和 `context.Canceled`。

## 运行与测试

```bash
cd stage0

go test -race -v ./...

# 流式调用，自动读取 ../.env
go run ./cmd/agent

# 同步调用
go run ./cmd/agent -stream=false
```

## 相关知识点

| 主题 | 说明 | 代码位置 |
| :--- | :--- | :--- |
| `iter.Seq2` | Go 1.23+ 的拉取式迭代器，调用方退出时能直接关闭响应 | `llm/types.go`、`llm/client.go` |
| SSE | 按行读取、空行分帧、注释行心跳、`[DONE]` 结束 | `llm/sse.go` |
| 指数退避 + Jitter | 避免并发重试同时打向上游，取消时立即中断 | `llm/retry.go` |
| 分层超时 | 响应头超时加外部 context，避免截断长流 | `llm/openai.go`、`llm/client.go` |
| 流式重试边界 | 输出第一个事件后不再自动重试 | `llm/client.go` |

完整概念和练习见：[../docs/stage-0-llm-client.md](../docs/stage-0-llm-client.md)。
