# Final 模块第三方开源库选型与重构指南

本文档记录 `final/` 生产服务模块已正式引入并完成重构的 **7 个行业标准 Go 开源依赖**（`go 1.26.0`），逐一说明其锁定版本、替换位置、相对手写标准库实现的优势、权衡与迁移细节。

## 1. 引入清单总览（已全部落盘并通过测试）

| 序号 | 模块路径 | 锁定版本 | 实际替换位置 | 解决的核心问题 | 许可证 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| 1 | `github.com/joho/godotenv` | `v1.5.1` | `internal/config/config.go` (`LoadDotEnv`) | `.env` 完整语法解析（转义、多行、变量展开、行内注释） | MIT |
| 2 | `golang.org/x/time` (`rate`) | `v0.16.0` | `internal/llm/retry.go` (`rateLimiter`) | 标准令牌桶限流（Burst 容忍、`Wait(ctx)` 取消归还预约） | BSD-3-Clause |
| 3 | `github.com/santhosh-tekuri/jsonschema/v5` | `v5.3.1` | `internal/schema/schema.go` (`Validate`) | 完整 JSON Schema Draft 4/6/7/2019-09/2020-12 校验 | Apache-2.0 |
| 4 | `golang.org/x/sync` (`errgroup`) | `v0.25.0` | `internal/rag/pipeline.go` (`Ingest`) | 结构化并发（`WithContext` 自动取消 + `SetLimit` 并发上限） | BSD-3-Clause |
| 5 | `github.com/prometheus/client_golang` + `common` | `v1.25.0` / `v0.72.0` | `internal/obs/metrics.go` + `internal/server/server.go` | 官方 Prometheus/OpenMetrics exposition、`promhttp` 处理器与标签转义 | Apache-2.0 |
| 6 | `go.opentelemetry.io/otel` + `sdk` + `trace` | `v1.48.0` | `internal/obs/tracer.go` (`Tracer` / `Span`) | 官方 OTel SDK、W3C TraceContext 传播与 OTLP 扩展能力 | Apache-2.0 |
| 7 | `github.com/google/uuid` | `v1.6.0` | `internal/server/server.go`（文档 ID） | RFC 4122 / 9562 标准 UUID 生成 | BSD-3-Clause |

## 2. 一键拉取依赖（本地终端执行）

```bash
cd final   # 从仓库根目录 learn-agent-with-go/ 进入

go get \
  github.com/google/uuid \
  github.com/joho/godotenv \
  github.com/prometheus/client_golang/prometheus \
  github.com/prometheus/client_golang/prometheus/promhttp \
  go.opentelemetry.io/otel \
  go.opentelemetry.io/otel/trace \
  go.opentelemetry.io/otel/sdk/trace \
  golang.org/x/time/rate \
  golang.org/x/sync/errgroup \
  github.com/santhosh-tekuri/jsonschema/v5
```

若处于国内网络环境，可先临时指定镜像代理：`GOPROXY=https://goproxy.cn,direct`。

## 3. 各第三方库详细介绍与优化方案

### 3.1 `github.com/joho/godotenv` — `.env` 环境变量加载
- **原手写实现（重构前）**：`internal/config/config.go` 中的 `LoadDotEnv(path string)` 按 `\n` 逐行拆分，仅处理了简单的 `export `、注释行和首尾成对引号。
- **存在局限**：不支持双引号内 `\n`/`\"` 转义、多行私钥/证书、行内注释（`KEY=val # comment`）以及 `$VAR` 变量引用。
- **引入收益**：`godotenv.Load(path)` 同样遵循“**不覆盖已存在系统环境变量**”的 12-Factor 原则；文件不存在时只需判 `errors.Is(err, os.ErrNotExist)` 返回 `nil` 即可。
- **迁移方式**：
  ```go
  func LoadDotEnv(path string) error {
      err := godotenv.Load(path)
      if err != nil && !errors.Is(err, os.ErrNotExist) {
          return fmt.Errorf("config: load dotenv %q: %w", path, err)
      }
      return nil
  }
  ```

### 3.2 `golang.org/x/time/rate` — 令牌桶限流器
- **原手写实现（重构前）**：`internal/llm/retry.go` 中的 `rateLimiter` 使用 `sync.Mutex` + `nextTime` 实现固定间隔限流（严格匀速排队）。
- **存在局限**：无法容忍合法的短时突发请求（Burst）；遇到取消时依赖手动回收并发槽位与 `nextTime` 计算，高并发下 `nextTime` 不会在调用方取消后自动回退。
- **引入收益**：Go 官方维护的令牌桶实现，原生支持 `rate.NewLimiter(rate.Limit(rps), burst)`、`limiter.Wait(ctx)`；被 `ctx` 取消时会归还未使用预约（Reservation），避免后续请求白白多等。
- **迁移方式**：保留 `sem chan struct{}` 控制最大并发槽位，把 `interval` + `nextTime` 逻辑替换为 `*rate.Limiter`：
  ```go
  if l.rps != nil {
      if err := l.rps.Wait(ctx); err != nil {
          if l.sem != nil {
              <-l.sem
          }
          return nil, err
      }
  }
  ```

### 3.3 `github.com/santhosh-tekuri/jsonschema/v5` — 完整 JSON Schema 校验器
- **原手写实现（重构前）**：`internal/schema/schema.go` 手写了基础子集校验（`type`、`properties`、`required`、`additionalProperties`、`enum`、数值与长度边界）。
- **存在局限**：不支持 `oneOf`/`anyOf`/`allOf`、`$ref`/`$defs`、`pattern` 正则、`format`（`email`/`uri`/`date-time`）、`uniqueItems` 等复杂结构，且难以覆盖全部 Draft 2020-12 边界。
- **引入收益**：纯 Go 实现、零额外重依赖，完整兼容 JSON Schema Draft 4/6/7/2019-09/2020-12，报错路径（如 `/items/2/email`）更精确，能直接喂回 Repair Loop 提高 LLM 自修复成功率。
- **保留不变**：`StripCodeFence`、`DisallowUnknownFields()` 严格解码与 `finish_reason == length` 立即报错不重试等 Agent 专属护栏继续保留。

### 3.4 `golang.org/x/sync/errgroup` — 结构化并发编排
- **原手写实现（重构前）**：
  - `internal/rag/pipeline.go` 手动维护 `sync.WaitGroup` + `errMu` + `firstEr` + `batchCh`。
  - `internal/workflow/graph.go` 在同一 Superstep 内手动管理 `sync.WaitGroup` 与 `outcomes` 切片。
- **引入收益**：`g, gctx := errgroup.WithContext(ctx)` 配合 `g.SetLimit(workers)`，代码量减少约 40%，任意 worker 出错时自动取消同组 `gctx`（避免无效消耗剩余批量的 Embedding API 配额），并自动安全返回首个错误。
- **注意**：`workflow.StateGraph` 中节点可能返回 `*InterruptError`（属于正常挂起信号而非失败），因此在图引擎内若使用 `errgroup`，应把 `InterruptError` 写入对应 `outcomes[i]` 后返回 `nil`，避免误取消同 Superstep 的其他并行分支。

### 3.5 `github.com/prometheus/client_golang` — 官方 Prometheus 指标库
- **原手写实现（重构前）**：`internal/obs/metrics.go` 用 `map[string]int64` + `fmt.Sprintf` 拼接指标文本。
- **存在局限**：缺乏 Histogram（无法统计 TTFT/端到端延迟 P50/P95/P99 分位数）；手动拼字符串存在标签值特殊字符转义风险；不包含 Go GC/Goroutine/Heap 运行时指标。
- **引入收益**：使用独立 `prometheus.NewRegistry()`（避免全局默认 Registry 在单元测试中重复注册 panic），配合 `CounterVec`、`GaugeVec`、`HistogramVec`（记录 TTFT 与 Step 耗时）以及 `promhttp.HandlerFor(reg, promhttp.HandlerOpts{})`，开箱即用支持 OpenMetrics 协商与 Gzip 压缩。

### 3.6 `go.opentelemetry.io/otel` + `go.opentelemetry.io/otel/sdk/trace` — 官方 OpenTelemetry SDK
- **原手写实现（重构前）**：`internal/obs/tracer.go` 使用 `context.WithValue` 与内存切片模拟父子 `Span`。
- **存在局限**：不支持 W3C Trace Context（`traceparent` / `tracestate`）跨 HTTP 服务透传，也无法直接对接 Jaeger、Tempo、Langfuse 等 OTLP 后端。
- **引入收益**：保留本模块的 `RedactPII` 脱敏封装与 `gen_ai.*` 语义约定常量，底层切换为官方 `sdktrace.NewTracerProvider(...)` + `otel.Tracer("learn-agent-with-go-final")`。生产环境只需挂载 `otlptracehttp` Exporter 即可直连观测平台，测试环境挂载 `tracetest.NewInMemoryExporter()` 即可离线断言 Span。

### 3.7 `github.com/google/uuid` — 标准 UUID 生成
- **原手写实现（重构前）**：`internal/obs/tracer.go` 中自定义 `randomHex(n)`，以及 `internal/server/server.go` 中使用 `fmt.Sprintf("doc-%d-%d", time.Now().UnixNano(), i)` 生成文档 ID。
- **存在局限**：时间戳 + 序号在多实例/高并发下存在潜在冲突，且不符合标准 UUID 格式。
- **引入收益**：`uuid.NewString()`（UUIDv4）或 `uuid.NewV7()`（按时间有序，更适合作为数据库主键减少 B-Tree 页分裂）。

## 4. 选型克制原则（为什么没引入这些库）
- **暂不引入重型 Web 框架（Gin/Echo/Fiber）**：Go 1.22+ 标准库 `net/http.ServeMux` 已原生支持方法 + 路径参数路由（如 `GET /v1/sessions/{id}`），当前服务接口清晰、中间件仅鉴权与 Panic 恢复，无需额外抽象层。
- **暂不引入第三方 Agent 框架（Eino/LangChainGo）**：本项目的核心价值在于掌握 Agent 底层运行时（ReAct 循环、原子回合裁剪、混合检索 RRF、CAS Checkpoint），保留自研核心层更利于调试与演进。
- **按需扩展的下一批依赖**（上线持久化时再引入）：`github.com/jackc/pgx/v5` + `pgvector-go`（替换内存向量库与 CheckpointStore）、`github.com/redis/go-redis/v9`（分布式限流与会话缓存）。
