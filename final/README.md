# Final：整合服务

本目录把 Stage 0–6 的内容整合成一个独立的 Go 服务模块（`learn-agent-with-go/final`，Go 1.27.5），引入 7 个常用的第三方库，具体选型见 [THIRD_PARTY_LIBRARIES.md](./THIRD_PARTY_LIBRARIES.md)。

服务提供 LLM 流式对话、ReAct 工具调用、RAG 检索、长期记忆、人工审批工作流和 OTel / Prometheus 可观测性接口。

## 目录结构

```text
final/
├── go.mod
├── THIRD_PARTY_LIBRARIES.md        # 第三方库选型、版本和迁移说明
├── README.md
├── cmd/server/main.go              # 入口：serve（HTTP/SSE 服务）或 eval（评估）
└── internal/
    ├── config/                     # .env 和环境变量加载、密钥脱敏
    ├── llm/                        # OpenAI / DeepSeek 兼容客户端、SSE、重试
    ├── memory/                     # 会话存储、Token 预算裁剪、原子回合保护
    ├── schema/                     # JSON Schema 校验（jsonschema/v5）和修复循环
    ├── tool/                       # 工具注册、并发执行、RAG 工具封装
    ├── agent/                      # ReAct 运行时、循环检测、预算护栏
    ├── rag/                        # 切分、Embedder、BM25 + 向量检索、RRF
    ├── longmem/                    # 按 (tenant, user) 隔离的长期记忆
    ├── mcp/                        # JSON-RPC、stdio / Streamable HTTP、工具指纹
    ├── sandbox/                    # SafePath、命令白名单、不可信数据包装
    ├── workflow/                   # Superstep 图引擎、Checkpoint、CAS
    ├── obs/                        # OTel Span、PII 脱敏、熔断、预算
    ├── eval/                       # 断言、工具轨迹、LLM Judge
    └── server/                     # HTTP/SSE 路由和集成测试
```

## 请求流程

```mermaid
flowchart TB
    Client["Web / CLI / App"] --> GW["server.Server (withRecover + withAuth)"]
    GW --> Health["GET /healthz & /metrics"]
    GW --> Chat["POST /v1/chat/stream (SSE)"]
    GW --> AgentAPI["POST /v1/agent/run (ReAct)"]
    GW --> MemAPI["/v1/sessions/{id} & /v1/memories"]
    GW --> RAGAPI["POST /v1/rag/ingest & /v1/rag/search"]
    GW --> WFAPI["POST /v1/workflow/approval/start & /resume"]
    AgentAPI --> LM["longmem.Store + memory.InMemoryStore"]
    AgentAPI --> Tools["tool.Registry (calculator, mock_weather, knowledge_search)"]
    Tools --> RAG["rag.HybridRetriever (Vector + BM25 + RRF)"]
    Chat --> Obs["obs.Tracer + MetricsRegistry + CostTracker + CircuitBreaker"]
    AgentAPI --> Obs
    WFAPI --> CP["workflow.StateGraph + CheckpointStore (CAS)"]
```

## HTTP / SSE API

业务接口可以选配 `Authorization: Bearer <token>`，启动时通过 `-auth-token` 开启。租户和用户通过 `X-Tenant-Id`、`X-User-Id` 请求头区分，默认都是 `default`。

| 方法和路径 | 功能 | 说明 |
| :--- | :--- | :--- |
| `GET /healthz` | 健康检查 | 返回模型、Provider、工具数量和各子系统状态 |
| `GET /metrics` | Prometheus 指标 | 终止原因、Token、成本、工具调用和熔断状态 |
| `GET /v1/tools` | 工具列表 | 显示名称、描述、风险等级和 Schema |
| `POST /v1/chat/stream` | 流式对话 | 可选 `session_id`；包含 SSE 响应头、心跳和取消传播 |
| `POST /v1/agent/run` | ReAct Agent | 注入会话历史和长期记忆，执行工具调用并记录 Trace |
| `GET /v1/sessions/{id}` | 会话历史 | 返回指定会话的消息 |
| `DELETE /v1/sessions/{id}` | 清空会话 | 删除指定会话历史 |
| `GET /v1/memories` | 查询长期记忆 | 按租户和用户隔离 |
| `POST /v1/memories` | 新增长期记忆 | 支持 `semantic` / `episodic` / `procedural` |
| `POST /v1/rag/ingest` | 摄取文档 | 服务端覆盖租户 ID，防止跨租户写入 |
| `POST /v1/rag/search` | 混合检索 | 向量和 BM25 经 RRF 融合，返回带引用 ID 的片段 |
| `POST /v1/workflow/approval/start` | 启动审批流程 | 执行 `prepare -> approve` 后保存 paused Checkpoint |
| `POST /v1/workflow/approval/resume` | 恢复审批流程 | 校验 `expected_version`，冲突返回 409 |

## 启动与测试

```bash
cd final

# 首次运行下载依赖（网络较慢时可使用 GOPROXY 镜像）
GOPROXY=https://goproxy.cn,direct go mod download

# 运行测试，不需要监听端口
go test -race -v ./...

# 启动服务，读取 ../.env，默认监听 :8080
go run ./cmd/server -mode=serve -addr=:8080 -budget-usd=1.0

# 可选：开启 Bearer Token 鉴权
go run ./cmd/server -mode=serve -addr=:8080 -auth-token="local-dev-token"

# 运行评估用例
go run ./cmd/server -mode=eval
```

## 调用示例

```bash
# 健康检查
curl -s http://localhost:8080/healthz | jq .

# ReAct Agent
curl -s -X POST http://localhost:8080/v1/agent/run \
  -H "Content-Type: application/json" \
  -d '{"session_id":"demo-1","input":"learn-agent-with-go 的 RAG 使用了什么融合方法？"}' | jq .

# SSE 流式对话
curl -N -X POST http://localhost:8080/v1/chat/stream \
  -H "Content-Type: application/json" \
  -d '{"session_id":"demo-1","messages":[{"role":"user","content":"用一句话介绍你自己"}]}'

# 审批工作流：挂起，再按版本号恢复
curl -s -X POST http://localhost:8080/v1/workflow/approval/start \
  -H "Content-Type: application/json" \
  -d '{"thread_id":"t-100","action":"deploy_prod"}' | jq .

curl -s -X POST http://localhost:8080/v1/workflow/approval/resume \
  -H "Content-Type: application/json" \
  -d '{"thread_id":"t-100","expected_version":2,"approved":true,"comment":"同意上线"}' | jq .
```

## 实现说明

- 存储和检索默认使用内存实现：`InMemoryStore`、`BM25Store`、`HashEmbedder`、`InMemoryCheckpointStore`，方便本地直接运行测试。各子包都定义了接口，比如 `VectorStore`、`KeywordStore`、`Embedder`、`CheckpointStore`，需要时可以替换为 PostgreSQL/pgvector、Qdrant 或 Redis。
- 基础设施使用常用开源库：OTel SDK、Prometheus client、`x/time/rate`、`jsonschema/v5`、`godotenv` 等。
- API Key 只放在根目录 `.env` 中，`.env` 已经在 `.gitignore` 里，不要提交。
- 第三方库的版本、替换位置和选择原因见 [THIRD_PARTY_LIBRARIES.md](./THIRD_PARTY_LIBRARIES.md)。
