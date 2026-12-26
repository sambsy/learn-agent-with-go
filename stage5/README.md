# Stage 5：多 Agent 协作与有状态工作流编排（独立模块）

本目录是一个**完全独立、零跨阶段依赖、零第三方依赖**的 Go Module（`module learn-agent-with-go/stage5`），对应学习指南 [../docs/stage-5-multi-agent-graph.md](../docs/stage-5-multi-agent-graph.md)。

## 1. 目录结构与增量说明

相对 Stage 4，本模块内置独立的 `config`、`llm`、`memory`、`schema`、`tool`、`agent`、`rag`、`longmem`、`mcp`、`sandbox` 副本（零跨目录 `import`），并新增 `internal/workflow` 包，实现受 Pregel / LangGraph 启发的轻量级有状态图引擎：

```text
stage5/
├── go.mod                          # 独立模块 learn-agent-with-go/stage5（go 1.24，零外部依赖）
├── README.md                       # 本文：实现级技术方案、设计原因与核心知识
├── cmd/agent/main.go               # CLI：离线演示 Interrupt 挂起 -> 模拟重启 -> CAS Resume 恢复
└── internal/
    ├── config/ llm/ memory/ schema/ tool/ agent/ rag/ longmem/ mcp/ sandbox/
    └── workflow/
        ├── state.go                # JSON 可序列化 State + Reducer（Replace / Append / Merge）
        ├── checkpoint.go           # Checkpoint 模型 + 乐观锁 CAS CheckpointStore（ErrVersionConflict）
        ├── graph.go                # StateGraph：Superstep 并行 Fan-out、Interrupt/Resume、MaxSupersteps
        ├── patterns.go             # 预设模式：Evaluator-Optimizer 与 Supervisor Fan-out/Fan-in
        └── workflow_test.go        # 并行 Reduce 无竞态、挂起恢复与 CAS 冲突、模式闭环单测
```

## 2. 核心架构与执行模型

```mermaid
flowchart TB
    Start["Run(thread_id, initState)"] --> Save0["Save Checkpoint (v1)"]
    Save0 --> Ready["同一 Superstep 就绪节点"]
    Ready --> FanOut["Fan-out 并行执行<br/>(各持只读 State JSON Snapshot)"]
    FanOut --> Int{"返回 InterruptError?"}
    Int -- 是 --> Pause["Save PAUSED Checkpoint<br/>释放 goroutine 与内存"]
    Pause -. "外部审批到来" .-> Res["Resume(thread_id, expectedVer, delta)<br/>CAS 乐观锁校验"]
    Res --> Ready
    Int -- 否 --> Reduce["串行 Reducer 归并 Delta<br/>(Replace / Append / Merge)"]
    Reduce --> SaveN["Save Checkpoint (v+1)"]
    SaveN --> Next{"NextNodes 非空<br/>且 Superstep < Max?"}
    Next -- 是 --> Ready
    Next -- 否 --> Done["StatusCompleted / Failed"]
```

## 3. 详细技术方案与设计原因

### 3.1 `Snapshot + Delta + Reducer` 彻底消除并发写竞态（`state.go`、`graph.go`）
- **方案**：同一 Superstep 内的并行节点接收 `cp.State.Clone()` 生成的只读 JSON 深拷贝快照，执行完毕只返回局部 `delta State`；所有并行 goroutine 退出后，由主循环按确定性顺序串行调用对应字段的 `Reducer`（`Replace` / `Append` / `Merge`）归并。
- **设计原因**：
  - Go 中多个 goroutine 并发写入同一个 `map` 会直接触发进程级崩溃 `fatal error: concurrent map writes`（`recover()` 也无法捕获）。
  - 通过集中式 Reduce，不仅从架构上消除 Data Race（已通过 `go test -race` 验证），还能让 `findings` 等列表在 Fan-in 时按规则合并，避免“后完成者覆盖先完成者”。
- **放弃的替代方案**：把共享 `State` 塞进 `sync.Mutex` 让节点随意读写（容易死锁、破坏可重放性与节点间上下文隔离）。

### 3.2 `InterruptError` + Checkpoint 持久化（拒绝内存阻塞等待）（`graph.go`、`checkpoint.go`）
- **方案**：需要人工审批（Human-in-the-loop）的节点直接返回 `&InterruptError{Reason, Payload}`；引擎立即保存 `StatusPaused` Checkpoint（记录 `NextNodes` 与当前 `State`）并返回退出，完全释放 goroutine 与内存。后续由 `Resume(ctx, threadID, expectedVersion, resumeDelta)` 从 `CheckpointStore` 加载状态并恢复执行。
- **设计原因**：如果在内存里开一个 goroutine `<-approvalCh` 傻等几小时，一旦服务发版、Pod 重启或扩缩容，所有待审批状态都会彻底丢失。持久化挂起让任意实例都能接管恢复。

### 3.3 乐观锁 CAS（`expectedVersion`）（`checkpoint.go`）
- **方案**：`CheckpointStore.Save` 强制校验当前存储版本是否等于 `expectedVersion`；不匹配时立即返回 `ErrVersionConflict` 并拒绝写入。
- **设计原因**：防止用户在前端双击“批准”按钮或网络超时重发，导致两个并发 `Resume` 请求同时推进同一个 `thread_id`（例如重复调用外部付款或发信工具）。

### 3.4 确定性循环护栏（`MaxSupersteps`）
- **方案**：图引擎在每次 Superstep 推进前检查 `superstep >= MaxSupersteps`，超限则落盘 `StatusFailed` 并中止。
- **设计原因**：`Evaluator-Optimizer` 等含环工作流如果遇到苛刻的评估器，可能无限在“生成 → 打回重写”间震荡烧钱，必须设置硬上限。

### 3.5 两种经典编排模式（`patterns.go`）
- **`NewEvaluatorOptimizerGraph`**：`generate -> evaluate -> 达标或超轮次结束，否则回环重写`，适用于需要多轮自查润色的开放式生成任务（代码、方案、报告）。
- **`NewSupervisorFanOutGraph`**：`supervisor -> 多个 worker 并行调研（上下文隔离）-> aggregate`，把每个子 Agent 冗长的中间检索过程隔离开，主节点只接收浓缩后的 `findings`，防止主上下文被瞬间撑爆。

## 4. 相关核心知识速查

| 知识维度 | 核心概念 / 设计原则 | 在本阶段的落地 |
| :--- | :--- | :--- |
| **Workflow vs Multi-Agent** | 流程确定、分支清晰用确定性 **Workflow**；目标开放、需并行独立上下文/角色分工才上 **Multi-Agent**。 | `internal/workflow` 同时支持确定性有向图与 Supervisor 协作模式。 |
| **Pregel / Superstep 模型** | 计算按离散超步（Superstep）推进：同一步内节点并行读上一帧快照，步末统一归并提交下一帧。 | `StateGraph` 每轮 Fan-out → Barrier 等待 → 串行 Reduce → Save Checkpoint。 |
| **State 与 Reducer** | 集中定义状态字段的合并语义：`Replace`（标量覆盖）、`Append`（列表累加）、`Merge`（键值合并）。 | `internal/workflow/state.go` 实现可 JSON 序列化的 `State` 与 `Reducer`。 |
| **上下文隔离** | 子 Agent 若直接共享主 Agent 全量消息历史，会产生大量噪音并击穿 Token 预算。 | Fan-out worker 仅接收所需子任务输入，只回传浓缩 `delta`。 |
| **持久化挂起 & CAS** | 人工审批必须落盘释放计算资源；恢复时用版本号 `CAS` 防并发重入双执行。 | `InterruptError` + `CheckpointStore.Save(expectedVersion)`。 |
| **副作用节点幂等** | 从 Checkpoint 崩溃恢复时，非原子节点可能被重试执行；发邮件/扣款等副作用节点需配合业务幂等键。 | `Resume` 从精确版本推进，业务侧应使用 `thread_id + node_name + step` 作为幂等键。 |

## 5. 运行与测试

```bash
cd stage5

# 1. 运行全部单元测试（开启竞态检测）
go test -race -v ./...

# 2. 离线演示 Checkpoint 挂起与跨实例 CAS 恢复
go run ./cmd/agent
```

**单元测试覆盖**：
- 继承自 Stage 0–4 的全部 39 项单测。
- `internal/workflow`：并行 Fan-out + `Append` Reducer 零竞态归并、`InterruptError` 挂起与跨实例 `Resume` + `ErrVersionConflict` 并发冲突拦截、`Evaluator-Optimizer` 与 `Supervisor Fan-out/Fan-in` 模式验证。

完整学习资料与面试题见：[../docs/stage-5-multi-agent-graph.md](../docs/stage-5-multi-agent-graph.md)。
