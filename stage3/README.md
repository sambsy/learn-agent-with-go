# Stage 3：RAG 检索增强与长短期记忆（独立模块）

本目录是一个**完全独立、零跨阶段依赖、零第三方依赖**的 Go Module（`module learn-agent-with-go/stage3`），对应学习指南 [../docs/stage-3-rag-memory.md](../docs/stage-3-rag-memory.md)。

## 1. 目录结构与增量说明

相对 Stage 2，本模块内置独立的 `config`、`llm`、`memory`、`schema`、`tool`、`agent` 副本（零跨目录 `import`），新增 `internal/rag`、`internal/longmem` 和 `internal/tool/rag_tool.go`：

```text
stage3/
├── go.mod                          # 独立模块 learn-agent-with-go/stage3（go 1.24，零外部依赖）
├── README.md                       # 本文：实现级技术方案、设计原因与相关知识
├── cmd/agent/main.go               # CLI：rag（离线混合检索）与 agent（Agentic RAG + 长期记忆合并）
└── internal/
    ├── config/ llm/ memory/ schema/ agent/
    ├── tool/
    │   ├── ...                     # 继承 Stage 2 工具注册表、并发执行器与中间件
    │   └── rag_tool.go             # Agentic RAG knowledge_search 工具（服务端闭包强绑权限）
    ├── rag/
    │   ├── types.go                # Document / Chunk / SearchFilter (Pre-filtering)
    │   ├── chunker.go              # UTF-8 安全递归切分器（Overlap + SHA-256 哈希）
    │   ├── embedder.go             # Embedder 接口、离线 HashEmbedder、OpenAIEmbedder、CJK 分词
    │   ├── vector_store.go         # 线程安全内存向量库（模型/维度一致性校验 + Pre-filtering）
    │   ├── bm25.go                 # 零依赖 Okapi BM25 倒排检索（中文 bigram + ASCII）
    │   ├── hybrid.go               # HybridRetriever + RRF (k=60) + Reranker 接口 + Citation 格式化
    │   ├── pipeline.go             # 并发摄取 Worker Pool（哈希去重 + 批量 Embedding）
    │   └── rag_test.go
    └── longmem/
        ├── store.go                # 跨会话长期记忆（TenantID + UserID 隔离与 CRUD）
        ├── extractor.go            # 结构化记忆合并（ADD / UPDATE / DELETE / NOOP）
        └── longmem_test.go
```

## 2. 核心架构与数据流

```mermaid
flowchart TB
    subgraph Offline["离线摄取流水线 (Pipeline)"]
        Docs["Document"] --> Split["RecursiveChunker<br/>(段落→换行→句号→字符 + Overlap)"]
        Split --> Hash{"ContentHash + Model<br/>已存在?"}
        Hash -- 是 --> Skip["Skipped（幂等增量）"]
        Hash -- 否 --> Pool["Worker Pool BatchEmbed"]
        Pool --> VS["VectorStore (Cosine)"]
        Pool --> BM["BM25Store (倒排索引)"]
    end

    subgraph Online["在线 Agentic RAG 查询"]
        Q["LLM 调用 knowledge_search(query)"] --> Bind["服务端闭包强绑<br/>SearchFilter(TenantID, Roles)"]
        Bind --> VQ["Vector Top-K<br/>(Pre-filtering)"]
        Bind --> BQ["BM25 Top-K<br/>(Pre-filtering)"]
        VQ --> RRF["FuseRRF (k=60)"]
        BQ --> RRF
        RRF --> Th{"MinRRF 阈值过滤"}
        Th -- 通过 --> Cit["FormatCitations [1] id=..."]
        Th -- 无命中 --> NoAns["明确声明未找到依据"]
    end

    subgraph LM["长期记忆合并"]
        Conv["对话片段"] --> Ext["longmem.Consolidate<br/>(GenerateStructured)"]
        Ext --> Act["ADD / UPDATE / DELETE / NOOP"]
        Act --> MS["longmem.Store"]
    end
```

## 3. 详细实现细节与设计原因

### 3.1 强制多租户 Pre-filtering 且绝不暴露 `tenant_id` 给 LLM（`rag/types.go`、`tool/rag_tool.go`）
- **实现细节**：
  - `SearchFilter.Allows(tenantID, docRoles)` 先校验租户严格相等，再校验用户角色是否命中 `docRoles`（空 `docRoles` 表示租户内全员可见）。
  - `VectorStore.Search` 和 `BM25Store.Search` 在**计算任何相似度/BM25 分数之前**先调用 `filter.Allows`。
  - `NewKnowledgeSearchTool` 通过 Go 闭包在服务端绑定 `serverFilter`，暴露给模型的 JSON Schema **只有 `query` 一个参数**。
- **设计原因**：若先召回全库 Top-10 再内存过滤（Post-filtering），合法结果可能被挤出且存在越权风险；若允许模型填 `tenant_id`，模型幻觉或遭受提示注入即可跨租户窃取数据。

### 3.2 UTF-8 安全递归切分 + 内容哈希增量摄取（`rag/chunker.go`、`rag/pipeline.go`）
- **实现细节**：
  - `RecursiveChunker` 按 `["\n\n", "\n", "。", ". ", "！", "？", "；", " ", ""]` 优先级递归切分，合并阶段保留 rune 级 `Overlap`（默认约 20%）。
  - 对 `TenantID + "\x00" + DocID + "\x00" + Content` 计算 SHA-256 前 16 字节作为 `ContentHash`。
  - `Pipeline.Ingest` 在分发进 Worker Pool 之前调用 `vector.HasHash(chunkID, hash, embeddingModel)` 跳过未变更片段；批次大小默认 `batchSize=16`、并发度 `workers=2`。
- **设计原因**：优先按自然语义边界切分减少断句；重复摄取时跳过未变更片段大幅降低 Embedding API 费用与耗时。

### 3.3 混合检索、中文 bigram 分词与 RRF（`rag/embedder.go`、`rag/bm25.go`、`rag/hybrid.go`）
- **实现细节**：
  - `tokenize` 同时处理 ASCII 小写词（保留 `_`/`-`，能精确命中 `ERR-402`）与 CJK 单字 + 2-gram（提升中文词组召回）。
  - `BM25Store` 实现标准 Okapi BM25（`k1=1.5`, `b=0.75`），维护全局文档频次 `df` 并在覆盖更新/删除文档时正确扣减 `df`。
  - `FuseRRF` 按公式 `1 / (k + rank)`（默认 `k=60`，`rank` 从 1 开始）融合向量与 BM25 结果；支持 `MinRRF` 阈值过滤与可选 `Reranker` 精排接口。
- **设计原因**：向量擅长语义同义但弱于专有名词/错误码；BM25 与余弦分数量纲和方差完全不同，直接相加极易失衡，而 RRF 只依赖名次、无需分数归一化即可稳定融合。

### 3.4 Embedding 模型与维度一致性保护（`rag/vector_store.go`）
- **实现细节**：`InMemoryVectorStore.Upsert` 强校验 `len(vector) == s.dims` 与 `chunk.EmbeddingModel == s.model`，不匹配立刻返回错误并提示需重建索引。
- **设计原因**：不同 Embedding 模型的向量空间互不兼容，静默混入会导致余弦相似度彻底失效。

### 3.5 离线零依赖 `HashEmbedder` 与 `OpenAIEmbedder`（`rag/embedder.go`）
- **实现细节**：同时提供远程批量接口 `OpenAIEmbedder`（`/embeddings`）和本地确定性特征哈希 `HashEmbedder`（FNV-32a + 符号哈希防碰撞抵消 + L2 归一化）。
- **设计原因**：DeepSeek 等部分服务不提供独立 Embedding 端点；内置 `HashEmbedder` 让学习者零额外 Key 即可离线跑通完整摄取、向量余弦、BM25、RRF 与权限隔离测试。

### 3.6 长期记忆合并 `ADD / UPDATE / DELETE / NOOP`（`longmem/store.go`、`longmem/extractor.go`）
- **实现细节**：`Store` 按 `(TenantID, UserID)` 隔离，`Update`/`Delete` 均校验归属权；`Consolidate` 复用 Stage 1 的 `schema.GenerateStructured` 约束模型输出带枚举动作的决策列表。
- **设计原因**：防止长期记忆“只增不减”——当用户说“我搬到上海了”时，必须 `UPDATE` 覆盖“目前住在北京”，否则同时召回矛盾事实会导致模型逻辑混乱。

## 4. 相关核心知识速查

| 知识主题 | 核心概念 | 在本阶段代码中的对应体现 |
| :--- | :--- | :--- |
| **Naive RAG vs Agentic RAG** | Naive 每次提问固定搜一次；Agentic 由模型决定是否检索、如何改写查询、不足时二次检索 | `internal/tool/rag_tool.go` |
| **RRF 融合公式** | $\text{RRF}(d) = \sum_{r} \frac{1}{k + \text{rank}_r(d)}$（$k=60$），与原始分数量纲无关 | `rag.FuseRRF` |
| **Okapi BM25** | 考虑词频饱和（`k1`）、文档长度归一化（`b`）与逆文档频率（IDF）的经典关键词相关性函数 | `rag.BM25Store` |
| **RAG 排查漏斗** | 先查数据解析/切分 → 再查召回（`Recall@K`）→ 再查精排（`Reranker`）→ 最后查生成（`Faithfulness`） | `FormatCitations` 拒答兜底 + `Reranker` 接口 |
| **CoALA 分层记忆** | Working（工作）、Semantic（语义事实/偏好）、Episodic（情景案例）、Procedural（规则 SOP） | `longmem.Kind` 常量 |
| **Pre-filtering** | 租户与 ACL 过滤必须在检索打分前执行，禁止 Post-filtering | `SearchFilter.Allows` |

## 5. 单元测试覆盖与运行

**单测覆盖（`internal/rag` + `internal/longmem`）**：
- `TestRecursiveChunkerOverlapAndHash`：中文递归切分与确定性哈希。
- `TestHybridRetrieverMultiTenantPreFilteringAndRRF`：增量幂等跳过、跨租户隔离、角色隔离（`employee` vs `hr`）。
- `TestHybridRetrieverThresholdAndEmptyCitation`：`MinRRF` 过滤与无依据拒答提示。
- `TestVectorStoreModelMismatchGuard`：模型名/维度不匹配拦截。
- `TestFuseRRFRanking`：双路第 2 名通过 RRF 反超单路第 1 名。
- `TestStoreIsolationAndCRUD` / `TestConsolidateAddUpdateDeleteNoop`：跨租户篡改拦截与四种记忆操作验证。

```bash
cd stage3

# 1. 运行全部单元测试（开启竞态检测）
go test -race -v ./...

# 2. 纯离线 Hybrid RAG 检索演示（无需 API Key）
go run ./cmd/agent -mode=rag -tenant=learn-agent-with-go -role=dev -query="ERR-402 和 RRF 怎么工作？"

# 3. 验证角色隔离（admin 可见内部审计手册，dev 不可见）
go run ./cmd/agent -mode=rag -tenant=learn-agent-with-go -role=admin -query="密钥轮换"

# 4. Agentic RAG + ReAct + 长期记忆合并（读取 ../.env 中的 DeepSeek 配置）
go run ./cmd/agent -mode=agent -query="为什么 learn-agent-with-go 要用 RRF 而不是分数相加？"
```

> 进阶概念、学习资料与高频面试题见 [../docs/stage-3-rag-memory.md](../docs/stage-3-rag-memory.md)。
