# Stage 1：对话状态、上下文窗口与结构化输出

> 📌 **实现对照**：本阶段落地代码与设计取舍见 [../stage1/README.md](../stage1/README.md)。`final/` 整合模块中手写 JSON Schema 校验已切换为 `santhosh-tekuri/jsonschema/v5`（完整支持 Draft 4/6/7/2019-09/2020-12，见 [../final/THIRD_PARTY_LIBRARIES.md](../final/THIRD_PARTY_LIBRARIES.md)）；本文以 stage1 零依赖手写实现为讲解基准。

## 1. 阶段目标与验收标准

**目标**：在 Stage 0 的 LLM Client 之上，构建**多轮对话状态管理（Short-term Memory）**、**基于 Token 预算的上下文裁剪器**以及**强类型的结构化输出解析与自修复机制**。

**验收标准（Definition of Done）**：
- 支持多轮对话，能按 Session ID 隔离并持久化对话历史。
- 在配置固定上下文预算（如 `max_context_tokens = 8192`）时，长对话不会触发模型超长报错，且始终保留 System Prompt 和最近完整的对话轮次。
- 裁剪过程**不会破坏消息配对约束**（例如不会单独删掉 `assistant(tool_calls)` 而留下孤立的 `tool` 响应消息）。
- 支持泛型化的结构化输出提取（如从模型返回中严格解码并校验为指定 JSON Schema / Go 结构体）。
- 当模型输出格式非法或校验不通过时，能把**具体校验错误信息**反馈给模型进行有限次数的自修复重试（Repair Loop）。

---

## 2. 技术方案与架构设计

```mermaid
flowchart LR
    In["用户输入 / 新消息"] --> Store["Session History Store"]
    Sys["System Prompt (固定保留)"] --> Assembler["Context Assembler"]
    Store --> Assembler
    Budget["Token Budget Allocator"] --> Assembler
    Assembler --> Trim{"超出预算?"}
    Trim -- 否 --> Req["组装 Request"]
    Trim -- 是 --> Strategy["裁剪策略: 滑窗 / 摘要压缩 / 工具结果瘦身"]
    Strategy --> Req
    Req --> LLM["Stage 0 LLM Client"]
    LLM --> Parse["Structured Output Parser & JSON Schema Validator"]
    Parse -- 校验通过 --> Out["强类型对象 / 回复"]
    Parse -- 失败 & retry < N --> Repair["构造修复 Prompt 回喂错误"]
    Repair --> LLM
```

### 上下文预算分配模型

假设模型总窗口为 `W`，不要把 `W` 全给历史消息，推荐显式切分：

| 槽位 | 建议占比/策略 | 说明 |
| :--- | :--- | :--- |
| `Output Reserve` | 固定预留（如 `max_tokens`） | 防止输入吃满窗口导致输出被截断 |
| `System Prompt` | 固定保留（高优先级） | 人设、规则、安全边界 |
| `Tool Definitions` | 按注册表动态计算 | 工具越多占用越大（Stage 2/4 尤其显著） |
| `RAG / Memory` | 有上限配额（Stage 3） | 防止检索结果淹没对话 |
| `Recent History` | 剩余预算 | 倒序保留最近的完整对话轮次 |
| `Safety Margin` | 预留 5%–10% | 吸收不同模型/tokenizer 的估算误差 |

### 消息裁剪策略（按复杂度递进）

1. **固定窗口（Message Count Window）**：只保留最近 `N` 条。最简单，但无法应对单条超长文本。
2. **Token 预算滑动窗口（Token-Budget Window）**：从最新消息往前累加 Token，直到触达预算上限。**硬约束**：必须以“完整回合”为单位裁剪，保证 `assistant(tool_calls)` 与对应的 `tool` 结果同生共死。
3. **滚动摘要（Rolling Summary）**：把被挤出窗口的旧消息异步交给轻量模型压缩成 `conversation_summary` 注入 System 区域，兼顾长期连贯性与 Token 成本。
4. **工具输出折叠（Tool Result Compaction）**：后续阶段会发现，真正撑爆窗口的往往是 API 返回的大 JSON，优先裁剪旧轮次的 `tool` 消息正文比删掉用户问题更划算。

### 结构化输出三层防线

1. **约束层（模型侧）**：优先使用 Provider 原生的 Structured Outputs（严格 JSON Schema / `json_schema` 模式），次选 `json_object` 模式，最后才是纯 Prompt 引导。
2. **清洗与解析层（代码侧）**：兼容剥离 Markdown 代码块围栏（```` ```json ... ``` ````）、拒绝未知字段（`DisallowUnknownFields`）或严格按 Schema 校验必填字段、枚举值与数值范围。
3. **自修复层（Repair Loop）**：校验失败时，不直接抛错，而是追加一条反馈消息：“你刚才的输出未通过校验，错误为 `xxx`，请仅修正并重新输出符合 Schema 的 JSON”，最多重试 1–2 次。

---

## 3. 核心知识点与 Golang 实现要点

### AI / Prompt 工程基础
- **无状态性**：LLM API 本身不记状态，“多轮对话”本质是客户端每次把历史消息打包重发。
- **Lost in the Middle**：长上下文中，模型对开头和结尾的信息注意力最强，中间部分容易被忽略。因此核心规则放 System 开头，当前任务和关键约束放末尾。
- **Prompt Caching 友好设计**：System Prompt 与工具定义尽量保持**字节级稳定**（不要把当前秒级时间戳拼在 System Prompt 最前面），否则每次请求都会击穿前缀缓存（Prefix Cache），成本和 TTFT 成倍上升。
- **Structured Outputs vs Prompt Engineering**：Prompt 只能提高格式遵循概率，Schema 约束解码（Constrained Decoding）才能在采样层面禁止非法 token。

### Golang 工程重点
- `encoding/json` 严格解码：`json.NewDecoder` + `DisallowUnknownFields()` + 检查尾随垃圾字符（防止模型在 JSON 后多吐一段解释文字）。
- **Token 估算接口抽象**：`TokenCounter.CountMessages(msgs)`。初期可用 `tiktoken` 的 Go 移植版或保守启发式（英文约 4 字符/token，中文约 1–1.5 字符/token + 每条消息固定开销），同时预留真实 `usage` 校准逻辑。
- **泛型解析器设计**：把 `DecodeAndValidate[T any](raw string, schema Schema) (T, error)` 封装成独立组件，方便后续在 Router、Evaluator、Memory Extractor 等多个模块复用。
- **线程安全会话存储**：内存实现用 `sync.RWMutex` 保护 map，且返回 slice 深拷贝防止调用方意外篡改历史。

---

## 4. 重点关注与易踩坑清单

1. **误删配对消息导致 API 直接报 `400`**：OpenAI/Anthropic 等协议严格要求 `tool` 消息前必须紧跟含对应 `tool_call_id` 的 `assistant` 消息。滑动窗口如果按“条数”硬切，极易把配对切开。
2. **把动态时间戳放在 System Prompt 开头**：这会导致 Prefix Caching 命中率降为 0。动态信息（如当前时间、用户位置）应放到最近一条 user 消息或 System 末尾。
3. **自修复循环无上限**：如果 Schema 本身有歧义或任务不可解，Repair Loop 会白白烧钱；必须限定最大重试次数（通常 `<= 2`）。
4. **忽略 `finish_reason == length`**：结构化 JSON 被截断时不要进入“语法错误重试”，那只会再次截断，应该检查输出预算或拆分任务。

---

## 5. 推荐学习资料

- **论文**：Liu et al., *Lost in the Middle: How Language Models Use Long Contexts* (2023) — 理解为什么“塞得越满不一定越准”。
- **官方文档**：OpenAI *Structured Outputs* 指南；Anthropic *Prompt Caching* 文档（理解 Prefix Cache 命中规则）。
- **规范**：JSON Schema Draft 2020-12 核心关键字（`type`、`properties`、`required`、`additionalProperties`、`enum`）。
- **Go 参考**：`encoding/json` 标准库陷阱（零值、指针可选字段、数字精度 `json.Number`）。

---

## 6. 面试高频问题、场景题与参考答案

### Q1：多轮对话很长时，直接截断最早的消息有什么问题？你会怎么设计上下文管理？
- **参考答案**：
  - 问题：直接截断会丢失用户早先提到的关键约束（如预算、偏好、身份），还可能把 `tool_calls` 与 `tool` 响应拆开导致 API `400` 报错。
  - 方案：分层管理——① 固定保留 System Prompt 与当前任务；② 按“完整交互回合”而非单条消息做 Token 预算滑动窗口；③ 旧轮次工具大返回先折叠为摘要或引用；④ 被挤出窗口的对话由后台异步压缩为滚动摘要（Rolling Summary），并把真正长期有效的偏好提取进 Stage 3 的长期记忆。

### Q2：如何保证 LLM 稳定输出合法的 JSON 并符合业务结构体要求？
- **参考答案**：
  - 不能只靠在 Prompt 里写“请只输出 JSON”。应该用三层机制：① 模型侧开启原生 Structured Outputs（基于 CFG/FSM 的受限解码，严格保证语法和 Schema 合法）；② 服务端做严格反序列化与业务规则校验（如 JSON Schema 不能表达的“结束时间 > 开始时间”）；③ 校验失败时把具体错误回喂给模型做 1–2 次自修复，同时检查 `finish_reason` 排除 `length` 截断情况。

### Q3：【场景题】你的 Agent 对话系统成本很高，监控发现 Prompt Cache 命中率几乎为 0%，可能是什么原因？怎么改？
- **参考答案**：
  - 常见原因：① System Prompt 开头拼了动态内容（如秒级时间戳、请求 ID、随机示例）；② 每次动态调整 `tools` 数组顺序，导致工具定义前缀变化；③ 不同用户请求在共享静态前缀之前就插入了个性化信息；④ 请求间隔超过缓存 TTL 或未达到最小缓存 Token 门槛。
  - 修复：将所有请求**严格按“静态到动态”排序**：稳定 System Prompt -> 固定排序的 Tool 定义 -> 公共 Few-shot -> 用户长期记忆 -> 历史对话 -> 最新动态上下文（含时间）。

### Q4：Go 的 `struct` 反序列化 LLM 输出的 JSON 时，`required` 字段缺失为什么有时不报错？怎么解决？
- **参考答案**：
  - Go 的 `encoding/json.Unmarshal` 在字段缺失时会静默赋予零值（`""`、`0`、`false`），无法区分“模型漏填”和“模型明确填了零值”。
  - 解决：方法一，在反序列化前先用 **JSON Schema Validator** 校验原始 JSON 字节；方法二，对必填字段使用指针类型（`*string`、`*int`）配合显式判空校验；方法三，配合 `DisallowUnknownFields()` 防止模型编造字段名。

## 7. 前沿规范与多厂商差异对照（2026 联网核验）

### 7.1 OpenAI 12 小时 vs 30 分钟分层 Prompt Caching（参考 [Prompt Caching 最佳实践](https://www.memorylake.ai/en/blogs/openai-12-hour-prompt-caching)）

- 将请求严格拆为三层：**Stable**（跨用户不变的指令、工具定义、共享参考资料，适合 `12h` 长周期断点）→ **Session**（当前会话/任务上下文，默认 `30m`）→ **Current**（当前问题与最新工具结果，不设缓存断点）。
- **容易踩的坑**：
  - 把用户名、当前日期或最新工单放进 `12h` 前缀会强制每次重写更高单价的缓存。
  - 缓存命中只会把覆盖延长到至少 **30 分钟**后，**不会**重置 `12h` 时钟。
  - 观察 `cache_write_tokens_details`（`ttl_30m_tokens` / `ttl_12h_tokens`）：若 `12h` 前缀每天被频繁重写，说明里面混入了变化内容。
  - **追加优于改写（Append instead of rewriting）**：裁剪与压缩会改写前缀并击穿缓存。

### 7.2 主流厂商 Structured Outputs（JSON Schema）差异表（参考 [HoneyHive 2026-11 对比](https://www.honeyhive.ai/learn/structured-output-llm)）

| 能力维度 | OpenAI | Claude | Gemini |
| :--- | :--- | :--- | :--- |
| **`required` 字段** | 严格模式下所有字段都必须 `required`（可选字段用 `null` 联合类型模拟） | 支持 | 支持 `required` |
| **`additionalProperties`** | 必须设为 `false` | 除 `false` 外不支持 | 支持 |
| **不支持或被忽略的关键字** | 不支持 `allOf`、`not`、`dependentRequired`、`dependentSchemas`、`if`/`then`/`else`；根级不可用 `anyOf` | 不支持递归 Schema、复杂 enum 类型、外部 `$ref`、`minimum`/`maximum`/`multipleOf`、`minLength`/`maxLength`、超过 0/1 的 `minItems` | 直接剥离而非报错：`minLength`、`maxLength`、`minProperties`、`maxProperties`、`uniqueItems`、`contains` |
| **规模限制** | 最多 5,000 个对象属性、10 层嵌套 | 每次请求最多 20 个 strict 工具 | 过深/过大 Schema 可能返回 `400 INVALID_ARGUMENT` |

**跨厂商共同盲区（仍需服务端代码兜底）**：
- **拒答（Refusal）**：OpenAI 返回 `refusal` 字段、Claude 返回 `stop_reason: "refusal"`（仍返回 HTTP 200 且计费），内容不保证符合 Schema。
- **截断（Truncation）**：触达输出上限会导致 JSON 半截断开，应检查 `finish_reason` / `incomplete` 后调大上限重试。
- **首次语法编译延迟**：首次携带新 Schema 请求会有额外编译开销；Claude 会将编译好的 grammar 缓存 24 小时（修改结构会失效，仅改 name/description 不会）。
- **“形状正确但值有幻觉”**：受限解码只保证语法与 Schema，业务值合理性仍须应用层校验。

## 8. 进阶面试问题与高阶场景题

### Q5：同样开启了 Structured Outputs（严格 JSON Schema），切换模型厂商（OpenAI / Claude / Gemini）时有哪些最容易踩的兼容性坑？
- **参考答案**：
  - ① **可选字段与 `additionalProperties`**：OpenAI 严格模式要求所有字段都出现在 `required` 中（用 `["string", "null"]` 模拟可选）且 `additionalProperties: false`；② **关键字支持差异**：Claude 不支持递归 Schema、`minimum`/`maximum`、`minLength`/`maxLength`，Gemini 则会**静默剥离** `minLength`/`uniqueItems` 等关键字而不报错；③ **拒答响应**：OpenAI 返回 `refusal`、Claude 返回 `stop_reason: "refusal"`（HTTP 仍为 200），解析前必须先判拒答再反序列化。

### Q6：在多轮对话做 Token 估算时，为什么不能简单用 `len(text) / 4`？Go 中怎么设计估算与校准机制？
- **参考答案**：
  - `len(text) / 4` 是针对纯英文的粗略经验值；对于 UTF-8 编码的中文（1 个汉字占 3 字节，通常对应 1–1.5 个 token），按字节除以 4 会严重低估，实际请求很容易直接超窗报错。
  - 工程做法：① 抽象 `TokenCounter` 接口；② 无外部 tokenizer 时采用保守启发式（ASCII 按 `(n+3)/4`，非 ASCII 按 `1 rune ≈ 1 token` + 每条消息固定开销）；③ 配合 `SafetyMarginRatio`（5%–10%）缓冲误差；④ 用上一轮 API 真实返回的 `usage.prompt_tokens` 做动态比例校准。

### Q7：【场景题】你的 Agent 上线后需要支持“跨 50 轮的长对话”，同时要求延迟低、Token 成本可控、不能忘掉用户第 2 轮说过的硬约束。怎么设计？
- **参考答案**：
  - 采用 **“分层上下文 + 异步滚动摘要 + 工具输出折叠”** 架构：① System Prompt 与固定顺序工具定义保持字节级不变（吃满 Prefix Caching）；② 先对旧轮次的大 `tool` 输出按 `[]rune` 安全折叠为短摘要（优先瘦身噪音而非丢弃用户意图）；③ 滑窗按**原子回合**（`assistant(tool_calls)` ↔ `tool` 成组）裁剪；④ 被挤出窗口的旧回合**异步**交给轻量模型压缩为 `RollingSummary`（不要阻塞当前轮 TTFT）；⑤ 用户明确提出的硬约束/偏好同步抽进长期记忆（Stage 3）并置于静态前缀之后。

### Q8：结构化输出走 Repair Loop（自修复循环）时，什么情况**绝对不应该**重试？
- **参考答案**：
  - ① `finish_reason == "length"`：输出被 `max_tokens` 硬截断，回喂“JSON 语法错误”只会再次截断烧钱，应调大输出预算或拆分任务；② `finish_reason == "content_filter"` 或 `refusal`：安全拒答重试无意义；③ 超过 `MaxRepairs`（通常 1–2 次）仍失败：说明 Prompt/Schema 有歧义或模型能力不足，应快速失败并记录样本进评估集。
