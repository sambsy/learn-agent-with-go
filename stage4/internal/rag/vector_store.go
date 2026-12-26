package rag

import (
	"fmt"
	"sort"
	"sync"
)

// VectorStore 抽象向量存储（后续可无缝替换为 pgvector / Qdrant）。
type VectorStore interface {
	HasHash(chunkID, contentHash, embeddingModel string) bool
	Upsert(chunk Chunk, vector []float32) error
	DeleteByDoc(tenantID, docID string)
	Search(queryVec []float32, filter SearchFilter, topK int) []ScoredChunk
}

type vectorEntry struct {
	chunk  Chunk
	vector []float32
}

// InMemoryVectorStore 是线程安全的内存向量库，强制在打分前执行 TenantID / Roles Pre-filtering。
type InMemoryVectorStore struct {
	mu      sync.RWMutex
	entries map[string]vectorEntry
	model   string
	dims    int
}

// NewInMemoryVectorStore 创建内存向量存储。
func NewInMemoryVectorStore(embeddingModel string, dims int) *InMemoryVectorStore {
	return &InMemoryVectorStore{
		entries: make(map[string]vectorEntry),
		model:   embeddingModel,
		dims:    dims,
	}
}

// HasHash 用于增量摄取跳过未变更的 Chunk。
func (s *InMemoryVectorStore) HasHash(chunkID, contentHash, embeddingModel string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.entries[chunkID]
	return ok && e.chunk.ContentHash == contentHash && e.chunk.EmbeddingModel == embeddingModel
}

// Upsert 插入或覆盖 Chunk 及其向量；校验 Embedding 模型与维度一致性。
func (s *InMemoryVectorStore) Upsert(chunk Chunk, vector []float32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dims > 0 && len(vector) != s.dims {
		return fmt.Errorf("vector_store: expected dim %d, got %d", s.dims, len(vector))
	}
	if s.model != "" && chunk.EmbeddingModel != "" && chunk.EmbeddingModel != s.model {
		return fmt.Errorf("vector_store: model mismatch index=%q chunk=%q (rebuild index required)", s.model, chunk.EmbeddingModel)
	}
	cpVec := make([]float32, len(vector))
	copy(cpVec, vector)
	s.entries[chunk.ID] = vectorEntry{
		chunk:  chunk,
		vector: cpVec,
	}
	return nil
}

// DeleteByDoc 删除指定租户下某个文档的全部片段。
func (s *InMemoryVectorStore) DeleteByDoc(tenantID, docID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, e := range s.entries {
		if e.chunk.TenantID == tenantID && e.chunk.DocID == docID {
			delete(s.entries, id)
		}
	}
}

// Search 严格执行 Pre-filtering -> Cosine 打分 -> Top-K 排序。
func (s *InMemoryVectorStore) Search(queryVec []float32, filter SearchFilter, topK int) []ScoredChunk {
	if topK <= 0 {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	results := make([]ScoredChunk, 0, len(s.entries))
	for _, e := range s.entries {
		// 强制先过滤权限，再计算相似度，杜绝跨租户信息泄漏。
		if !filter.Allows(e.chunk.TenantID, e.chunk.Roles) {
			continue
		}
		score := cosineSimilarity(queryVec, e.vector)
		if score <= 0 {
			continue
		}
		results = append(results, ScoredChunk{
			Chunk:  e.chunk,
			Score:  score,
			Source: "vector",
		})
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].Score == results[j].Score {
			return results[i].Chunk.ID < results[j].Chunk.ID
		}
		return results[i].Score > results[j].Score
	})
	if len(results) > topK {
		results = results[:topK]
	}
	return results
}
