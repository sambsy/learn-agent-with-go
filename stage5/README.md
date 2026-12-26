# Stage 5：工作流编排与多 Agent 模式

对应学习指南：[../docs/stage-5-multi-agent-graph.md](../docs/stage-5-multi-agent-graph.md)

独立的 Go Module（`learn-agent-with-go/stage5`）。在前一阶段的基础上新增 `workflow` 包，实现一个轻量的有状态图引擎。

## 目录结构

```text
stage5/
├── go.mod
├── README.md
├── cmd/agent/main.go               # CLI：演示挂起、模拟重启和 CAS 恢复
└── internal/
    ├── config/ llm/ memory/ schema/ tool/ agent/ rag/ longmem/ mcp/ sandbox/
    └── workflow/
        ├── state.go                # 可 JSON 序列化的 State 和 Reducer
        ├── checkpoint.go           # Checkpoint 和带乐观锁的 CheckpointStore
        ├── graph.go                # StateGraph：并行 Fan-out、Interrupt/Resume、最大超步
        ├── patterns.go             # Evaluator-Optimizer 和 Supervisor Fan-out/Fan-in
        └── workflow_test.go
```

## 执行模型

```mermaid
flowchart TB
    Start["Run(thread_id, initState)"] --> Save0["保存 Checkpoint v1"]
    Save0 --> Ready["同一 Superstep 的就绪节点"]
    Ready --> FanOut["并行执行（各自读取 State 快照）"]
    FanOut --> Int{"返回 InterruptError?"}
    Int -- 是 --> Pause["保存 PAUSED 状态并返回"]
    Pause -. "审批完成后" .-> Res["Resume(thread_id, expectedVersion, delta)"]
    Res --> Ready
    Int -- 否 --> Reduce["按 Reducer 串行合并 Delta"]
    Reduce --> SaveN["保存 Checkpoint v+1"]
    SaveN --> Next{"NextNodes 非空且未超最大超步?"}
    Next -- 是 --> Ready
    Next -- 否 --> Done["Completed / Failed"]
```

## 实现说明

### 快照、Delta 和 Reducer

同一 Superstep 里的节点收到的是 `cp.State.Clone()` 生成的只读副本。节点执行完只返回自己改动的部分，主循环等所有节点结束后，再按固定顺序调用各字段的 Reducer。

这样做的直接原因是 Go 不允许并发写同一个 map，触发后是进程级崩溃，`recover` 也捕获不到。用快照加重放的方式可以从结构上避免数据竞争，`go test -race` 也能验证。相比给共享 State 加锁，这种方式更容易重放，节点之间也不会互相看到中间状态。

### 中断与恢复

需要人工审批的节点返回 `&InterruptError{Reason, Payload}`。引擎收到后保存 `StatusPaused` 的 Checkpoint，记录当前 State 和下一批节点，然后返回。这里不会在内存里开 goroutine 等审批，否则服务重启或扩缩容时等待中的流程都会丢。

审批完成后调用 `Resume(ctx, threadID, expectedVersion, resumeDelta)`，从 Checkpoint 加载状态，合并审批结果，再继续执行。

### 乐观锁

`CheckpointStore.Save` 会检查存储中的版本号是否等于传入的 `expectedVersion`，不相等就返回 `ErrVersionConflict`。这样可以防止两个并发 `Resume` 请求同时推进同一个流程，比如用户双击批准按钮或网络重试。

### 最大超步限制

图引擎在推进前检查 `superstep >= MaxSupersteps`，超过后保存 `StatusFailed` 并停止。Evaluator-Optimizer 这类带环的流程如果没有上限，可能一直重复生成和评价。

### 两种编排模式

- `NewEvaluatorOptimizerGraph`：`generate -> evaluate`，不达标就回去重新生成，达标或达到最大轮数后结束。适合代码生成、文案修改这类有评价标准的任务。
- `NewSupervisorFanOutGraph`：`supervisor -> 多个 worker 并行执行 -> aggregate`。每个 worker 只拿自己需要的输入，只回传精简后的结果，避免主节点的上下文被中间过程占满。

## 运行与测试

```bash
cd stage5

go test -race -v ./...

# 演示 Checkpoint 挂起和 CAS 恢复
go run ./cmd/agent
```

## 相关知识点

| 主题 | 说明 | 代码位置 |
| :--- | :--- | :--- |
| Superstep | 同一批节点并行读取快照，结束后统一合并 | `workflow/graph.go` |
| State / Reducer | 声明字段的合并方式：替换、追加、合并 map | `workflow/state.go` |
| Checkpoint | 每个超步保存完整状态和下一批节点 | `workflow/checkpoint.go` |
| 中断与恢复 | 返回中断信号并退出，之后按 thread_id 恢复 | `workflow/graph.go` |
| CAS | 版本号不匹配时拒绝保存，防止并发重入 | `workflow/checkpoint.go` |
| 上下文隔离 | Fan-out worker 只接收子任务输入，只返回精简结果 | `workflow/patterns.go` |

完整概念和练习见：[../docs/stage-5-multi-agent-graph.md](../docs/stage-5-multi-agent-graph.md)。
