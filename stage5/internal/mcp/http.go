package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// HTTPTransport 实现 MCP Streamable HTTP 传输层：
// 通过单个 HTTP Endpoint 发送 JSON-RPC POST，兼容直接返回 application/json 或按需升级为 text/event-stream。
type HTTPTransport struct {
	endpoint   string
	httpClient *http.Client
	headers    map[string]string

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
		endpoint:   strings.TrimSpace(endpoint),
		httpClient: httpClient,
		headers:    headers,
	}
}

func (t *HTTPTransport) doPost(ctx context.Context, payload rpcRequest) (*http.Response, error) {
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
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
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
