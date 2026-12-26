package llm

import (
	"context"
	"errors"
	"iter"
	"log/slog"
	"time"
)

// Client 在 Provider 之上统一封装：限流、超时、带抖动指数退避重试、结构化脱敏日志与 Token 统计。
type Client struct {
	provider       Provider
	logger         *slog.Logger
	requestTimeout time.Duration
	retry          RetryPolicy
	limiter        *rateLimiter
}

// ClientOption 用于通过 Functional Options 配置 Client。
type ClientOption func(*Client)

// WithLogger 注入 slog 日志器。
func WithLogger(logger *slog.Logger) ClientOption {
	return func(c *Client) {
		if logger != nil {
			c.logger = logger
		}
	}
}

// WithRequestTimeout 配置单次逻辑请求的总超时（含重试）。
func WithRequestTimeout(d time.Duration) ClientOption {
	return func(c *Client) {
		if d > 0 {
			c.requestTimeout = d
		}
	}
}

// WithRetryPolicy 配置指数退避重试策略。
func WithRetryPolicy(p RetryPolicy) ClientOption {
	return func(c *Client) {
		c.retry = p
	}
}

// WithRateLimit 配置最大并发数与可选 QPS 上限。
func WithRateLimit(maxConcurrent int, rps float64) ClientOption {
	return func(c *Client) {
		if maxConcurrent > 0 || rps > 0 {
			c.limiter = newRateLimiter(maxConcurrent, rps)
		}
	}
}

// NewClient 创建统一 LLM 客户端。
func NewClient(provider Provider, opts ...ClientOption) *Client {
	c := &Client{
		provider:       provider,
		logger:         slog.Default(),
		requestTimeout: 120 * time.Second,
		retry: RetryPolicy{
			MaxRetries: 3,
			BaseDelay:  500 * time.Millisecond,
			MaxDelay:   10 * time.Second,
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Provider 返回底层 Provider（方便测试或检查名称）。
func (c *Client) Provider() Provider {
	return c.provider
}

// Generate 发起带限流、重试与日志的同步调用。
func (c *Client) Generate(ctx context.Context, req Request) (Response, error) {
	if c.requestTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.requestTimeout)
		defer cancel()
	}

	release, err := c.limiter.Acquire(ctx)
	if err != nil {
		return Response{}, err
	}
	defer release()

	maxAttempts := c.retry.MaxRetries + 1
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := c.retry.NextDelay(attempt-1, retryAfterFromErr(lastErr))
			c.logger.Warn("llm retrying generate request",
				"provider", c.provider.Name(),
				"model", req.Model,
				"attempt", attempt,
				"backoff_ms", delay.Milliseconds(),
				"error", lastErr,
			)
			if err := sleepWithContext(ctx, delay); err != nil {
				return Response{}, err
			}
		}

		resp, err := c.provider.Generate(ctx, req)
		if err == nil {
			c.logger.Info("llm generate completed",
				"provider", c.provider.Name(),
				"model", resp.Model,
				"request_id", resp.RawRequestID,
				"finish_reason", resp.FinishReason,
				"latency_ms", resp.Latency.Milliseconds(),
				"prompt_tokens", resp.Usage.PromptTokens,
				"completion_tokens", resp.Usage.CompletionTokens,
				"total_tokens", resp.Usage.TotalTokens,
				"cached_tokens", resp.Usage.CachedTokens,
				"attempts", attempt+1,
			)
			return resp, nil
		}

		lastErr = err
		if !IsRetryableError(err) || attempt == maxAttempts-1 {
			break
		}
	}

	c.logger.Error("llm generate failed",
		"provider", c.provider.Name(),
		"model", req.Model,
		"error", lastErr,
	)
	return Response{}, lastErr
}

// Stream 发起带限流、安全首包重试与日志的流式调用。
// 关键安全原则：仅在“尚未向调用方产出任何事件”前允许自动重试；
// 一旦已产出 chunk，严禁静默重发以免出现重复/拼错文本。
func (c *Client) Stream(ctx context.Context, req Request) iter.Seq2[StreamEvent, error] {
	return func(yield func(StreamEvent, error) bool) {
		if c.requestTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, c.requestTimeout)
			defer cancel()
		}

		release, err := c.limiter.Acquire(ctx)
		if err != nil {
			yield(StreamEvent{}, err)
			return
		}
		defer release()

		maxAttempts := c.retry.MaxRetries + 1
		var lastErr error

		for attempt := 0; attempt < maxAttempts; attempt++ {
			if attempt > 0 {
				delay := c.retry.NextDelay(attempt-1, retryAfterFromErr(lastErr))
				c.logger.Warn("llm retrying stream request before first chunk",
					"provider", c.provider.Name(),
					"model", req.Model,
					"attempt", attempt,
					"backoff_ms", delay.Milliseconds(),
					"error", lastErr,
				)
				if err := sleepWithContext(ctx, delay); err != nil {
					yield(StreamEvent{}, err)
					return
				}
			}

			emitted := false
			retryThisAttempt := false
			var (
				lastModel  string
				lastReqID  string
				finishRsn  FinishReason
				ttft       time.Duration
				totalLat   time.Duration
				finalUsage Usage
			)

			for ev, err := range c.provider.Stream(ctx, req) {
				if err != nil {
					lastErr = err
					if !emitted && IsRetryableError(err) && attempt < maxAttempts-1 {
						retryThisAttempt = true
						break
					}
					c.logger.Error("llm stream failed",
						"provider", c.provider.Name(),
						"model", lastModel,
						"request_id", lastReqID,
						"emitted_before_err", emitted,
						"error", err,
					)
					yield(StreamEvent{}, err)
					return
				}

				emitted = true
				if ev.Model != "" {
					lastModel = ev.Model
				}
				if ev.RawRequestID != "" {
					lastReqID = ev.RawRequestID
				}
				if ev.TTFT > 0 && ttft == 0 {
					ttft = ev.TTFT
				}
				if ev.Latency > 0 {
					totalLat = ev.Latency
				}
				if ev.Usage != nil {
					finalUsage = *ev.Usage
				}
				if ev.FinishReason != "" {
					finishRsn = ev.FinishReason
				}

				if !yield(ev, nil) {
					return
				}
			}

			if retryThisAttempt {
				continue
			}

			c.logger.Info("llm stream completed",
				"provider", c.provider.Name(),
				"model", lastModel,
				"request_id", lastReqID,
				"finish_reason", finishRsn,
				"ttft_ms", ttft.Milliseconds(),
				"latency_ms", totalLat.Milliseconds(),
				"prompt_tokens", finalUsage.PromptTokens,
				"completion_tokens", finalUsage.CompletionTokens,
				"total_tokens", finalUsage.TotalTokens,
				"cached_tokens", finalUsage.CachedTokens,
				"attempts", attempt+1,
			)
			return
		}

		yield(StreamEvent{}, lastErr)
	}
}

func retryAfterFromErr(err error) time.Duration {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.RetryAfter
	}
	return 0
}
