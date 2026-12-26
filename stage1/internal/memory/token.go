package memory

import (
	"unicode/utf8"

	"learn-agent-with-go/stage1/internal/llm"
)

// TokenCounter 抽象 Token 估算能力，便于后续替换为真实 tokenizer（如 tiktoken）。
type TokenCounter interface {
	CountText(text string) int
	CountMessage(msg llm.Message) int
	CountMessages(msgs []llm.Message) int
}

// HeuristicTokenCounter 是零依赖的保守 Token 估算器：
// - ASCII 字符约 4 字符 ≈ 1 token
// - 非 ASCII（中文/日文/Emoji 等）约 1 字符 ≈ 1 token（略保守，减少超窗风险）
// - 每条消息附加固定协议开销（role / 分隔符）
type HeuristicTokenCounter struct {
	PerMessageOverhead int
	ReplyPrimingTokens int
}

// NewHeuristicTokenCounter 返回默认保守估算器。
func NewHeuristicTokenCounter() *HeuristicTokenCounter {
	return &HeuristicTokenCounter{
		PerMessageOverhead: 4,
		ReplyPrimingTokens: 3,
	}
}

// CountText 估算纯文本 Token 数。
func (c *HeuristicTokenCounter) CountText(text string) int {
	if text == "" {
		return 0
	}
	ascii := 0
	nonASCII := 0
	for _, r := range text {
		if r < utf8.RuneSelf {
			ascii++
		} else {
			nonASCII++
		}
	}
	return (ascii+3)/4 + nonASCII
}

// CountMessage 估算单条消息 Token 数（含角色、名称、工具调用参数与固定开销）。
func (c *HeuristicTokenCounter) CountMessage(msg llm.Message) int {
	overhead := c.PerMessageOverhead
	if overhead <= 0 {
		overhead = 4
	}
	total := overhead
	total += c.CountText(msg.Content)
	if msg.Name != "" {
		total += c.CountText(msg.Name)
	}
	if msg.ToolCallID != "" {
		total += c.CountText(msg.ToolCallID)
	}
	for _, tc := range msg.ToolCalls {
		total += 4 + c.CountText(tc.ID) + c.CountText(tc.Function.Name) + c.CountText(tc.Function.Arguments)
	}
	return total
}

// CountMessages 估算完整消息列表的总 Token 数（含模型回复引导开销）。
func (c *HeuristicTokenCounter) CountMessages(msgs []llm.Message) int {
	priming := c.ReplyPrimingTokens
	if priming < 0 {
		priming = 0
	}
	total := priming
	for _, m := range msgs {
		total += c.CountMessage(m)
	}
	return total
}
