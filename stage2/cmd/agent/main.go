package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"learn-agent-with-go/stage2/internal/agent"
	"learn-agent-with-go/stage2/internal/config"
	"learn-agent-with-go/stage2/internal/llm"
	"learn-agent-with-go/stage2/internal/tool"
)

func main() {
	prompt := flag.String("prompt", "请帮我查一下北京和上海的天气，并计算 (12 + 6) * 2。", "用户任务目标")
	maxSteps := flag.Int("max-steps", 6, "ReAct 最大步数上限")
	autoApprove := flag.Bool("auto-approve", false, "是否自动批准 write/destructive 高风险工具")
	flag.Parse()

	_ = config.LoadDotEnv(".env")
	_ = config.LoadDotEnv("../.env")

	cfg, err := config.LoadFromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "加载配置失败: %v\n请在根目录 .env 或环境变量中配置 LLM_API_KEY。\n", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: parseLogLevel(cfg.LogLevel)}))
	slog.SetDefault(logger)

	providerName := "openai-compat"
	if strings.Contains(strings.ToLower(cfg.BaseURL), "deepseek.com") {
		providerName = "deepseek"
	}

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

	reg := tool.NewRegistry()
	tool.RegisterBuiltinDemoTools(reg)

	stdinReader := bufio.NewReader(os.Stdin)
	confirmHook := func(_ context.Context, req tool.CallRequest) (bool, string) {
		if *autoApprove {
			return true, "auto-approved"
		}
		fmt.Printf("\n[审批请求] 即将执行高风险工具 %s (risk=%s)\n参数: %s\n是否批准？[y/N]: ",
			req.Tool.Name(), req.Tool.RiskLevel(), string(req.Arguments))
		line, _ := stdinReader.ReadString('\n')
		ans := strings.ToLower(strings.TrimSpace(line))
		if ans == "y" || ans == "yes" {
			return true, "approved"
		}
		return false, "用户在终端拒绝执行"
	}

	executor := tool.NewExecutor(reg, 4,
		tool.WithLogging(logger),
		tool.WithApproval(confirmHook),
		tool.WithTimeout(10*time.Second),
		tool.WithPanicRecover(logger),
		tool.WithTruncation(2000),
	)

	temp := 0.2
	ag := agent.New(client, reg, executor, agent.Config{
		Model:        cfg.Model,
		SystemPrompt: "你是一个严谨的 Go AI Agent 助手。需要查询实时数据、天气、时间、数值计算或发邮件时，请调用合适工具，不要编造结果。",
		MaxSteps:     *maxSteps,
		Temperature:  &temp,
		OnEvent: func(ev agent.Event) {
			if ev.Kind != agent.EventFinalReply {
				fmt.Println(agent.FormatTraceLine(ev))
			}
		},
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	res, err := ag.Run(ctx, *prompt)
	if err != nil {
		fmt.Fprintf(os.Stderr, "\nReAct 执行失败: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("\n=== 最终回答 ===\n%s\n\n[reason=%s steps=%d total_tokens=%d cached=%d duration=%v]\n",
		res.FinalAnswer, res.TerminationReason, res.Steps, res.TotalUsage.TotalTokens, res.TotalUsage.CachedTokens, res.Duration)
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
