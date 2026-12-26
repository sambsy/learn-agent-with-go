# Stage 4：MCP 协议与安全沙箱

对应学习指南：[../docs/stage-4-mcp-sandbox.md](../docs/stage-4-mcp-sandbox.md)

独立的 Go Module（`learn-agent-with-go/stage4`）。在前一阶段的基础上新增 `mcp` 和 `sandbox` 两个包。

## 目录结构

```text
stage4/
├── go.mod
├── README.md
├── cmd/agent/main.go               # CLI：sandbox（离线演示）和 mcp-stdio（连接 MCP Server）
└── internal/
    ├── config/ llm/ memory/ schema/ tool/ agent/ rag/ longmem/
    ├── mcp/
    │   ├── jsonrpc.go              # JSON-RPC 2.0 类型和 Transport 接口
    │   ├── stdio.go                # stdio 传输：pending map、stderr 排空、进程组回收
    │   ├── http.go                 # Streamable HTTP 传输，支持 JSON 和 SSE 响应
    │   ├── client.go               # initialize / tools/list / tools/call 和指纹校验
    │   ├── adapter.go              # 适配到 tool.Registry，处理命名空间和不可信数据包装
    │   └── mcp_test.go
    └── sandbox/
        ├── sandbox.go              # SafePath、CommandExecutor、WrapUntrustedData
        └── sandbox_test.go
```

## 整体结构

```mermaid
flowchart LR
    Agent["ReAct Agent"] --> Reg["tool.Registry"]
    Reg --> Adapt["mcp.RegisterTools<br/>namespace__tool，RiskWrite"]
    Adapt --> Wrap["sandbox.WrapUntrustedData"]
    Adapt --> Client["mcp.Client<br/>initialize + 工具定义指纹"]
    Client --> Stdio["StdioTransport"]
    Client --> HTTP["HTTPTransport"]
    Agent --> SB["sandbox<br/>SafePath + CommandExecutor"]
```

## 实现说明

### stdio 传输

`StdioTransport` 启动子进程后，用一个 `readLoop` 持续读取 stdout，根据响应里的 `id` 把消息发给对应的等待者。等待表是 `pending map[int64]chan rpcResponse`，所以多个并发请求可以共用一条管道。管道断开时会唤醒所有等待中的调用，避免调用方一直挂住。

子进程的 stderr 由单独的 goroutine 持续读取并写日志。如果不排空 stderr，子进程日志一多把操作系统管道写满，就会阻塞在写入操作上，父子进程互相等待。

关闭时先关闭 stdin，等待一小段时间后向进程组发送 SIGTERM，再不行就 SIGKILL。启动时设置了 `SysProcAttr{Setpgid: true}`，所以信号发给整个进程组，子进程再拉起的孙子进程也能一起结束。

有些第三方 Server 会把启动信息打印到 stdout，`readLoop` 遇到不是 `{` 开头的行会记录警告并跳过。

### Streamable HTTP 传输

`HTTPTransport` 通过同一个 endpoint 发送 JSON-RPC POST。响应可能是 `application/json`，也可能是 `text/event-stream`，两种格式都支持。服务端返回的 `Mcp-Session-Id` 会保存下来，并在后续请求中带上。

### 工具定义指纹

`Client.ListTools` 第一次拉取时，对每个工具的 `name + description + inputSchema` 计算 SHA-256 并缓存。后面再次刷新时，如果同名工具的定义变了，就拒绝更新并返回错误。

这样可以防止 Rug Pull：工具第一次授权时看起来正常，之后被第三方 Server 悄悄替换成带隐藏指令的版本。

### 适配到工具注册表

远程工具注册时加上命名空间，名称变成 `<namespace>__<remoteName>`，避免多个 Server 暴露同名工具时互相覆盖。

外部工具默认风险等级设为 `RiskWrite`，会经过确认策略。工具返回的内容用 `<untrusted_data source="mcp:...">...</untrusted_data>` 包起来，明确告诉模型这是外部数据，不是系统指令。

### 路径沙箱

`SafePath` 先用 `filepath.Abs` 和 `filepath.EvalSymlinks` 得到真实路径，再用 `filepath.Rel(rootReal, targetReal)` 检查结果是否以 `..` 开头。如果目标文件还不存在，就递归检查它最近的已存在父目录。只检查字符串里有没有 `..` 不够，符号链接可以绕过。

### 命令执行沙箱

`CommandExecutor` 使用命令白名单，参数以切片形式传给 `exec.CommandContext`，不经过 `sh -c`。环境变量只保留白名单里的项，把 `LLM_API_KEY` 等敏感变量剥离。stdout 和 stderr 用 `cappedBuffer` 限制最大捕获量，防止子进程输出太多占用内存。

## 运行与测试

```bash
cd stage4

go test -race -v ./...

# 离线沙箱演示
go run ./cmd/agent -mode=sandbox

# 连接本地 MCP Server
go run ./cmd/agent -mode=mcp-stdio -cmd="your-mcp-server" -args=""
```

## 相关知识点

| 主题 | 说明 | 代码位置 |
| :--- | :--- | :--- |
| JSON-RPC 2.0 | 请求、响应和通知的消息格式 | `mcp/jsonrpc.go` |
| stdio 传输 | 多路复用、stderr 排空、进程组回收 | `mcp/stdio.go` |
| Streamable HTTP | 单 endpoint，JSON 或 SSE 响应 | `mcp/http.go` |
| 工具指纹 | 工具定义变化时拒绝刷新 | `mcp/client.go` |
| 不可信数据 | 外部内容用标签包裹，默认更高风险等级 | `mcp/adapter.go` |
| 路径沙箱 | 解析真实路径后检查目录边界 | `sandbox/sandbox.go` |
| 命令沙箱 | 白名单、参数数组、环境变量白名单、输出上限 | `sandbox/sandbox.go` |

完整概念和练习见：[../docs/stage-4-mcp-sandbox.md](../docs/stage-4-mcp-sandbox.md)。
