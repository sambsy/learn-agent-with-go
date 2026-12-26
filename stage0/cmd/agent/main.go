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

	"learn-agent-with-go/stage0/internal/config"
	"learn-agent-with-go/stage0/internal/llm"
)

func main() {
	streamMode := flag.Bool("stream", true, "是否启用 SSE 流式输出")
	prompt := flag.String("prompt", "用三句话介绍什么是 AI Agent。", "发送给模型的测试提问")
	system := flag.String("system", "你是一个简洁、准确的 Go 与 AI 工程助手。", "System Prompt")
	flag.Parse()

	// 优先读取当前目录 .env，否则回退读取仓库根目录 ../.env（避免重复拷贝密钥）。
	_ = config.LoadDotEnv(".env")
	_ = config.LoadDotEnv("../.env")

	cfg, err := config.LoadFromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "加载配置失败: %v\n请在根目录 .env 或环境变量中配置 LLM_API_KEY（可参考 .env.example）。\n", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: parseLogLevel(cfg.LogLevel),
	}))
	slog.SetDefault(logger)

	providerName := "openai-compat"
	if strings.Contains(strings.ToLower(cfg.BaseURL), "deepseek.com") {
		providerName = "deepseek"
	}

	logger.Info("starting learn-agent-with-go stage0 client",
		"provider", providerName,
		"base_url", cfg.BaseURL,
		"model", cfg.Model,
		"api_key", cfg.MaskedAPIKey(),
		"stream", *streamMode,
	)

	provider := llm.NewOpenAIProvider(
		cfg.BaseURL,
		cfg.APIKey,
		cfg.Model,
		llm.WithProviderName(providerName),
		llm.WithResponseHeaderTimeout(cfg.ResponseHeaderTimeout),
	)
	client := llm.NewClient(
		provider,
		llm.WithLogger(logger),
		llm.WithRequestTimeout(cfg.RequestTimeout),
		llm.WithRetryPolicy(llm.RetryPolicy{
			MaxRetries: cfg.MaxRetries,
			BaseDelay:  cfg.RetryBaseDelay,
			MaxDelay:   cfg.RetryMaxDelay,
		}),
		llm.WithRateLimit(cfg.MaxConcurrent, cfg.RateLimitRPS),
	)

	// 捕获 Ctrl+C / SIGTERM，通过 context.Cancel 即刻中断底层 HTTP 流与重试等待。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	req := llm.Request{
		Model: cfg.Model,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: *system},
			{Role: llm.RoleUser, Content: *prompt},
		},
	}

	if *streamMode {
		for ev, err := range client.Stream(ctx, req) {
			if err != nil {
				fmt.Fprintf(os.Stderr, "\n[流式调用中断] %v\n", err)
				os.Exit(1)
			}
			switch ev.Type {
			case llm.StreamEventDelta:
				fmt.Print(ev.TextDelta)
			case llm.StreamEventDone:
				fmt.Printf("\n\n--- finish=%s ttft=%v latency=%v", ev.FinishReason, ev.TTFT, ev.Latency)
				if ev.Usage != nil {
					fmt.Printf(" tokens(p=%d,c=%d,t=%d)", ev.Usage.PromptTokens, ev.Usage.CompletionTokens, ev.Usage.TotalTokens)
				}
				fmt.Println(" ---")
			}
		}
		return
	}

	resp, err := client.Generate(ctx, req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "调用失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(resp.Message.Content)
	fmt.Printf("\n--- finish=%s latency=%v tokens(p=%d,c=%d,t=%d) ---\n",
		resp.FinishReason, resp.Latency, resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.Usage.TotalTokens)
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
