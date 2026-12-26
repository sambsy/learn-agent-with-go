# Final 模块第三方库说明

`final/` 使用了 7 个常见的 Go 开源依赖，Go 版本为 1.27.5。下面说明每个库的版本、替换了哪里的手写实现，以及为什么替换。

## 1. 依赖清单

| 序号 | 模块 | 版本 | 使用位置 | 用途 | 许可证 |
| :--- | :--- | :--- | :--- | :--- | :--- |
| 1 | `github.com/joho/godotenv` | `v1.5.1` | `internal/config/config.go` | `.env` 解析，支持转义、多行和变量展开 | MIT |
| 2 | `golang.org/x/time` (`rate`) | `v0.16.0` | `internal/llm/retry.go` | 令牌桶限流 | BSD-3-Clause |
| 3 | `github.com/santhosh-tekuri/jsonschema/v5` | `v5.3.1` | `internal/schema/schema.go` | 完整 JSON Schema 校验 | Apache-2.0 |
| 4 | `golang.org/x/sync` (`errgroup`) | `v0.25.0` | `internal/rag/pipeline.go` | 带并发上限的结构化并发 | BSD-3-Clause |
| 5 | `github.com/prometheus/client_golang` + `common` | `v1.25.0` / `v0.72.0` | `internal/obs/metrics.go`、`internal/server/server.go` | Prometheus 指标和 HTTP 处理器 | Apache-2.0 |
| 6 | `go.opentelemetry.io/otel` + `sdk` + `trace` | `v1.48.0` | `internal/obs/tracer.go` | OpenTelemetry SDK 和 TraceContext | Apache-2.0 |
| 7 | `github.com/google/uuid` | `v1.6.0` | `internal/server/server.go` | UUID 生成 | BSD-3-Clause |

## 2. 安装依赖

```bash
cd final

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

如果网络访问较慢，可以临时设置代理：`GOPROXY=https://goproxy.cn,direct`。

## 3. 各个库的替换说明

### 3.1 `github.com/joho/godotenv`

教学版 `LoadDotEnv` 按行拆分 `KEY=VALUE`，只处理简单的注释、`export ` 和首尾引号，不支持双引号里的 `\n`、多行内容、行内注释和变量引用。

`godotenv.Load` 支持这些语法，并且同样不会覆盖已经存在的系统环境变量。文件不存在时判断 `os.ErrNotExist` 后返回 `nil` 即可：

```go
func LoadDotEnv(path string) error {
    err := godotenv.Load(path)
    if err != nil && !errors.Is(err, os.ErrNotExist) {
        return fmt.Errorf("config: load dotenv %q: %w", path, err)
    }
    return nil
}
```

### 3.2 `golang.org/x/time/rate`

教学版的 `rateLimiter` 用互斥锁和 `nextTime` 实现固定间隔排队，短时突发请求也要严格依次等待；请求取消后还要手动处理预约时间。

换成 `rate.NewLimiter(rate.Limit(rps), burst)` 后，可以通过 `Wait(ctx)` 等待令牌，支持 Burst；context 取消时会归还未使用的预约。最大并发仍然由 `sem chan struct{}` 控制：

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

### 3.3 `github.com/santhosh-tekuri/jsonschema/v5`

教学版只实现了 JSON Schema 的一个子集，包括 `type`、`properties`、`required`、`additionalProperties`、`enum`、数值和长度范围，不支持 `oneOf` / `anyOf` / `allOf`、`$ref`、`pattern`、`format`、`uniqueItems` 等。

`jsonschema/v5` 支持 Draft 4/6/7/2019-09/2020-12，错误信息会包含路径，比如 `/items/2/email`，可以直接作为修复循环的输入。

`StripCodeFence`、`DisallowUnknownFields()` 和 `finish_reason == length` 直接报错这些 Agent 层面的处理仍然保留，库只负责 Schema 校验。

### 3.4 `golang.org/x/sync/errgroup`

教学版在 `internal/rag/pipeline.go` 里手动维护 `sync.WaitGroup`、错误锁、首个错误和批次 channel；`internal/workflow/graph.go` 也手动管理同一 Superstep 的等待。

RAG 摄取使用 `errgroup.WithContext` 和 `SetLimit(workers)` 后，任意 worker 出错会取消同组 context，避免继续消耗剩余批次的 Embedding 请求。

工作流图引擎的情况不同：节点返回 `*InterruptError` 是正常的挂起信号，不是失败。所以在图引擎里如果使用 `errgroup`，需要把 `InterruptError` 写入对应的 `outcomes[i]` 后返回 `nil`，不能让它取消其他并行分支。

### 3.5 `github.com/prometheus/client_golang`

教学版用 `map[string]int64` 和 `fmt.Sprintf` 拼接文本指标，没有直方图，也缺少标签值转义和运行时指标。

改为独立 `prometheus.NewRegistry()`（每个测试创建自己的 Registry，避免重复注册冲突），使用 `CounterVec`、`GaugeVec`、`HistogramVec` 记录计数、状态和 TTFT/步数耗时，通过 `promhttp.HandlerFor` 暴露 `/metrics`。

### 3.6 `go.opentelemetry.io/otel`

教学版用 `context.WithValue` 和内存切片模拟 Span，无法通过 W3C Trace Context 在 HTTP 服务间传播，也不能直接导出到 Jaeger、Tempo、Langfuse 等后端。

`final/` 保留了自己的 PII 脱敏逻辑和 `gen_ai.*` 属性常量，底层换成官方 `sdktrace.NewTracerProvider` 和 `otel.Tracer`。生产环境挂上 OTLP Exporter 即可；测试里可以用内存 Exporter 检查 Span。

### 3.7 `github.com/google/uuid`

教学版用自定义 `randomHex` 和时间戳拼接生成文档 ID，高并发或多实例下可能冲突。

改用 `uuid.NewString()` 生成 UUIDv4。如果要把 UUID 当数据库主键，也可以考虑时间有序的 `uuid.NewV7()`。

## 4. 没有引入的库

- Web 框架（Gin / Echo / Fiber）：Go 1.22+ 的 `net/http.ServeMux` 已经支持方法和路径参数路由，这个服务的接口不多，标准库够用。
- 第三方 Agent 框架（Eino / LangChainGo）：这个项目本身就是为了理解 ReAct、上下文裁剪、RRF 和 Checkpoint 的实现，保留自研核心代码更便于阅读和修改。
- 持久化相关依赖：上线需要持久化时再引入，比如 `pgx` + `pgvector-go` 替换向量库和 CheckpointStore，`go-redis` 做分布式限流和会话缓存。
