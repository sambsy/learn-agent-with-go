# Stage 5：多 Agent 协作与有状态工作流

本阶段代码见 [../stage5/README.md](../stage5/README.md)。教学版使用的是带 CAS 乐观锁的内存 CheckpointStore，生产环境可以按同样的接口换成 SQLite 或 PostgreSQL；`final/` 中的 `/v1/workflow/approval/*` 接口就是基于这个引擎实现的。

## 1. 这一阶段做什么

当任务需要固定阶段、并行子任务、多轮修改或中途人工审批时，单次 ReAct 循环就不太够用了。这一阶段实现一个轻量的有状态图引擎，以及几种常见的多 Agent 协作模式。

完成后应该能：

- 实现 `StateGraph`，支持节点、边、条件边、并行 Fan-out / Fan-in、受控循环和最大超步数。
- 每个 Superstep 结束后保存 Checkpoint，保存状态和下一批待执行节点。
- 节点可以返回中断信号，把流程挂起并释放资源，之后用 `thread_id` 和版本号恢复。
- 实现 Evaluator-Optimizer 和 Supervisor Fan-out/Fan-in 两种模式。

## 2. 适用场景

先尽量用单 Agent 加工具，确实需要确定性流程时再用工作流，最后才考虑拆多 Agent。

| 模式 | 适合的场景 | 代价 |
| :--- | :--- | :--- |
| Prompt Chaining | 步骤固定，比如提取 -> 翻译 -> 校验 | 不够灵活 |
| Routing | 意图差异大，不同请求走不同提示词和工具集 | 路由错误会让后续全部跑偏 |
| Parallelization | 多个独立子任务可以同时做 | 需要设计状态合并规则 |
| Evaluator-Optimizer | 有明确评价标准，可以反复改到达标 | 成本和延迟翻倍 |
| Plan-and-Execute | 长链路任务，需要先规划再逐步执行 | 计划经常变化时开销高 |
| Supervisor / Handoff | 跨领域任务，子任务需要隔离上下文和权限 | 上下文传递有损耗，调试更复杂 |

### 执行模型

```mermaid
flowchart TB
    Start["Run(thread_id)"] --> Save0["保存 Checkpoint v1"]
    Save0 --> Ready["同一 Superstep 的就绪节点"]
    Ready --> FanOut["并行执行（各自读取 State 快照）"]
    FanOut --> Int{"返回 InterruptError?"}
    Int -- 是 --> Pause["保存 PAUSED 状态并退出"]
    Pause -. "人工审批后" .-> Res["Resume(thread_id, expectedVersion, delta)"]
    Res --> Ready
    Int -- 否 --> Reduce["按 Reducer 合并 Delta"]
    Reduce --> SaveN["保存 Checkpoint v+1"]
    SaveN --> Next{"还有下一批节点?"}
    Next -- 是 --> Ready
    Next -- 否 --> Done["Completed / Failed"]
```

### State 与 Reducer

并行节点不能直接修改共享 State，否则在 Go 里很容易出现并发写 map 的问题。这里的做法是：

- 每个并行节点拿到 State 的 JSON 深拷贝快照。
- 节点只返回局部 delta。
- 所有节点结束后，主循环按固定顺序对每个字段调用 Reducer，比如替换标量、追加列表、合并 map。

这样做既避免了并发写，也方便重放。

### 中断与恢复

需要人工审批的节点返回 `*InterruptError{Reason, Payload}`。引擎保存 `PAUSED` 状态的 Checkpoint，记录当前 State 和下一批节点，然后直接返回，不在内存里开 goroutine 一直等审批。服务重启后，只要 Checkpoint 还在，就可以从数据库加载状态继续执行。

恢复时调用 `Resume(ctx, threadID, expectedVersion, delta)`，用版本号做 CAS 校验，防止前端重复点击或网络重试导致同一个流程被推进两次。

### 循环保护

Evaluator-Optimizer 这类带环的流程可能一直在“生成 -> 评价 -> 重写”之间循环。图引擎在执行前检查 `superstep >= MaxSupersteps`，超过后标记为失败并停止。

## 3. 实现模式

- Evaluator-Optimizer：`generate -> evaluate`，未达标就回到 `generate`，达标或达到最大轮数后结束。适合代码生成、文案润色等有明确标准的任务。
- Supervisor Fan-out：`supervisor -> 多个 worker 并行调研 -> aggregate`。每个 worker 只拿到自己需要的输入，只回传精简结果，避免主上下文被大量中间检索内容撑满。

## 4. 常见坑

1. 并行节点共享同一个 State 指针，触发 data race，甚至导致进程崩溃。
2. 人工审批时用 goroutine 阻塞等待，Pod 重启后所有等待中的流程都丢了。
3. 恢复接口没有版本检查，并发调用导致节点重复执行。
4. 有环工作流没有最大轮数限制。
5. 副作用节点在恢复时被重试但服务端没有幂等保护。可以让业务层使用 `thread_id + node_name + step` 作为幂等键。

## 5. 延伸阅读

- Pregel 论文和 LangGraph 的 StateGraph / Checkpointer 设计。
- 工作流引擎中的乐观锁和幂等设计。
- Anthropic 关于多 Agent 架构模式的工程文章。

## 6. 练习与讨论

### Q1：什么时候应该用多 Agent，什么时候单 Agent 就够了？

如果任务可以由一个 Agent 加几个清晰工具完成，通常优先单 Agent，调试和成本都更好控制。当子任务确实需要独立上下文、不同工具权限，或者需要并行处理多路信息时，再考虑多 Agent。不要为了架构好看而拆分。

### Q2：一个执行 10 分钟、中间有经理审批的报销 Agent，服务重启后怎么不丢进度？

把流程状态按 `thread_id` 持久化到数据库，每次节点完成并合并状态后写 Checkpoint。审批步骤返回中断信号，记录当前状态、已完成节点和下一步节点，然后释放资源。恢复时从 Checkpoint 加载，校验版本号后继续执行。副作用节点配合幂等键，避免恢复时重复打款。

### Q3：并行执行多个分支时，怎么保证 State 一致且没有数据竞争？

每个分支读取各自的只读快照，只产出局部 delta；主循环等所有分支完成后串行执行 Reducer 合并，再保存 Checkpoint。不要直接让多个 goroutine 修改同一个 map。

### Q4：多 Agent 系统最难排查的线上问题是什么？

常见的是上下文传递错误、子 Agent 的结果没有被正确合并、某个分支超时后拖住整体，以及循环调用导致成本升高。需要为每个子任务记录 trace ID、输入输出摘要、耗时和状态，能把一次请求拆成可回放的执行记录。

### Q5：LangGraph 的 Checkpointer 为什么拆成 Checkpoints 和 Writes 两张表？

Checkpoints 保存某个版本的完整状态快照，Writes 保存超步内各个任务的中间写入结果，用于故障恢复和回放。不同 Durability 级别决定什么时候落盘，可以在性能和恢复粒度之间取舍。

### Q6：Supervisor 和 Swarm 两种多 Agent 架构怎么选？

Supervisor 是中心化调度，由一个节点决定下一步交给谁，流程清晰、容易统一控制权限和预算，但中心节点可能成为瓶颈。Swarm 是去中心化 handoff，Agent 之间直接转交任务，更灵活但流程更难预测，调试和成本控制也更困难。多数业务场景用 Supervisor 更容易管理。

### Q7：两个管理员同时点“批准”，后端收到两次 `Resume`，怎么保证下游只执行一次？

CheckpointStore 使用乐观锁，每次保存都校验 `expectedVersion`。第一个请求成功后版本号增加，第二个请求的版本号不匹配，返回冲突。同时下游副作用节点使用幂等键，保证即使发生重试也只执行一次。

### Q8：Evaluator-Optimizer 模式在生产中容易出现什么问题？

评价标准模糊时，评分可能反复变化，导致无限重写；生成和评价用同一个模型时，模型可能给自己打高分提前结束；每轮都调用一次模型，成本和延迟会成倍增加。需要限制最大轮数、明确评价细项、尽量用不同模型或加入人工抽检。

### Q9：工作流和代码里的 if/else 有什么区别？

代码更适合固定、可预测的流程；工作流引擎适合需要持久化状态、断点恢复、并行分支和人工审批的流程。如果只是简单条件判断，没必要上工作流引擎。
