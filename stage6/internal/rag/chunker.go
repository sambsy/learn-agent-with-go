package rag

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"strings"
)

// RecursiveChunker 按语义边界（段落 -> 换行 -> 句号 -> 字符）递归切分文档并保留 overlap，
// 全程按 UTF-8 rune 处理，避免切断中文多字节字符。
type RecursiveChunker struct {
	ChunkSize      int
	Overlap        int
	ChunkerVersion string
}

// NewRecursiveChunker 创建递归切分器。
func NewRecursiveChunker(chunkSize, overlap int) *RecursiveChunker {
	if chunkSize <= 0 {
		chunkSize = 400
	}
	if overlap < 0 || overlap >= chunkSize {
		overlap = chunkSize / 5
	}
	return &RecursiveChunker{
		ChunkSize:      chunkSize,
		Overlap:        overlap,
		ChunkerVersion: "recursive-v1",
	}
}

// Split 将 Document 切分为带哈希和来源元数据的 Chunk 列表。
func (c *RecursiveChunker) Split(doc Document) []Chunk {
	text := strings.TrimSpace(doc.Content)
	if text == "" {
		return nil
	}
	separators := []string{"\n\n", "\n", "。", ". ", "！", "？", "；", " ", ""}
	rawPieces := c.splitText(text, separators)
	merged := c.mergeWithOverlap(rawPieces)

	chunks := make([]Chunk, 0, len(merged))
	for i, content := range merged {
		content = strings.TrimSpace(content)
		if content == "" {
			continue
		}
		meta := make(map[string]string, len(doc.Metadata)+1)
		maps.Copy(meta, doc.Metadata)
		meta["chunker_version"] = c.ChunkerVersion

		sum := sha256.Sum256([]byte(doc.TenantID + "\x00" + doc.ID + "\x00" + content))
		hash := hex.EncodeToString(sum[:16])

		var roles []string
		if len(doc.Roles) > 0 {
			roles = append([]string(nil), doc.Roles...)
		}

		chunks = append(chunks, Chunk{
			ID:             fmt.Sprintf("%s#%d", doc.ID, i),
			DocID:          doc.ID,
			Title:          doc.Title,
			Index:          i,
			Content:        content,
			ContentHash:    hash,
			TenantID:       doc.TenantID,
			Roles:          roles,
			Metadata:       meta,
			ChunkerVersion: c.ChunkerVersion,
		})
	}
	return chunks
}

func (c *RecursiveChunker) splitText(text string, seps []string) []string {
	if runeLen(text) <= c.ChunkSize {
		return []string{text}
	}
	if len(seps) == 0 {
		return splitByRunes(text, c.ChunkSize)
	}

	sep := seps[0]
	if sep == "" {
		return splitByRunes(text, c.ChunkSize)
	}
	if !strings.Contains(text, sep) {
		return c.splitText(text, seps[1:])
	}

	parts := strings.Split(text, sep)
	var out []string
	for i, p := range parts {
		if i < len(parts)-1 && sep != "\n\n" && sep != "\n" && sep != " " {
			p += sep
		}
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if runeLen(p) > c.ChunkSize {
			out = append(out, c.splitText(p, seps[1:])...)
		} else {
			out = append(out, p)
		}
	}
	return out
}

func (c *RecursiveChunker) mergeWithOverlap(pieces []string) []string {
	if len(pieces) == 0 {
		return nil
	}
	var out []string
	var cur []rune

	for _, p := range pieces {
		pr := []rune(p)
		sepRunes := 0
		if len(cur) > 0 {
			sepRunes = 1
		}
		if len(cur)+sepRunes+len(pr) <= c.ChunkSize {
			if len(cur) > 0 {
				cur = append(cur, '\n')
			}
			cur = append(cur, pr...)
			continue
		}
		if len(cur) > 0 {
			out = append(out, string(cur))
			if c.Overlap > 0 {
				tail := c.Overlap
				if tail > len(cur) {
					tail = len(cur)
				}
				cur = append([]rune(nil), cur[len(cur)-tail:]...)
			} else {
				cur = nil
			}
		}
		if len(pr) > c.ChunkSize {
			out = append(out, splitByRunes(p, c.ChunkSize)...)
			cur = nil
			continue
		}
		if len(cur) > 0 {
			cur = append(cur, '\n')
		}
		cur = append(cur, pr...)
	}
	if len(cur) > 0 {
		out = append(out, string(cur))
	}
	return out
}

func splitByRunes(s string, size int) []string {
	r := []rune(s)
	var out []string
	for i := 0; i < len(r); i += size {
		end := min(i+size, len(r))
		out = append(out, string(r[i:end]))
	}
	return out
}

func runeLen(s string) int {
	return len([]rune(s))
}
