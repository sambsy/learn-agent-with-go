# Stage 5：多 Agent 协作与有状态工作流编排

> 📌 **实现对照**：本阶段落地代码与设计取舍见 [../stage5/README.md](../stage5/README.md)。学习期为 `InMemoryCheckpointStore`（带 CAS 乐观锁），生产可按 `CheckpointStore` 接口替换为 SQLite/Postgres；`final/` 的 `/v1/workflow/approval/*` API 即基于此引擎。

## 1. 阶段目标与验收标准

**目标**：当任务复杂度超过单个 ReAct 循环的能力上限（需要明确阶段约束、并行子任务、反思迭代或长周期可暂停审批）时，构建一个**有状态的 Graph/DAG 编排引擎**，并实现主流的多 Agent 协作模式。

**验收标准（Definition of Done）**：
- 设计并实现轻量级 `StateGraph` 引擎：支持 `Node`、`Edge`、`ConditionalEdge`、`Fan-out / Fan-in` 并行分支、受控环（Cycle）与最大超步（Superstep）限制。
- 支持 **Checkpoint 持久化**：每执行完一个 Node/Superstep，将完整 `State` 与下一个待执行节点列表序列化落盘（SQLite/Postgres/Redis）。学习期实现为 `InMemoryCheckpointStore`（带乐观锁 CAS），`CheckpointStore` 接口可平滑替换为数据库实现。
- 支持 **Human-in-the-Loop（HITL）断点挂起与恢复**：进程重启后仍能凭 `thread_id` / `checkpoint_id` 从中断节点继续跑，不重跑已完成的昂贵 LLM 调用。
- 实现至少 3 种经典编排模式：**Router（路由）**、**Evaluator-Optimizer（反思迭代）**、**Plan-and-Execute / Supervisor（规划执行与多 Agent 分工）**。

---

## 2. 技术方案与架构设计

```mermaid
flowchart TB
    Start(["Start (thread_id)"]) --> Router{"Supervisor / Router"}
    Router -- "需检索" --> RAgent["Researcher Sub-Agent"]
    Router -- "需编码/计算" --> CAgent["Coder Sub-Agent"]
    Router -- "需审批/高风险" --> Pause["Interrupt (Checkpoint & Wait Human)"]
    RAgent --> FanIn["State Reducer (合并分支输出)"]
    CAgent --> FanIn
    Pause -- "Resume with Approval" --> Exec["Executor Node"]
    FanIn --> Eval{"Evaluator / Critic"}
    Eval -- "未达标 & round < 3" --> Router
    Eval -- "达标" --> EndNode(["Final Output"])
    Exec --> EndNode
```

### 什么时候该用工作流？什么时候才上多 Agent？

**黄金原则：先单 Agent + 好工具，再确定性 Workflow，最后才考虑多 Agent。**

| 模式 | 适用场景 | 优点 | 缺点 |
| :--- | :--- | :--- | :--- |
| **Prompt Chaining** | 步骤固定（如：提取 -> 翻译 -> 校验） | 最稳定、最便宜、可测性强 | 不够灵活 |
| **Routing** | 意图差异大（售前 / 售后 / 技术排查） | 各自 System Prompt 与工具集干净 | 路由分错会连带跑偏 |
| **Parallelization** | 独立子任务（多源调研、多维度安全审校） | 显著降低端到端延迟 | 需设计 State 合并规则 |
| **Evaluator-Optimizer** | 有清晰评判标准（代码生成+测试、文案润色） | 输出质量明显高于单次生成 | 成本和延迟翻倍 |
| **Plan-and-Execute** | 长链路复杂任务（先出计划再逐步执行与重规划） | 全局视野更强，不易迷失 | 计划频繁变化时开销高 |
| **Supervisor / Handoff** | 跨专业领域、需要隔离上下文与权限 | 工具集隔离、模块化好 | **上下文传递损耗、延迟与成本高、难调试** |

### StateGraph 核心设计（借鉴 Pregel / LangGraph 思想）

1. **`State` 与 `Reducer`**：
   - 每个字段声明合并策略（如 `replace` 覆盖、`append` 追加消息列表、`mergeMap` 合并字典），这样并行分支（Fan-out）回到同一个节点时不会互相覆盖数据。
2. **Superstep（超步）执行模型**：
   - 同一层所有就绪节点并发执行 -> 收集各自返回的 `StateDelta` -> 用 `Reducer` 原子合并 -> 持久化 `Checkpoint` -> 计算下一批就绪节点。
3. **中断与恢复（Interrupt / Resume）**：
   - 节点返回特殊信号 `InterruptError{Reason, Payload}` 时，引擎立刻保存当前 Checkpoint 并将任务状态置为 `PAUSED`，释放 goroutine 与内存（**绝对不要**在内存里开一个 goroutine `<-approvalCh` 傻等几小时！）。
   - 人类审批完成后，外部调用 `Resume(ctx, threadID, expectedVersion, resumeDelta)` 从 Checkpoint 加载状态（CAS 校验版本号防并发重入），注入决策结果，继续推进后续节点。

---

## 3. 核心知识点与 Golang 实现要点

### AI / 架构基础
- **上下文隔离（Context Isolation）**：多 Agent 最大的真正价值不是“拟人化开会”，而是**隔离子任务的冗长中间过程**。例如 Research Agent 内部读了 20 页网页（耗费 40k Token），最后只向 Supervisor 返回 500 字结构化结论，避免污染主上下文。
- **失败域隔离与重规划（Replan）**：某个子任务失败时，不要推翻重来，而是把失败原因交给 Planner 局部调整剩余步骤。
- **通信契约化**：Agent 之间交互应尽量使用**强类型 JSON / 结构化摘要**，减少自由文本“传话游戏（Telephone Game）”带来的信息失真。

### Golang 工程重点
- **Fan-out / Fan-in 并发编排**：同一 Superstep 内的多个并行 Node 用 `errgroup` / `WaitGroup` 并发跑，**节点自身不直接修改共享 `State`**，而是只读快照 + 返回 `Delta`，在主循环单线程通过 `Reducer` 确定性合并，彻底消除 Data Race。
- **乐观锁与幂等恢复**：Checkpoint 表带 `version` 字段；更新状态时校验版本（CAS），防止两个并发 Resume 请求同时推进同一个 `thread_id`。
- **可序列化约束**：所有放入 `State` 的数据必须可 JSON 序列化（不要塞 `http.Client`、数据库连接或 `func`），运行时依赖通过单独的 `RuntimeDeps` / `context` 注入。
- **防止图无限循环**：除了条件边退出，引擎必须强制执行全局 `max_supersteps` 限制。

---

## 4. 重点关注与易踩坑清单

1. **过度设计 Multi-Agent**：明明一个带 5 个工具的 Agent 能 2 步搞定，硬拆成 4 个 Agent 互相发消息，结果延迟 ×4、Token ×5、出错率更高。
2. **内存阻塞等待人工审批**：用 channel 挂着 goroutine 等用户点按钮，一旦服务发版重启，所有审批状态全部丢失。必须采用 **Checkpoint 落盘 + 异步 Resume**。
3. **并行节点直接写共享 map**：Go 中直接并发写 map 会直接 `fatal error: concurrent map writes`（`recover()` 都救不了！）。必须坚持“只读输入 + 返回 Delta + 集中 Reduce”。
4. **Handoff 丢信息**：子 Agent 汇总时把关键数字、引用 ID 或报错细节过滤掉了，导致下游胡猜。Handoff Schema 必须显式规定必填字段。

---

## 5. 推荐学习资料

- **工程必读**：Anthropic Engineering Blog — *Building Effective Agents*（Workflow vs Agent 的经典分界）。
- **编排思想**：Google Pregel 论文 / LangGraph Core Concepts（State, Nodes, Edges, Reducers, Checkpointing, Human-in-the-loop）。
- **多 Agent 研究**：*AutoGen: Enabling Next-Gen LLM Applications via Multi-Agent Conversation*、*Plan-and-Solve Prompting*。
- **Go 并发**：`go test -race` 竞态检测、不可变数据结构与 Reducer 模式。

---

## 6. 面试高频问题、场景题与参考答案

### Q1：什么情况下应该用多 Agent（Multi-Agent），什么情况下单 Agent 就够了？
- **参考答案**：
  - **优先用单 Agent / Workflow** 的情况：任务步骤相对固定、工具数量少（< 10–15 个）、上下文不会迅速爆炸、对延迟和成本敏感。
  - **考虑多 Agent** 的核心信号只有三个：① **工具与指令冲突**（不同角色需要截然不同的 System Prompt 和数十个工具）；② **上下文污染**（某个子任务产生大量中间检索/调试噪音，需要独立沙箱只吐回浓缩结论）；③ **并行加速或独立评审**（如 Coder 与独立的 Security Reviewer 交叉校验，或同时调研多个实体）。

### Q2：【场景题】一个需要执行 10 分钟、中间包含“经理审批”步骤的自动化报销 Agent，服务发布重启后怎么保证不丢失进度、不重复调用前面的步骤？
- **参考答案**：
  - 核心是 **Stateful Graph + Checkpoint 持久化 + 无状态 Resume**：
    1. 每个流程分配唯一 `thread_id`；每次 Node 完成并 Reduce 后，将当前 `State`、已完成节点记录、下一步待执行节点与递增 `version` 事务写入数据库（Checkpoint）。
    2. 走到“经理审批”节点时，持久化 `status = WAITING_APPROVAL` 并返回，**完全释放 goroutine 和内存**。
    3. 审批回调到来时，无论落在哪台实例上，都根据 `thread_id` 从 DB 加载最新 Checkpoint，校验乐观锁防止重复提交，注入审批结果后从中断点继续执行后续节点。
    4. 对包含外部副作用的节点（如付款/通知），仍需携带确定性幂等键（`thread_id + node_id`）防止进程在“调完外部 API 但尚未写回 Checkpoint”的瞬间崩溃导致重放重复执行。

### Q3：并行执行多个 Agent 分支时，怎么保证 State 状态一致性且在 Go 里不出现 Data Race？
- **参考答案**：
  - 采用 **Snapshot + Delta + Reducer** 模式（类似 MapReduce / Pregel）：
    - 分叉时给每个并行节点传入只读的 `State` 深拷贝/不可变快照；
    - 各节点返回独立的 `StateDelta`（不直接修改共享状态）；
    - 等本 Superstep 所有分支完成后，由调度协程串行调用各字段对应的 `Reducer`（例如列表 `append`、标量显式检测冲突或按优先级覆盖）生成新状态并写入 Checkpoint。
    - 全程通过 `go test -race` 强制验证。

### Q4：多 Agent 系统中最难排查的线上问题是什么？怎么解决？
- **参考答案**：
  - 最难的是**错误放大与责任归因**（到底是 Router 派错人、Researcher 漏查信息、还是 Summarizer 扭曲了结论？），以及**隐性死循环**（A 把任务推给 B，B 又推回 A）。
  - 解决：引入 **Parent-Child Span 链路追踪**（Stage 6），完整记录每次 Handoff 的输入/输出/理由；为每个子任务设置局部和全局步数预算；对关键边界节点（Router、Evaluator）建立独立的单元测试与 Golden Dataset 回归集。

## 7. 编排引擎底层机制与架构选型补充（2026 联网核验）

### 7.1 Checkpointer 存储模型与三级 Durability（参考 [LangGraph Checkpointers 官方文档](https://docs.langchain.com/oss/python/langgraph/checkpointers)）

1. **双表持久化抽象**：
   - **`Checkpoints` 表**：每个 Superstep 一行，存储序列化的图状态（`channel_values`、`channel_versions`、`versions_seen`）及父 Checkpoint 链接（支持时间旅行回放）。
   - **`Writes` 表**：单个 Superstep 内每个节点输出的 `(task_id, channel, value)` 记录，与 Checkpoint 关联，用于故障恢复时避免重跑同超步内已成功节点。
2. **命名空间隔离（`checkpoint_ns`）**：根图为空字符串 `""`，子图使用 `node_name:uuid`（嵌套以 `|` 连接）。
3. **三级 Durability 模式权衡**：
   - **`exit`**：仅在运行结束/出错/中断时落盘；性能最好，但进程中途崩溃无法恢复。
   - **`async`**：执行下一步时异步落盘；兼顾性能与可靠性，崩溃瞬间存在极小丢最新步风险。
   - **`sync`**：每步同步调度落盘并在结束前等待全部写入完成；可靠性最高（`PostgresSaver` 适合生产，`SqliteSaver` 适合本地实验）。

### 7.2 Anthropic 多 Agent 与协作模式基准参考（参考 [Building Effective AI Agents PDF](https://resources.anthropic.com/hubfs/Building%20Effective%20AI%20Agents-%20Architecture%20Patterns%20and%20Implementation%20Frameworks.pdf)）

- 在需要**同时探索多个独立方向**的复杂研究任务上，Anthropic 内部评测显示多 Agent 系统比单 Agent 提升 **`90.2%`**。
- 早期基准还显示，**Swarm（去中心化直接协作）** 在部分场景下略优于需要中央翻译层的 **Supervisor**，但在强合规/业务规则约束场景下，仍推荐用 Supervisor 统一强制执行策略边界。
- **核心选型规则**：只有当单 Agent + 清晰工具确实遇到上下文污染、指令冲突或并发瓶颈时，再升级到多 Agent。

## 8. 进阶面试问题与高阶场景题

### Q5：LangGraph 的 Checkpointer 为什么要拆成 `Checkpoints` 和 `Writes` 两张表？三级 Durability 模式怎么选？
- **参考答案**：
  - **`Checkpoints` 表**按 Superstep 记录完整图状态快照与 `parent_checkpoint_id`（支撑时间旅行回放）；**`Writes` 表**记录同一个 Superstep 内各节点单独产生的 `(task_id, channel, value)` 写入——这样当某并行超步里 3 个节点成功了 2 个、第 3 个崩溃时，恢复时只需重跑失败的节点，不必重跑已成功的昂贵 LLM 调用。
  - **Durability 选型**：无状态短任务追求极限延迟可用 `exit`；一般线上服务权衡吞吐与可靠性可用 `async`；涉及资金/审批/长链路不可重跑的核心生产流程用 `sync`（搭配 `PostgresSaver`）。

### Q6：Supervisor（中心化调度）和 Swarm（去中心化 Handoff）两种多 Agent 架构怎么取舍？
- **参考答案**：
  - **Supervisor**：所有任务经中心节点统一规划、分发、校验并汇总，优点是**业务规则集中可控、易审计、易设置全局预算**；缺点是多了一层“翻译/转述”，可能增加延迟与信息损耗。
  - **Swarm**：子 Agent 之间可直接通过 Handoff 工具交接控制权，减少中心翻译开销，适合自由度高的协作与研究场景；但在强合规/权限边界要求高的企业系统中，更容易失控或产生互踢死循环（Ping-Pong）。

### Q7：【场景题】两个管理员几乎同时在审批页面点击了“批准”按钮，后端调用了两次 `Resume(thread_id)`，如何保证下游“发版/打款”节点只执行一次？
- **参考答案**：
  - 双层防线：① **Checkpoint 乐观锁 CAS**：前端携带当前 Checkpoint 的 `version`，服务端在 `CheckpointStore.Save(cp, expectedVersion)` 中原子校验版本；第一个请求成功后版本 `+1`，第二个请求直接返回 `ErrVersionConflict`（HTTP `409 Conflict`）拒绝重入；② **业务副作用幂等键**：下游执行节点调用外部 API 时强制传入确定性幂等键（如 `thread_id + ":" + node_name + ":" + superstep`），即使进程在“外部 API 已成功但 Checkpoint 尚未提交”的瞬间宕机重试，下游也不会重复扣款/发版。

### Q8：Evaluator-Optimizer（反思迭代）模式在生产中容易出现什么问题？怎么设护栏？
- **参考答案**：
  - 常见问题：① 评委标准过于模糊导致分数反复横跳、无限“打回重写”；② 生成与评估使用同一模型产生自我偏好（Self-Preference），永远自评高分提前退出；③ 成本和端到端延迟成倍放大。
  - 护栏设计：① 图引擎强制设 `MaxSupersteps` 和节点内部 `max_rounds`（通常 `<= 3`）；② 评估器尽量使用确定性校验（编译/单测/Schema）或异构模型 + 明确 Rubric 扣分项；③ 每轮保留历史最高分版本（Best-of-N），防止越改越差。
