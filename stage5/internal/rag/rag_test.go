package rag

import (
	"context"
	"strings"
	"testing"
)

func TestRecursiveChunkerOverlapAndHash(t *testing.T) {
	doc := Document{
		ID:       "doc1",
		Title:    "Go Agent",
		TenantID: "t1",
		Content:  "第一段介绍了 LLM Client 的分层超时和重试。\n\n第二段介绍了 ContextAssembler 如何保护 tool_calls 配对。\n\n第三段介绍了混合检索与 RRF 融合排序的原理。",
	}
	ch := NewRecursiveChunker(35, 8)
	chunks := ch.Split(doc)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	for _, c := range chunks {
		if c.ContentHash == "" || c.DocID != "doc1" || c.TenantID != "t1" {
			t.Fatalf("unexpected chunk metadata: %+v", c)
		}
	}
	// 相同内容哈希必须幂等一致
	chunks2 := ch.Split(doc)
	if chunks[0].ContentHash != chunks2[0].ContentHash {
		t.Fatalf("expected deterministic content hash")
	}
}

func TestHybridRetrieverMultiTenantPreFilteringAndRRF(t *testing.T) {
	emb := NewHashEmbedder(128)
	vs := NewInMemoryVectorStore(emb.ModelName(), emb.Dimensions())
	kw := NewBM25Store()
	pipe := NewPipeline(NewRecursiveChunker(200, 20), emb, vs, kw, 2, 2)

	docs := []Document{
		{ID: "a1", Title: "A公司报销制度", TenantID: "tenant_a", Content: "报销流程需要在每月 25 日前提交发票，错误码 ERR-402 表示发票抬头不符。"},
		{ID: "a2", Title: "A公司薪酬机密", TenantID: "tenant_a", Roles: []string{"hr"}, Content: "内部调薪审批必须经过 HR 总监签字。"},
		{ID: "b1", Title: "B公司报销制度", TenantID: "tenant_b", Content: "B公司机密报销流程：错误码 ERR-402 联系财务总监，金额上限 50000 元。"},
	}

	stats, err := pipe.Ingest(context.Background(), docs)
	if err != nil {
		t.Fatalf("ingest failed: %v", err)
	}
	if stats.Indexed != 3 || stats.Skipped != 0 {
		t.Fatalf("unexpected ingest stats: %+v", stats)
	}

	// 增量幂等：重复摄取相同文档应全部跳过
	stats2, err := pipe.Ingest(context.Background(), docs)
	if err != nil || stats2.Skipped != 3 || stats2.Indexed != 0 {
		t.Fatalf("expected all 3 skipped on re-ingest, got: %+v err=%v", stats2, err)
	}

	retriever := NewHybridRetriever(emb, vs, kw, nil, HybridConfig{CandidateK: 10, TopN: 5, RRFK: 60})

	// 租户 A 普通员工只能看到 a1，绝对不能看到 b1 或仅限 hr 的 a2
	hits, err := retriever.Retrieve(context.Background(), "ERR-402 报销 调薪", SearchFilter{
		TenantID:     "tenant_a",
		AllowedRoles: []string{"employee"},
	})
	if err != nil {
		t.Fatalf("retrieve failed: %v", err)
	}
	if len(hits) != 1 || hits[0].Chunk.DocID != "a1" {
		t.Fatalf("tenant/role isolation broken! expected only [a1], got: %+v", hits)
	}

	// 租户 A HR 可以看到 a1 和 a2，仍然看不到 b1
	hrHits, err := retriever.Retrieve(context.Background(), "ERR-402 报销 调薪", SearchFilter{
		TenantID:     "tenant_a",
		AllowedRoles: []string{"hr"},
	})
	if err != nil {
		t.Fatalf("hr retrieve failed: %v", err)
	}
	if len(hrHits) != 2 {
		t.Fatalf("expected 2 hits for hr, got %d: %+v", len(hrHits), hrHits)
	}
	for _, h := range hrHits {
		if h.Chunk.TenantID != "tenant_a" {
			t.Fatalf("cross-tenant leak detected: %+v", h)
		}
	}
}

func TestHybridRetrieverThresholdAndEmptyCitation(t *testing.T) {
	emb := NewHashEmbedder(64)
	vs := NewInMemoryVectorStore(emb.ModelName(), emb.Dimensions())
	kw := NewBM25Store()
	pipe := NewPipeline(NewRecursiveChunker(200, 0), emb, vs, kw, 1, 1)
	_, _ = pipe.Ingest(context.Background(), []Document{
		{ID: "d1", Title: "Go", TenantID: "t1", Content: "Golang context cancellation"},
	})

	retriever := NewHybridRetriever(emb, vs, kw, nil, HybridConfig{
		CandidateK: 5,
		TopN:       5,
		RRFK:       60,
		MinRRF:     0.9, // 刻意设高阈值触发过滤
	})
	hits, err := retriever.Retrieve(context.Background(), "完全无关的词汇", SearchFilter{TenantID: "t1"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("expected 0 hits below MinRRF, got %d", len(hits))
	}
	if msg := FormatCitations(hits); !strings.Contains(msg, "未找到") {
		t.Fatalf("expected no-evidence message, got %q", msg)
	}
}

func TestVectorStoreModelMismatchGuard(t *testing.T) {
	vs := NewInMemoryVectorStore("model-v1", 4)
	err := vs.Upsert(Chunk{ID: "c1", EmbeddingModel: "model-v2"}, []float32{1, 0, 0, 0})
	if err == nil || !strings.Contains(err.Error(), "model mismatch") {
		t.Fatalf("expected model mismatch error, got %v", err)
	}
	err = vs.Upsert(Chunk{ID: "c2", EmbeddingModel: "model-v1"}, []float32{1, 0})
	if err == nil || !strings.Contains(err.Error(), "expected dim") {
		t.Fatalf("expected dim mismatch error, got %v", err)
	}
}

func TestFuseRRFRanking(t *testing.T) {
	a := Chunk{ID: "docA"}
	b := Chunk{ID: "docB"}
	c := Chunk{ID: "docC"}
	// docB 在两路都排第 2，理应反超只在单路排第 1 的 docA / docC
	vec := []ScoredChunk{{Chunk: a, Score: 0.99}, {Chunk: b, Score: 0.80}}
	bm := []ScoredChunk{{Chunk: c, Score: 12.0}, {Chunk: b, Score: 8.0}}

	fused := FuseRRF(60, vec, bm)
	if len(fused) != 3 || fused[0].Chunk.ID != "docB" {
		t.Fatalf("expected docB ranked first by RRF, got: %+v", fused)
	}
}
