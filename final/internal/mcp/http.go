package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ProtocolVersionLatest 对齐 MCP 2026-07-28 无状态 Streamable HTTP 规范。
const ProtocolVersionLatest = "2026-07-28"

// HTTPTransport 实现 MCP Streamable HTTP 传输层（对齐 2026-07-28，并向后兼容 2025-xx 会话头）：
//   - 每个 POST 携带 MCP-Protocol-Version、Mcp-Method 及适用的 Mcp-Name 路由头
//   - 在 body params._meta 中镜像 io.modelcontextprotocol/protocolVersion，防止 HeaderMismatch
//   - 兼容 application/json 与 text/event-stream 响应
type HTTPTransport struct {
	endpoint        string
	httpClient      *http.Client
	headers         map[string]string
	protocolVersion string

	sessionMu sync.RWMutex
	sessionID string
	nextID    atomic.Int64
}

// NewHTTPTransport 创建远程 Streamable HTTP MCP 传输层。
func NewHTTPTransport(endpoint string, httpClient *http.Client, headers map[string]string) *HTTPTransport {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	return &HTTPTransport{
		endpoint:        strings.TrimSpace(endpoint),
		httpClient:      httpClient,
		headers:         headers,
		protocolVersion: ProtocolVersionLatest,
	}
}

// WithProtocolVersion 覆盖发送的 MCP-Protocol-Version 请求头（例如兼容 2025-11-25）。
func (t *HTTPTransport) WithProtocolVersion(version string) *HTTPTransport {
	if v := strings.TrimSpace(version); v != "" {
		t.protocolVersion = v
	}
	return t
}

func (t *HTTPTransport) doPost(ctx context.Context, payload rpcRequest) (*http.Response, error) {
	// 按 MCP 2026-07-28 规范镜像 _meta.io.modelcontextprotocol/protocolVersion。
	if m, ok := payload.Params.(map[string]any); ok {
		cloned := make(map[string]any, len(m)+1)
		for k, v := range m {
			cloned[k] = v
		}
		meta, _ := cloned["_meta"].(map[string]any)
		metaClone := make(map[string]any, len(meta)+1)
		for k, v := range meta {
			metaClone[k] = v
		}
		if _, exists := metaClone["io.modelcontextprotocol/protocolVersion"]; !exists {
			metaClone["io.modelcontextprotocol/protocolVersion"] = t.protocolVersion
		}
		cloned["_meta"] = metaClone
		payload.Params = cloned
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", t.protocolVersion)
	if payload.Method != "" {
		req.Header.Set("Mcp-Method", payload.Method)
	}
	if name := extractMCPNameHeader(payload.Method, payload.Params); name != "" {
		req.Header.Set("Mcp-Name", encodeHeaderValue(name))
	}
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	// 仅在旧版服务端返回过 Mcp-Session-Id 时向后兼容透传。
	t.sessionMu.RLock()
	sid := t.sessionID
	t.sessionMu.RUnlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if gotSID := resp.Header.Get("Mcp-Session-Id"); gotSID != "" {
		t.sessionMu.Lock()
		t.sessionID = gotSID
		t.sessionMu.Unlock()
	}
	return resp, nil
}

func extractMCPNameHeader(method string, params any) string {
	switch method {
	case "tools/call", "prompts/get":
		if m, ok := params.(map[string]any); ok {
			if name, ok := m["name"].(string); ok {
				return name
			}
		}
	case "resources/read":
		if m, ok := params.(map[string]any); ok {
			if uri, ok := m["uri"].(string); ok {
				return uri
			}
		}
	}
	return ""
}

func encodeHeaderValue(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return "base64:" + base64.StdEncoding.EncodeToString([]byte(s))
		}
	}
	return s
}

// Send 发送 JSON-RPC 请求并解析 JSON 或 SSE 响应。
func (t *HTTPTransport) Send(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := t.nextID.Add(1)
	resp, err := t.doPost(ctx, rpcRequest{
		JSONRPC: RPCVersion,
		ID:      &id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("mcp http: status=%d body=%s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var rpcResp rpcResponse
	if strings.Contains(ct, "text/event-stream") {
		rpcResp, err = readSSEResponse(resp.Body, id)
		if err != nil {
			return nil, err
		}
	} else {
		if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
			return nil, fmt.Errorf("mcp http: decode json: %w", err)
		}
	}
	if rpcResp.Error != nil {
		return nil, rpcResp.Error
	}
	return rpcResp.Result, nil
}

// Notify 发送单向 JSON-RPC 通知。
func (t *HTTPTransport) Notify(ctx context.Context, method string, params any) error {
	resp, err := t.doPost(ctx, rpcRequest{
		JSONRPC: RPCVersion,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("mcp http notify: status=%d body=%s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

// Close 关闭传输层（Streamable HTTP 无本地子进程需要回收）。
func (t *HTTPTransport) Close() error { return nil }

func readSSEResponse(r io.Reader, expectedID int64) (rpcResponse, error) {
	reader := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if data != "" {
				var resp rpcResponse
				if jerr := json.Unmarshal([]byte(data), &resp); jerr == nil && resp.ID != nil && *resp.ID == expectedID {
					return resp, nil
				}
			}
		}
		if err != nil {
			return rpcResponse{}, fmt.Errorf("mcp http sse: response for id=%d not received: %w", expectedID, err)
		}
	}
}
