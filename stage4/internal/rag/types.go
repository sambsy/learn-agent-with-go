package rag

import "slices"

// Document 表示待摄取的原始私有文档。
type Document struct {
	ID       string
	Title    string
	Content  string
	TenantID string
	Roles    []string // 允许访问的角色集合；为空表示租户内全员可见
	Metadata map[string]string
}

// Chunk 表示切分后的索引单元，携带来源追溯与索引版本元数据。
type Chunk struct {
	ID             string
	DocID          string
	Title          string
	Index          int
	Content        string
	ContentHash    string // 用于增量幂等摄取，内容未变跳过重新 Embedding
	TenantID       string
	Roles          []string
	Metadata       map[string]string
	EmbeddingModel string
	ChunkerVersion string
}

// SearchFilter 强制在检索层执行 Pre-filtering（先过滤权限，再做相似度/BM25 打分）。
// 关键安全红线：TenantID 和 AllowedRoles 必须来自服务端认证上下文，绝不允许 LLM 自行传入。
type SearchFilter struct {
	TenantID     string
	AllowedRoles []string
}

// Allows 判断某个 Chunk 是否对当前过滤条件可见。
func (f SearchFilter) Allows(tenantID string, docRoles []string) bool {
	if f.TenantID != "" && tenantID != f.TenantID {
		return false
	}
	if len(docRoles) == 0 {
		return true
	}
	for _, r := range docRoles {
		if slices.Contains(f.AllowedRoles, r) {
			return true
		}
	}
	return false
}

// ScoredChunk 表示带检索分数的命中片段。
type ScoredChunk struct {
	Chunk  Chunk
	Score  float64
	Source string // "vector" | "bm25" | "hybrid" | "rerank"
}
