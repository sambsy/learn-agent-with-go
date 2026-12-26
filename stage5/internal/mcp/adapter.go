package mcp

import (
	"context"
	"encoding/json"
	"fmt"

	"learn-agent-with-go/stage5/internal/sandbox"
	"learn-agent-with-go/stage5/internal/tool"
)

// RegisterTools 将 MCP Server 暴露的工具适配进 tool.Registry。
// 使用 `<namespace>__<tool>` 命名空间前缀避免多个 MCP Server 工具重名冲突，
// 并将外部返回包裹为不可信数据边界（防御间接提示注入）。
func RegisterTools(ctx context.Context, reg *tool.Registry, client *Client, namespace string, risk tool.RiskLevel) (int, error) {
	specs, err := client.ListTools(ctx)
	if err != nil {
		return 0, err
	}
	if risk == "" {
		risk = tool.RiskWrite // 默认按保守风险等级对待外部 MCP 工具
	}

	count := 0
	for _, spec := range specs {
		remoteName := spec.Name
		localName := remoteName
		if namespace != "" {
			localName = namespace + "__" + remoteName
		}
		schema := spec.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		wrapped := tool.NewFuncTool(
			localName,
			spec.Description,
			schema,
			risk,
			func(callCtx context.Context, rawArgs json.RawMessage) tool.Result {
				res, callErr := client.CallTool(callCtx, remoteName, rawArgs)
				if callErr != nil {
					return tool.Result{Content: fmt.Sprintf("MCP 工具调用失败: %v", callErr), IsError: true}
				}
				return tool.Result{
					Content: sandbox.WrapUntrustedData("mcp:"+localName, res.Text()),
					IsError: res.IsError,
				}
			},
		)
		if err := reg.Register(wrapped); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}
