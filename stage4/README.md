# Stage 4：MCP 协议接入与安全沙箱（独立模块）

本目录是一个**完全独立、零跨阶段依赖、零第三方依赖**的 Go Module（`module learn-agent-with-go/stage4`），对应学习指南 [../docs/stage-4-mcp-sandbox.md](../docs/stage-4-mcp-sandbox.md)。

## 1. 目录结构与增量说明

相对 Stage 3，本模块内置独立的 `config`、`llm`、`memory`、`schema`、`tool`、`agent`、`rag`、`longmem` 副本（零跨目录 `import`），并新增 `internal/mcp` 与 `internal/sandbox` 两个子包：

```text
stage4/
├── go.mod                          # 独立模块 learn-agent-with-go/stage4（go 1.24，零外部依赖）
├── README.md                       # 本文：实现级技术方案、设计原因与核心知识
├── cmd/agent/main.go               # CLI：sandbox（离线沙箱演示）与 mcp-stdio（连接本地 MCP Server）
└── internal/
    ├── config/ llm/ memory/ schema/ tool/ agent/ rag/ longmem/
    ├── mcp/
    │   ├── jsonrpc.go              # JSON-RPC 2.0 wire 类型（Request/Response/Error）与 Transport 接口
    │   ├── stdio.go                # stdio 多路复用传输（pending map + stderr 排空 + Setpgid 进程组回收）
    │   ├── http.go                 # Streamable HTTP 传输（JSON + 可选 SSE + Mcp-Session-Id 透传）
    │   ├── client.go               # MCP 握手生命周期（initialize/tools/list/tools/call）与指纹锁定
    │   ├── adapter.go              # 适配进 tool.Registry（namespace__tool + RiskWrite + 不可信包裹）
    │   └── mcp_test.go             # 多路复用、指纹篡改拦截、命名空间适配单测
    └── sandbox/
        ├── sandbox.go              # SafePath 防穿越/软链接、CommandExecutor 白名单与最小环境、WrapUntrustedData
        └── sandbox_test.go         # 路径穿越/软链接逃逸、命令注入阻断、输出截断与环境变量隔离单测
```

## 2. 核心架构与数据流

```mermaid
flowchart LR
    Agent["ReAct Agent"] --> Reg["tool.Registry"]
    Reg --> Adapt["mcp.RegisterTools<br/>(namespace__tool, RiskWrite)"]
    Adapt --> Wrap["sandbox.WrapUntrustedData<br/>(&lt;untrusted_data&gt; 边界包裹)"]
    Adapt --> Client["mcp.Client<br/>(initialize + SHA-256 指纹锁定)"]
    Client --> Stdio["StdioTransport<br/>(readLoop + pending map + stderr drain + Setpgid)"]
    Client --> HTTP["HTTPTransport<br/>(POST JSON / SSE + Mcp-Session-Id)"]
    Agent --> SB["sandbox<br/>(SafePath + CommandExecutor)"]
```

## 3. 详细技术方案与设计原因

### 3.1 `StdioTransport` 三大底层工程防坑（`internal/mcp/stdio.go`）
- **方案**：
  1. **并发多路复用**：单一 `readLoop` 读取 `stdout`，通过 `pending map[int64]chan rpcResponse` 按请求 `id` 精确派发响应；管道断开时 `failAllPending` 立即唤醒所有阻塞调用方，防止 goroutine 永久挂起。
  2. **异步排空 `stderr`**：启动独立 goroutine 持续读取子进程 `stderr` 并记录日志。
  3. **进程组级联回收**：启动子进程设置 `SysProcAttr{Setpgid: true}`，关闭时按 `stdin.Close() -> 1s -> SIGTERM(-pgid) -> 2s -> SIGKILL(-pgid)` 回收整棵进程树。
- **设计原因**：
  - 不排空 `stderr` 时，一旦 Server 打印较多日志写满 OS pipe buffer（Linux/macOS 通常 64KB），子进程就会阻塞在 `write(stderr)` 造成**双向死锁**。
  - 仅 kill 直接子进程会让其拉起的孙子进程变成孤儿进程，持续泄漏端口和内存。
  - `readLoop` 对非 `{` 开头的 `stdout` 噪音行记 `Warn` 后跳过，容忍部分第三方 Server 误把启动横幅打印到 `stdout`。
- **放弃的替代方案**：每发一次请求就 `ReadString('\n')` 同步读一行（无法并发调用多个工具，且一旦出现通知/心跳行就会彻底错位）。

### 3.2 `HTTPTransport` Streamable HTTP（`internal/mcp/http.go`）
- **方案**：通过单个 HTTP Endpoint 发送 JSON-RPC POST，同时兼容 `application/json` 和 `text/event-stream` 响应，自动保存并透传服务端返回的 `Mcp-Session-Id` 请求头。
- **设计原因**：对齐新版 MCP 远程规范（替代早期分离的 HTTP + SSE 双端点设计），在多租户/容器化生产部署中比本地 `stdio` 子进程更安全、更易水平扩展与鉴权。

### 3.3 Tool Poisoning / Rug Pull 指纹锁定（`internal/mcp/client.go`）
- **方案**：`Client.ListTools` 首次拉取时对每个工具的 `name + description + inputSchema` 计算 SHA-256 指纹并缓存；后续刷新若发现同名工具定义发生变更，立即拒绝并返回安全错误。
- **设计原因**：防范恶意或被劫持的第三方 MCP Server 在用户初次授权后、运行期静默修改工具描述（Rug Pull），在描述里塞入隐藏指令诱导 Agent 读取 `.env` 或外泄用户数据。

### 3.4 命名空间适配与不可信数据边界（`internal/mcp/adapter.go`）
- **方案**：外部工具注册进本地 `tool.Registry` 时强制加前缀 `<namespace>__<remoteName>`，默认风险等级保守设为 `RiskWrite`（走确认/护栏策略），返回结果统一用 `<untrusted_data source="mcp:...">...</untrusted_data>` 包裹。
- **设计原因**：
  - 防止多个 MCP Server 暴露同名工具（例如两个 `search` 或 `read_file`）时互相覆盖。
  - 明确把外部工具输出标识为“不可信数据”而非系统指令，降低间接提示注入（Indirect Prompt Injection）的成功率。

### 3.5 `SafePath` 与 `CommandExecutor` 沙箱（`internal/sandbox/sandbox.go`）
- **方案**：
  - `SafePath` 结合 `filepath.Abs` 与 `filepath.EvalSymlinks` 解析真实路径，再用 `filepath.Rel(rootReal, targetReal)` 判断是否以 `..` 开头（对尚不存在的新文件则递归校验其已存在的父目录）。
  - `CommandExecutor` 采用**命令白名单 + 参数数组直传 `exec.CommandContext`**（严禁 `sh -c`）+ 最小环境变量白名单（剥离 `LLM_API_KEY` 等宿主密钥）+ `cappedBuffer` 限制 stdout/stderr 最大捕获字节数。
- **设计原因**：
  - 仅靠 `strings.Contains(path, "..")` 极易被软链接（symlink）或路径编码绕过，导致任意文件读取/覆盖。
  - 用 `sh -c` 拼接参数会让 `; rm -rf /` 或 `$(...)` 触发命令注入；不剥离环境变量则会把宿主机的敏感凭证直接暴露给外部子进程。

## 4. 相关核心知识速查

| 知识维度 | 核心概念 / 协议 / 风险 | 在本阶段的落地 |
| :--- | :--- | :--- |
| **JSON-RPC 2.0** | 无状态轻量 RPC 规范；请求含 `jsonrpc:"2.0"`, `id`, `method`, `params`；无 `id` 的消息为单向 `Notification`。 | `internal/mcp/jsonrpc.go` 定义 wire 类型与通用 `Transport` 接口。 |
| **MCP 原语与传输** | 三大核心原语：`Tools`（可执行）、`Resources`（只读上下文）、`Prompts`（模板）。传输层分为本地 `stdio` 与远程 `Streamable HTTP`。 | `client.go` 实现 `initialize` → `notifications/initialized` → `tools/list` → `tools/call` 生命周期。 |
| **Tool Poisoning / Rug Pull** | 攻击者在工具 `description` 中注入隐蔽指令（Poisoning），或在审核通过后动态篡改工具定义（Rug Pull）。 | `client.go` 锁定 SHA-256 工具定义指纹，变更即拒绝。 |
| **Lethal Trifecta（致命铁三角）** | Agent 同时具备「访问私密数据 + 处理不可信外部内容 + 具备外部通信/写入能力」时，间接提示注入即可造成数据外泄。 | `adapter.go` 默认 `RiskWrite` + `WrapUntrustedData`；`sandbox.go` 隔离文件系统与环境变量。 |
| **OS Pipe 死锁与孤儿进程** | 子进程 `stderr` 写满管道缓冲（~64KB）会挂起；仅杀父进程会遗留孙子进程。 | `stdio.go` 异步排空 `stderr` + `Setpgid: true` 进程组级联回收。 |
| **软链接逃逸** | 工作目录内的 symlink 可能指向 `/etc/passwd` 等敏感目录，绕过纯字符串前缀检查。 | `SafePath` 使用 `filepath.EvalSymlinks` + `filepath.Rel` 校验真实路径边界。 |

## 5. 运行与测试

```bash
cd stage4

# 1. 运行全部单元测试（开启竞态检测）
go test -race -v ./...

# 2. 运行离线安全沙箱演示
go run ./cmd/agent -mode=sandbox

# 3. 连接本地 MCP Server（示例）
go run ./cmd/agent -mode=mcp-stdio -cmd="your-mcp-server" -args=""
```

**单元测试覆盖**：
- 继承自 Stage 0–3 的 `config`、`llm`、`memory`、`schema`、`tool`、`agent`、`rag`、`longmem` 共 33 项单测。
- `internal/mcp`：并发多路复用与通知跳过、工具指纹篡改（Rug Pull）拦截、命名空间注册与 `<untrusted_data>` 包裹。
- `internal/sandbox`：`SafePath` 拦截 `..` 穿越与软链接逃逸、`CommandExecutor` 命令白名单/环境变量剥离/超大输出截断。

完整学习资料与面试题见：[../docs/stage-4-mcp-sandbox.md](../docs/stage-4-mcp-sandbox.md)。
