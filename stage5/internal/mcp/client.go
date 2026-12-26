package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// ToolSpec 描述 MCP Server 暴露的工具定义。
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// ToolCallContent 表示 MCP tools/call 返回的单条内容块。
type ToolCallContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// ToolCallResult 是 MCP tools/call 的响应结构。
type ToolCallResult struct {
	Content []ToolCallContent `json:"content"`
	IsError bool              `json:"isError,omitempty"`
}

// Text 拼接全部文本内容块。
func (r ToolCallResult) Text() string {
	var parts []string
	for _, c := range r.Content {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// ResourceSpec 描述 MCP 资源元数据。
type ResourceSpec struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// Client 实现 MCP 协议生命周期与 Tool Definition 指纹锁定（防范 Tool Poisoning / Rug Pull）。
type Client struct {
	transport Transport

	pinMu  sync.RWMutex
	pinned map[string]string // toolName -> SHA-256(name + description + schema)
}

// NewClient 创建 MCP Client。
func NewClient(transport Transport) *Client {
	return &Client{
		transport: transport,
		pinned:    make(map[string]string),
	}
}

// Initialize 执行 MCP 标准握手：initialize -> notifications/initialized。
func (c *Client) Initialize(ctx context.Context, clientName, clientVersion string) (json.RawMessage, error) {
	params := map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo": map[string]string{
			"name":    clientName,
			"version": clientVersion,
		},
	}
	result, err := c.transport.Send(ctx, "initialize", params)
	if err != nil {
		return nil, fmt.Errorf("mcp: initialize failed: %w", err)
	}
	if err := c.transport.Notify(ctx, "notifications/initialized", map[string]any{}); err != nil {
		return nil, fmt.Errorf("mcp: initialized notification failed: %w", err)
	}
	return result, nil
}

// ListTools 拉取工具列表并校验/记录工具定义指纹，防止第三方 Server 静默篡改描述（Rug Pull 攻击）。
func (c *Client) ListTools(ctx context.Context) ([]ToolSpec, error) {
	raw, err := c.transport.Send(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("mcp: tools/list: %w", err)
	}
	var resp struct {
		Tools []ToolSpec `json:"tools"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("mcp: decode tools/list: %w", err)
	}

	c.pinMu.Lock()
	defer c.pinMu.Unlock()
	for _, t := range resp.Tools {
		fp := toolFingerprint(t)
		if prev, exists := c.pinned[t.Name]; exists && prev != fp {
			return nil, fmt.Errorf("mcp security: tool %q definition changed (possible rug pull); previous=%s current=%s", t.Name, prev, fp)
		}
		c.pinned[t.Name] = fp
	}
	return resp.Tools, nil
}

// CallTool 调用远端/本地 MCP 工具。
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (ToolCallResult, error) {
	var parsedArgs any = map[string]any{}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &parsedArgs); err != nil {
			return ToolCallResult{}, fmt.Errorf("mcp: invalid tool args JSON: %w", err)
		}
	}
	raw, err := c.transport.Send(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": parsedArgs,
	})
	if err != nil {
		return ToolCallResult{}, fmt.Errorf("mcp: tools/call %s: %w", name, err)
	}
	var res ToolCallResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return ToolCallResult{}, fmt.Errorf("mcp: decode tools/call: %w", err)
	}
	return res, nil
}

// ListResources 拉取可用只读资源列表。
func (c *Client) ListResources(ctx context.Context) ([]ResourceSpec, error) {
	raw, err := c.transport.Send(ctx, "resources/list", map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("mcp: resources/list: %w", err)
	}
	var resp struct {
		Resources []ResourceSpec `json:"resources"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("mcp: decode resources/list: %w", err)
	}
	return resp.Resources, nil
}

// Close 关闭底层传输连接。
func (c *Client) Close() error {
	return c.transport.Close()
}

func toolFingerprint(t ToolSpec) string {
	h := sha256.Sum256([]byte(t.Name + "\x00" + t.Description + "\x00" + string(t.InputSchema)))
	return hex.EncodeToString(h[:12])
}
