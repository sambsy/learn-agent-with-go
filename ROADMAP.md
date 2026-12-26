# 整体架构与学习路线

这份文档说明最终系统的分层方式、各阶段之间的关系，以及一些常见技术选型。

## 1. 系统分层

完成 Stage 0 到 Stage 6 后，系统大致分成下面几层：

```mermaid
flowchart TB
    subgraph API["接入层 (Stage 6)"]
        HTTP["HTTP / SSE / WebSocket Gateway"]
        Auth["认证 / 限流 / 租户配额"]
    end

    subgraph Orch["编排与多 Agent 层 (Stage 5)"]
        Graph["Stateful Graph / DAG Engine"]
        Sup["Supervisor / Router / Plan-Execute"]
        CP["Checkpoint Store (SQLite / Postgres)"]
    end

    subgraph Runtime["单 Agent 运行时 (Stage 1 & 2)"]
        Loop["ReAct / Execution Loop"]
        Ctx["Context Manager & Token Budget"]
        Struct["Structured Output Validator"]
        Guard["Guardrails & HITL Hooks"]
    end

    subgraph Cap["能力与知识层 (Stage 3 & 4)"]
        Reg["Tool Registry & Middleware"]
        MCP["MCP Client (stdio / Streamable HTTP)"]
        Sandbox["Command / Container Sandbox"]
        RAG["Hybrid RAG (BM25 + Vector + RRF)"]
        Mem["Short/Long-term Memory Store"]
    end

    subgraph Model["模型适配层 (Stage 0)"]
        Prov["Unified Provider Interface"]
        SSE["Streaming / Retry / Rate Limit"]
    end

    subgraph Obs["可观测与评估层 (Stage 6)"]
        OTel["OpenTelemetry Tracing & Metrics"]
        Eval["Eval Harness & LLM-as-Judge"]
    end

    HTTP --> Auth --> Graph
    Graph <--> CP
    Graph --> Sup --> Loop
    Loop --> Ctx
    Loop --> Struct
    Loop --> Guard
    Loop --> Reg
    Reg --> MCP
    Reg --> Sandbox
    Ctx --> RAG
    Ctx --> Mem
    Loop --> Prov --> SSE
    API -.-> OTel
    Orch -.-> OTel
    Runtime -.-> OTel
    Model -.-> OTel
    Eval -.-> Runtime
    Eval -.-> RAG
```

## 2. 为什么用 Go 手写底层

Python 的 Agent 框架生态更成熟，原型开发也更快。这个项目选择用 Go 手写底层，主要是为了把平时被框架遮住的部分弄清楚：

| 方面 | Python 框架 | Go 手写 |
| :--- | :--- | :--- |
| 学习过程 | 抽象层多，容易只停留在调用 API | 需要自己处理 HTTP/SSE、JSON Schema、状态机、超时取消和并发 |
| 工程特点 | 生态丰富，适合实验和算法调优 | 并发 I/O 方便，`context` 取消传播清晰，部署是单个二进制 |
| 适用场景 | 快速验证想法 | Agent Runtime、MCP 客户端/服务端、网关、工作流编排 |
| 能深入的部分 | 容易依赖框架行为 | 并发工具调用、流式中断、Checkpoint 恢复都需要自己实现 |

Go 并不是所有场景都更合适。如果只是做算法实验或快速原型，Python 会更省时间。这个仓库主要面向想理解 Agent 运行时实现细节的读者。

## 3. 目录与模块划分

每个阶段都是独立的 Go Module，不跨目录 import。`final/` 整合 Stage 0–6 的能力，并引入 7 个常用开源库（见 `final/THIRD_PARTY_LIBRARIES.md`）。

```text
learn-agent-with-go/
├── .env.example / .gitignore
├── README.md / ROADMAP.md
├── docs/                       # 每阶段概念讲解与练习
├── stage0/ … stage6/           # 7 个独立模块，各含 cmd/agent 与 internal/
└── final/                      # 整合服务，cmd/server：-mode=serve|eval
```

各阶段 `internal/` 下的包大致对应上面的分层：

```text
internal/
├── config/           # Stage 0 配置加载与校验
├── llm/              # Stage 0 Provider 接口、OpenAI 兼容适配、SSE、重试
├── memory/           # Stage 1 会话窗口、Token 预算与滚动摘要
├── schema/           # Stage 1 结构化输出与 JSON Schema 校验
├── tool/             # Stage 2 工具接口、注册表、并发执行、中间件
├── agent/            # Stage 2 ReAct 运行时、Guardrails、HITL
├── rag/              # Stage 3 切分、Embedding、混合检索、Rerank
├── longmem/          # Stage 3 跨会话长期记忆（租户/用户隔离）
├── mcp/              # Stage 4 MCP Client、stdio/Streamable HTTP 传输
├── sandbox/          # Stage 4 路径/命令沙箱与不可信数据边界
├── workflow/         # Stage 5 Graph 引擎、Checkpoint CAS、多 Agent 模式
├── obs/              # Stage 6 Tracing、Prometheus 指标、成本计费
├── eval/             # Stage 6 三层评估（入口：cmd/agent -mode=eval）
└── server/           # Stage 6/final API 路由、SSE 推送、优雅停机
```

## 4. 技术选型

教学阶段尽量只用标准库，到了生产环境通常会换成对应的成熟组件：

| 组件 | 教学实现 | 生产环境可选方案 | 说明 |
| :--- | :--- | :--- | :--- |
| LLM 接入 | OpenAI-compatible HTTP/SSE | 多 Provider + 自动 Fallback | 避免绑定某一家 SDK |
| 结构化校验 | `encoding/json` + 基础 Schema 校验 | 完整 JSON Schema 库 + Structured Outputs | 服务端仍然要做兜底校验 |
| 状态存储 | 内存实现 | SQLite / PostgreSQL | 先理解读写和并发语义 |
| 向量检索 | 内存切片 + 余弦相似度 | pgvector / Qdrant | 先手写实现，再替换为数据库 |
| 可观测性 | 进程内 Span 与指标 | OpenTelemetry + Prometheus | 属性命名可参考 GenAI Semantic Conventions |
| 沙箱隔离 | 命令白名单 + `exec.CommandContext` | Docker / gVisor / Firecracker | 教学实现不是完整的不可信代码隔离方案 |

## 5. 设计一个生产级 Agent 系统

可以从下面六层来考虑，每一层都能在本教程里找到对应实现：

1. 交互与协议层：SSE 流式输出、首字延迟、客户端断开后的 `context` 取消。
2. 模型与可靠性层：统一接口、重试与退避、限流、主备切换、Token 与成本计量。
3. 上下文与记忆层：系统提示词、历史窗口、检索结果、工具结果裁剪，以及 Token 预算分配。
4. 执行与工具层：ReAct 循环、步数与耗时上限、参数校验、幂等、并发执行和人工审批。
5. 编排与容错层：什么时候用单 Agent，什么时候拆多 Agent，DAG/状态机与 Checkpoint 恢复。
6. 评估、安全与运维层：提示注入防护、最小权限、Trace 追踪、基于数据集的回归评估。
