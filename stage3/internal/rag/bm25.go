package rag

import (
	"math"
	"sort"
	"sync"
)

// KeywordStore 抽象关键词/BM25 检索（后续可替换为 SQLite FTS5 / Elasticsearch / PG ts_vector）。
type KeywordStore interface {
	Upsert(chunk Chunk)
	DeleteByDoc(tenantID, docID string)
	Search(query string, filter SearchFilter, topK int) []ScoredChunk
}

type bm25Doc struct {
	chunk  Chunk
	freqs  map[string]int
	length int
}

// BM25Store 是零依赖的 Okapi BM25 内存倒排检索器（支持中文 bigram + ASCII 词）。
type BM25Store struct {
	mu   sync.RWMutex
	docs map[string]bm25Doc
	df   map[string]int // 包含某词项的文档数
	k1   float64
	b    float64
}

// NewBM25Store 创建 BM25 关键词检索器（默认 k1=1.5, b=0.75）。
func NewBM25Store() *BM25Store {
	return &BM25Store{
		docs: make(map[string]bm25Doc),
		df:   make(map[string]int),
		k1:   1.5,
		b:    0.75,
	}
}

// Upsert 插入或更新 Chunk 的词频统计。
func (s *BM25Store) Upsert(chunk Chunk) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, exists := s.docs[chunk.ID]; exists {
		s.decrementDF(old.freqs)
	}
	tokens := tokenize(chunk.Title + " " + chunk.Content)
	freqs := make(map[string]int, len(tokens))
	for _, tok := range tokens {
		freqs[tok]++
	}
	for tok := range freqs {
		s.df[tok]++
	}
	s.docs[chunk.ID] = bm25Doc{
		chunk:  chunk,
		freqs:  freqs,
		length: len(tokens),
	}
}

// DeleteByDoc 删除指定租户下某个文档的全部片段。
func (s *BM25Store) DeleteByDoc(tenantID, docID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, d := range s.docs {
		if d.chunk.TenantID == tenantID && d.chunk.DocID == docID {
			s.decrementDF(d.freqs)
			delete(s.docs, id)
		}
	}
}

func (s *BM25Store) decrementDF(freqs map[string]int) {
	for tok := range freqs {
		if s.df[tok] <= 1 {
			delete(s.df, tok)
		} else {
			s.df[tok]--
		}
	}
}

// Search 严格执行 Pre-filtering -> Okapi BM25 打分 -> Top-K 排序。
func (s *BM25Store) Search(query string, filter SearchFilter, topK int) []ScoredChunk {
	if topK <= 0 {
		return nil
	}
	qTokens := tokenize(query)
	if len(qTokens) == 0 {
		return nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	totalDocs := len(s.docs)
	if totalDocs == 0 {
		return nil
	}
	totalLen := 0
	for _, d := range s.docs {
		totalLen += d.length
	}
	avgDL := float64(totalLen) / float64(totalDocs)
	if avgDL == 0 {
		avgDL = 1
	}

	// 查询词去重
	seen := make(map[string]struct{}, len(qTokens))
	var uniqueQ []string
	for _, tok := range qTokens {
		if _, ok := seen[tok]; !ok {
			seen[tok] = struct{}{}
			uniqueQ = append(uniqueQ, tok)
		}
	}

	var results []ScoredChunk
	for _, d := range s.docs {
		if !filter.Allows(d.chunk.TenantID, d.chunk.Roles) {
			continue
		}
		score := 0.0
		for _, qt := range uniqueQ {
			tf := float64(d.freqs[qt])
			if tf == 0 {
				continue
			}
			df := float64(s.df[qt])
			idf := math.Log(1.0 + (float64(totalDocs)-df+0.5)/(df+0.5))
			denom := tf + s.k1*(1.0-s.b+s.b*(float64(d.length)/avgDL))
			score += idf * (tf * (s.k1 + 1.0)) / denom
		}
		if score > 0 {
			results = append(results, ScoredChunk{
				Chunk:  d.chunk,
				Score:  score,
				Source: "bm25",
			})
		}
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
