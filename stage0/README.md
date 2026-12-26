# Stage 0：最小 LLM 调用与流式通信（独立模块）

本目录是一个**完全独立、零跨阶段依赖、零第三方依赖**的 Go Module（`module learn-agent-with-go/stage0`），对应学习指南 [../docs/stage-0-llm-client.md](../docs/stage-0-llm-client.md)。

## 1. 目录结构

```text
stage0/
├── go.mod                      # 独立模块 learn-agent-with-go/stage0（go 1.24，零外部依赖）
├── README.md                   # 本文：实现级技术方案与设计原因
├── cmd/agent/main.go           # CLI 入口：流式/同步演示、Ctrl+C 即刻取消、slog 脱敏日志
└── internal/
    ├── config/
    │   ├── config.go           # 环境变量与 .env 加载、校验、API Key 脱敏
    │   └── config_test.go      # 配置默认值、校验、脱敏与 .env 优先级单测
    └── llm/
        ├── types.go            # 统一消息/请求/响应/流事件与 Provider 接口
        ├── errors.go           # 结构化 APIError、可重试判定、Retry-After 解析
        ├── retry.go            # 指数退避 + Full Jitter、可中断等待、并发/QPS 限流
        ├── sse.go              # 基于 bufio.Reader 的 SSE 流式分帧解析器
        ├── openai.go           # OpenAI/DeepSeek 兼容 HTTP/SSE Provider 实现
        ├── client.go           # 统一 Client、Functional Options、日志与安全重试
        └── llm_test.go         # RoundTripper + io.Pipe 离线单测
```

## 2. 调用链路与分层架构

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
    Client->>Limiter: Acquire(ctx)（并发槽位 + QPS 间隔）
    loop 最多 MaxRetries+1 次（流式仅在未吐出 chunk 前允许）
        Client->>Prov: 调用底层 Provider
        Prov->>API: HTTP POST /chat/completions
        API-->>Prov: 200 OK (text/event-stream)
        Prov->>SSE: Next() 按空行分帧、跳过心跳注释
        SSE-->>Prov: data JSON / [DONE]
        Prov-->>Client: StreamEvent (delta / tool_call / usage / done)
        Client-->>CLI: yield(ev, nil)
    end
    Client->>Limiter: defer release()
```

## 3. 详细技术方案与设计原因

### 3.1 统一 `Provider` 接口与字段预留（`internal/llm/types.go`）
- **方案**：定义厂商无关的 `Message`、`Request`、`Response`、`Usage`、`StreamEvent` 与 `Provider` 接口；在 `Request` / `Message` 中预先保留 `ResponseFormat`、`ToolCalls`、`ToolCallID`、`Tools`、`ToolChoice`、`CachedTokens` 等字段。
- **设计原因**：
  - 避免业务层直接耦合某个厂商 SDK 的请求/响应结构体，切换 OpenAI、DeepSeek、Ollama 或其他兼容端点只需更换配置或新增 Adapter。
  - 预先留好字段能让 Stage 1/2/6 平滑扩展，不必在每个阶段重写核心协议类型。
  - `CachedTokens` 从 Stage 0 就纳入计量，便于后续监控 Prompt Cache 命中率与成本优化。

### 3.2 `Stream()` 采用 `iter.Seq2[StreamEvent, error]` 而非 `chan` + goroutine
- **方案**：利用 Go 1.23+ 标准库迭代器，让 `Provider.Stream` 和 `Client.Stream` 返回 `iter.Seq2[StreamEvent, error]`，在调用方 goroutine 内同步拉取 SSE 事件。
- **设计原因**：
  - **零后台 goroutine 泄漏**：如果使用 `chan` 模式且忘记在后台发送侧 `select { case ch <- ev: case <-ctx.Done(): }`，调用方提前 `break` 或出错退出就会永久阻塞 goroutine；`iter.Seq2` 在调用方 `break` 时 `yield` 直接返回 `false`，外层函数立即执行 `defer httpResp.Body.Close()` 并返回。
  - 逻辑线性可读，错误无需额外开 error channel 传递。
- **放弃的替代方案**：返回 `(<-chan StreamEvent, <-chan error)` 双 channel 模式（调用复杂、容易泄漏、需要额外的关闭协议）。

### 3.3 SSE 解析器使用 `bufio.Reader` 而非 `bufio.Scanner`（`internal/llm/sse.go`）
- **方案**：`newSSEReader` 使用 `bufio.NewReaderSize(r, 64*1024)` + `ReadString('\n')`，按 SSE 规范处理空行分帧、跳过 `:` 开头的心跳注释行、剥离冒号后单个前导空格，支持多行 `data:` 拼接。
- **设计原因**：
  - `bufio.Scanner` 默认单行上限为 **64KB**，当模型流式吐出超长代码块或大 Tool Call JSON 分片时会触发 `ErrTooLong` 导致流异常中断；`ReadString('\n')` 无固定行长上限（已在 `TestOpenAIStreamWithCommentsUsageAndLargeLine` 中用 80KB 单行实测验证）。
  - 忽略 `:` 注释行可以兼容网关/厂商发送的 `: keep-alive` 保活心跳，避免误报 JSON 解析错误。

### 3.4 分层超时：刻意不设置短全局 `http.Client.Timeout`（`internal/llm/openai.go`）
- **方案**：`OpenAIProvider` 自定义 `http.Transport`，分别设置 `DialContext.Timeout`（10s）、`TLSHandshakeTimeout`（10s）、`ResponseHeaderTimeout`（默认 30s，控制首字节/响应头上限）以及连接池参数（`MaxIdleConnsPerHost: 32`），但**不设置 `http.Client.Timeout`**；整体调用时长由 `Client` 层 `context.WithTimeout` 控制（默认 120s）。
- **设计原因**：
  - `http.Client.Timeout` 会把读取 `resp.Body` 的整个时间算进去；对于正常的长时间流式输出（例如持续吐字 40 秒），设置一个 30 秒的全局 `Client.Timeout` 会把正常回答直接截断。
  - 分层超时同时兼顾了“快速发现上游卡死（建连/响应头超时）”与“允许长流完整结束”。

### 3.5 流式 `include_usage`、中途错误与异常截断检测（`internal/llm/openai.go`）
- **方案**：
  - 流式请求自动附带 `stream_options: {"include_usage": true}`，兼容部分厂商在 `[DONE]` 前发一条 `choices: []` 但带 `usage` 的事件。
  - 检查每个 SSE chunk 的 `chunk.Error` 字段；即使 HTTP 状态码已是 `200 OK`，中途下发 error JSON 也会被转为结构化 `*APIError` 上报。
  - 循环结束时检查 `if !sawDone && finishReason == ""`，两者都缺失则视为流被异常中断并返回错误。
- **设计原因**：
  - SSE 一旦写出响应头，HTTP 状态码永远是 `200`，绝不能靠 HTTP 200 判断流式调用一定成功。
  - 明确区分“正常结束（有 `[DONE]` 或 `finish_reason`）”与“网络半路断开（静默 EOF）”，防止调用方把半截回答当完整结果入库。

### 3.6 结构化错误分类与 `Retry-After`（`internal/llm/errors.go`）
- **方案**：定义 `*APIError` 封装 `StatusCode`、`Code`、`Type`、`Message`、`RequestID`、`RetryAfter`、`Retryable`；仅对 `429` 和 `5xx`（以及非 `context` 取消的网络临时错误）标记为可重试，对 `400`/`401`/`403`/`404` 立即快速失败。
- **设计原因**：
  - 参数错误、鉴权失败等重试 100 次也不可能成功，只会浪费延迟和配额。
  - 解析 `Retry-After` 支持秒数和 HTTP-date 两种 RFC 标准格式，优先尊重上游限流指示。

### 3.7 指数退避 + Full Jitter 与可中断睡眠（`internal/llm/retry.go`）
- **方案**：`RetryPolicy.NextDelay` 实现 AWS 推荐的 Full Jitter：`random(0, min(MaxDelay, BaseDelay * 2^attempt))`，并使用 `min(attempt, 30)` 防止移位溢出；等待采用 `sleepWithContext`（`time.NewTimer` + `select` 监听 `ctx.Done()`）。
- **设计原因**：
  - 固定间隔或无抖动的指数退避在大量并发请求同时遭遇 `429` 时会产生“重试风暴（Thundering Herd）”，同一时刻再次打爆上游。
  - 不用 `time.Sleep` 是为了让 Ctrl+C 或上游请求取消能够**毫秒级打断**退避等待，而不是傻等几秒。

### 3.8 流式重试安全边界（`internal/llm/client.go`）
- **方案**：`Client.Stream` 维护 `emitted` 布尔标记，**仅在尚未向调用方 yield 任何事件前**（如连接失败、`429`/`503` 首包报错）允许自动重试；一旦 `emitted == true`，后续任何错误立即透传终止。
- **设计原因**：
  - 如果已经把前半段文字推给前端终端/浏览器，静默重试会导致用户看到两段重复甚至矛盾的文本拼接。

### 3.9 并发信号量 + 可选 QPS 限流（`internal/llm/retry.go`）
- **方案**：用带缓冲 channel 实现并发信号量 `MaxConcurrent`，用互斥锁 + `nextTime` 计算实现可选 `RateLimitRPS` 平滑间隔限流；两者均响应 `ctx.Done()`，并在间隔等待被取消时正确归还已占用的并发槽位。
- **设计原因**：
  - 防止上游抖动或调用方突发流量时堆积大量并发 goroutine，零第三方依赖即可覆盖学习与中小规模工具需求。

### 3.10 零依赖 `.env` 加载、配置脱敏与 CLI（`internal/config/config.go`、`cmd/agent/main.go`）
- **方案**：
  - `LoadDotEnv` 仅在环境变量**尚未存在**时写入（系统环境变量优先级高于 `.env`），文件不存在时静默忽略。
  - `cmd/agent/main.go` 依次尝试 `./.env` 和 `../.env`，避免把真实 AK 复制到每个 stage 目录。
  - `Config.MaskedAPIKey()` 对日志输出脱敏，仅保留前 4 位与后 4 位。
- **设计原因**：
  - 保持零依赖的同时获得开箱即用的本地体验，同时满足容器/CI 中“系统环境变量覆盖本地文件”的标准 12-Factor 原则。

### 3.11 测试设计：为什么用 `RoundTripper` + `io.Pipe`（`internal/llm/llm_test.go`）
- **方案**：通过 `WithHTTPClient(&http.Client{Transport: roundTripFunc(...)})` 注入内存 Mock，并用 `io.Pipe` 模拟分片 SSE 与 `context.Canceled` 即时中断。
- **设计原因**：
  - 不需要绑定本地 TCP 端口（在受限沙箱/CI 环境下 `httptest.NewServer` 可能因权限失败），执行更快、无端口冲突、100% 确定性。

## 4. 运行与测试

```bash
cd stage0

# 1. 运行全部单元测试（开启竞态检测）
go test -race -v ./...

# 2. 流式调用（自动读取 ../.env 中的 DeepSeek 配置）
go run ./cmd/agent -stream=true -prompt="用三句话介绍什么是 AI Agent。"

# 3. 同步调用
go run ./cmd/agent -stream=false -prompt="用一句话解释 SSE。"
```

**单元测试覆盖**：
- `internal/config`：默认值与必填校验、短/长 Key 脱敏、自定义数值解析、`.env` 注释/引号/覆盖优先级与缺失跳过。
- `internal/llm`：同步成功解析、`>64KB` 长行 SSE + `: keep-alive` 心跳 + `[DONE]` 前置 `usage`、`429` 退避恢复、`400` 不重试、流式首包前重试、首包后截断严禁重试、`ctx.Cancel` 即时终止。

## 5. 相关核心知识速查

| 知识维度 | 核心概念 / 公式 / 规范 | 在本阶段的落地 |
| :--- | :--- | :--- |
| **SSE 流式协议** | 基于 HTTP `text/event-stream`，按空行 `\n\n` 分帧；`:` 开头为心跳注释行；以 `data: [DONE]` 标记结束。一旦发出 HTTP 200 响应头，中途错误只能通过 JSON chunk 传递。 | `internal/llm/sse.go` 用 `bufio.Reader` 规避 `Scanner` 64KB 上限；`openai.go` 检查 `chunk.Error` 与静默 EOF。 |
| **分层超时设计** | `DialTimeout` + `TLSHandshakeTimeout` + `ResponseHeaderTimeout`（管首字节/建连）与 `context.WithTimeout`（管整条长流）；切忌设短全局 `http.Client.Timeout`。 | `internal/llm/openai.go` 自定义 `http.Transport`，`client.go` 统一控制总超时。 |
| **Full Jitter 退避** | `delay = random(0, min(MaxDelay, BaseDelay * 2^attempt))`；叠加 `Retry-After`（秒或 HTTP-date）可防止高并发 429 重试风暴。 | `internal/llm/retry.go` + `errors.go`；等待使用 `time.NewTimer` + `select <-ctx.Done()`。 |
| **流式重试边界** | 仅当尚未向调用方吐出任何 chunk（`emitted == false`）时允许重试，否则会造成文本重复拼接。 | `Client.Stream` 内显式维护 `emitted` 状态位。 |
| **Go `iter.Seq2`** | Go 1.23+ 拉取式迭代器，调用方 `break` 时 `yield` 返回 `false`，同步触发 `defer resp.Body.Close()`，无后台 goroutine 泄漏风险。 | `Provider.Stream` 与 `Client.Stream` 统一返回 `iter.Seq2[StreamEvent, error]`。 |
| **Prompt Cache 计量** | 主流模型（如 DeepSeek/OpenAI）自动缓存相同请求前缀，`cached_tokens` 单价显著低于普通输入 token。 | `Usage.CachedTokens` 从 Stage 0 就预留并透传。 |
| **12-Factor 配置** | 系统环境变量优先级高于本地 `.env` 文件；日志严禁打印明文 AK。 | `LoadDotEnv` 仅填充未设置变量；`MaskedAPIKey()` 仅保留首尾 4 位。 |

完整学习资料与面试题见：[../docs/stage-0-llm-client.md](../docs/stage-0-llm-client.md)。
