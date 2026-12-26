# Stage 3：RAG 检索增强与长短期记忆

> 📌 **实现对照**：本阶段落地代码与设计取舍见 [../stage3/README.md](../stage3/README.md)。`final/` 整合模块中摄取流水线的手写 Worker Pool 已切换为 `golang.org/x/sync/errgroup`（`WithContext` 自动取消 + `SetLimit` 并发上限，见 [../final/THIRD_PARTY_LIBRARIES.md](../final/THIRD_PARTY_LIBRARIES.md)）；本文以 stage3 零依赖手写实现为讲解基准。

## 1. 阶段目标与验收标准

**目标**：打破模型知识截止和上下文窗口的限制，构建两条核心数据链路：
1. **RAG（Retrieval-Augmented Generation）**：把私有文档转化为可精确检索、带引用来源的上下文知识。
2. **分层记忆（Memory）**：区分当前会话的**短期工作记忆**与跨会话沉淀的**长期记忆**（用户偏好、事实、历史经验），并支持写入、去重更新与检索注入。

**验收标准（Definition of Done）**：
- 实现离线文档摄取流水线（Ingestion Pipeline）：读取文档 -> 解析清洗 -> 切分（Chunking + Overlap + Metadata）-> 并发生成 Embedding -> 入库。
- 实现**混合检索（Hybrid Search）**：稠密向量检索 + 关键词/BM25 检索 + RRF（Reciprocal Rank Fusion）融合排序。
- 预留 `Reranker` 接口，支持把 Top-K（如 30）精排为 Top-N（如 5）。
- 生成回答时附带可溯源的 Chunk 引用（文档名、页码/段落 ID），并在检索相关度低于阈值时明确拒答/提示“未找到依据”。
- 实现跨会话长期记忆提取（Fact/Preference Extraction）与冲突覆盖机制（如用户搬家或换偏好时更新旧记忆而非并存矛盾记录）。

---

## 2. 技术方案与架构设计

```mermaid
flowchart TB
    subgraph Offline["离线摄取流水线 (Ingestion)"]
        Docs["PDF / Markdown / HTML"] --> Parse["解析与清洗"]
        Parse --> Chunk["语义/递归切分 (size + overlap + metadata)"]
        Chunk --> Embed["Embedding Worker Pool (批处理 + 限流)"]
        Embed --> VDB["Vector Store (内存 -> pgvector / Qdrant)"]
        Chunk --> BM25["Inverted Index / FTS (SQLite FTS5 / PG)"]
    end

    subgraph Online["在线检索与生成 (Query)"]
        Q["User Query"] --> Rewrite["Query Rewrite / HyDE (可选)"]
        Rewrite --> VSearch["Vector Search (Top-K)"]
        Rewrite --> KSearch["BM25 / FTS Search (Top-K)"]
        VSearch --> RRF["RRF 融合排序"]
        KSearch --> RRF
        RRF --> Rerank["Reranker 精排 (Top-N)"]
        Rerank --> Threshold{"相关性阈值过滤"}
        Threshold -- 低于阈值 --> NoAns["声明未找到依据 / 追问"]
        Threshold -- 通过 --> Assemble["注入 Context Assembler (带 Citation ID)"]
    end

    subgraph Mem["长期记忆子系统"]
        Turn["对话结束 / 后台异步任务"] --> Extract["记忆抽取 (LLM Structured Output)"]
        Extract --> Dedup["相似度查重 + LLM 决策: ADD / UPDATE / DELETE / NOOP"]
        Dedup --> MemStore["Memory Store (带时间戳/来源/置信度)"]
    end

    MemStore -.-> Assemble
    Assemble --> LLM["Agent Runtime (Stage 2)"]
```

### Agentic RAG vs 传统 Naive RAG

- **传统 RAG**：每次提问无脑先搜一次向量库，把 Top-5 塞进 Prompt。缺点：对不需要检索的闲聊浪费延迟；查询词太泛时召回很差且无法二次改写。
- **Agentic RAG（本项目推荐）**：同时把检索能力封装成一个 **Tool**（`knowledge_search`），由 Agent 决定：① 是否需要检索；② 如何改写多个子查询；③ 如果首次结果不够充分，是否换关键词再查一次。

### 分层记忆模型

| 记忆类型 | 存储内容 | 生命周期 | 常见实现 |
| :--- | :--- | :--- | :--- |
| **工作记忆（Working）** | 当前任务状态、中间推理、工具结果 | 单次运行/单会话 | Stage 1 Context + Stage 2 State |
| **语义记忆（Semantic）** | 用户的长期偏好、稳定事实、项目背景 | 跨会话持久 | KV / 向量 + 结构化表（需支持 UPDATE） |
| **情景记忆（Episodic）** | 过去发生的关键事件或成功解决过的案例 | 跨会话（带时间衰减） | 带时间戳的摘要向量库 |
| **程序性记忆（Procedural）** | 可复用的操作 SOP、Prompt 规则、Skill | 长期演进 | 版本化配置 / 模板库 |

---

## 3. 核心知识点与 Golang 实现要点

### AI / 检索核心原理
- **Chunking 策略**：固定字符切分易切断语义；**递归字符切分（Recursive Split）** 按段落 -> 换行 -> 句号逐级切分并保留 Overlap；Markdown/代码文档应优先按标题/函数边界切分（Structure-aware Chunking）。
- **为什么必须做 Hybrid Search？**：向量擅长语义同义匹配（“怎么请假”匹配“年假申请流程”），但对**专有名词、错误码、版本号、SKU 编号**很弱；BM25 恰好互补。
- **RRF（Reciprocal Rank Fusion）公式**：
  $$\text{RRF}(d) = \sum_{r \in R} \frac{1}{k + \text{rank}_r(d)}$$
  通常取 $k = 60$。优点是**不依赖不同检索器的原始分数尺度对齐**（余弦相似度与 BM25 分数无法直接相加）。
- **Embedding 模型一致性**：入库与查询**必须使用同一个 Embedding 模型和维度**；切换模型必须触发全量重建索引（建议在索引元数据里记录 `embedding_model` 和 `chunker_version`）。

### Golang 工程重点
- **Ingestion 并发流水线**：用 `channel` 串联 `Read -> Chunk -> BatchEmbed -> Upsert` 多阶段 worker pool，控制批大小（batch size）和并发度防止打爆 Embedding API。
- **接口抽象**：定义 `VectorStore`、`KeywordStore`、`Embedder`、`Reranker`、`MemoryStore` 接口。Stage 3 先用内存切片 + 余弦相似度（或 SQLite + FTS5）跑通，后期无痛切换 `pgvector`。
- **幂等增量索引**：对每个文档/Chunk 计算内容 Hash（SHA-256），未变更的文件跳过重新 Embedding，节省大量成本。

---

## 4. 重点关注与易踩坑清单

1. **Chunk 太大或太小**：太小丢失上下文（指代不明，如“它支持…”不知道“它”是谁）；太大稀释向量表征并浪费 Token。常见做法是 **Contextual Retrieval / Parent-Child Indexing**：用小 Chunk 做精确索引，命中后把所属大段落（Parent）喂给模型。
2. **跨租户/权限泄露（致命安全问题）**：RAG 检索必须在**数据库查询层（Pre-filtering）** 强制带上 `tenant_id` / `acl` 过滤条件，绝对不能先把全库 Top-10 查出来再在内存过滤权限。
3. **长期记忆只增不减**：用户说“我从北京搬到上海了”，如果只是 `INSERT` 一条新向量，下次检索可能同时召回“住北京”和“住上海”，导致模型精神分裂。必须做 **ADD / UPDATE / DELETE 合并**。
4. **Rerank 延迟过高**：Cross-Encoder 精排精度高但耗时大，候选集通常控制在 20–50 条以内，不要把 500 条都丢给 Reranker。

---

## 5. 推荐学习资料

- **经典论文**：Lewis et al., *Retrieval-Augmented Generation for Knowledge-Intensive NLP Tasks* (2020)。
- **工程必读**：Anthropic Engineering Blog — *Contextual Retrieval*（非常清晰地讲解了 Contextual Embeddings + Contextual BM25 + Reranking 的收益）。
- **记忆架构**：MemGPT / Letta 论文（*MemGPT: Towards LLMs as Operating Systems*）；CoALA 框架（*Cognitive Architectures for Language Agents*）。
- **检索算法**：Cormack et al., *Reciprocal Rank Fusion outperforms Condorcet and individual Rank Learning Methods* (2009)。

---

## 6. 面试高频问题、场景题与参考答案

### Q1：RAG 回答不准（答非所问或幻觉），你会按什么顺序排查？
- **参考答案**：遵循“**先查召回，再查排序，最后查生成**”的漏斗排查法：
  1. **数据与解析层**：PDF 表格/多栏是否解析乱码？文档是否过期或缺失？
  2. **切分层**：关键答案是否被切碎或丢失主语上下文？
  3. **召回层（Recall@K）**：正确片段是否在 Top-K 中？如果不在，检查是否需要 Hybrid Search（专有名词）、Query Rewrite 或更换 Embedding 模型。
  4. **排序与筛选层**：正确片段在 Top-30 里但掉出 Top-5，则引入 Reranker 并调整相似度阈值。
  5. **生成层**：正确片段已在上下文中但模型仍胡说，检查 Prompt 约束（要求仅依据引用作答、不确定时拒答）、上下文是否过长触发 Lost in the Middle。

### Q2：为什么 Hybrid Search 通常用 RRF 而不是直接把向量分数和 BM25 分数相加？
- **参考答案**：余弦相似度通常在 `[-1, 1]` 或 `[0, 1]` 之间且分布紧凑，而 BM25 分数是无上界的正实数且随文档长度、词频剧烈波动。两者量纲与分布完全不同，直接加权会被某个高方差分数主导；做 min-max 归一化又极易受离群值影响。RRF 只依赖**名次（rank）**而非绝对分值，实现简单、对异常值鲁棒，且实践中效果稳定。

### Q3：【场景题】多租户 SaaS 客服 Agent 的知识库检索，如何设计才能保证 A 公司绝不会看到 B 公司的内部文档？
- **参考答案**：
  - ① **强制 Metadata Pre-filtering**：`tenant_id` 和用户可见角色/部门标签随 Chunk 写入索引，查询时必须由服务端从**认证上下文（Auth Context）** 注入过滤条件，**绝不允许 LLM 自己填写 `tenant_id` 参数**；
  - ② **逻辑/物理隔离**：敏感大客户可按独立 namespace / collection 甚至独立 schema 隔离；
  - ③ **缓存隔离**：如果存在语义缓存（Stage 6），缓存 Key 必须包含 `tenant_id` 与权限指纹；
  - ④ **自动化越权测试**：在 CI/Eval 中加入跨租户探测用例验证召回结果。

### Q4：怎么评估一个 RAG 系统的好坏？核心指标有哪些？
- **参考答案**：拆分为检索指标与生成指标（如 RAGAS 框架思路）：
  - **检索侧**：`Hit Rate@K`、`Recall@K`、`MRR`（Mean Reciprocal Rank）、`NDCG`（需要标注好的 query -> 黄金片段数据集）。
  - **生成侧**：`Faithfulness`（忠实度：答案中的陈述是否都能在检索片段中找到依据，衡量幻觉）、`Answer Relevance`（相关性：是否正面回答了用户问题）、`Context Precision`（信噪比）。

## 7. 前沿基准数据与优化结论（2026 联网核验）

### 7.1 检索策略基准对比（参考 [arXiv:2604.01733v1](https://arxiv.org/html/2604.01733v1)，2026-04）

| 类别 | 方法 | R@1 | R@5 | R@10 | MRR@3 | nDCG@10 |
| :--- | :--- | :---: | :---: | :---: | :---: | :---: |
| 单路检索 | BM25（稀疏） | `0.293` | `0.644` | `0.735` | `0.411` | `0.515` |
| 单路检索 | Dense（`text-embed-3-large`） | `0.248` | `0.587` | `0.703` | `0.351` | `0.466` |
| 索引增强 | Contextual Hybrid | `0.327` | `0.717` | `0.818` | `0.454` | `0.571` |
| 自适应 | CRAG（`gpt-4.1-mini`） | `0.302` | `0.658` | `0.788` | `0.415` | `0.536` |
| 混合融合 | Hybrid（BM25 + Dense, RRF） | `0.308` | `0.695` | `0.801` | `0.433` | `0.551` |
| **双阶段精排** | **Hybrid + Cohere Rerank** | **`0.472`** | **`0.816`** | **`0.861`** | **`0.605`** | **`0.683`** |

- **核心结论**：在文本+表格混合的领域文档上，**Reranking 是单项收益最大的组件**（相比未精排 Hybrid 提升 `+17.2pp MRR@3` 与 `+12.1pp Recall@5`）；HyDE 在该基准上反而低于纯 Dense（`nDCG@10 = 0.433` vs `0.466`）。
- **RRF 参数与分数融合权衡**：基准中 `k = 10` 的 RRF（Recall@5 `0.716`）优于默认 `k = 60`（`0.695`）；经过分布对齐的等权分数融合（`α = 0.5`）在 Recall@5 达 `0.726`。建议先用 RRF `k = 60` 作为零调参稳健基线，有标注集后再调 `k` 或分数融合。

### 7.2 为什么稀疏检索（BM25）依然不可替代（参考 [Sesen AI 2026-08 实验](https://sesen.ai/blog/bm25-vs-embeddings-hybrid-retrieval)）

- 在 40 条含稀有标识符（Rare Identifiers）的查询上：**BM25 达到 `nDCG@10 = 1.0000`（40/40 排第 1，零漏召回）**；Dense 仅为 `0.4682`（14/40 排第 1，8 条完全漏出 Top-100）。
- 消融实验显示，BM25 三要素缺一不可：去掉词频饱和下降 `-0.121` nDCG@10，去掉 IDF 下降 `-0.126`，去掉长度归一化下降 `-0.012`。
- **工程建议**：把 **BM25 + Dense Hybrid Retrieval** 作为任何生产 RAG 的最低可行基线，再视延迟与预算叠加 Cross-Encoder Reranker。

## 8. 进阶面试问题与高阶场景题

### Q5：什么叫“Vocabulary Gap”与“Lexical Gap”？为什么它们证明了生产 RAG 必须用 Hybrid Search？
- **参考答案**：
  - **Vocabulary Gap（语义鸿沟）**：用户问法和文档表述用词不同但语义相同（如“年假怎么请” vs “带薪休假审批流程”），BM25 无共同词直接得 0 分，需要 **Dense 向量检索**兜底。
  - **Lexical Gap（字面/标识符鸿沟）**：查询含专有名词、错误码、版本号、SKU 编号等低频字符串（无语义可泛化），Dense 检索容易把关键文档漏出 Top-100（2026 实验显示 40 条稀有标识符查询 BM25 命中 40/40，Dense 仅 14/40 排第 1），需要 **BM25** 精确命中。

### Q6：在中文 RAG 场景下，如果只按空格分词跑 BM25 会发生什么？怎么在 Go 中零依赖改善？
- **参考答案**：
  - 中文词与词之间没有空格，按空格分词会把一整句话当成一个巨型 token，导致几乎所有查询都无法命中任何文档。
  - 零依赖优化方案：在分词器中对 CJK 连续字符同时提取 **单字（Unigram）+ 相邻双字（Bigram）**（如“混合检索”切出 `混, 合, 检, 索, 混合, 合检, 检索`），并保留 ASCII 小写单词与数字编号。生产环境规模更大时可无缝替换为 jieba/gse、PG `ts_vector` 或 Elasticsearch IK 分词。

### Q7：【场景题】知识库每天增量更新 10 万篇文档，如何防止重复 Embedding 烧钱以及切换 Embedding 模型后搜不准？
- **参考答案**：
  - ① **内容指纹幂等去重**：对每个 Chunk 计算 `SHA-256`（`ContentHash`）并记录 `EmbeddingModel` 与 `ChunkerVersion`；增量摄取时 `HasHash` 命中且模型未变则直接跳过；② **模型一致性强校验**：`VectorStore.Upsert` 强制校验维度与 `EmbeddingModel` 名是否与当前索引一致，防止混入两套不同向量空间导致余弦相似度彻底失效；③ **蓝绿重建索引**：切换模型时建新索引全量回灌，校验 Recall@K 达标后再原子切换读流量。

### Q8：长期记忆（Long-term Memory）和 RAG 有什么本质区别？如何避免记忆污染？
- **参考答案**：
  - **RAG** 面向相对静态的客观事实/文档库（强调引用溯源、权限过滤、只读检索）；**长期记忆**面向动态演进的用户个体状态/偏好/经验（强调时效性、按 `(tenant_id, user_id)` 隔离、以及冲突覆盖）。
  - 防污染机制：① 区分 `Semantic` / `Episodic` / `Procedural` 类型；② 新提取的事实先查重，走 `ADD / UPDATE / DELETE / NOOP` 决策而非无脑追加；③ 给每条记忆打时间戳和来源，注入上下文时放在静态 System 前缀之后以保护 Prefix Caching。
