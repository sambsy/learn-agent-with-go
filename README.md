# learn-agent-with-go

用 Go 从零实现一个 AI Agent 的渐进式教程。

项目不依赖现成的 Agent 框架，从最底层的 HTTP/SSE 调用开始，逐步加入上下文管理、工具调用、RAG、MCP、工作流和可观测性。Stage 0 到 Stage 6 是七个互相独立的 Go Module，只使用标准库；`final/` 把前七个阶段的内容整合成一个可运行的服务，并换用了一些常用的第三方库。

## 每个阶段做什么

| 阶段 | 代码目录 | 新增内容 |
| :--- | :--- | :--- |
| Stage 0 | [stage0/](stage0/README.md) | 统一 LLM 接口、SSE 流式解析、重试与限流 |
| Stage 1 | [stage1/](stage1/README.md) | 会话历史、Token 预算裁剪、摘要压缩、结构化输出校验 |
| Stage 2 | [stage2/](stage2/README.md) | 工具注册与并发执行、ReAct 循环、循环检测、人工审批 |
| Stage 3 | [stage3/](stage3/README.md) | 文档切分、Embedding、BM25 + 向量检索、RRF、长期记忆 |
| Stage 4 | [stage4/](stage4/README.md) | MCP 客户端（stdio / Streamable HTTP）、路径与命令沙箱 |
| Stage 5 | [stage5/](stage5/README.md) | 有状态图工作流、Checkpoint、挂起恢复、多 Agent 模式 |
| Stage 6 | [stage6/](stage6/README.md) | Trace、Prometheus 指标、熔断与预算、评估、HTTP/SSE 服务 |
| Final | [final/](final/README.md) | 整合以上能力，使用 7 个常用开源库，提供 REST + SSE 接口 |

每个阶段的代码说明见对应的 `stageX/README.md`，概念讲解和练习题见 `docs/`：

- [Stage 0：LLM 客户端](docs/stage-0-llm-client.md)
- [Stage 1：上下文与结构化输出](docs/stage-1-memory-structured.md)
- [Stage 2：工具调用与 ReAct](docs/stage-2-tool-react.md)
- [Stage 3：RAG 与记忆](docs/stage-3-rag-memory.md)
- [Stage 4：MCP 与沙箱](docs/stage-4-mcp-sandbox.md)
- [Stage 5：工作流与多 Agent](docs/stage-5-multi-agent-graph.md)
- [Stage 6：可观测性、评估与部署](docs/stage-6-prod-eval-otel.md)

## 目录结构

```text
learn-agent-with-go/
├── .env.example          # 配置模板
├── .gitignore
├── README.md
├── ROADMAP.md            # 整体架构和分层设计说明
├── docs/                 # 各阶段概念讲解与练习
├── stage0/               # 独立模块 learn-agent-with-go/stage0
├── stage1/
├── stage2/
├── stage3/
├── stage4/
├── stage5/
├── stage6/
└── final/                # 独立模块 learn-agent-with-go/final
```

每个 stage 都有自己的 `go.mod`，不要跨目录 import。这样可以把每个阶段的代码单独拿出来看，也方便对比前后差异。

## 配置

```bash
cp .env.example .env
```

在 `.env` 里填入 `LLM_API_KEY`。`LLM_BASE_URL` 和 `LLM_MODEL` 默认指向 DeepSeek 的 OpenAI 兼容接口，也可以改成其他兼容端点。

各个 CLI 会先读当前目录的 `.env`，找不到再读上一级目录的 `.env`，所以不需要在每个 stage 里重复复制 key。已经存在的系统环境变量优先于 `.env`。

## 快速开始

需要 Go 1.27.5。各阶段不依赖外部服务，单元测试可以离线运行。

```bash
# 运行某个阶段的测试
cd stage0
go test -race ./...

# 需要调用模型的示例
go run ./cmd/agent
```

`final/` 会下载第三方依赖：

```bash
cd final
go mod download
go test -race ./...
```

## 学习顺序

1. 先看 [ROADMAP.md](ROADMAP.md)，了解整个系统分成哪些层。
2. 进入 `stageX/README.md`，对照目录结构和关键实现。
3. 阅读 `docs/stage-X-*.md`，补充概念背景。
4. 运行 `go test -race -v ./...` 看边界条件是怎么测的。
5. 试着回答文档末尾的练习，再回到代码里找对应实现。
