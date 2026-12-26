# Stage 2：工具调用与 ReAct 循环

本阶段代码见 [../stage2/README.md](../stage2/README.md)。工具执行器没有使用 `errgroup` 的 Fail-Fast，因为一个工具报错不应该取消同一轮的其他工具；`final/` 里的 `errgroup` 只用于 RAG 摄取流水线。

## 1. 这一阶段做什么

让模型能调用外部工具，并根据结果继续推理，形成一个最小的 Agent 运行时。

完成后应该能：

- 用统一的 `Tool` 接口注册工具，导出 JSON Schema 给模型。
- 实现 `LLM 决策 -> 解析 tool_calls -> 校验参数 -> 执行工具 -> 回填结果 -> 再请求 LLM` 的循环。
- 同一轮有多个 `tool_calls` 时并发执行，并把结果按 `tool_call_id` 对应回去。
- 有最大步数、单工具超时、总耗时和 Token 预算限制。
- 能检测重复调用；工具 panic 会被捕获并作为错误结果回喂给模型。
- 写操作或高风险工具可以触发人工确认。

## 2. 执行流程

```mermaid
flowchart TB
    Start["用户任务"] --> Check{"Step < MaxSteps 且预算未超?"}
    Check -- 否 --> Wrap["收尾: 总结当前进展"]
    Check -- 是 --> CallLLM["调用 LLM（附带工具定义）"]
    CallLLM --> HasTool{"返回 tool_calls?"}
    HasTool -- 否 --> Done["返回最终回答"]
    HasTool -- 是 --> LoopDetect{"检测到重复调用?"}
    LoopDetect -- 是 --> Warn["注入警告 / 强制收尾"]
    Warn --> Check
    LoopDetect -- 否 --> Exec["并发执行工具（经过中间件）"]
    Exec --> HITL{"需要审批?"}
    HITL -- 拒绝 --> FeedErr["回填拒绝原因"] --> Check
    HITL -- 通过或无需 --> RunTool["参数校验 -> 超时 -> panic 恢复 -> 执行"]
    RunTool --> Trunc["截断过长输出"]
    Trunc --> Append["按 tool_call_id 追加 Tool 消息"]
    Append --> Check
```

### 工具接口

一个工具需要提供：

- `Name() string`：唯一名称，通常用小写蛇形命名。
- `Description() string`：说明什么时候用、什么时候不要用、返回什么。
- `InputSchema() json.RawMessage`：参数 JSON Schema。
- `RiskLevel()`：`read` / `write` / `destructive`。
- `Execute(ctx, rawArgs json.RawMessage) (Result, error)`。

### 中间件

顺序大致是：

```text
Logging -> Approval(HITL) -> Timeout -> PanicRecover -> Truncation -> ActualTool
```

超时、审批、日志、panic 恢复这些逻辑放在中间件里，具体工具就不用重复实现。新增工具，包括后面从 MCP 接入的工具，也会自动经过这些处理。

### 返回给模型的错误

工具执行失败时，一般不要直接终止整个 Agent 循环。可以把 `is_error: true` 和具体的错误说明作为工具结果返回，让模型下一轮自行修正。例如参数日期格式不对时，告诉模型“`date` 需要 `YYYY-MM-DD` 格式”，比只返回“参数错误”更有用。

工具输出过长时也要截断，并告诉模型截断了多少，避免它误以为拿到了完整结果。

### 流式工具调用

流式响应里的 `tool_calls` 往往分多个 chunk 到达，`id`、`function.name` 和 `function.arguments` 都可能被拆开。需要按 `index` 维护累加器，等流结束或收到完整的工具调用后再反序列化参数。

## 3. 相关知识

### ReAct 与 Function Calling

ReAct 的基本过程是“思考 -> 动作 -> 观察”，再根据观察继续下一轮。现代模型大多原生支持 Function Calling，返回结构化的工具名和参数，比用正则从文本里解析 `Action:` 可靠得多。

### Agent-Computer Interface

工具不是越多越好。把一百个零碎 API 原样暴露给模型，会占用大量上下文，也容易选错。设计工具时可以考虑：

- 粒度适中，一个工具对应一类完整操作。
- 参数尽量扁平，减少嵌套。
- 描述里写清楚适用场景和返回格式。
- 用枚举或格式说明约束参数，减少模型乱填。

### 幂等与人工确认

模型可能因为重试或循环而重复调用同一个有副作用的工具。常见做法是：

- 写操作和删除操作设置更高的风险等级，需要人工确认。
- 请求里带幂等键，服务端对相同幂等键只执行一次。

## 4. 常见坑

1. 工具报错时直接让整个循环失败，用户拿不到其他工具的结果，也失去了让模型自我纠正的机会。
2. 使用带 Fail-Fast 的并发组执行工具，一个工具失败会取消同轮其他正常工具。
3. 流式工具调用一整段当成一个 JSON 解析，实际参数可能分片到达。
4. 只限制最大步数，没有限制总耗时和 Token，模型可能在步数内消耗大量成本。
5. 把工具输出直接拼进系统提示词，外部内容可能包含提示注入。

## 5. 延伸阅读

- ReAct 和 Toolformer 相关论文。
- OpenAI / Anthropic 的 Function Calling 文档。
- 关于 Agent-Computer Interface 和工具设计的工程文章。

## 6. 练习与讨论

### Q1：Agent 进入死循环，反复调用同一个工具和参数，可能是什么原因？

常见原因有：工具一直返回错误但模型没有理解，模型认为结果不完整而重复查询，或者模型陷入了固定的推理模式。工程上可以在循环检测器里记录工具名和规范化后的参数，第一次重复时给模型注入警告，第二次再强制结束。同时设置最大步数和 Token 预算。

### Q2：单轮返回三个并发 `tool_calls`，在 Go 里怎么执行？第二个报错怎么办？

可以用 `sync.WaitGroup` 加并发信号量，把结果写到预先分配好的固定位置切片里，保证返回顺序和请求顺序一致。单个工具报错时，把错误包装成带 `is_error` 的结果回填给模型，不要取消其他工具。只有父 `context` 被取消时才停止整批任务。

### Q3：怎么防止发退款邮件或更新订单时出现资损？

高风险工具走人工确认；工具参数做严格校验；写操作要求幂等键，服务端记录已处理的键；调用日志保留 `tool_call_id` 和审批记录；对重试、超时后的重复调用要能识别并返回已有结果，而不是再次执行。

### Q4：为什么把所有 API 都一对一封装成工具，效果反而不好？

工具数量太多会增加选择和传参错误，Schema 和描述也会占满上下文。很多 API 需要组合调用才能完成一个用户目标，应该按任务封装成更高层、参数更少的工具，并在描述中说明适用场景。

### Q5：什么是 Poka-yoke 工具设计？举两个例子。

Poka-yoke 指通过设计避免误操作。比如：把日期参数限制成枚举 `last_7d` / `last_30d`，或者严格校验 `YYYY-MM-DD` 并返回示例；删除类工具要求传入上一次查询得到的对象 ID，而不是让模型自由拼接路径或名称。

### Q6：流式响应里的 `tool_calls` JSON 参数分片到达，怎么拼接？

按 `index` 建立槽位，分别累加 `id`、`function.name`、`function.arguments` 字符串片段。流结束时按 `index` 排序，再对完整参数字符串做 JSON 解析。解析失败的片段要作为工具参数错误回喂给模型。

### Q7：触发 `max_steps` 后，直接报错和优雅收尾有什么区别？

直接报错会让用户拿不到任何中间结果。优雅收尾可以不传工具定义，再调用一次模型，把已经拿到的工具结果整理成阶段性回答，并说明是因为步数限制停止的。实现上要注意先补齐未配对的 `tool_calls` 占位响应，否则请求可能被 API 拒绝。

### Q8：为什么工具执行器不能直接用 `errgroup.WithContext`？

`errgroup.WithContext` 在任意一个子任务返回错误时会取消共享 context，导致同轮其他工具被中断。对于一个工具查天气失败但另一个工具的计算结果仍然有用的场景，这并不合适。可以用 `WaitGroup`、信号量和独立的结果槽位，把错误作为结果返回，由 Agent 决定下一步。
