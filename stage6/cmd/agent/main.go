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

	"learn-agent-with-go/stage6/internal/agent"
	"learn-agent-with-go/stage6/internal/config"
	"learn-agent-with-go/stage6/internal/eval"
	"learn-agent-with-go/stage6/internal/llm"
	"learn-agent-with-go/stage6/internal/obs"
	"learn-agent-with-go/stage6/internal/server"
	"learn-agent-with-go/stage6/internal/tool"
)

func main() {
	mode := flag.String("mode", "eval", "运行模式：eval（跑三层评估基线） | serve（启动生产 HTTP/SSE 网关）")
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
		llm.WithRetryPolicy(llm.RetryPolicy{MaxRetries: cfg.MaxRetries, BaseDelay: cfg.RetryBaseDelay, MaxDelay: cfg.RetryMaxDelay}),
		llm.WithRateLimit(cfg.MaxConcurrent, cfg.RateLimitRPS),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch strings.ToLower(*mode) {
	case "serve":
		srv := server.New(server.Config{
			AuthToken: *authToken,
			Model:     cfg.Model,
		}, client, tracer, metrics, costs, logger)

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
		logger.Info("starting stage6 HTTP/SSE server", "addr", *addr, "model", cfg.Model, "provider", providerName)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fmt.Fprintf(os.Stderr, "server error: %v\n", err)
			os.Exit(1)
		}
	case "eval":
		runEval(ctx, client, cfg.Model, logger)
	default:
		fmt.Fprintf(os.Stderr, "未知模式 %q，可选: eval | serve\n", *mode)
		os.Exit(1)
	}
}

func runEval(ctx context.Context, client *llm.Client, model string, logger *slog.Logger) {
	reg := tool.NewRegistry()
	tool.RegisterBuiltinDemoTools(reg)
	exec := tool.NewExecutor(reg, 4, tool.WithLogging(logger), tool.WithTimeout(10*time.Second), tool.WithPanicRecover(logger))

	ag := agent.New(client, reg, exec, agent.Config{
		Model:        model,
		SystemPrompt: "你是一个严谨的 Go AI Agent 助手。需要计算或查天气时必须调用工具。",
		MaxSteps:     5,
	})

	cases := []eval.EvalCase{
		{ID: "calc-basic", Input: "请计算 (15 + 5) * 3 的结果。", ExpectedTools: []string{"calculator"}, MustContain: []string{"60"}},
		{ID: "weather-bj", Input: "北京今天的模拟天气怎么样？", ExpectedTools: []string{"mock_weather"}, MustContain: []string{"北京"}},
	}

	report, err := eval.Run(ctx, cases, func(c context.Context, input string) (agent.RunResult, error) {
		return ag.Run(c, input)
	}, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "eval failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("=== Eval Report ===\npassed=%d/%d (%.1f%%) avg_steps=%.2f total_tokens=%d\n",
		report.Passed, report.Total, report.PassRate*100, report.AvgSteps, report.TotalTokens)
	for _, cr := range report.Cases {
		fmt.Printf("- [%v] %s steps=%d tools=%v l1_err=%v l2_err=%v\n",
			cr.Passed, cr.CaseID, cr.Steps, cr.CalledTools, cr.L1Errors, cr.L2Errors)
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
