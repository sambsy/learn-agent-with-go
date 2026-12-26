# Stage 2：工具调用与 ReAct 循环

对应学习指南：[../docs/stage-2-tool-react.md](../docs/stage-2-tool-react.md)

独立的 Go Module（`learn-agent-with-go/stage2`）。在前一阶段的基础上新增 `tool` 和 `agent` 两个包。

## 目录结构

```text
stage2/
├── go.mod
├── README.md
├── cmd/agent/main.go               # CLI：ReAct 演示、HITL 终端审批
└── internal/
    ├── config/ llm/ memory/ schema/
    ├── tool/
    │   ├── tool.go                 # Tool 接口、Registry、Definitions 排序
    │   ├── middleware.go           # 日志 / 审批 / 超时 / panic 恢复 / 截断
    │   ├── executor.go             # 并发执行器，单个工具失败不取消其他工具
    │   ├── builtin.go              # calculator / time / weather / 幂等邮件 mock
    │   └── tool_test.go
    └── agent/
        ├── loop_detector.go        # 基于规范化 JSON 的循环检测
        ├── react.go                # ReAct 运行时、护栏、优雅收尾、流式工具调用拼接
        └── react_test.go
```

## 执行流程

```mermaid
flowchart TB
    Start["用户目标"] --> Loop{"Step <= MaxSteps?"}
    Loop -- 否 --> Wrap["收尾：去掉工具定义，总结已有结果"]
    Loop -- 是 --> Asm["组装上下文（扣掉工具定义的 Token）"]
    Asm --> LLM["llm.Client.Generate"]
    LLM --> HasTC{"有 tool_calls?"}
    HasTC -- 否 --> Done["返回最终回答"]
    HasTC -- 是 --> Budget{"Token 预算超限?"}
    Budget -- 是 --> Wrap
    Budget -- 否 --> LD{"循环检测"}
    LD -- "第一次重复" --> Warn["注入警告 Tool 消息"] --> Loop
    LD -- "第二次重复" --> Wrap
    LD -- 正常 --> Exec["Executor.ExecuteBatch"]
    Exec --> MW["Middleware：Logging -> Approval -> Timeout -> PanicRecover -> Truncation"]
    MW --> Append["按 tool_call_id 回填 Tool 消息"] --> Loop
```

## 实现说明

### 工具定义与注册

`Registry.Register` 拒绝重名工具，避免后注册的覆盖前面的。`Definitions()` 导出给模型前会对工具名排序。Go map 的遍历顺序是随机的，如果不排序，每轮发给模型的工具定义顺序都可能变化，Prompt Cache 就很难命中。

如果工具没有提供 Schema，会补一个默认的 `{"type":"object","properties":{}}`。

### 中间件链

中间件采用和 `net/http` 类似的做法：`Chain(base, mws...)` 把多个处理器串起来。默认顺序是：

```text
Logging -> Approval -> Timeout -> PanicRecover -> Truncation
```

`WithTimeout` 会在子 goroutine 里执行工具，所以它内部也做了一次 `recover`，否则子 goroutine 里的 panic 会绕过外层的 PanicRecover 直接终止进程。

`WithTruncation` 按 `[]rune` 截断，避免切坏 UTF-8 字符，并在结果里说明原始长度和截断后的长度，方便模型调整查询。

### 并发执行工具

`Executor.ExecuteBatch` 使用 `sync.WaitGroup`、缓冲 channel 信号量和固定长度的结果切片。每个 goroutine 只写自己对应的 `results[idx]`，不需要加锁，结果顺序也和请求顺序一致。

这里没有用 `errgroup.WithContext`，因为它在任意子任务失败时会取消共享 context。实际场景里，同一轮查天气失败不应该连带取消旁边的计算任务。工具的业务错误会包装成 `Result{IsError: true}` 回喂给模型，只有父 context 被取消时才停止整批任务。

### 风险等级与审批

`Tool.RiskLevel()` 区分 `read`、`write`、`destructive`。`WithApproval` 只对后两种调用确认钩子。

`send_email_mock` 用来演示副作用工具的处理方式：调用时必须提供 `idempotency_key`，内部用 map 记录已处理过的键，同一个键再次调用会返回 deduplicated 结果，不会重复发送。

`calculator` 是一个简单的四则运算解析器，支持括号、加减乘除，处理了除零和溢出，不使用 shell 或 eval。

### 循环检测

`LoopDetector` 先把参数 JSON 反序列化再重新序列化，得到稳定的键顺序，然后对 `toolName + "\x00" + canonicalJSON` 计算 SHA-256 指纹。这样 `{"a":1,"b":2}` 和 `{"b":2,"a":1}` 会被视为同一次调用。

检测窗口支持连续重复（A, A）和周期重复（A, B, A, B）。第一次检测到重复时先注入一条警告消息，让模型自己纠正；第二次再触发强制收尾。

### 收尾

触发 `max_steps`、`budget_exceeded`、`loop_detected` 或 `timeout` 时，如果历史最后一条是带 `tool_calls` 的 assistant 消息，先补上对应的占位 tool 消息，否则下一次请求会因为消息不配对被 API 拒绝。

然后用一个独立的短超时 context 调用模型总结已有结果，这次不传工具定义，让模型直接给出阶段性回答。

### 流式工具调用拼接

`ToolCallAccumulator` 按 `ToolCall.Index` 保存槽位，把 SSE delta 中的 id、name 和 arguments 片段拼起来，最后按 index 升序输出。

## 运行与测试

```bash
cd stage2

go test -race -v ./...

# 查天气和计算
go run ./cmd/agent -prompt="请帮我查一下北京和上海的天气，并计算 (12 + 6) * 2。"

# 演示写操作和终端审批
go run ./cmd/agent -prompt="帮我给 test@example.com 发一封主题为日报的邮件，内容是本周项目进展。"
```

## 相关知识点

| 主题 | 说明 | 代码位置 |
| :--- | :--- | :--- |
| ReAct | 模型决策 -> 工具执行 -> 结果回填，循环到得到答案 | `agent/react.go` |
| Function Calling | 使用模型原生的结构化工具调用，不解析文本 Action | `llm`、`agent/react.go` |
| 工具设计 | 描述清楚适用场景，参数扁平，错误信息可操作 | `tool/builtin.go` |
| 幂等 | 相同幂等键只执行一次副作用 | `tool/builtin.go` |
| 局部失败 | 单个工具报错回喂模型，不取消同轮其他工具 | `tool/executor.go` |
| 终止原因 | `stop` / `max_steps` / `loop_detected` / `budget_exceeded` / `timeout` | `agent/react.go` |

完整概念和练习见：[../docs/stage-2-tool-react.md](../docs/stage-2-tool-react.md)。
