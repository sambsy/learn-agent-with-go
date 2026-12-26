# Stage 2：Tool Calling 与 ReAct 执行循环（独立模块）

本目录是一个**完全独立、零跨阶段依赖、零第三方依赖**的 Go Module（`module learn-agent-with-go/stage2`），对应学习指南 [../docs/stage-2-tool-react.md](../docs/stage-2-tool-react.md)。

## 1. 目录结构与增量说明

相对 Stage 1，本模块内置了独立的 `config`、`llm`、`memory`、`schema` 副本（零跨目录 `import`），并新增 `internal/tool` 与 `internal/agent` 两个核心子包：

```text
stage2/
├── go.mod                          # 独立模块 learn-agent-with-go/stage2（go 1.24，零外部依赖）
├── README.md                       # 本文：实现级技术方案、设计原因与相关知识
├── cmd/agent/main.go               # CLI：ReAct 轨迹展示、并发工具执行、终端 HITL [y/N] 审批
└── internal/
    ├── config/ llm/ memory/ schema/ # 独立拷贝的 Stage 0/1 基础能力
    ├── tool/
    │   ├── tool.go                 # Tool 契约、RiskLevel、FuncTool、确定性排序 Registry
    │   ├── middleware.go           # 洋葱模型：日志 / 审批 / 超时 / Panic 恢复 / 输出截断
    │   ├── executor.go             # 受控并发批量执行器（无 fail-fast、槽位保序）
    │   ├── builtin.go              # 确定性本地工具（calculator / time / weather / 幂等 email mock）
    │   └── tool_test.go
    └── agent/
        ├── loop_detector.go        # 规范化 JSON SHA-256 指纹循环检测器
        ├── react.go                # ReAct 运行时、护栏、优雅收尾、流式 ToolCallAccumulator
        └── react_test.go
```

## 2. 核心架构与执行流程

```mermaid
flowchart TB
    Start["User Goal"] --> Loop{"Step <= MaxSteps?"}
    Loop -- 否 --> Wrap["gracefulWrapUp<br/>(去掉 Tools 总结)"]
    Loop -- 是 --> Asm["ContextAssembler<br/>(含 toolDefTokens 扣减)"]
    Asm --> LLM["llm.Client.Generate"]
    LLM --> HasTC{"有 ToolCalls?"}
    HasTC -- 否 --> Done["返回 FinalAnswer (TermStop)"]
    HasTC -- 是 --> Budget{"TotalTokens >= Max?"}
    Budget -- 是 --> Wrap
    Budget -- 否 --> LD{"LoopDetector<br/>重复 / A→B→A→B?"}
    LD -- "第 1 次" --> Warn["注入警告 ToolMessage 自纠"] --> Loop
    LD -- "第 2 次" --> Wrap
    LD -- 否 --> Exec["Executor.ExecuteBatch<br/>(WaitGroup + 信号量 + 固定槽位)"]
    Exec --> MW["Middleware 洋葱链:<br/>Logging → Approval → Timeout → PanicRecover → Truncation"]
    MW --> Append["按 tool_call_id 回填 Messages"] --> Loop
```

## 3. 详细实现细节与设计原因

### 3.1 `Registry.Definitions()` 固定字典序排序（`internal/tool/tool.go`）
- **实现细节**：导出工具列表给 LLM 前执行 `sort.Strings(names)`；若工具 `InputSchema()` 为空，则补齐合法默认 `{"type":"object","properties":{}}`；`Register` 对重名工具直接报错拒绝覆盖。
- **设计原因**：Go 的 `map` 遍历顺序每次随机。如果不排序，每次请求发送的 `tools` 数组顺序都可能变化，从而**彻底击穿 Prefix Caching**，导致输入成本与 TTFT 成倍上涨。

### 3.2 洋葱模型 Middleware 链（`internal/tool/middleware.go`）
- **实现细节**：借鉴 `net/http.Handler` 实现 `Chain(base, mws...)`，默认推荐顺序：`WithLogging → WithApproval → WithTimeout → WithPanicRecover → WithTruncation`。
- **设计原因**：
  - 将超时、审批、Panic 恢复、截断等横切逻辑与具体工具业务解耦，新增任何工具（包括 Stage 4 的 MCP 工具）自动获得全部安全护栏。
  - **两层 Panic 捕获**：`WithTimeout` 内部启动子 goroutine 时额外做一层 `recover()`，防止工具在子 goroutine 中 panic 绕过外层 `WithPanicRecover` 导致整个进程崩溃。
  - **截断带可行动提示**：`WithTruncation` 按 `[]rune` UTF-8 安全截断，并附加“原长 N 字符，已截断前 M 字符，请使用更精确的过滤条件重试”，引导模型改进查询而不是误以为结果完整。

### 3.3 并发工具执行：刻意放弃 `errgroup` 的 Fail-Fast（`internal/tool/executor.go`）
- **实现细节**：使用 `sync.WaitGroup` + 缓冲 channel 并发信号量 `sem` + 预分配固定长度切片 `results := make([]ExecutionResult, len(calls))`，每个 goroutine 独占写入 `results[idx]`。
- **设计原因**：
  - `errgroup.WithContext` 在任意一个子任务返回 error 时会 cancel 共享 `ctx`。在 Agent 场景下，如果同一轮查天气报错了，**绝不应连带杀死**旁边正常运行的计算器或数据库查询。
  - 固定槽位写入无需加锁且天然保持返回顺序与请求顺序一致。
  - 业务错误一律包装为 `Result{IsError: true, Content: "可纠错的提示"}` 回填给模型，让模型在下一轮同时看到成功结果与失败原因并自行决策。

### 3.4 风险分级 HITL 与幂等键演示（`internal/tool/builtin.go`）
- **实现细节**：
  - `Tool.RiskLevel()` 区分 `read` / `write` / `destructive`；`WithApproval` 仅对 `write`/`destructive` 触发 `ConfirmHook`。
  - `send_email_mock` 强制要求 `idempotency_key`，使用 `sync.Mutex` 保护的内存 map 做重复发送去重，第二次调用返回 `{"status":"deduplicated"}`。
  - 内置 `calculator` 采用纯 Go 递归下降四则运算解析器（支持 `+ - * / ()`、除零检查、溢出检查），绝不使用 Shell 或 `eval`。
- **设计原因**：模型可能因重试或循环震荡重复调用副作用工具，**审批防误操作 + 幂等键防重复执行**是生产级工具必备的双重防线。

### 3.5 循环检测：规范化 JSON 指纹 + 两阶段介入（`internal/agent/loop_detector.go`）
- **实现细节**：把参数 JSON 反序列化再序列化（Go `encoding/json` 会对 map key 自动字典序排序），拼接 `toolName + "\x00" + canonicalJSON` 计算 SHA-256 前 12 字节 hex 指纹，维护滑动窗口检测连续重复（`A, A`）与周期震荡（`A, B, A, B`）。
- **设计原因**：
  - 防止模型用 `{"a":1,"b":2}` 与 `{"b":2,"a":1}` 绕过朴素字符串比对。
  - 采用“**首次命中注入警告给模型自纠 → 二次命中才强制熔断**”的两阶段策略，既保留纠错机会又杜绝死循环烧钱。

### 3.6 触达护栏后的优雅收尾 `gracefulWrapUp`（`internal/agent/react.go`）
- **实现细节**：触发 `max_steps`、`budget_exceeded`、`loop_detected` 或 `timeout` 时，检查历史末尾是否存在未配对的 `assistant(tool_calls)`，若有则先补齐占位 `tool` 响应（防止 API 报 `400`），再用 `context.WithoutCancel(ctx)` 派生 20s 独立短超时总结上下文，**刻意不传 `Tools` 字段**调用一次 LLM 输出阶段性结论。
- **设计原因**：用户宁可拿到“已查到 A 和 B，因步数限制未查 C”的阶段性结果，也不希望看到冷冰冰的报错中断。

### 3.7 流式 `ToolCallAccumulator`（`internal/agent/react.go`）
- **实现细节**：按 `ToolCall.Index` 维护槽位，逐步拼接 SSE delta 中的 `ID`、`Type`、`Function.Name` 与 `Function.Arguments`，最终按 `index` 升序输出。
- **设计原因**：SSE 流中模型往往分多个 chunk 吐出同一条工具调用的 JSON 参数片段，不能对单 chunk 直接反序列化；先预留拼接器可平滑升级到流式 ReAct。

## 4. 相关核心知识速查

| 知识主题 | 核心概念 | 在本阶段代码中的对应体现 |
| :--- | :--- | :--- |
| **ReAct 范式** | Thought/Reason → Action(Tool Call) → Observation(Tool Result) 循环迭代，显著降低幻觉 | `Agent.Run` 主循环 |
| **原生 Function Calling vs 文本 ReAct** | 原生模式经模型微调支持结构化 JSON 参数，可靠度远高于正则解析 `Action: ...` | `llm.Request.Tools` 与 `FinishReasonToolCalls` |
| **ACI（Agent-Computer Interface）** | 工具粒度要适中、参数扁平、描述写清“何时用/何时不用”，避免把 100+ 零碎 API 1:1 透传 | `builtin.go` 中清晰的 Schema 与错误提示 |
| **工具幂等性（Idempotency）** | 相同 `idempotency_key` 多次执行只产生一次副作用，防范重试/循环导致的资损 | `send_email_mock` 的去重表 |
| **Fail-Fast vs 局部降级** | 批处理并发中应区分“父 `ctx` 取消（全停）”和“单个工具业务报错（局部回喂）” | `Executor.ExecuteBatch` |
| **业务终态指标** | `stop` / `max_steps` / `loop_detected` / `budget_exceeded` / `timeout` 是 Agent 健康度核心信号 | `TerminationReason`（Stage 6 直接接入 Prometheus） |

## 5. 单元测试覆盖与运行

**单测覆盖（`internal/tool` + `internal/agent`）**：
- `TestRegistrySortedDefinitionsAndDuplicateCheck`：验证字典序排序与重名拦截。
- `TestExecutorParallelWithoutFailFast`：慢成功工具、业务报错工具与 Panic 工具同轮并发，验证互不连带取消与槽位保序。
- `TestMiddlewareApprovalAndTruncation`：HITL 拒绝回喂、批准放行 + 幂等去重、UTF-8 中文安全截断。
- `TestBuiltinCalculator`：括号优先级与除零拦截。
- `TestReActMultiStepAndParallelTools` / `TestReActLoopDetectionWarnThenTrip` / `TestReActMaxStepsGracefulWrapUp` / `TestToolCallAccumulator` / `TestLoopDetectorCanonicalJSON`。

```bash
cd stage2

# 1. 运行全部单元测试（开启竞态检测）
go test -race -v ./...

# 2. 运行 ReAct CLI（自动读取 ../.env 中的 DeepSeek 配置）
go run ./cmd/agent -prompt="请帮我查一下北京和上海的天气，并计算 (12 + 6) * 2。"

# 3. 触发 write 工具与 HITL 终端审批演示
go run ./cmd/agent -prompt="帮我给 test@example.com 发一封主题为日报的邮件，内容是今天完成了 Stage 2。"
```

> 进阶概念、学习资料与高频面试题见 [../docs/stage-2-tool-react.md](../docs/stage-2-tool-react.md)。
