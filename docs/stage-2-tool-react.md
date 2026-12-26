# Stage 2：Tool Calling 与 ReAct 执行循环

> 📌 **实现对照**：本阶段落地代码与设计取舍见 [../stage2/README.md](../stage2/README.md)。注意：工具并发执行器刻意不用 `errgroup` 的 Fail-Fast（避免单工具报错连带取消同轮其他工具）；`final/` 中 `errgroup` 仅用于 RAG 摄取流水线（见 [../final/THIRD_PARTY_LIBRARIES.md](../final/THIRD_PARTY_LIBRARIES.md)）。

## 1. 阶段目标与验收标准

**目标**：让模型从“只会说话的 Chatbot”进化为“能观察环境、调用工具、根据结果继续决策的 Agent”。本阶段实现 **Tool Registry（工具注册表）**、**并发工具执行器**、**ReAct 循环运行时**、**防御护栏（Guardrails）** 和 **Human-in-the-Loop（HITL）审批钩子**。

**验收标准（Definition of Done）**：
- 可通过统一 `Tool` 接口注册本地确定性工具（如计算器、文件读取、天气/搜索 Mock），并自动导出给 LLM 的 JSON Schema 定义。
- 运行时实现完整的 `LLM 决策 -> 解析 tool_calls -> 校验参数 -> 执行工具 -> 结果回填 -> 再次请求 LLM` 闭环。
- 当 LLM 在单轮返回多个互不依赖的 `tool_calls` 时，支持受控并发执行，且回填结果时保持每个 `tool_call_id` 精确对应。
- 具备完整的失控保护：最大步数上限（`max_steps`）、单工具超时、全局耗时与 Token 预算、重复调用检测（Loop Detector）、`panic` 捕获并转为错误消息回喂给 LLM。
- 写操作/高风险工具可触发 `ConfirmHook`（人工确认暂停/拒绝/放行）。

---

## 2. 技术方案与架构设计

```mermaid
flowchart TB
    Start["User Goal"] --> Init["初始化 AgentState (Messages, Step=0, Budget)"]
    Init --> Check{"Step < MaxSteps<br/>且 Budget 未超限?"}
    Check -- 否 --> Fallback["触发熔断: 请求模型总结当前进展 / 返回部分结果"]
    Check -- 是 --> CallLLM["调用 LLM (含 Tool 定义)"]
    CallLLM --> HasTool{"FinishReason == tool_calls<br/>且 ToolCalls 非空?"}
    HasTool -- 否 --> Done["返回最终文本答案"]
    HasTool -- 是 --> LoopDetect{"检测到死循环?<br/>(相同工具+相同参数连续出现)"}
    LoopDetect -- 是 --> InjectWarn["注入警告提示 / 强制收尾"] --> Check
    LoopDetect -- 否 --> Exec["并发执行 ToolCalls (经 Middleware 链)"]
    Exec --> HITL{"需要人工审批?"}
    HITL -- 拒绝 --> FeedErr["回填用户拒绝原因"] --> Check
    HITL -- 通过/无需 --> RunTool["Validate Args -> Timeout -> Recover Panic -> Run"]
    RunTool --> Trunc["超大输出截断 / 摘要"]
    Trunc --> Append["将 ToolResult 按 tool_call_id 追加到 Messages"]
    Append --> Check
```

### 核心组件设计

1. **`Tool` 契约**
   - `Name() string`（唯一、语义清晰、小写蛇形命名）
   - `Description() string`（给模型看的“说明书”：**什么时候用、什么时候不要用、返回格式是什么**）
   - `InputSchema() json.RawMessage`（参数 JSON Schema）
   - `RiskLevel()`（`read` / `write` / `destructive`）
   - `Execute(ctx, rawArgs json.RawMessage) (Result, error)`
2. **工具中间件链（Middleware Chain）**
   - 借鉴 `http.Handler` 洋葱模型：`Tracing -> Logging -> RateLimit -> Approval(HITL) -> Timeout -> PanicRecover -> Retry -> ActualTool`。
   - 好处：安全、超时、日志与审批逻辑无需在每个工具里重复写。
3. **工具返回值设计（面向 LLM 的 ergonomics）**
   - 工具出错时**不要直接终止整个 Agent 循环**，而是返回结构化的 `is_error: true` + 可行动的错误提示（例如：“参数 `date` 格式应为 `YYYY-MM-DD`，你传了 `tomorrow`”），让模型有机会自我纠正。
   - 对超长输出（如整篇网页、大 SQL 结果）做上限截断，并附加提示（如“结果共 12000 字符，已截断前 3000 字符，请使用更精确的过滤条件重试”）。
4. **流式 Tool Calling 拼接**
   - 当使用 Stage 0 的 SSE 流时，模型会分片返回 `tool_calls[index].id`、`function.name`、`function.arguments`（字符串片段）。运行时必须按 `index` 维护累加器，等 `finish_reason == tool_calls` 后再整体反序列化参数。

---

## 3. 核心知识点与 Golang 实现要点

### AI / Agent 架构基础
- **ReAct（Reasoning + Acting）**：交替进行思考（Thought/Reason）、行动（Action/Tool Call）与观察（Observation/Tool Result），降低单次推理的幻觉率。
- **原生 Function Calling vs 文本解析 ReAct**：原生 Function Calling 由模型微调支持，参数合法率远高于早期正则匹配 `Action: ...`；但在不支持原生工具调用的开源小模型上仍需了解文本协议兜底。
- **Agent-Computer Interface (ACI)**：工具设计决定 Agent 上限——工具粒度要适中（不要暴露 200 个零碎 API），参数尽量扁平、枚举化、带明确示例。

### Golang 工程重点
- **并发工具执行**：使用 `errgroup.WithContext` 或 `sync.WaitGroup` + **固定大小结果槽位切片**（`results[i] = ...`），避免对共享 slice 加锁或打乱顺序。注意：如果多个工具中某个返回普通业务错误，**不要**取消其他兄弟工具（业务错误应转为 `ToolResult` 回喂模型，只有父 `ctx` 取消才中断全部）。
- **Panic Recovery**：工具代码可能访问空指针或第三方库崩掉；在每个并发 goroutine 内 `defer recover()` 并带堆栈日志记录，把 panic 转为安全错误返回给 Agent。
- **JSON Schema 校验与生成**：可基于 Go struct tag（如 `json`、`jsonschema`）生成 Schema，并在执行前用 validator 强校验入参。
- **Loop Detection**：对 `(toolName, canonicalJSON(args))` 计算 SHA-256 指纹，维护滑动窗口，连续重复或 `A->B->A->B` 周期震荡时触发干预。

---

## 4. 重点关注与易踩坑清单

1. **误用 `errgroup` 的 Fail-Fast 语义**：某个搜索工具查无结果返回 `error`，如果 `errgroup` 立刻 cancel 了整个 `ctx`，会导致同一轮另一个正常的数据库查询被连带杀死。
2. **工具返回“静默空结果”**：返回 `""` 会让模型以为没调用成功并反复重试。应返回明确语义（如 `{"count": 0, "message": "未找到匹配的订单"}`）。
3. **写操作不幂等**：模型重试或循环震荡时可能重复调用 `create_order` / `send_email`。所有副作用工具必须引入 **幂等键（Idempotency Key）** 或 HITL 审批。
4. **流式文本与工具调用混杂**：模型有时会先吐一段过渡语（“我先帮你查一下……”），再发 `tool_calls`。UI 层需要区分“中间过程事件”与“最终答案”，避免把内部思考直接当终态展示。
5. **工具数量爆炸**：一次给模型塞 50+ 个工具会导致定义 Token 暴涨、选择准确率骤降。后期（Stage 4/5）需配合工具检索（Tool Retrieval）或按领域拆分子 Agent。

---

## 5. 推荐学习资料

- **经典论文**：Yao et al., *ReAct: Synergizing Reasoning and Acting in Language Models* (2022)。
- **工程必读**：Anthropic Engineering Blog — *Building Effective Agents*（重点看 Agentic Design 与 Tool Engineering 部分）。
- **工具设计**：Anthropic — *Writing effective tools for agents* / *Swe-agent* 论文中关于 ACI 的讨论。
- **Go 参考**：`golang.org/x/sync/errgroup`、`sync.WaitGroup`、HTTP Middleware 洋葱模型设计。

---

## 6. 面试高频问题、场景题与参考答案

### Q1：Agent 进入了死循环（反复调用同一个工具和参数），可能的原因是什么？工程上怎么防？
- **参考答案**：
  - **常见原因**：工具返回错误信息含糊（模型不知道怎么改参数）、返回空结果未说明原因、任务本身无解但 System Prompt 强迫模型“必须解决”、上下文过长导致模型忘了自己刚查过。
  - **防御组合拳**：① **硬上限**：`max_steps`、总耗时超时、单会话 Token/费用预算；② **指纹去重**：计算 `(tool, canonical_args)` 哈希，检测到重复调用时先注入提醒（“该调用已执行过，请基于已有结果换思路或直接总结”），再次重复则强制熔断；③ **工具侧优化**：返回结构化、可纠错的错误提示；④ **收尾机制**：触达上限时不要直接抛 500，而是去掉工具定义再调一次 LLM，让它基于已收集的信息输出最佳阶段性总结。

### Q2：单轮模型返回了 3 个并发的 `tool_calls`，在 Go 里怎么执行？如果第 2 个报错了怎么处理？
- **参考答案**：
  - 使用 `sync.WaitGroup`（配合并发度信号量防止打爆下游）并行派发 3 个 goroutine，每个 goroutine 写入预分配的 `results[i]` 槽位（无锁且保序），内部自带 `recover()` 与单工具 `context.WithTimeout`。
  - **关键点**：第 2 个工具的普通错误**不应**取消第 1、3 个工具；将其包装为 `ToolResult{ToolCallID: id2, IsError: true, Content: "..."}`，3 个全部完成后按对应 `tool_call_id` 一并回填到消息列表，让模型在下一轮统一看到 2 个成功结果和 1 个失败原因并自行决策。

### Q3：【场景题】用户让 Agent“给客户发退款邮件并更新订单状态”，怎么防止模型幻觉参数或重复执行导致资损？
- **参考答案**：
  - ① **Schema 与业务层双重校验**：如金额上限、订单状态合法性、收件人必须在订单绑定邮箱内，不能只信模型传参；② **风险分级 + HITL**：标记为 `write/destructive` 的工具在执行前挂起并生成审批摘要，需人工确认；③ **幂等键与两阶段提交**：工具层强制要求基于 `(session_id, action, order_id)` 生成幂等键，防止网络重试或 Agent 循环造成重复扣款/发信；④ **最小权限凭证**：执行工具的令牌按租户与操作范围严格授权。

### Q4：为什么有时候把所有 API 都 1:1 封装成 Tool 给 Agent，效果反而很差？
- **参考答案**：
  - ① 工具过多会稀释注意力并浪费大量输入 Token；② 底层 API 往往需要多步拼装（如先查 `user_id` 再查 `order_id` 再查物流），增加出错概率和步数；③ 参数命名往往面向内部数据库而非自然语言语义。正确做法是设计**面向任务的高内聚工具**（合并常见连查、提供清晰文档与枚举约束）。

## 7. 工程实践补充：ACI 工具设计与 Poka-yoke（2026 联网核验）

结合 Anthropic 官方实践（[Building effective AI agents](https://www.anthropic.com/research/building-effective-agents) 与 [Writing effective tools for AI agents](https://www.anthropic.com/research/writing-tools-for-agents)），设计高可靠工具应重点落地以下准则：

1. **命名空间与克制暴露**：用明确前缀划分工具边界，避免重叠工具分散模型注意力。
2. **控制返回体 Token 效率（`ResponseFormat`）**：为检索/查询类工具提供类似 GraphQL 的粒度开关（例如 `enum ResponseFormat { DETAILED = "detailed", CONCISE = "concise" }`），让 Agent 按需索取摘要或全量字段。
3. **Poka-yoke（防呆设计）**：从参数形态上降低模型犯错概率。典型案例：模型在切换工作目录后使用相对文件路径极易出错，改为**强制要求绝对路径**后错误率大幅下降。
4. **把报错和截断做成“导航路标”**：低质量报错只给 `500 Internal Error`，高质量报错和截断文案会引导模型改用分页、过滤条件或提供合法参数示例。
5. **评估时必须看原始 Transcript，而不只看 CoT**：模型在思考链里未必会说清楚“工具哪儿难用”，直接检查原始工具调用参数、重复重试与错误日志才能发现工具设计糙点。
6. **MCP 工具注解**：对于通过 MCP 暴露的工具，善用注解标记只读（read-only）、开放世界访问（open-world）与破坏性操作（destructive），辅助运行时制定审批策略。

## 8. 进阶面试问题与高阶场景题

### Q5：什么是“Poka-yoke（防呆）”工具设计？请举 2 个你在 Agent 工具开发中的具体例子。
- **参考答案**：
  - Poka-yoke 指通过改造工具参数和返回结构，让模型**从物理上不容易传错参数**，而不是指望在 System Prompt 里反复叮嘱。
  - 例子 1：**文件工具强制绝对路径**（避免切换目录后相对路径出错）；
  - 例子 2：**提供 `ResponseFormat` 枚举（`concise` / `detailed`）与分页参数**，并在输出截断时返回明确指引（“已截断前 3000 字符，请加 `filter` 或增大 `offset` 重试”）；
  - 例子 3：**枚举替代自由字符串**（如日期范围用 `last_7d` / `last_30d` 或强校验 `YYYY-MM-DD`，并在报错时回传合法示例）。

### Q6：在流式（SSE）ReAct Agent 中，模型返回的 `tool_calls` JSON 参数是分片到达的，怎么安全拼接？
- **参考答案**：
  - 维护一个按 `tool_call.Index` 索引的累加器（如本项目的 `ToolCallAccumulator`）：每收到一条 delta，按 `index` 合并 `ID`、`Type`、`Function.Name`（拼接）和 `Function.Arguments`（字符串追加）；**切勿**在每个 chunk 到达时就尝试 `json.Unmarshal`，必须等到 `finish_reason == "tool_calls"` 或流正常结束后，再按 `index` 升序组装完整的 `[]ToolCall` 统一校验执行。

### Q7：【场景题】同一个 ReAct 步数内触发了 `max_steps` 熔断，直接给前端报错 vs 优雅收尾有什么区别？怎么在 Go 里实现优雅收尾？
- **参考答案**：
  - 直接返回错误会让用户白等了几十秒、消耗了几万 Token 却一无所获。
  - **优雅收尾（Graceful Wrap-up）**：触发 `max_steps` / `loop_detected` / `budget_exceeded` 时，先检查历史末尾是否存在未配对的 `assistant(tool_calls)`（若有则补齐占位 `tool` 响应防止上游报 HTTP `400`），然后追加提示要求总结已知进展，并**刻意去掉 `Request.Tools` 字段**再调用一次 LLM（用 `context.WithoutCancel` + 独立短超时），强制模型输出纯文本阶段性结论。

### Q8：为什么 Agent 工具执行器里不能直接用 `errgroup.WithContext` 处理一批并发工具调用？
- **参考答案**：
  - `errgroup.WithContext` 默认是 **Fail-Fast** 语义：只要其中一个工具返回普通 `error`（例如查无此订单），它就会立刻取消共享的 `gctx`，导致同一轮并发执行的另外两个正常工具（如查天气、查知识库）被无辜中断。
  - 正确做法：使用 `sync.WaitGroup` + 并发信号量 + 预分配 `results[i]` 槽位切片，每个 goroutine 内部自带 `recover()` 和单工具 `context.WithTimeout`；业务错误转为 `Result{IsError: true, Content: "..."}` 一并回填给模型决策，仅在父 `ctx`（用户取消/总超时）触发时中断全部工具。
