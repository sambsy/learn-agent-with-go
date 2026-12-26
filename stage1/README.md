# Stage 1：对话状态、上下文窗口与结构化输出（独立模块）

本目录是一个**完全独立、零跨阶段依赖、零第三方依赖**的 Go Module（`module learn-agent-with-go/stage1`），对应学习指南 [../docs/stage-1-memory-structured.md](../docs/stage-1-memory-structured.md)。

## 1. 目录结构与增量说明

相对 Stage 0，本模块内置了一份独立的 `internal/config` 与 `internal/llm` 副本（零跨目录 `import`），并新增 `internal/memory` 与 `internal/schema` 两个核心子包：

```text
stage1/
├── go.mod                          # 独立模块 learn-agent-with-go/stage1（go 1.24，零外部依赖）
├── README.md                       # 本文：实现级技术方案与设计原因
├── cmd/agent/main.go               # CLI：chat（多轮对话+裁剪+摘要）与 struct（结构化提取+自修复）
└── internal/
    ├── config/                     # 独立拷贝：环境变量与 .env 加载、脱敏（详见 stage0）
    ├── llm/                        # 独立拷贝：统一 LLM Client 与 SSE（详见 stage0）
    ├── memory/
    │   ├── token.go                # TokenCounter 接口与保守启发式估算器
    │   ├── session.go              # 线程安全 InMemoryStore（深拷贝防篡改 + 摘要存取）
    │   ├── assembler.go            # 预算分配、前缀稳定排序、工具输出折叠、原子回合滑窗
    │   ├── summarizer.go           # 被挤出旧回合的滚动摘要压缩器
    │   └── memory_test.go          # Token、隔离/深拷贝、配对保护、工具折叠单测
    └── schema/
        ├── schema.go               # 轻量 JSON Schema 校验、代码围栏剥离、泛型解码、Repair Loop
        └── schema_test.go          # 校验边界、自修复恢复、length 截断不重试单测
```

## 2. 核心架构与数据流

### 多轮对话上下文组装链路（`-mode=chat`）

```mermaid
flowchart LR
    In["用户输入"] --> Store["InMemoryStore<br/>(按 sessionID 隔离 + 深拷贝)"]
    Sys["静态 SystemPrompt<br/>(Prefix Cache 稳定)"] --> Asm["ContextAssembler"]
    Sum["RollingSummary<br/>(可选历史摘要)"] --> Asm
    Dyn["DynamicContext<br/>(如当前日期)"] --> Asm
    Store --> Asm
    Asm --> Group["1. groupAtomicTurns<br/>绑定 tool_calls ↔ tool"]
    Group --> Compact["2. 工具输出折叠<br/>(超预算优先瘦身旧 tool)"]
    Compact --> Window["3. 倒序保留最新原子回合"]
    Window --> LLM["llm.Client.Stream"]
    Window -. "Evicted 旧回合" .-> Summarizer["SummarizeEvicted<br/>更新滚动摘要"]
```

### 结构化输出与自修复链路（`-mode=struct`）

```mermaid
flowchart LR
    Req["Request + Schema"] --> LLM["llm.Client.Generate<br/>(可选 json_object 模式)"]
    LLM --> Trunc{"finish_reason<br/>== length?"}
    Trunc -- 是 --> Fail["立即报错终止<br/>(不无效重试)"]
    Trunc -- 否 --> Strip["StripCodeFence<br/>剥离 ```json 围栏"]
    Strip --> Val["Schema.Validate<br/>+ DisallowUnknownFields<br/>+ 拒绝尾随文本"]
    Val -- 通过 --> Custom{"CustomValidate?"}
    Custom -- 通过 --> Ok["返回强类型 T"]
    Val -- 失败 --> Repair{"attempt < MaxRepairs?"}
    Custom -- 失败 --> Repair
    Repair -- 是 --> Feed["回喂失败输出与精确报错"] --> LLM
    Repair -- 否 --> Fail
```

## 3. 详细技术方案与设计原因

### 3.1 Token 估算器接口抽象与保守启发式（`internal/memory/token.go`）
- **方案**：定义 `TokenCounter` 接口；默认提供 `HeuristicTokenCounter`——ASCII 按 `(ascii+3)/4`（约 4 字符/token），非 ASCII（中文等）按 `1 rune = 1 token`，外加每条消息固定开销（`4`）和回复引导开销（`3`）。
- **设计原因**：
  - LLM 厂商 tokenizer 并不完全一致，为了保持 Stage 1 零依赖且可快速运行，先用略保守的启发式估算（中文宁可多算不要少算），再配合 `ContextAssembler` 的 `SafetyMarginRatio` 吸收误差。
  - 通过接口抽象，未来在 Stage 6 或生产环境可以零改动替换成 `tiktoken` 或基于上一次响应 `usage.PromptTokens` 校准的估算器。
- **放弃的替代方案**：按 `len(s)/4` 统一估算（在中文场景下会严重低估 3–4 倍，导致实际请求直接超出模型窗口报错）。

### 3.2 线程安全 `InMemoryStore` 与读写深拷贝（`internal/memory/session.go`）
- **方案**：使用 `sync.RWMutex` 保护 `sessions` 与 `summaries` 两个按 `sessionID` 索引的 map；`Append`、`History`、`Replace` 均通过 `cloneMessage` / `cloneMessages` 深拷贝（含 `ToolCalls` 切片）。
- **设计原因**：
  - 避免调用方在组装上下文或做工具结果折叠时**原地修改**存储中的原始历史（例如把历史消息的 `Content` 改写为折叠文本后，下次再想查看或生成摘要就丢失原文）。
  - 并发读写多会话时天然无 Data Race（已通过 `go test -race` 验证）。

### 3.3 显式预算槽位与前缀稳定排序（`internal/memory/assembler.go`）
- **方案**：
  - 预算公式：`historyBudget = MaxContextTokens - OutputReserve - SafetyMargin - ToolDefTokens - prefixTokens`。
  - 消息组装严格按 **静态 → 动态** 排列：`SystemPrompt`（最前）→ `RollingSummary` → `DynamicContext`（如当前日期）→ `History`。
- **设计原因**：
  - 显式扣除 `OutputReserve` 避免输入吃满窗口导致输出刚吐几字就 `finish_reason=length` 截断；预留 `ToolDefTokens` 为 Stage 2/4 留出扩展口。
  - 把变化频繁的当前日期放在 `DynamicContext` 而不是拼进 `SystemPrompt` 开头，避免每次请求击穿模型的 **Prefix Caching**（如 DeepSeek/OpenAI 的自动前缀缓存），显著降低延迟与输入成本。

### 3.4 原子回合组保护 `tool_calls` ↔ `tool` 配对（`internal/memory/assembler.go`）
- **方案**：`groupAtomicTurns` 将含 `ToolCalls` 的 `assistant` 消息与其紧随的全部 `RoleTool` 响应绑定为一个不可拆分的原子组；滑动窗口倒序按“组”保留或整体丢弃，且保底保留最新 1 个原子组。
- **设计原因**：
  - OpenAI / DeepSeek 等 Chat Completions 协议严格要求：每条 `tool` 消息前面必须存在包含对应 `tool_call_id` 的 `assistant` 消息。如果按“消息条数”硬切，极易把 `assistant` 裁掉而留下孤立的 `tool` 响应，导致上游直接返回 HTTP `400`。
  - 保底保留最新 1 组避免预算极端紧张时把用户刚刚发出的当前提问也裁空。
- **放弃的替代方案**：简单截取 `history[len-N:]`（在接入 Stage 2 Tool Calling 后必然崩溃）。

### 3.5 工具输出折叠先于丢弃历史（`internal/memory/assembler.go`）
- **方案**：当历史总估算超过 `historyBudget` 时，先对最近 `ToolResultKeepRecentTurns` 个回合之外的超大 `RoleTool` 消息（默认 `>600` 字符）做 UTF-8 安全的预览折叠（`[工具输出已折叠，原长 N 字符] ...`），再执行滑窗丢弃。
- **设计原因**：
  - 在真实 Agent 会话中，真正撑爆上下文窗口的通常是早期某次 API/网页/SQL 返回的巨大 JSON，而不是用户简短的提问。优先折叠旧工具正文可以在同样的 Token 预算下保留更长的对话脉络。
  - 使用 `[]rune` 按字符截断避免把中文 UTF-8 多字节序列劈成乱码。

### 3.6 滚动摘要压缩器（`internal/memory/summarizer.go`）
- **方案**：当 `AssembleResult.Evicted` 非空时，`SummarizeEvicted` 将“现有摘要 + 新被挤出的旧回合”交给模型压缩为 `<=200` 字的关键事实/偏好/约束要点，并写回 `store.SetSummary`。
- **设计原因**：
  - 兼顾“窗口长度可控”和“长期上下文不彻底失忆”。CLI 中为了便于直观观察摘要变化采用同步调用；在注释中明确标注生产环境应改用更便宜的轻量模型**异步**执行，以免阻塞当前轮 TTFT。

### 3.7 手写轻量 JSON Schema 校验器 + 三层解析防线（`internal/schema/schema.go`）
- **方案**：
  1. **清洗层**：`StripCodeFence` 兼容剥离 LLM 常加的 ```` ```json ... ``` ```` 代码围栏。
  2. **Schema 校验层**：零依赖支持 `type`、`properties`、`required`、`additionalProperties`、`enum`、`minimum`/`maximum`、`minLength`/`maxLength`、`items`/`minItems`/`maxItems`，并用 `dec.UseNumber()` 区分整数与浮点数、同时检查第二次 `Decode` 返回 `io.EOF` 以拒绝尾随垃圾文本。
  3. **严格解码层**：`DecodeAndValidate[T]` 开启 `dec.DisallowUnknownFields()` 解码为泛型强类型 `T`。
- **设计原因**：
  - Go 的 `encoding/json.Unmarshal` 在字段缺失时会**静默赋予零值**（`""`、`0`、`false`），无法区分“模型漏填了 `score`”还是“模型明确填了 `score=0`”。必须先经过 JSON Schema 校验 `required` 字段再反序列化。
  - 拒绝尾随文本可拦截模型在合法 JSON 后多吐一段解释文字（如 `{"score":9} 以上是我的计划`）的情况。

### 3.8 自修复循环（Repair Loop）与截断护栏（`internal/schema/schema.go`）
- **方案**：`GenerateStructured[T]` 支持 `MaxRepairs`（建议 1–2 次）与可选 `CustomValidate`（用于 JSON Schema 无法表达的跨字段业务校验，如“结束时间 > 开始时间”）。校验失败时，把模型刚才的原始输出和**精确报错信息**追加为新一轮对话回喂模型要求修正。
- **关键护栏**：当 `resp.FinishReason == llm.FinishReasonLength` 时**立刻返回错误，绝不进入 Repair Loop**。
- **设计原因**：
  - `length` 表示输出因 `max_tokens` 被硬截断，JSON 不完整不是“模型不会写 JSON”，此时让模型“修复语法错误”只会再次截断并白白烧钱；正确做法是调大 `max_tokens` 或拆分任务。
  - 通过 `UseJSONObjectMode: true` 发送 `response_format: {"type":"json_object"}`，兼容 DeepSeek、OpenAI 等主流服务。

### 3.9 CLI 双模式与 `.env` 复用（`cmd/agent/main.go`）
- **方案**：单一 CLI 提供 `-mode=chat`（支持 `/clear`、`/stats`、`/exit` 以及每轮打印估算预算、裁剪回合数、折叠工具数和真实 `actual_tokens`）与 `-mode=struct`；启动时自动依次尝试 `./.env` 与 `../.env`。
- **设计原因**：
  - 让学习者能直接对比 `est_input`（启发式估算）与 API 返回的 `actual_tokens(p=..., cache=...)`，直观感受估算误差与 Prefix Cache 命中效果。

## 4. 运行与测试

```bash
cd stage1

# 1. 运行全部单元测试（开启竞态检测）
go test -race -v ./...

# 2. 多轮对话 + 预算裁剪 + 滚动摘要（自动读取 ../.env 中的 DeepSeek 配置）
go run ./cmd/agent -mode=chat -max-context=4096 -output-reserve=1024

# 3. 结构化输出 + JSON Schema 校验 + Repair Loop
go run ./cmd/agent -mode=struct -prompt="我想在 3 天内掌握 Go AI Agent 的多轮对话与结构化输出。"
```

**单元测试覆盖**：
- `internal/config`、`internal/llm`：完整复用 Stage 0 的 10 项测试。
- `internal/memory`：中英文 Token 估算、Session 隔离与读写深拷贝防篡改、`assistant(tool_calls)` ↔ `tool` 原子配对不拆分、旧回合大工具输出折叠。
- `internal/schema`：代码围栏剥离、必填字段缺失拦截（防零值掩盖）、枚举/额外字段/尾随文本拦截、Repair Loop 回喂报错后第 2 次自修复恢复、`finish_reason=length` 立即终止不重试。

## 5. 相关核心知识速查

| 知识维度 | 核心概念 / 公式 / 规范 | 在本阶段的落地 |
| :--- | :--- | :--- |
| **Token 估算** | 英文约 `4 chars ≈ 1 token`，中文因 BPE 词表差异通常更高（保守按 `1 rune ≈ 1 token`），且每条消息存在角色/分隔符固定开销。 | `HeuristicTokenCounter` 宁可高估不可低估，配合 `SafetyMarginRatio` 缓冲。 |
| **Prefix Caching** | 缓存从消息序列第 0 个 token 开始精确前缀匹配；把日期/用户实时状态放进 `SystemPrompt` 开头会导致每次请求缓存全失。 | `ContextAssembler` 固定顺序：`SystemPrompt` → `RollingSummary` → `DynamicContext` → `History`。 |
| **上下文预算分配** | `historyBudget = MaxContext - OutputReserve - SafetyMargin - ToolDefTokens - prefixTokens`。不预留 `OutputReserve` 会导致输出 `length` 截断。 | `internal/memory/assembler.go` 显式扣除各项固定预算。 |
| **原子回合配对** | OpenAI/DeepSeek 协议要求每条 `role: tool` 消息前必须存在携带匹配 `tool_call_id` 的 `assistant` 消息，否则返回 HTTP 400。 | `groupAtomicTurns` 绑定 `tool_calls` ↔ `tool`，滑窗按组整体保留或丢弃。 |
| **UTF-8 安全截断** | Go `string` 切片按字节截取，直接 `s[:N]` 可能切断多字节中文字符导致乱码。 | 旧工具结果折叠统一转 `[]rune` 按字符截断。 |
| **零值陷阱** | Go `json.Unmarshal` 对缺失字段静默赋零值（`""`/`0`/`false`），无法区分“模型漏填”与“模型填了 0”。 | 先走零依赖 JSON Schema 校验 `required`/`enum`/数值范围，再开启 `DisallowUnknownFields()` 解码。 |
| **Repair Loop 边界** | 格式/字段错误适合回喂精确报错自修复（1–2 次）；但 `finish_reason=length` 是被 `max_tokens` 硬截断，自修复只会重复截断烧钱。 | `GenerateStructured[T]` 检测到 `FinishReasonLength` 立即报错退出。 |
| **并发深拷贝** | Go 切片和 map 是引用类型，直接返回内部 `[]Message` 会让调用方折叠/修改操作污染原始会话历史。 | `InMemoryStore` 在 `Append`/`History`/`Replace` 全程执行深拷贝。 |

完整学习资料与面试题见：[../docs/stage-1-memory-structured.md](../docs/stage-1-memory-structured.md)。
