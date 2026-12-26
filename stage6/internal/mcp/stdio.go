package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// StdioTransport 实现基于换行分帧的 JSON-RPC 2.0 stdio 传输层。
// 关键工程设计：
// 1. 单一 readLoop goroutine 读取 stdout，配合 pending map[id]chan 实现并发请求多路复用；
// 2. 启动独立 stderr drain goroutine，防止写满 OS 64KB pipe buffer 导致子进程死锁；
// 3. 启动子进程时设置 Setpgid: true，关闭时回收整个进程组避免孙子进程变孤儿。
type StdioTransport struct {
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	cmd     *exec.Cmd
	logger  *slog.Logger
	writeMu sync.Mutex

	pendingMu sync.Mutex
	pending   map[int64]chan rpcResponse
	nextID    atomic.Int64

	closed    atomic.Bool
	closeOnce sync.Once
	done      chan struct{}
}

// NewStdioProcess 启动本地 MCP Server 子进程并建立 stdio JSON-RPC 通信。
// 严禁通过 `sh -c` 拼接命令行；参数以数组形式安全传递，且环境仅保留白名单变量。
func NewStdioProcess(ctx context.Context, command string, args []string, env []string, logger *slog.Logger) (*StdioTransport, error) {
	if logger == nil {
		logger = slog.Default()
	}
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if len(env) > 0 {
		cmd.Env = env
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp stdio: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp stdio: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp stdio: stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("mcp stdio: start %q: %w", command, err)
	}

	// 必须异步排空 stderr，否则写满 OS 管道缓冲区（通常 64KB）会导致子进程彻底卡死。
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			logger.Debug("mcp server stderr", "cmd", command, "line", sc.Text())
		}
	}()

	t := &StdioTransport{
		stdin:   stdin,
		stdout:  stdout,
		cmd:     cmd,
		logger:  logger,
		pending: make(map[int64]chan rpcResponse),
		done:    make(chan struct{}),
	}
	go t.readLoop()
	return t, nil
}

// NewPipeTransport 用于单元测试或内存对接：从 r 读取响应，向 w 写入请求。
func NewPipeTransport(r io.ReadCloser, w io.WriteCloser, logger *slog.Logger) *StdioTransport {
	if logger == nil {
		logger = slog.Default()
	}
	t := &StdioTransport{
		stdin:   w,
		stdout:  r,
		logger:  logger,
		pending: make(map[int64]chan rpcResponse),
		done:    make(chan struct{}),
	}
	go t.readLoop()
	return t
}

func (t *StdioTransport) readLoop() {
	defer close(t.done)
	defer t.failAllPending(errors.New("mcp stdio: connection closed"))

	// 使用 bufio.Reader 而非 bufio.Scanner，规避 64KB 单行上限。
	reader := bufio.NewReaderSize(t.stdout, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			// 容错：跳过第三方 Server 误打印到 stdout 的非 JSON 噪音行。
			if !strings.HasPrefix(trimmed, "{") {
				t.logger.Warn("mcp stdio: ignoring non-json stdout line", "line", trimmed)
			} else {
				var resp rpcResponse
				if jerr := json.Unmarshal([]byte(trimmed), &resp); jerr == nil && resp.ID != nil {
					t.pendingMu.Lock()
					ch, ok := t.pending[*resp.ID]
					if ok {
						delete(t.pending, *resp.ID)
					}
					t.pendingMu.Unlock()
					if ok {
						ch <- resp
					}
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (t *StdioTransport) failAllPending(err error) {
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	for id, ch := range t.pending {
		ch <- rpcResponse{
			JSONRPC: RPCVersion,
			ID:      &id,
			Error:   &RPCError{Code: -32000, Message: err.Error()},
		}
		delete(t.pending, id)
	}
}

func (t *StdioTransport) writeFrame(payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	_, err = t.stdin.Write(b)
	return err
}

// Send 发送带递增 ID 的 JSON-RPC 请求并等待对应响应（支持多路并发）。
func (t *StdioTransport) Send(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if t.closed.Load() {
		return nil, errors.New("mcp stdio: transport closed")
	}
	id := t.nextID.Add(1)
	ch := make(chan rpcResponse, 1)

	t.pendingMu.Lock()
	t.pending[id] = ch
	t.pendingMu.Unlock()

	if err := t.writeFrame(rpcRequest{
		JSONRPC: RPCVersion,
		ID:      &id,
		Method:  method,
		Params:  params,
	}); err != nil {
		t.pendingMu.Lock()
		delete(t.pending, id)
		t.pendingMu.Unlock()
		return nil, fmt.Errorf("mcp stdio: write %s: %w", method, err)
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		t.pendingMu.Lock()
		delete(t.pending, id)
		t.pendingMu.Unlock()
		return nil, ctx.Err()
	}
}

// Notify 发送无 ID 的单向 JSON-RPC 通知。
func (t *StdioTransport) Notify(_ context.Context, method string, params any) error {
	if t.closed.Load() {
		return errors.New("mcp stdio: transport closed")
	}
	return t.writeFrame(rpcRequest{
		JSONRPC: RPCVersion,
		Method:  method,
		Params:  params,
	})
}

// Close 优雅回收子进程组：关闭 stdin -> 短暂等待 -> SIGTERM -> SIGKILL。
func (t *StdioTransport) Close() error {
	var closeErr error
	t.closeOnce.Do(func() {
		t.closed.Store(true)
		_ = t.stdin.Close()

		if t.cmd == nil || t.cmd.Process == nil {
			_ = t.stdout.Close()
			<-t.done
			return
		}

		waitCh := make(chan error, 1)
		go func() {
			waitCh <- t.cmd.Wait()
		}()

		select {
		case closeErr = <-waitCh:
		case <-time.After(1 * time.Second):
			_ = syscall.Kill(-t.cmd.Process.Pid, syscall.SIGTERM)
			select {
			case closeErr = <-waitCh:
			case <-time.After(2 * time.Second):
				_ = syscall.Kill(-t.cmd.Process.Pid, syscall.SIGKILL)
				closeErr = <-waitCh
			}
		}
		_ = t.stdout.Close()
		<-t.done
	})
	return closeErr
}
