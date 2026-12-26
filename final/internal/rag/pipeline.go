package rag

import (
	"context"
	"fmt"
	"sync/atomic"

	"golang.org/x/sync/errgroup"
)

// IngestStats 记录离线摄取流水线的执行统计。
type IngestStats struct {
	Documents   int
	TotalChunks int
	Indexed     int
	Skipped     int // 因 ContentHash + EmbeddingModel 未变更而跳过的增量去重片段
}

// Pipeline 实现并发文档摄取流水线：Chunk -> 哈希去重 -> BatchEmbed -> VectorStore & BM25Store Upsert。
// 使用 golang.org/x/sync/errgroup 实现结构化并发与首错自动取消。
type Pipeline struct {
	chunker   *RecursiveChunker
	embedder  Embedder
	vector    VectorStore
	keyword   KeywordStore
	batchSize int
	workers   int
}

// NewPipeline 创建摄取流水线。
func NewPipeline(chunker *RecursiveChunker, embedder Embedder, vector VectorStore, keyword KeywordStore, batchSize, workers int) *Pipeline {
	if chunker == nil {
		chunker = NewRecursiveChunker(400, 80)
	}
	if batchSize <= 0 {
		batchSize = 16
	}
	if workers <= 0 {
		workers = 2
	}
	return &Pipeline{
		chunker:   chunker,
		embedder:  embedder,
		vector:    vector,
		keyword:   keyword,
		batchSize: batchSize,
		workers:   workers,
	}
}

// Ingest 使用 errgroup 并发摄取一批文档并写入向量索引与 BM25 索引。
func (p *Pipeline) Ingest(ctx context.Context, docs []Document) (IngestStats, error) {
	stats := IngestStats{Documents: len(docs)}
	var pending []Chunk

	for _, doc := range docs {
		chunks := p.chunker.Split(doc)
		stats.TotalChunks += len(chunks)
		for _, ch := range chunks {
			ch.EmbeddingModel = p.embedder.ModelName()
			if p.vector != nil && p.vector.HasHash(ch.ID, ch.ContentHash, ch.EmbeddingModel) {
				stats.Skipped++
				continue
			}
			pending = append(pending, ch)
		}
	}

	if len(pending) == 0 {
		return stats, nil
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(p.workers)
	var indexed atomic.Int64

	for i := 0; i < len(pending); i += p.batchSize {
		end := min(i+p.batchSize, len(pending))
		batch := pending[i:end]
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			texts := make([]string, len(batch))
			for j, ch := range batch {
				texts[j] = ch.Content
			}
			vecs, err := p.embedder.EmbedBatch(gctx, texts)
			if err != nil {
				return fmt.Errorf("pipeline: embed batch: %w", err)
			}
			if len(vecs) != len(batch) {
				return fmt.Errorf("pipeline: embed batch count mismatch got=%d want=%d", len(vecs), len(batch))
			}
			for j, ch := range batch {
				if p.vector != nil {
					if err := p.vector.Upsert(ch, vecs[j]); err != nil {
						return err
					}
				}
				if p.keyword != nil {
					p.keyword.Upsert(ch)
				}
				indexed.Add(1)
			}
			return nil
		})
	}

	err := g.Wait()
	stats.Indexed = int(indexed.Load())
	return stats, err
}
