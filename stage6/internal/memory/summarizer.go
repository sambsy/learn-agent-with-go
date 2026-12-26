package memory

import (
	"context"
	"fmt"
	"strings"

	"learn-agent-with-go/stage6/internal/llm"
)

// SummarizeEvicted 将被滑窗挤出的旧对话压缩进已有滚动摘要中。
// 生产中通常调用更便宜的轻量模型异步执行。
func SummarizeEvicted(ctx context.Context, client *llm.Client, model, existingSummary string, evicted []llm.Message) (string, error) {
	if len(evicted) == 0 {
		return existingSummary, nil
	}

	var b strings.Builder
	if strings.TrimSpace(existingSummary) != "" {
		b.WriteString("【现有摘要】\n")
		b.WriteString(strings.TrimSpace(existingSummary))
		b.WriteString("\n\n")
	}
	b.WriteString("【新增待合并对话】\n")
	for _, m := range evicted {
		fmt.Fprintf(&b, "- %s: %s\n", m.Role, m.Content)
	}

	temp := 0.2
	maxTok := 512
	resp, err := client.Generate(ctx, llm.Request{
		Model:       model,
		Temperature: &temp,
		MaxTokens:   &maxTok,
		Messages: []llm.Message{
			{
				Role:    llm.RoleSystem,
				Content: "你是对话摘要器。请将现有摘要与新增对话合并为不超过 200 字的紧凑要点，仅保留关键事实、用户偏好、未完成事项与明确约束，不要编造信息。",
			},
			{
				Role:    llm.RoleUser,
				Content: b.String(),
			},
		},
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Message.Content), nil
}
