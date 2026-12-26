package rag

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
)

// IngestStats 记录离线摄取流水线的执行统计。
type IngestStats struct {
	Documents   int
	TotalChunks int
	Indexed     int
	Skipped     int // 因 ContentHash + EmbeddingModel 未变更而跳过的增量去重片段
}

// Pipeline 实现并发文档摄取流水线：Chunk -> 哈希去重 -> BatchEmbed -> VectorStore & BM25Store Upsert。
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

// Ingest 并发摄取一批文档并写入向量索引与 BM25 索引。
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

	// 按 batchSize 切分后通过 channel 分发给 worker pool 并发调用 EmbedBatch。
	batchCh := make(chan []Chunk)
	var (
		wg      sync.WaitGroup
		indexed atomic.Int64
		errMu   sync.Mutex
		firstEr error
	)
	recordErr := func(err error) {
		errMu.Lock()
		if firstEr == nil {
			firstEr = err
		}
		errMu.Unlock()
	}

	for w := 0; w < p.workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for batch := range batchCh {
				if ctx.Err() != nil {
					recordErr(ctx.Err())
					continue
				}
				texts := make([]string, len(batch))
				for i, ch := range batch {
					texts[i] = ch.Content
				}
				vecs, err := p.embedder.EmbedBatch(ctx, texts)
				if err != nil {
					recordErr(fmt.Errorf("pipeline: embed batch: %w", err))
					continue
				}
				if len(vecs) != len(batch) {
					recordErr(fmt.Errorf("pipeline: embed batch count mismatch got=%d want=%d", len(vecs), len(batch)))
					continue
				}
				for i, ch := range batch {
					if p.vector != nil {
						if err := p.vector.Upsert(ch, vecs[i]); err != nil {
							recordErr(err)
							continue
						}
					}
					if p.keyword != nil {
						p.keyword.Upsert(ch)
					}
					indexed.Add(1)
				}
			}
		}()
	}

	for i := 0; i < len(pending); i += p.batchSize {
		end := min(i+p.batchSize, len(pending))
		select {
		case batchCh <- pending[i:end]:
		case <-ctx.Done():
			recordErr(ctx.Err())
			break
		}
	}
	close(batchCh)
	wg.Wait()

	stats.Indexed = int(indexed.Load())
	return stats, firstEr
}
