package rag

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// Reranker 抽象精排阶段（生产中可接 Cross-Encoder 或 Cohere/Jina/BGE Rerank API）。
type Reranker interface {
	Rerank(ctx context.Context, query string, candidates []ScoredChunk, topN int) ([]ScoredChunk, error)
}

// HybridConfig 控制混合检索与 RRF 融合参数。
type HybridConfig struct {
	CandidateK int     // 单路召回候选数（向量与 BM25 各取 Top-CandidateK）
	TopN       int     // 最终返回片段数
	RRFK       float64 // RRF 平滑常数，默认 60
	MinRRF     float64 // 低于此融合分数的结果被过滤（防止无关噪声进入上下文）
}

// DefaultHybridConfig 返回稳健默认参数。
func DefaultHybridConfig() HybridConfig {
	return HybridConfig{
		CandidateK: 20,
		TopN:       5,
		RRFK:       60,
		MinRRF:     0.0,
	}
}

// HybridRetriever 组合 VectorStore + BM25 KeywordStore + RRF + 可选 Reranker。
type HybridRetriever struct {
	embedder Embedder
	vector   VectorStore
	keyword  KeywordStore
	reranker Reranker
	cfg      HybridConfig
}

// NewHybridRetriever 创建混合检索器。
func NewHybridRetriever(embedder Embedder, vector VectorStore, keyword KeywordStore, reranker Reranker, cfg HybridConfig) *HybridRetriever {
	if cfg.CandidateK <= 0 {
		cfg.CandidateK = 20
	}
	if cfg.TopN <= 0 {
		cfg.TopN = 5
	}
	if cfg.RRFK <= 0 {
		cfg.RRFK = 60
	}
	return &HybridRetriever{
		embedder: embedder,
		vector:   vector,
		keyword:  keyword,
		reranker: reranker,
		cfg:      cfg,
	}
}

// Retrieve 执行：向量召回 + BM25 召回 -> RRF 融合 -> 可选 Rerank -> 阈值过滤。
func (r *HybridRetriever) Retrieve(ctx context.Context, query string, filter SearchFilter) ([]ScoredChunk, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}

	var vecHits []ScoredChunk
	if r.embedder != nil && r.vector != nil {
		vecs, err := r.embedder.EmbedBatch(ctx, []string{query})
		if err != nil {
			return nil, fmt.Errorf("rag: embed query: %w", err)
		}
		if len(vecs) > 0 {
			vecHits = r.vector.Search(vecs[0], filter, r.cfg.CandidateK)
		}
	}

	var kwHits []ScoredChunk
	if r.keyword != nil {
		kwHits = r.keyword.Search(query, filter, r.cfg.CandidateK)
	}

	fused := FuseRRF(r.cfg.RRFK, vecHits, kwHits)
	if r.cfg.MinRRF > 0 {
		filtered := fused[:0]
		for _, item := range fused {
			if item.Score >= r.cfg.MinRRF {
				filtered = append(filtered, item)
			}
		}
		fused = filtered
	}

	if r.reranker != nil && len(fused) > 0 {
		// 精排候选集控制在 CandidateK 以内，避免 Cross-Encoder 延迟过高。
		if len(fused) > r.cfg.CandidateK {
			fused = fused[:r.cfg.CandidateK]
		}
		return r.reranker.Rerank(ctx, query, fused, r.cfg.TopN)
	}

	if len(fused) > r.cfg.TopN {
		fused = fused[:r.cfg.TopN]
	}
	return fused, nil
}

// FuseRRF 使用 Reciprocal Rank Fusion 融合多路检索结果：
// RRF(d) = sum( 1 / (k + rank_r(d)) )，rank 从 1 开始。
// 优点：不依赖向量余弦分数与 BM25 分数的量纲对齐。
func FuseRRF(k float64, lists ...[]ScoredChunk) []ScoredChunk {
	if k <= 0 {
		k = 60
	}
	type agg struct {
		chunk Chunk
		score float64
	}
	byID := make(map[string]*agg)

	for _, list := range lists {
		for idx, item := range list {
			rank := float64(idx + 1)
			entry, ok := byID[item.Chunk.ID]
			if !ok {
				entry = &agg{chunk: item.Chunk}
				byID[item.Chunk.ID] = entry
			}
			entry.score += 1.0 / (k + rank)
		}
	}

	out := make([]ScoredChunk, 0, len(byID))
	for _, entry := range byID {
		out = append(out, ScoredChunk{
			Chunk:  entry.chunk,
			Score:  entry.score,
			Source: "hybrid",
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score == out[j].Score {
			return out[i].Chunk.ID < out[j].Chunk.ID
		}
		return out[i].Score > out[j].Score
	})
	return out
}

// FormatCitations 将检索命中的片段格式化为可溯源上下文块，供 LLM 引用。
func FormatCitations(chunks []ScoredChunk) string {
	if len(chunks) == 0 {
		return "未找到与当前问题相关的知识库依据。请勿编造答案，直接说明未找到相关依据或向用户追问。"
	}
	var b strings.Builder
	for i, sc := range chunks {
		fmt.Fprintf(&b, "[%d] id=%s title=%q score=%.4f\n%s\n\n", i+1, sc.Chunk.ID, sc.Chunk.Title, sc.Score, sc.Chunk.Content)
	}
	return strings.TrimSpace(b.String())
}
