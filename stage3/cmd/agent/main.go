package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"learn-agent-with-go/stage3/internal/agent"
	"learn-agent-with-go/stage3/internal/config"
	"learn-agent-with-go/stage3/internal/llm"
	"learn-agent-with-go/stage3/internal/longmem"
	"learn-agent-with-go/stage3/internal/rag"
	"learn-agent-with-go/stage3/internal/tool"
)

func main() {
	mode := flag.String("mode", "rag", "运行模式：rag（纯离线混合检索演示） | agent（Agentic RAG + ReAct + 长期记忆合并）")
	tenant := flag.String("tenant", "learn-agent-with-go", "服务端认证上下文中的 TenantID（演示隔离，不暴露给 LLM）")
	role := flag.String("role", "dev", "服务端认证上下文中的用户角色（dev | admin）")
	query := flag.String("query", "为什么 Hybrid Search 要用 RRF 而不是直接分数相加？", "查询问题")
	flag.Parse()

	// 1. 构建离线混合检索库（演示零外部依赖完整摄取流水线）
	embedder := rag.NewHashEmbedder(128)
	vecStore := rag.NewInMemoryVectorStore(embedder.ModelName(), embedder.Dimensions())
	kwStore := rag.NewBM25Store()
	pipeline := rag.NewPipeline(rag.NewRecursiveChunker(260, 40), embedder, vecStore, kwStore, 8, 2)

	stats, err := pipeline.Ingest(context.Background(), sampleDocs())
	if err != nil {
		fmt.Fprintf(os.Stderr, "知识库摄取失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("[Ingest] docs=%d chunks=%d indexed=%d skipped=%d\n", stats.Documents, stats.TotalChunks, stats.Indexed, stats.Skipped)

	retriever := rag.NewHybridRetriever(embedder, vecStore, kwStore, nil, rag.HybridConfig{
		CandidateK: 10,
		TopN:       3,
		RRFK:       60,
	})
	filter := rag.SearchFilter{
		TenantID:     *tenant,
		AllowedRoles: []string{*role},
	}

	if strings.ToLower(*mode) == "rag" {
		hits, err := retriever.Retrieve(context.Background(), *query, filter)
		if err != nil {
			fmt.Fprintf(os.Stderr, "检索失败: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("\n=== Hybrid Search (tenant=%s role=%s) ===\n%s\n", *tenant, *role, rag.FormatCitations(hits))
		return
	}

	// 2. Agentic RAG + 长期记忆合并模式（需 .env 中的 DeepSeek/OpenAI 配置）
	_ = config.LoadDotEnv(".env")
	_ = config.LoadDotEnv("../.env")
	cfg, err := config.LoadFromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "加载配置失败: %v\n请在根目录 .env 配置 LLM_API_KEY，或使用 -mode=rag 运行离线检索演示。\n", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: parseLogLevel(cfg.LogLevel)}))
	slog.SetDefault(logger)

	providerName := "openai-compat"
	if strings.Contains(strings.ToLower(cfg.BaseURL), "deepseek.com") {
		providerName = "deepseek"
	}
	provider := llm.NewOpenAIProvider(
		cfg.BaseURL, cfg.APIKey, cfg.Model,
		llm.WithProviderName(providerName),
		llm.WithResponseHeaderTimeout(cfg.ResponseHeaderTimeout),
	)
	client := llm.NewClient(provider,
		llm.WithLogger(logger),
		llm.WithRequestTimeout(cfg.RequestTimeout),
		llm.WithRetryPolicy(llm.RetryPolicy{MaxRetries: cfg.MaxRetries, BaseDelay: cfg.RetryBaseDelay, MaxDelay: cfg.RetryMaxDelay}),
	)

	memStore := longmem.NewStore()
	memStore.Add(*tenant, "u1", longmem.KindSemantic, "用户偏好使用 Golang 实现 AI Agent。", "seed")

	reg := tool.NewRegistry()
	tool.RegisterBuiltinDemoTools(reg)
	reg.MustRegister(tool.NewKnowledgeSearchTool(retriever, filter))

	exec := tool.NewExecutor(reg, 4,
		tool.WithLogging(logger),
		tool.WithTimeout(10*time.Second),
		tool.WithPanicRecover(logger),
		tool.WithTruncation(2500),
	)

	sysPrompt := "你是 learn-agent-with-go AI Agent 助手。遇到项目规范或知识库问题时，请调用 knowledge_search 工具，并在回答中保留引用 ID（如 [1]）。若未找到依据，请明确说明不要编造。\n\n" +
		longmem.FormatForContext(memStore.List(*tenant, "u1"))

	temp := 0.2
	ag := agent.New(client, reg, exec, agent.Config{
		Model:        cfg.Model,
		SystemPrompt: sysPrompt,
		MaxSteps:     5,
		Temperature:  &temp,
		OnEvent: func(ev agent.Event) {
			if ev.Kind != agent.EventFinalReply {
				fmt.Println(agent.FormatTraceLine(ev))
			}
		},
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	res, err := ag.Run(ctx, *query)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Agent 运行失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("\n=== 最终回答 ===\n%s\n\n[reason=%s steps=%d total_tokens=%d]\n",
		res.FinalAnswer, res.TerminationReason, res.Steps, res.TotalUsage.TotalTokens)

	// 演示对话后自动抽取/合并长期记忆
	convo := fmt.Sprintf("user: %s\nassistant: %s", *query, res.FinalAnswer)
	if rep, err := longmem.Consolidate(ctx, client, cfg.Model, memStore, *tenant, "u1", convo, "cli"); err == nil {
		fmt.Printf("[LongMem] added=%d updated=%d deleted=%d noop=%d total=%d\n",
			rep.Added, rep.Updated, rep.Deleted, rep.Noop, len(memStore.List(*tenant, "u1")))
	}
}

func sampleDocs() []rag.Document {
	return []rag.Document{
		{
			ID:       "arch-rrf",
			Title:    "learn-agent-with-go RAG 设计：Hybrid Search 与 RRF",
			TenantID: "learn-agent-with-go",
			Content:  "向量检索擅长语义同义匹配，但对专有名词、错误码（如 ERR-402）和版本号很弱；BM25 关键词检索恰好互补。由于余弦相似度与 BM25 分数量纲完全不同，直接相加容易被高方差分数主导。因此 learn-agent-with-go 采用 RRF（Reciprocal Rank Fusion）公式 1/(k+rank)，通常取 k=60，只依赖名次融合排序。",
		},
		{
			ID:       "arch-tenant",
			Title:    "learn-agent-with-go 安全红线：多租户 Pre-filtering",
			TenantID: "learn-agent-with-go",
			Content:  "RAG 检索必须在数据库/索引查询层强制执行 Pre-filtering（先按 TenantID 与 AllowedRoles 过滤，再打分取 Top-K）。绝对不能先把全库 Top-10 召回后再在内存中过滤权限，也绝不允许把 tenant_id 暴露给 LLM 作为工具参数填写。",
		},
		{
			ID:       "admin-secret",
			Title:    "内部管理员审计手册",
			TenantID: "learn-agent-with-go",
			Roles:    []string{"admin"},
			Content:  "仅限 admin 角色查阅：每月 1 号执行密钥轮换与异常调用审计。",
		},
		{
			ID:       "other-tenant",
			Title:    "外部租户私有文档",
			TenantID: "other_corp",
			Content:  "这是 other_corp 的私有数据，learn-agent-with-go 租户在任何情况下都不能检索到本条内容。",
		},
	}
}

func parseLogLevel(lvl string) slog.Level {
	switch strings.ToLower(lvl) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
