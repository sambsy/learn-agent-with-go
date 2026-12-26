# 全局架构演进与面试知识图谱

## 1. 最终系统分层架构

完成 Stage 0 到 Stage 6 后，learn-agent-with-go 的逻辑分层如下：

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

## 2. 为什么选择 Golang 手写底座？

| 维度 | Python 框架生态（LangGraph / CrewAI 等） | Go 自研底座（本项目） |
| :--- | :--- | :--- |
| **学习价值** | 抽象层多，容易停留在“调 API”，面试被问底层容易卡壳 | 直面 HTTP/SSE、JSON Schema、状态机、超时取消与并发控制 |
| **工程特性** | 生态丰富，原型极快，适合离线实验和算法调优 | 高并发 I/O、原生 `context` 取消传播、单二进制部署、低内存占用 |
| **工具与协议** | SDK 更新快 | 非常适合写 Agent Runtime、MCP Server/Client、网关与编排层 |
| **面试辨识度** | 简历同质化严重 | 能讲清“怎么控制并发 Tool 调用、怎么做流式中断、怎么做 Checkpoint 恢复” |

## 3. 实际目录结构（已落地）

项目采用**多模块隔离**结构：每个阶段都是完全独立的 Go Module（零跨阶段 `import`），便于逐阶段追溯演进差异；`final/` 是整合 Stage 0–6 全部能力的生产服务模块（已引入 7 个业界标准开源库，见 `final/THIRD_PARTY_LIBRARIES.md`）：

```text
learn-agent-with-go/
├── .env.example / .gitignore   # 配置模板与忽略规则（.env 存本地密钥，严禁提交）
├── README.md / ROADMAP.md      # 全局总览与本设计总纲
├── docs/                       # 每阶段学习/面试指南（stage-0 ~ stage-6）
├── stage0/ … stage6/           # 7 个独立模块，各含 cmd/agent 与 internal/
└── final/                      # 独立模块 learn-agent-with-go/final（cmd/server：-mode=serve|eval）
```

各模块 `internal/` 包分层与第 1 节逻辑架构一一对应（每阶段是前一阶段的超集）：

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
├── obs/              # Stage 6 OTel Tracing、Prometheus 指标、成本计费
├── eval/             # Stage 6 三层评估（入口：cmd/agent -mode=eval）
└── server/           # Stage 6/final API 路由、SSE 推送、优雅停机
```

## 4. 关键技术选型参考

| 组件 | 学习期轻量方案 | 生产期演进方案 | 选型理由 |
| :--- | :--- | :--- | :--- |
| **LLM 接入** | OpenAI-compatible HTTP/SSE | 多 Provider + 自动 Fallback | 避免强绑定某一家 SDK |
| **结构化校验** | `encoding/json` + JSON Schema 校验库 | 受限解码（Structured Outputs）+ 重试 | 既依赖模型原生能力，又做服务端兜底 |
| **关系与状态存储** | SQLite | PostgreSQL | 零依赖快速启动，SQL 语义与生产一致 |
| **向量检索** | 内存 Slice + 余弦相似度 | `pgvector` / Qdrant | 先手写理解检索原理，再切到数据库 |
| **可观测性** | 结构化日志（`slog`） | OpenTelemetry + Jaeger/Langfuse + Prometheus | 遵循 GenAI Semantic Conventions |
| **沙箱隔离** | 允许列表 + `exec.CommandContext` | Docker / gVisor / Firecracker | 区分“学习 Demo”与“不可信执行边界” |

## 5. 面试高频系统设计总纲

被问到“**如何从零设计一个生产级 AI Agent 系统？**”时，可以按以下 6 层回答，并直接映射到本项目的 6 个阶段：

1. **交互与协议层**：SSE 流式输出、TTFT（首字延迟）优化、断开取消（`context` 传播）。
2. **模型与可靠性层**：统一抽象、重试与退避、限流、主备切换、成本与 Token 计量。
3. **上下文与记忆层**：系统提示词 + 历史窗口 + RAG + 工具结果裁剪，明确 Token 预算分配。
4. **执行与工具层**：ReAct 循环、步数与耗时上限、工具 Schema 校验、幂等性、并发执行、人工审批（HITL）。
5. **编排与容错层**：单 Agent 与多 Agent 边界（不要过度拆分）、DAG/状态机、Checkpoint 断点续跑。
6. **评估、安全与运维层**：Prompt Injection 防御、最小权限沙箱、Trace 链路追踪、Golden Dataset 回归评估。
