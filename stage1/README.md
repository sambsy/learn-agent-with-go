# Stage 1：上下文管理与结构化输出

对应学习指南：[../docs/stage-1-memory-structured.md](../docs/stage-1-memory-structured.md)

这是一个独立的 Go Module（`learn-agent-with-go/stage1`）。它内置了一份 `config` 和 `llm` 副本，不引用 stage0 目录，新增 `memory` 和 `schema` 两个包。

## 目录结构

```text
stage1/
├── go.mod                          # module learn-agent-with-go/stage1（go 1.27.5）
├── README.md
├── cmd/agent/main.go               # CLI：chat（多轮对话）和 struct（结构化输出）
└── internal/
    ├── config/                     # 配置加载与脱敏
    ├── llm/                        # 统一 LLM 客户端与 SSE
    ├── memory/
    │   ├── token.go                # TokenCounter 接口和启发式估算
    │   ├── session.go              # 线程安全的内存会话存储
    │   ├── assembler.go            # 预算分配、前缀排序、工具输出折叠、原子回合裁剪
    │   ├── summarizer.go           # 被裁掉旧回合的滚动摘要
    │   └── memory_test.go
    └── schema/
        ├── schema.go               # JSON Schema 校验、去代码围栏、泛型解析、修复循环
        └── schema_test.go
```

## 对话上下文组装

```mermaid
flowchart LR
    In["用户输入"] --> Store["InMemoryStore"]
    Sys["SystemPrompt"] --> Asm["ContextAssembler"]
    Sum["RollingSummary"] --> Asm
    Dyn["DynamicContext（如当前日期）"] --> Asm
    Store --> Asm
    Asm --> Group["按原子回合分组"]
    Group --> Compact["折叠旧工具输出"]
    Compact --> Window["从最新回合往前保留"]
    Window --> LLM["llm.Client.Stream"]
    Window -. "被挤出的旧回合" .-> Summarizer["SummarizeEvicted"]
```

### Token 估算

`internal/memory/token.go` 定义了 `TokenCounter` 接口，默认实现是比较保守的启发式估算：ASCII 字符、中文、空格和标点分别按不同密度计算。接口化的好处是以后可以换成真实 tokenizer，而不用改上下文组装代码。

### 会话存储

`InMemoryStore` 按 session ID 隔离。`Append`、`History`、`Replace` 都做深拷贝，避免调用方修改返回的切片或 map 时影响存储里的原始数据。并发访问用读写锁保护。

### 预算分配和排序

`ContextAssembler` 把上下文分成几个明确的槽位：系统提示词、滚动摘要、动态上下文、历史消息和输出预留。消息顺序保持为：

```text
SystemPrompt -> RollingSummary -> DynamicContext -> History
```

静态内容放前面，动态内容放后面，目的是让 Prompt Cache 的前缀尽量稳定。工具定义在导出时按名称排序，也是同一个原因。

### 原子回合与工具输出折叠

消息如果按单条裁剪，可能留下孤立的 `tool` 响应或丢掉对应的 `assistant(tool_calls)`。这里先把消息分成完整回合，再以回合为单位丢弃。

在丢弃历史之前，先尝试压缩旧回合里的工具输出。工具返回的 JSON 或网页内容通常很长，折叠这些内容比直接删用户消息更划算。

### 滚动摘要

被裁掉的回合会交给轻量模型生成摘要，和旧摘要合并后保存到 Store。摘要只会更新摘要槽位，不改变最近的历史回合。

## 结构化输出

```mermaid
flowchart LR
    Req["Request + Schema"] --> LLM["Client.Generate"]
    LLM --> Trunc{"finish_reason == length?"}
    Trunc -- 是 --> Fail["直接报错"]
    Trunc -- 否 --> Strip["去掉 Markdown 代码围栏"]
    Strip --> Val["Schema 校验 + 严格解码"]
    Val -- 通过 --> Custom{"业务校验通过?"}
    Custom -- 通过 --> Ok["返回 T"]
    Val -- 失败 --> Repair{"还有重试次数?"}
    Custom -- 失败 --> Repair
    Repair -- 是 --> Feed["回喂原输出和错误信息"] --> LLM
    Repair -- 否 --> Fail
```

### 校验与解析

`schema.go` 里有一个轻量的 JSON Schema 子集校验器，支持 `type`、`properties`、`required`、`additionalProperties`、`enum`、数值范围和字符串长度等。`StripCodeFence` 会去掉 ` ```json ` 包裹。

解析时使用 `json.Decoder.DisallowUnknownFields()`，并检查解码结束后是否还有多余内容，防止模型在 JSON 后面继续写解释文字。

### 修复循环

校验失败后，把模型原来的输出和具体校验错误一起发回去，让它重新生成。重试次数默认 1 到 2 次。如果 `finish_reason == "length"`，说明输出被 `max_tokens` 截断，重试大概率还是同样结果，所以直接报错，不进入修复循环。

### CLI 参数

- `-mode=chat`：多轮对话，支持上下文预算、输出预留和滚动摘要开关。
- `-mode=struct`：结构化输出演示，内部定义了一个学习计划结构体，展示校验和修复过程。
- 程序会从 `./.env` 或 `../.env` 读取模型配置。

## 运行与测试

```bash
cd stage1

go test -race -v ./...

# 多轮对话 + 预算裁剪 + 滚动摘要
go run ./cmd/agent -mode=chat -max-context=4096 -output-reserve=1024

# 结构化输出 + 校验 + 修复循环
go run ./cmd/agent -mode=struct -prompt="请帮我制定一个 3 天内上手 Go AI Agent 的多轮对话与结构化输出的学习计划。"
```

## 相关知识点

| 主题 | 说明 | 代码位置 |
| :--- | :--- | :--- |
| Token 预算 | 为输出、系统提示词、动态内容和安全余量分别留空间 | `memory/assembler.go` |
| 原子回合 | `assistant(tool_calls)` 和 `tool` 消息必须同进同出 | `memory/assembler.go` |
| 滚动摘要 | 把被挤出的旧回合压缩后保留在上下文中 | `memory/summarizer.go` |
| 前缀缓存 | 静态内容放前面，工具定义顺序固定 | `memory/assembler.go`、`tool` 定义导出 |
| Repair Loop | 失败时回喂具体错误，截断类错误不重试 | `schema/schema.go` |

完整概念和练习见：[../docs/stage-1-memory-structured.md](../docs/stage-1-memory-structured.md)。
