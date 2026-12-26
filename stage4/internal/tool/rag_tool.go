package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"learn-agent-with-go/stage4/internal/rag"
)

// NewKnowledgeSearchTool 将 HybridRetriever 封装为 Agentic RAG 工具。
// 安全红线：filter（含 TenantID 与 AllowedRoles）通过服务端闭包强制绑定，
// 绝不作为工具 JSON Schema 参数暴露给 LLM，防止越权与提示注入跨租户读取。
func NewKnowledgeSearchTool(retriever *rag.HybridRetriever, serverFilter rag.SearchFilter) Tool {
	schema := json.RawMessage(`{
		"type": "object",
		"required": ["query"],
		"additionalProperties": false,
		"properties": {
			"query": {"type": "string", "description": "用于在私有知识库中进行混合检索（向量+BM25）的查询关键词或问句"}
		}
	}`)
	return NewFuncTool(
		"knowledge_search",
		"检索当前用户有权访问的私有知识库文档，返回带引用 ID 的相关片段。遇到私有文档、内部规范或项目细节问题时调用；若首次结果不足，可改写关键词再次检索。",
		schema,
		RiskRead,
		func(ctx context.Context, rawArgs json.RawMessage) Result {
			var in struct {
				Query string `json:"query"`
			}
			if err := json.Unmarshal(rawArgs, &in); err != nil || strings.TrimSpace(in.Query) == "" {
				return Result{Content: "参数错误：请提供非空字符串 query。", IsError: true}
			}
			hits, err := retriever.Retrieve(ctx, in.Query, serverFilter)
			if err != nil {
				return Result{Content: fmt.Sprintf("知识库检索失败：%v", err), IsError: true}
			}
			return Result{Content: rag.FormatCitations(hits)}
		},
	)
}
