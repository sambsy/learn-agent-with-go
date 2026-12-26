package memory

import (
	"fmt"
	"strings"

	"learn-agent-with-go/stage5/internal/llm"
)

// BudgetConfig 定义显式上下文预算槽位（见 docs/stage-1-memory-structured.md）。
type BudgetConfig struct {
	// MaxContextTokens 是模型总上下文窗口上限。
	MaxContextTokens int
	// OutputReserve 为模型输出预留的 Token（如 max_tokens）。
	OutputReserve int
	// SafetyMarginRatio 为估算误差预留的安全比例（默认 0.10，即 10%）。
	SafetyMarginRatio float64
	// ToolResultCompactThreshold 超过该字符数的旧工具返回将被优先折叠。
	ToolResultCompactThreshold int
	// ToolResultKeepRecentTurns 保留最近 N 个完整回合内的工具原文不被折叠。
	ToolResultKeepRecentTurns int
}

// DefaultBudgetConfig 返回适合日常多轮对话的保守默认预算配置。
func DefaultBudgetConfig(maxContext, outputReserve int) BudgetConfig {
	return BudgetConfig{
		MaxContextTokens:           maxContext,
		OutputReserve:              outputReserve,
		SafetyMarginRatio:          0.10,
		ToolResultCompactThreshold: 600,
		ToolResultKeepRecentTurns:  2,
	}
}

// AssembleInput 是组装上下文的输入。
type AssembleInput struct {
	// SystemPrompt 必须保持字节级稳定（不要在开头拼秒级时间戳），以利于 Prefix Cache。
	SystemPrompt string
	// RollingSummary 可选的旧对话滚动摘要。
	RollingSummary string
	// History 是当前会话的完整历史消息（不包含 SystemPrompt）。
	History []llm.Message
	// DynamicContext 可选的动态上下文（如当前时间、检索片段），追加到历史之前或独立 system 尾部。
	DynamicContext string
	// ToolDefTokens 已注册工具定义占用的估算 Token（Stage 2/4 注入）。
	ToolDefTokens int
}

// AssembleResult 返回组装后的消息列表与裁剪诊断信息。
type AssembleResult struct {
	Messages       []llm.Message
	Evicted        []llm.Message // 被滑窗挤出的完整旧回合，可用于生成滚动摘要
	EstimatedInput int
	HistoryBudget  int
	CompactedTools int
	DroppedTurns   int
}

// ContextAssembler 按预算组装消息列表，并严格保护 tool_calls <-> tool 配对完整性。
type ContextAssembler struct {
	budget  BudgetConfig
	counter TokenCounter
}

// NewContextAssembler 创建上下文组装器。
func NewContextAssembler(budget BudgetConfig, counter TokenCounter) *ContextAssembler {
	if counter == nil {
		counter = NewHeuristicTokenCounter()
	}
	if budget.SafetyMarginRatio < 0 || budget.SafetyMarginRatio >= 0.5 {
		budget.SafetyMarginRatio = 0.10
	}
	if budget.ToolResultCompactThreshold <= 0 {
		budget.ToolResultCompactThreshold = 600
	}
	if budget.ToolResultKeepRecentTurns < 0 {
		budget.ToolResultKeepRecentTurns = 0
	}
	return &ContextAssembler{
		budget:  budget,
		counter: counter,
	}
}

// Assemble 执行：静态前缀固定 -> 预算扣除 -> 旧工具输出折叠 -> 按完整回合滑动窗口裁剪。
func (a *ContextAssembler) Assemble(in AssembleInput) AssembleResult {
	var prefix []llm.Message

	// 1. 静态 System Prompt 始终放在最前，确保 Prefix Caching 命中。
	if strings.TrimSpace(in.SystemPrompt) != "" {
		prefix = append(prefix, llm.Message{
			Role:    llm.RoleSystem,
			Content: in.SystemPrompt,
		})
	}
	if strings.TrimSpace(in.RollingSummary) != "" {
		prefix = append(prefix, llm.Message{
			Role:    llm.RoleSystem,
			Content: "[历史对话摘要]\n" + strings.TrimSpace(in.RollingSummary),
		})
	}
	if strings.TrimSpace(in.DynamicContext) != "" {
		prefix = append(prefix, llm.Message{
			Role:    llm.RoleSystem,
			Content: strings.TrimSpace(in.DynamicContext),
		})
	}

	usableWindow := a.budget.MaxContextTokens - a.budget.OutputReserve
	margin := int(float64(usableWindow) * a.budget.SafetyMarginRatio)
	inputBudget := usableWindow - margin - in.ToolDefTokens
	if inputBudget < 0 {
		inputBudget = 0
	}

	prefixTokens := a.counter.CountMessages(prefix)
	historyBudget := inputBudget - prefixTokens
	if historyBudget < 0 {
		historyBudget = 0
	}

	// 2. 先将历史按“原子回合组（turn group）”切分，保证 assistant(tool_calls) 与后续 tool 响应永不分离。
	groups := groupAtomicTurns(cloneMessages(in.History))

	// 3. 优先折叠较旧回合中的超大 tool 输出，尽可能保留更多的用户意图与对话脉络。
	compactedTools := 0
	if a.counter.CountMessages(flattenGroups(groups)) > historyBudget {
		cutoff := len(groups) - a.budget.ToolResultKeepRecentTurns
		for gi := 0; gi < cutoff; gi++ {
			for mi := range groups[gi] {
				if groups[gi][mi].Role == llm.RoleTool && len(groups[gi][mi].Content) > a.budget.ToolResultCompactThreshold {
					preview := truncateUTF8(groups[gi][mi].Content, 160)
					groups[gi][mi].Content = fmt.Sprintf("[工具输出已折叠，原长 %d 字符] %s...", len(groups[gi][mi].Content), preview)
					compactedTools++
				}
			}
		}
	}

	// 4. 从最新回合倒序保留，直到触达 historyBudget。
	keptCount := 0
	usedHistoryTokens := 0
	for i := len(groups) - 1; i >= 0; i-- {
		gt := 0
		for _, m := range groups[i] {
			gt += a.counter.CountMessage(m)
		}
		if usedHistoryTokens+gt <= historyBudget || keptCount == 0 {
			// 至少保留最新一个原子回合，避免把当前用户问题裁没。
			usedHistoryTokens += gt
			keptCount++
		} else {
			break
		}
	}

	splitIdx := len(groups) - keptCount
	evicted := flattenGroups(groups[:splitIdx])
	keptHistory := flattenGroups(groups[splitIdx:])

	finalMsgs := make([]llm.Message, 0, len(prefix)+len(keptHistory))
	finalMsgs = append(finalMsgs, prefix...)
	finalMsgs = append(finalMsgs, keptHistory...)

	return AssembleResult{
		Messages:       finalMsgs,
		Evicted:        evicted,
		EstimatedInput: a.counter.CountMessages(finalMsgs) + in.ToolDefTokens,
		HistoryBudget:  historyBudget,
		CompactedTools: compactedTools,
		DroppedTurns:   splitIdx,
	}
}

// groupAtomicTurns 将消息划分为不可拆分的原子组：
// - 包含 ToolCalls 的 assistant 消息与其紧随的所有 RoleTool 响应绑定为同一组。
// - 其他单条消息（user / 普通 assistant / system）各自成组。
func groupAtomicTurns(msgs []llm.Message) [][]llm.Message {
	var groups [][]llm.Message
	for i := 0; i < len(msgs); {
		m := msgs[i]
		if m.Role == llm.RoleAssistant && len(m.ToolCalls) > 0 {
			group := []llm.Message{m}
			i++
			for i < len(msgs) && msgs[i].Role == llm.RoleTool {
				group = append(group, msgs[i])
				i++
			}
			groups = append(groups, group)
			continue
		}
		// 若历史中已存在孤立的 tool 消息，仍单独成组避免丢失。
		groups = append(groups, []llm.Message{m})
		i++
	}
	return groups
}

func flattenGroups(groups [][]llm.Message) []llm.Message {
	var out []llm.Message
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

func truncateUTF8(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}
