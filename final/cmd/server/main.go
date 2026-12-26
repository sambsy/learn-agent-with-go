package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"learn-agent-with-go/final/internal/agent"
	"learn-agent-with-go/final/internal/config"
	"learn-agent-with-go/final/internal/eval"
	"learn-agent-with-go/final/internal/llm"
	"learn-agent-with-go/final/internal/longmem"
	"learn-agent-with-go/final/internal/memory"
	"learn-agent-with-go/final/internal/obs"
	"learn-agent-with-go/final/internal/rag"
	"learn-agent-with-go/final/internal/server"
	"learn-agent-with-go/final/internal/tool"
	"learn-agent-with-go/final/internal/workflow"
)

func main() {
	mode := flag.String("mode", "serve", "运行模式：serve（启动整合 HTTP/SSE 服务） | eval（跑三层评估基线）")
	addr := flag.String("addr", ":8080", "serve 模式监听地址")
	authToken := flag.String("auth-token", "", "serve 模式可选 Bearer Auth Token")
	budgetUSD := flag.Float64("budget-usd", 1.0, "单租户成本预算上限（USD）")
	flag.Parse()

	_ = config.LoadDotEnv(".env")
	_ = config.LoadDotEnv("../.env")
	cfg, err := config.LoadFromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "加载配置失败: %v\n请在根目录 .env 配置 LLM_API_KEY。\n", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: parseLogLevel(cfg.LogLevel)}))
	slog.SetDefault(logger)

	providerName := "openai-compat"
	if strings.Contains(strings.ToLower(cfg.BaseURL), "deepseek.com") {
		providerName = "deepseek"
	}

	baseProvider := llm.NewOpenAIProvider(
		cfg.BaseURL, cfg.APIKey, cfg.Model,
		llm.WithProviderName(providerName),
		llm.WithResponseHeaderTimeout(cfg.ResponseHeaderTimeout),
	)
	tracer := obs.NewTracer()
	metrics := obs.NewMetricsRegistry()
	breaker := obs.NewCircuitBreaker(3, 30*time.Second)
	provider := obs.NewFallbackProvider(baseProvider, nil, breaker, metrics)
	costs := obs.NewCostTracker(map[string]obs.ModelPrice{
		"deepseek-flash": {InputPer1M: 0.30, CachedInput1M: 0.006, OutputPer1M: 1.20},
		"gpt-4o-mini":    {InputPer1M: 0.15, CachedInput1M: 0.075, OutputPer1M: 0.60},
	})
	costs.SetBudget("default", *budgetUSD)

	client := llm.NewClient(provider,
		llm.WithLogger(logger),
		llm.WithRequestTimeout(cfg.RequestTimeout),
		llm.WithRetryPolicy(llm.RetryPolicy{
			MaxRetries: cfg.MaxRetries,
			BaseDelay:  cfg.RetryBaseDelay,
			MaxDelay:   cfg.RetryMaxDelay,
		}),
		llm.WithRateLimit(cfg.MaxConcurrent, cfg.RateLimitRPS),
	)

	// 初始化 RAG 混合检索组件（零外部依赖，开箱即用）
	embedder := rag.NewHashEmbedder(128)
	vecStore := rag.NewInMemoryVectorStore(embedder.ModelName(), embedder.Dimensions())
	bm25Store := rag.NewBM25Store()
	pipeline := rag.NewPipeline(rag.NewRecursiveChunker(400, 80), embedder, vecStore, bm25Store, 16, 2)
	retriever := rag.NewHybridRetriever(embedder, vecStore, bm25Store, nil, rag.DefaultHybridConfig())

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 预置一条示例知识库文档，方便启动后直接体验 RAG 与 knowledge_search
	_, _ = pipeline.Ingest(ctx, []rag.Document{
		{
			ID:       "learn-agent-with-go-guide",
			TenantID: "default",
			Title:    "learn-agent-with-go 架构指南",
			Content:  "learn-agent-with-go 是一个纯 Go 标准库实现的多阶段 AI Agent 学习与生产服务框架，涵盖 LLM 流式客户端、上下文窗口管理、ReAct 工具循环、BM25+向量 RRF 混合检索、MCP 安全沙箱、Pregel 状态图工作流与 OTel 可观测性。",
		},
	})

	// 注册内置工具 + 服务端绑定租户过滤的 RAG 工具
	reg := tool.NewRegistry()
	tool.RegisterBuiltinDemoTools(reg)
	reg.MustRegister(tool.NewKnowledgeSearchTool(retriever, rag.SearchFilter{TenantID: "default"}))
	exec := tool.NewExecutor(reg, 4, tool.WithLogging(logger), tool.WithTimeout(10*time.Second), tool.WithPanicRecover(logger))

	switch strings.ToLower(*mode) {
	case "serve":
		sessions := memory.NewInMemoryStore()
		lm := longmem.NewStore()
		cpStore := workflow.NewInMemoryCheckpointStore()

		srv := server.New(server.Config{
			AuthToken:    *authToken,
			Model:        cfg.Model,
			ProviderName: providerName,
		}, server.Dependencies{
			Client:    client,
			Tracer:    tracer,
			Metrics:   metrics,
			Costs:     costs,
			Sessions:  sessions,
			LongMem:   lm,
			Pipeline:  pipeline,
			Retriever: retriever,
			Registry:  reg,
			Executor:  exec,
			Checkpts:  cpStore,
			Logger:    logger,
		})

		httpSrv := &http.Server{
			Addr:              *addr,
			Handler:           srv.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = httpSrv.Shutdown(shutCtx)
		}()

		logger.Info("starting learn-agent-with-go final service",
			"addr", *addr,
			"model", cfg.Model,
			"provider", providerName,
			"tools", len(reg.Definitions()),
		)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fmt.Fprintf(os.Stderr, "server error: %v\n", err)
			os.Exit(1)
		}

	case "eval":
		ag := agent.New(client, reg, exec, agent.Config{
			Model:        cfg.Model,
			SystemPrompt: "你是一个严谨的 Go AI Agent 助手。需要计算、查天气或查内部文档时必须调用工具。",
			MaxSteps:     5,
		})
		cases := []eval.EvalCase{
			{ID: "calc-basic", Input: "请计算 (15 + 5) * 3 的结果。", ExpectedTools: []string{"calculator"}, MustContain: []string{"60"}},
			{ID: "weather-bj", Input: "北京今天的模拟天气怎么样？", ExpectedTools: []string{"mock_weather"}, MustContain: []string{"北京"}},
			{ID: "rag-guide", Input: "learn-agent-with-go 的 RAG 使用了什么检索融合方法？", ExpectedTools: []string{"knowledge_search"}, MustContain: []string{"RRF"}},
		}
		report, err := eval.Run(ctx, cases, func(c context.Context, input string) (agent.RunResult, error) {
			return ag.Run(c, input)
		}, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "eval failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("=== learn-agent-with-go Final Eval Report ===\npassed=%d/%d (%.1f%%) avg_steps=%.2f total_tokens=%d\n",
			report.Passed, report.Total, report.PassRate*100, report.AvgSteps, report.TotalTokens)
		for _, cr := range report.Cases {
			fmt.Printf("- [%v] %s steps=%d tools=%v l1_err=%v l2_err=%v\n",
				cr.Passed, cr.CaseID, cr.Steps, cr.CalledTools, cr.L1Errors, cr.L2Errors)
		}

	default:
		fmt.Fprintf(os.Stderr, "未知模式 %q，可选: serve | eval\n", *mode)
		os.Exit(1)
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
