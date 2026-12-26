# learn-agent-with-go — Golang AI Agent 系统学习项目

> **当前状态**：已完成 **Stage 0 ~ Stage 6 全部 7 个独立 Go Module**（零第三方依赖、纯标准库）与 **`final/` 整合生产服务模块**（已引入 7 个行业标准开源库并完成重构），全部通过 `go test -race` 与编译校验，每个阶段目录均互不调用，并配备独立的实现级 `README.md` 与学习/面试指南 `docs/stage-*.md`。

## 项目定位与目标

**learn-agent-with-go** 是一个从零起步、用 **Go（Golang）** 实现的渐进式 AI Agent 学习项目。目标不是“调通某个 SDK Demo”，而是让你从最底层的 HTTP + SSE 流式调用出发，**不依赖黑盒 Agent 框架**，亲手构建出一个具备以下能力的生产级 Agent 底座：

- 统一的多模型 Provider 抽象与流式通信（Stage 0）
- 可控的上下文窗口管理与严格结构化输出（Stage 1）
- 可靠的工具注册表、并发执行与 ReAct 循环（Stage 2）
- 混合检索（RAG）与长短期分层记忆（Stage 3）
- MCP（Model Context Protocol）协议接入与安全沙箱（Stage 4）
- 有状态的工作流/DAG 编排与多 Agent 协作（Stage 5）
- OpenTelemetry 语义链路追踪、熔断降级、成本治理与三层评估（Eval）（Stage 6）

## 全局路线图与模块索引

| 阶段 | 独立代码目录（Module） | 核心实现与增量包 | 难度 | 学习与面试指南 |
| :--- | :--- | :--- | :---: | :--- |
| **Stage 0** | [stage0/](stage0/README.md) (`learn-agent-with-go/stage0`) | `config`、`llm`（HTTP/SSE、重试、限流） | ⭐ | [docs/stage-0-llm-client.md](docs/stage-0-llm-client.md) |
| **Stage 1** | [stage1/](stage1/README.md) (`learn-agent-with-go/stage1`) | `+ memory`（预算裁剪/摘要）、`+ schema`（校验/自修复） | ⭐⭐ | [docs/stage-1-memory-structured.md](docs/stage-1-memory-structured.md) |
| **Stage 2** | [stage2/](stage2/README.md) (`learn-agent-with-go/stage2`) | `+ tool`（注册/中间件/并发）、`+ agent`（ReAct/防死循环） | ⭐⭐⭐ | [docs/stage-2-tool-react.md](docs/stage-2-tool-react.md) |
| **Stage 3** | [stage3/](stage3/README.md) (`learn-agent-with-go/stage3`) | `+ rag`（Hybrid/BM25/RRF）、`+ longmem`（合并去重） | ⭐⭐⭐ | [docs/stage-3-rag-memory.md](docs/stage-3-rag-memory.md) |
| **Stage 4** | [stage4/](stage4/README.md) (`learn-agent-with-go/stage4`) | `+ mcp`（stdio/Streamable HTTP）、`+ sandbox`（防穿越/白名单） | ⭐⭐⭐⭐ | [docs/stage-4-mcp-sandbox.md](docs/stage-4-mcp-sandbox.md) |
| **Stage 5** | [stage5/](stage5/README.md) (`learn-agent-with-go/stage5`) | `+ workflow`（StateGraph、Checkpoint CAS、HITL 恢复） | ⭐⭐⭐⭐ | [docs/stage-5-multi-agent-graph.md](docs/stage-5-multi-agent-graph.md) |
| **Stage 6** | [stage6/](stage6/README.md) (`learn-agent-with-go/stage6`) | `+ obs`（Trace/Prometheus/熔断预算）、`+ eval`、`+ server` | ⭐⭐⭐⭐⭐ | [docs/stage-6-prod-eval-otel.md](docs/stage-6-prod-eval-otel.md) |
| **Final** | [final/](final/README.md) (`learn-agent-with-go/final`) | 整合 Stage 0–6 的 REST+SSE 生产服务；引入 7 个业界标准库（见 [THIRD_PARTY_LIBRARIES.md](final/THIRD_PARTY_LIBRARIES.md)） | ⭐⭐⭐⭐⭐ | — |

## 目录隔离与配置约定

为便于追溯每一阶段的演进差异，**每个阶段都是完全独立、互不调用的 Go Module**（零跨阶段 `import`），仓库根目录仅保留共享配置与全局文档：

```text
learn-agent-with-go/
├── .env                  # 本地真实密钥（已加入 .gitignore，严禁提交）
├── .env.example          # 配置模板（DeepSeek / OpenAI 兼容端点示例）
├── .gitignore            # 忽略 .env 与编译产物
├── README.md             # 项目总览与索引
├── ROADMAP.md            # 全局分层架构、技术选型与面试系统设计总纲
├── docs/                 # 每阶段概念讲解、学习资料与高频面试题（28 题）
├── stage0/               # 独立模块 learn-agent-with-go/stage0（实现细节见 stage0/README.md）
├── stage1/               # 独立模块 learn-agent-with-go/stage1
├── stage2/               # 独立模块 learn-agent-with-go/stage2
├── stage3/               # 独立模块 learn-agent-with-go/stage3
├── stage4/               # 独立模块 learn-agent-with-go/stage4
├── stage5/               # 独立模块 learn-agent-with-go/stage5
├── stage6/               # 独立模块 learn-agent-with-go/stage6
└── final/                # 独立模块 learn-agent-with-go/final（整合生产服务，含 7 个第三方标准库）
```

所有需要调用模型的阶段 CLI 都会自动按 `./.env` → `../.env` 的顺序读取配置，无需在每个 stage 目录重复拷贝 API Key。

## 推荐学习顺序

1. **先读设计**：从 [ROADMAP.md](ROADMAP.md) 建立全局心智模型，再按阶段阅读 `docs/stage-X-*.md`。
2. **对照源码与实现 README**：进入 `stageX/` 阅读 `stageX/README.md` 的架构图、设计取舍和相关知识，结合单测理解边界条件。
3. **离线验证优先**：每个阶段都可用 `go test -race -v ./...` 离线验证（不依赖外网和端口绑定）。
4. **带着面试题复盘**：用 `docs/stage-X-*.md` 末尾的场景题反推对应代码里的防御机制（如流式首包后不重试、原子回合配对保护、`Pre-filtering`、乐观锁 CAS、PII 脱敏）。
