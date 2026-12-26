package memory

import (
	"strings"
	"testing"

	"learn-agent-with-go/stage6/internal/llm"
)

func TestHeuristicTokenCounter(t *testing.T) {
	tc := NewHeuristicTokenCounter()
	if got := tc.CountText(""); got != 0 {
		t.Fatalf("expected 0, got %d", got)
	}
	ascii := tc.CountText("hello world!") // 12 bytes -> 3 tokens
	if ascii != 3 {
		t.Fatalf("expected 3 ascii tokens, got %d", ascii)
	}
	zh := tc.CountText("你好世界") // 4 runes -> 4 tokens
	if zh != 4 {
		t.Fatalf("expected 4 chinese tokens, got %d", zh)
	}
}

func TestInMemoryStoreIsolationAndDeepCopy(t *testing.T) {
	store := NewInMemoryStore()
	orig := llm.Message{
		Role:    llm.RoleAssistant,
		Content: "calling",
		ToolCalls: []llm.ToolCall{{
			ID:       "call_1",
			Type:     "function",
			Function: llm.FunctionCall{Name: "get_time", Arguments: "{}"},
		}},
	}
	store.Append("s1", orig)
	store.Append("s2", llm.Message{Role: llm.RoleUser, Content: "other session"})

	// 外部修改不应污染存储内部
	orig.ToolCalls[0].Function.Name = "mutated"
	h1 := store.History("s1")
	if len(h1) != 1 || h1[0].ToolCalls[0].Function.Name != "get_time" {
		t.Fatalf("expected immutable tool call name, got %+v", h1)
	}
	h1[0].Content = "mutated-after-read"
	if store.History("s1")[0].Content != "calling" {
		t.Fatalf("read copy mutation leaked into store")
	}
	if len(store.History("s2")) != 1 {
		t.Fatalf("expected session isolation")
	}

	store.SetSummary("s1", "用户想学 Go Agent")
	if store.Summary("s1") != "用户想学 Go Agent" || store.Summary("s2") != "" {
		t.Fatalf("summary isolation failed")
	}
	store.Clear("s1")
	if len(store.History("s1")) != 0 || store.Summary("s1") != "" {
		t.Fatalf("expected session s1 cleared")
	}
}

func TestContextAssemblerPreservesToolPairing(t *testing.T) {
	// 构造：早先普通对话 -> 一组 assistant(tool_calls) + 2 条 tool 响应 -> 最新 user 提问
	history := []llm.Message{
		{Role: llm.RoleUser, Content: strings.Repeat("旧问题", 40)},
		{Role: llm.RoleAssistant, Content: strings.Repeat("旧回答", 40)},
		{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{
				{ID: "tc_1", Type: "function", Function: llm.FunctionCall{Name: "search", Arguments: `{"q":"go"}`}},
				{ID: "tc_2", Type: "function", Function: llm.FunctionCall{Name: "calc", Arguments: `{"expr":"1+1"}`}},
			},
		},
		{Role: llm.RoleTool, ToolCallID: "tc_1", Content: "结果一"},
		{Role: llm.RoleTool, ToolCallID: "tc_2", Content: "结果二"},
		{Role: llm.RoleUser, Content: "请总结上面的结果"},
	}

	asm := NewContextAssembler(DefaultBudgetConfig(400, 100), nil)
	res := asm.Assemble(AssembleInput{
		SystemPrompt: "你是助手。",
		History:      history,
	})

	if res.Messages[0].Role != llm.RoleSystem {
		t.Fatalf("expected system prompt preserved at index 0")
	}

	// 检查任意 RoleTool 消息前面都必定能在同一组内找到对应的 ToolCallID，绝不能孤立
	seenToolCallIDs := map[string]bool{}
	for _, m := range res.Messages {
		for _, tc := range m.ToolCalls {
			seenToolCallIDs[tc.ID] = true
		}
		if m.Role == llm.RoleTool && !seenToolCallIDs[m.ToolCallID] {
			t.Fatalf("found orphaned tool message for tool_call_id=%q", m.ToolCallID)
		}
	}
	if res.DroppedTurns == 0 {
		t.Fatalf("expected older turns dropped under tight budget")
	}
}

func TestContextAssemblerCompactsOldLargeToolResult(t *testing.T) {
	bigTool := strings.Repeat("数据项", 350) // > 600 字符
	history := []llm.Message{
		{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{
				{ID: "old_tc", Type: "function", Function: llm.FunctionCall{Name: "fetch", Arguments: `{}`}},
			},
		},
		{Role: llm.RoleTool, ToolCallID: "old_tc", Content: bigTool},
		{Role: llm.RoleUser, Content: "继续"},
		{Role: llm.RoleAssistant, Content: "好的"},
		{Role: llm.RoleUser, Content: "当前问题"},
	}

	asm := NewContextAssembler(BudgetConfig{
		MaxContextTokens:           600,
		OutputReserve:              100,
		SafetyMarginRatio:          0.05,
		ToolResultCompactThreshold: 200,
		ToolResultKeepRecentTurns:  2,
	}, nil)

	res := asm.Assemble(AssembleInput{
		SystemPrompt: "系统规则",
		History:      history,
	})

	if res.CompactedTools != 1 {
		t.Fatalf("expected 1 compacted tool result, got %d", res.CompactedTools)
	}
	foundFolded := false
	for _, m := range res.Messages {
		if m.Role == llm.RoleTool && strings.Contains(m.Content, "[工具输出已折叠") {
			foundFolded = true
		}
	}
	if !foundFolded {
		t.Fatalf("expected compacted tool marker in assembled messages: %+v", res.Messages)
	}
}
