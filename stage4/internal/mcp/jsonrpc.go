package mcp

import (
	"context"
	"encoding/json"
	"fmt"
)

// RPCVersion 遵循 JSON-RPC 2.0 规范（MCP 协议的数据层）。
const RPCVersion = "2.0"

// RPCError 描述 JSON-RPC 2.0 标准错误对象。
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"` // notification 无 ID
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// Transport 抽象 MCP 传输层（stdio 子进程 / Streamable HTTP）。
type Transport interface {
	Send(ctx context.Context, method string, params any) (json.RawMessage, error)
	Notify(ctx context.Context, method string, params any) error
	Close() error
}
