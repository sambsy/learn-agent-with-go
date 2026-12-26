# Stage 3：RAG 与长期记忆

对应学习指南：[../docs/stage-3-rag-memory.md](../docs/stage-3-rag-memory.md)

独立的 Go Module（`learn-agent-with-go/stage3`）。在前一阶段的基础上新增 `rag`、`longmem` 和 `tool/rag_tool.go`。

## 目录结构

```text
stage3/
├── go.mod
├── README.md
├── cmd/agent/main.go               # CLI：rag（离线混合检索）和 agent（Agentic RAG）
└── internal/
    ├── config/ llm/ memory/ schema/ agent/
    ├── tool/
    │   ├── ...                     # 继承 Stage 2 的工具注册、执行器和中间件
    │   └── rag_tool.go             # knowledge_search 工具，服务端绑定租户和角色
    ├── rag/
    │   ├── types.go                # Document / Chunk / SearchFilter
    │   ├── chunker.go              # 递归切分，保留 overlap 和内容哈希
    │   ├── embedder.go             # Embedder 接口、HashEmbedder、OpenAIEmbedder、CJK 分词
    │   ├── vector_store.go         # 内存向量库，校验模型和维度，支持 Pre-filtering
    │   ├── bm25.go                 # Okapi BM25，中文使用单字 + bigram
    │   ├── hybrid.go               # HybridRetriever、RRF、Reranker 接口、引用格式化
    │   ├── pipeline.go             # 并发摄取，按哈希跳过未变化片段
    │   └── rag_test.go
    └── longmem/
        ├── store.go                # 按 (TenantID, UserID) 隔离的长期记忆存储
        ├── extractor.go            # 记忆合并：ADD / UPDATE / DELETE / NOOP
        └── longmem_test.go
```

## 整体流程

```mermaid
flowchart TB
    subgraph Offline["文档摄取"]
        Docs["Document"] --> Split["RecursiveChunker"]
        Split --> Hash{"内容哈希已存在?"}
        Hash -- 是 --> Skip["跳过"]
        Hash -- 否 --> Pool["Worker Pool 批量 Embedding"]
        Pool --> VS["VectorStore"]
        Pool --> BM["BM25Store"]
    end

    subgraph Online["Agentic RAG 查询"]
        Q["模型调用 knowledge_search(query)"] --> Bind["服务端绑定 SearchFilter"]
        Bind --> VQ["向量检索 Top-K（先过滤）"]
        Bind --> BQ["BM25 检索 Top-K（先过滤）"]
        VQ --> RRF["FuseRRF (k=60)"]
        BQ --> RRF
        RRF --> Th{"MinRRF 阈值"}
        Th -- 通过 --> Cit["FormatCitations"]
        Th -- 无命中 --> NoAns["说明未找到依据"]
    end

    subgraph LM["长期记忆"]
        Conv["对话片段"] --> Ext["longmem.Consolidate"]
        Ext --> Act["ADD / UPDATE / DELETE / NOOP"]
        Act --> MS["longmem.Store"]
    end
```

## 实现说明

### 租户和角色过滤

`SearchFilter.Allows` 先检查租户 ID 是否相等，再检查用户角色是否在文档允许的角色里。空的 `docRoles` 表示租户内所有人可见。

过滤放在计算相似度之前，也就是 Pre-filtering。如果先召回全库 Top-10 再过滤，合法结果可能被挤出，也可能留下越权访问的风险。

`NewKnowledgeSearchTool` 用闭包在服务端绑定 `SearchFilter`，暴露给模型的 Schema 只有 `query` 一个参数。模型不能自己填 `tenant_id`，避免提示注入导致跨租户查询。

### 文档切分与增量摄取

`RecursiveChunker` 按 `["\n\n", "\n", "。", ". ", "！", "？", "；", " ", ""]` 的优先级递归切分，合并时保留 rune 级的 overlap，默认大约是 chunk 大小的 20%。

每个片段的哈希由租户 ID、文档 ID 和内容一起计算。`Pipeline.Ingest` 在分发到 Worker Pool 之前先查询 `HasHash`，内容没变化的片段直接跳过，减少 Embedding 调用。批次默认 16 条，并发 2 个 worker。

### 混合检索

`tokenize` 同时处理 ASCII 小写词和 CJK 文本。ASCII 词保留 `_` 和 `-`，这样 `ERR-402` 这类错误码能精确匹配；中文使用单字加 2-gram，在零依赖的情况下改善召回。

`BM25Store` 实现标准 Okapi BM25，参数 `k1=1.5`、`b=0.75`，维护文档频率 `df`，更新或删除文档时会扣减旧文档的频次。

`FuseRRF` 按 `1 / (k + rank)` 融合两路结果，默认 `k=60`，rank 从 1 开始。之后可以按 `MinRRF` 做阈值过滤，也可以接一个 `Reranker` 做精排。

### Embedding 模型和维度校验

`InMemoryVectorStore.Upsert` 会检查向量长度是否等于 `dims`，以及 `EmbeddingModel` 是否和库里的模型一致。不匹配时直接报错，避免不同模型的向量混在一起。

项目里有两个 Embedder：

- `OpenAIEmbedder`：调用远程 `/embeddings` 接口。
- `HashEmbedder`：本地确定性的特征哈希，FNV-32a 加符号哈希，最后做 L2 归一化。没有 Embedding API Key 时也能跑通完整测试。

### 长期记忆

`longmem.Store` 按 `(TenantID, UserID)` 隔离，`Update` 和 `Delete` 都会校验记录归属。

`Consolidate` 复用 Stage 1 的结构化输出能力，让模型返回带动作的决策列表，比如新增一条偏好、更新旧的住址、删除过期信息或忽略。这样记忆不会只增不减，也能减少互相矛盾的事实。

## 运行与测试

```bash
cd stage3

go test -race -v ./...

# 纯离线混合检索
go run ./cmd/agent -mode=rag -tenant=learn-agent-with-go -role=dev -query="ERR-402 和 RRF 怎么工作？"

# 验证角色隔离
go run ./cmd/agent -mode=rag -tenant=learn-agent-with-go -role=admin -query="密钥轮换"

# Agentic RAG + ReAct + 长期记忆
go run ./cmd/agent -mode=agent -query="为什么 learn-agent-with-go 要用 RRF 而不是分数相加？"
```

## 相关知识点

| 主题 | 说明 | 代码位置 |
| :--- | :--- | :--- |
| Hybrid Search | 向量和 BM25 各取 Top-K 后融合 | `rag/hybrid.go` |
| RRF | 只按排名融合，不依赖原始分数尺度 | `rag/hybrid.go` |
| BM25 | 词频饱和度、文档长度归一化和 IDF | `rag/bm25.go` |
| Pre-filtering | 租户和角色过滤在打分前执行 | `rag/types.go`、`rag/vector_store.go` |
| 增量摄取 | 内容哈希未变化时跳过 Embedding | `rag/pipeline.go` |
| 记忆合并 | ADD / UPDATE / DELETE / NOOP | `longmem/extractor.go` |

完整概念和练习见：[../docs/stage-3-rag-memory.md](../docs/stage-3-rag-memory.md)。
