package longmem

import (
	"context"
	"fmt"
	"strings"

	"learn-agent-with-go/stage4/internal/llm"
	"learn-agent-with-go/stage4/internal/schema"
)

// DecisionAction 描述记忆合并决策：防止“只增不减”导致的矛盾事实并存。
type DecisionAction string

const (
	ActionAdd    DecisionAction = "ADD"
	ActionUpdate DecisionAction = "UPDATE"
	ActionDelete DecisionAction = "DELETE"
	ActionNoop   DecisionAction = "NOOP"
)

// Decision 是 LLM 记忆抽取与去重器输出的单条操作。
type Decision struct {
	Action   DecisionAction `json:"action"`
	TargetID string         `json:"target_id,omitempty"`
	Kind     Kind           `json:"kind,omitempty"`
	Content  string         `json:"content,omitempty"`
	Reason   string         `json:"reason,omitempty"`
}

type consolidationOutput struct {
	Decisions []Decision `json:"decisions"`
}

// ConsolidateReport 记录本轮记忆合并应用了哪些变更。
type ConsolidateReport struct {
	Added   int
	Updated int
	Deleted int
	Noop    int
}

// Consolidate 从最新对话中抽取长期有效的用户事实/偏好，
// 与现有记忆比对后执行 ADD / UPDATE / DELETE / NOOP 合并。
func Consolidate(ctx context.Context, client *llm.Client, model string, store *Store, tenantID, userID, conversationSnippet, source string) (ConsolidateReport, error) {
	var report ConsolidateReport
	existing := store.List(tenantID, userID)

	var memBuf strings.Builder
	if len(existing) == 0 {
		memBuf.WriteString("（当前无历史长期记忆）")
	} else {
		for _, e := range existing {
			fmt.Fprintf(&memBuf, "- id=%s kind=%s content=%q\n", e.ID, e.Kind, e.Content)
		}
	}

	s := &schema.Schema{
		Type:     "object",
		Required: []string{"decisions"},
		Properties: map[string]*schema.Schema{
			"decisions": {
				Type: "array",
				Items: &schema.Schema{
					Type:     "object",
					Required: []string{"action"},
					Properties: map[string]*schema.Schema{
						"action":    {Type: "string", Enum: []any{"ADD", "UPDATE", "DELETE", "NOOP"}},
						"target_id": {Type: "string"},
						"kind":      {Type: "string", Enum: []any{"semantic", "episodic", "procedural"}},
						"content":   {Type: "string"},
						"reason":    {Type: "string"},
					},
				},
			},
		},
	}

	temp := 0.1
	res, err := schema.GenerateStructured[consolidationOutput](ctx, client, llm.Request{
		Model:       model,
		Temperature: &temp,
		Messages: []llm.Message{
			{
				Role: llm.RoleSystem,
				Content: "你是长期记忆管理员。根据【现有记忆】和【新对话】，输出需要执行的记忆维护操作：\n" +
					"- 新出现的稳定事实/偏好 -> ADD\n" +
					"- 与现有记忆矛盾或更新（如搬家、换工作、改偏好） -> UPDATE（必须填写 target_id）\n" +
					"- 用户明确要求忘记/删除 -> DELETE（必须填写 target_id）\n" +
					"- 临时寒暄、无长期价值或已存在且未变化 -> NOOP",
			},
			{
				Role:    llm.RoleUser,
				Content: fmt.Sprintf("【现有记忆】\n%s\n\n【新对话】\n%s", memBuf.String(), conversationSnippet),
			},
		},
	}, s, schema.StructuredOptions{
		MaxRepairs:        1,
		UseJSONObjectMode: true,
	})
	if err != nil {
		return report, err
	}

	for _, d := range res.Value.Decisions {
		switch d.Action {
		case ActionAdd:
			if strings.TrimSpace(d.Content) == "" {
				continue
			}
			store.Add(tenantID, userID, d.Kind, d.Content, source)
			report.Added++
		case ActionUpdate:
			if d.TargetID == "" || strings.TrimSpace(d.Content) == "" {
				continue
			}
			if _, ok := store.Update(tenantID, userID, d.TargetID, d.Content); ok {
				report.Updated++
			}
		case ActionDelete:
			if d.TargetID == "" {
				continue
			}
			if store.Delete(tenantID, userID, d.TargetID) {
				report.Deleted++
			}
		case ActionNoop:
			report.Noop++
		}
	}
	return report, nil
}
