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

	"learn-agent-with-go/stage1/internal/config"
	"learn-agent-with-go/stage1/internal/llm"
	"learn-agent-with-go/stage1/internal/memory"
	"learn-agent-with-go/stage1/internal/schema"
)

type studyPlan struct {
	Topic      string   `json:"topic"`
	Difficulty string   `json:"difficulty"`
	Days       int      `json:"days"`
	KeyPoints  []string `json:"key_points"`
}

func main() {
	mode := flag.String("mode", "chat", "运行模式：chat（多轮对话+预算裁剪） | struct（结构化输出+自修复）")
	sessionID := flag.String("session", "default", "对话 Session ID")
	maxContext := flag.Int("max-context", 4096, "上下文预算总 Token 上限")
	outputReserve := flag.Int("output-reserve", 1024, "为输出预留的 Token 数")
	enableSummary := flag.Bool("summary", true, "超出预算滑窗时是否压缩滚动摘要")
	prompt := flag.String("prompt", "请帮我制定一个 3 天内上手 Go AI Agent 的多轮对话与结构化输出的学习计划。", "struct 模式下的测试输入")
	flag.Parse()

	// 优先读取当前目录 .env，否则回退读取仓库根目录 ../.env（避免重复拷贝密钥）。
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch strings.ToLower(*mode) {
	case "struct":
		runStructMode(ctx, client, cfg.Model, *prompt)
	case "chat":
		runChatMode(ctx, client, cfg.Model, *sessionID, *maxContext, *outputReserve, *enableSummary)
	default:
		fmt.Fprintf(os.Stderr, "未知模式 %q，可选: chat | struct\n", *mode)
		os.Exit(1)
	}
}

func runStructMode(ctx context.Context, client *llm.Client, model, prompt string) {
	minDays := 1.0
	maxDays := 30.0
	minItems := 1
	allowExtra := false

	s := &schema.Schema{
		Type:                 "object",
		Required:             []string{"topic", "difficulty", "days", "key_points"},
		AdditionalProperties: &allowExtra,
		Properties: map[string]*schema.Schema{
			"topic":      {Type: "string"},
			"difficulty": {Type: "string", Enum: []any{"beginner", "intermediate", "advanced"}},
			"days":       {Type: "integer", Minimum: &minDays, Maximum: &maxDays},
			"key_points": {Type: "array", MinItems: &minItems, Items: &schema.Schema{Type: "string"}},
		},
	}

	temp := 0.2
	res, err := schema.GenerateStructured[studyPlan](ctx, client, llm.Request{
		Model:       model,
		Temperature: &temp,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "你是一个严谨的学习规划助手。"},
			{Role: llm.RoleUser, Content: prompt},
		},
	}, s, schema.StructuredOptions{
		MaxRepairs:        2,
		UseJSONObjectMode: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "结构化提取失败: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("解析成功（attempts=%d total_tokens=%d）：\n%+v\n\n原始 JSON：\n%s\n",
		res.Attempts, res.Usage.TotalTokens, res.Value, res.Raw)
}

func runChatMode(ctx context.Context, client *llm.Client, model, sessionID string, maxContext, outputReserve int, enableSummary bool) {
	store := memory.NewInMemoryStore()
	assembler := memory.NewContextAssembler(memory.DefaultBudgetConfig(maxContext, outputReserve), nil)
	const systemPrompt = "你是一个简洁、准确的 Go 与 AI Agent 学习助手。"

	fmt.Printf("learn-agent-with-go Stage 1 多轮对话模式（session=%s max_context=%d output_reserve=%d）\n", sessionID, maxContext, outputReserve)
	fmt.Println("输入 /clear 清空会话，/stats 查看摘要与消息数，/exit 退出。")

	scanner := bufio.NewScanner(os.Stdin)
	for {
		fmt.Print("\nYou> ")
		if !scanner.Scan() {
			break
		}
		input := strings.TrimSpace(scanner.Text())
		if input == "" {
			continue
		}
		switch input {
		case "/exit", "/quit":
			return
		case "/clear":
			store.Clear(sessionID)
			fmt.Println("已清空当前会话。")
			continue
		case "/stats":
			fmt.Printf("messages=%d summary=%q\n", len(store.History(sessionID)), store.Summary(sessionID))
			continue
		}

		store.Append(sessionID, llm.Message{Role: llm.RoleUser, Content: input})

		// 将动态信息（当前时间）置于动态区而非 System 开头，保持 Prefix Cache 稳定。
		dynamic := "当前日期：" + time.Now().Format("2006-01-02")
		assembled := assembler.Assemble(memory.AssembleInput{
			SystemPrompt:   systemPrompt,
			RollingSummary: store.Summary(sessionID),
			History:        store.History(sessionID),
			DynamicContext: dynamic,
		})

		if enableSummary && len(assembled.Evicted) > 0 {
			if newSum, err := memory.SummarizeEvicted(ctx, client, model, store.Summary(sessionID), assembled.Evicted); err == nil {
				store.SetSummary(sessionID, newSum)
				// 用新摘要重新组装一次，保证模型立刻看到被挤出对话的压缩信息。
				assembled = assembler.Assemble(memory.AssembleInput{
					SystemPrompt:   systemPrompt,
					RollingSummary: newSum,
					History:        store.History(sessionID),
					DynamicContext: dynamic,
				})
			}
		}

		fmt.Printf("Assistant> ")
		var reply strings.Builder
		var finalUsage *llm.Usage
		var ttft time.Duration
		for ev, err := range client.Stream(ctx, llm.Request{
			Model:    model,
			Messages: assembled.Messages,
		}) {
			if err != nil {
				fmt.Fprintf(os.Stderr, "\n[流式中断] %v\n", err)
				break
			}
			switch ev.Type {
			case llm.StreamEventDelta:
				fmt.Print(ev.TextDelta)
				reply.WriteString(ev.TextDelta)
			case llm.StreamEventDone:
				finalUsage = ev.Usage
				ttft = ev.TTFT
			}
		}

		if reply.Len() > 0 {
			store.Append(sessionID, llm.Message{Role: llm.RoleAssistant, Content: reply.String()})
		}
		fmt.Printf("\n[ctx est_input=%d/%d dropped_turns=%d compacted_tools=%d ttft=%v",
			assembled.EstimatedInput, maxContext-outputReserve, assembled.DroppedTurns, assembled.CompactedTools, ttft)
		if finalUsage != nil {
			fmt.Printf(" actual_tokens(p=%d,c=%d,cache=%d)", finalUsage.PromptTokens, finalUsage.CompletionTokens, finalUsage.CachedTokens)
		}
		fmt.Println("]")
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
