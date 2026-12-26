# Final：learn-agent-with-go 整合生产服务模块（独立模块）

本目录是整合 Stage 0–6 全部能力的**独立、零跨阶段依赖** Go 服务模块（`module learn-agent-with-go/final`，go 1.26.0，已引入 7 个行业标准开源库，详见 [THIRD_PARTY_LIBRARIES.md](./THIRD_PARTY_LIBRARIES.md)），启动即可提供涵盖 LLM 流式对话、ReAct 工具调用、RAG 混合检索、长期记忆、HITL 人工审批工作流与 OTel/Prometheus 可观测性的完整 REST + SSE 服务。

## 1. 目录结构

```text
final/
├── go.mod                          # 独立模块 learn-agent-with-go/final（go 1.26.0，7 个业界标准依赖）
├── THIRD_PARTY_LIBRARIES.md        # 第三方库选型、锁定版本与重构记录
├── README.md                       # 本文：架构说明、API 手册与 curl 示例
├── cmd/server/main.go              # 服务入口：serve（默认，HTTP/SSE 网关） | eval（回归评估基线）
└── internal/
    ├── config/                     # Stage 0：.env 与环境变量加载、Key 脱敏
    ├── llm/                        # Stage 0：OpenAI/DeepSeek 兼容客户端、SSE、Full Jitter 重试
    ├── memory/                     # Stage 1：会话存储（深拷贝）、Token 预算裁剪与原子回合保护
    ├── schema/                     # Stage 1：JSON Schema 校验（jsonschema/v5）与 Repair Loop
    ├── tool/                       # Stage 2：工具注册表、并发执行器与 RAG 工具封装
    ├── agent/                      # Stage 2：带循环检测与预算护栏的 ReAct 运行时
    ├── rag/                        # Stage 3：分块、Hash/OpenAI Embedder、BM25+向量 RRF 混合检索
    ├── longmem/                    # Stage 3：按 (tenant, user) 隔离的跨会话长期记忆
    ├── mcp/                        # Stage 4：JSON-RPC 2.0、Stdio/Streamable HTTP 客户端与指纹锁定
    ├── sandbox/                    # Stage 4：SafePath 防穿越、命令白名单与不可信数据包裹
    ├── workflow/                   # Stage 5：Pregel Superstep 图引擎、Checkpoint 与乐观锁 CAS
    ├── obs/                        # Stage 6：OTel GenAI Span 追踪、PII 脱敏、熔断降级与预算熔断
    ├── eval/                       # Stage 6：L1 断言 + L2 工具轨迹 + L3 LLM-as-a-Judge 评估器
    └── server/                     # 整合网关：挂载全部能力的 HTTP/SSE 路由与全链路集成单测
```

## 2. 架构与请求流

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

## 3. HTTP / SSE API 一览

所有业务接口支持可选 `Authorization: Bearer <token>`（启动时传 `-auth-token` 开启），并支持通过 `X-Tenant-Id` 与 `X-User-Id` 请求头隔离租户/用户数据（缺省均为 `default`）。

| 方法与路径 | 功能 | 核心特性 |
| :--- | :--- | :--- |
| `GET /healthz` | 健康检查 | 返回 `model`、`provider`、已注册工具数与各子系统状态 |
| `GET /metrics` | Prometheus 指标 | 暴露终态分布、Token 用量、成本、工具调用次数与熔断状态 |
| `GET /v1/tools` | 列出已注册工具 | 返回名称、描述、风险等级与 JSON Schema |
| `POST /v1/chat/stream` | 流式对话（SSE） | 支持可选 `session_id`；`X-Accel-Buffering: no`、首帧心跳、`r.Context()` 取消传播 |
| `POST /v1/agent/run` | ReAct Agent 执行 | 自动注入长期记忆与会话历史，支持工具调用、追踪 ID、Token/成本计量 |
| `GET /v1/sessions/{id}` | 查询会话历史 | 深拷贝返回指定会话的消息列表与数量 |
| `DELETE /v1/sessions/{id}` | 清空会话历史 | 清除指定会话上下文 |
| `GET /v1/memories` | 查询长期记忆 | 按 `(X-Tenant-Id, X-User-Id)` 隔离返回 |
| `POST /v1/memories` | 新增长期记忆 | 支持 `semantic` / `episodic` / `procedural` |
| `POST /v1/rag/ingest` | 知识库文档摄取 | 服务端强制覆写 `TenantID`，防跨租户注入 |
| `POST /v1/rag/search` | 混合检索查询 | Vector + BM25 经 RRF 融合，返回带引用 ID 的格式化片段 |
| `POST /v1/workflow/approval/start` | 启动审批工作流 | 执行 `prepare -> approve` 后落盘 `paused` Checkpoint |
| `POST /v1/workflow/approval/resume` | 恢复审批工作流 | 强制校验 `expected_version`（CAS），冲突返回 `409 Conflict` |

## 4. 启动与测试

```bash
cd final

# 0. 首次运行需拉取第三方依赖（国内网络可使用镜像代理）
GOPROXY=https://goproxy.cn,direct go mod download

# 1. 运行全部单元测试（开启竞态检测，完全离线无需端口）
go test -race -v ./...

# 2. 启动整合服务（自动读取 ../.env 中的 DeepSeek 配置，默认监听 :8080）
go run ./cmd/server -mode=serve -addr=:8080 -budget-usd=1.0

# 可选：开启 Bearer Token 鉴权
go run ./cmd/server -mode=serve -addr=:8080 -auth-token="my-secret"

# 3. 运行三层评估基线（含计算、天气与 RAG 工具调用用例）
go run ./cmd/server -mode=eval
```

## 5. 调用示例

```bash
# 健康检查
curl -s http://localhost:8080/healthz | jq .

# ReAct Agent 调用（自动检索预置的 learn-agent-with-go 架构指南）
curl -s -X POST http://localhost:8080/v1/agent/run \
  -H "Content-Type: application/json" \
  -d '{"session_id":"demo-1","input":"learn-agent-with-go 的 RAG 使用了什么融合方法？"}' | jq .

# SSE 流式对话
curl -N -X POST http://localhost:8080/v1/chat/stream \
  -H "Content-Type: application/json" \
  -d '{"session_id":"demo-1","messages":[{"role":"user","content":"用一句话介绍你自己"}]}'

# 工作流挂起与 CAS 审批恢复
curl -s -X POST http://localhost:8080/v1/workflow/approval/start \
  -H "Content-Type: application/json" \
  -d '{"thread_id":"t-100","action":"deploy_prod"}' | jq .

curl -s -X POST http://localhost:8080/v1/workflow/approval/resume \
  -H "Content-Type: application/json" \
  -d '{"thread_id":"t-100","expected_version":2,"approved":true,"comment":"批准上线"}' | jq .
```

## 6. 设计说明与生产替换建议

- **内存实现起步，标准库护航**：存储与检索默认使用内存 `InMemoryStore`、`BM25Store`、`HashEmbedder` 和 `InMemoryCheckpointStore`，确保克隆即跑通全链路测试；基础设施层已切换为业界标准库（官方 OTel SDK、Prometheus client、`x/time/rate`、`jsonschema/v5` 等）。各子包均已抽象接口（`VectorStore`、`KeywordStore`、`Embedder`、`CheckpointStore`），上线时可按需平滑替换为 PostgreSQL/pgvector、Qdrant 与 Redis。
- **密钥管理**：真实 `LLM_API_KEY` 仅放在根目录 `.env`（已被 `.gitignore` 忽略），切勿提交到代码库。
- **第三方开源库选型与重构记录**：已正式引入并完成重构的 7 个依赖（`godotenv`、`x/time/rate`、`jsonschema/v5`、`x/sync/errgroup`、`prometheus/client_golang`、`opentelemetry-go`、`google/uuid`）的锁定版本、替换位置与权衡见 [THIRD_PARTY_LIBRARIES.md](./THIRD_PARTY_LIBRARIES.md)。
