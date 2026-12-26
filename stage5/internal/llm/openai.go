package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"net/http"
	"strings"
	"time"
)

// OpenAIProvider 实现 OpenAI Chat Completions 兼容协议的 Provider。
type OpenAIProvider struct {
	name         string
	baseURL      string
	apiKey       string
	defaultModel string
	httpClient   *http.Client
}

// OpenAIOption 用于配置 OpenAIProvider。
type OpenAIOption func(*OpenAIProvider)

// WithProviderName 自定义 Provider 名称（例如 "deepseek"、"ollama"），便于日志与指标区分。
func WithProviderName(name string) OpenAIOption {
	return func(p *OpenAIProvider) {
		if strings.TrimSpace(name) != "" {
			p.name = strings.TrimSpace(name)
		}
	}
}

// WithHTTPClient 注入自定义 HTTP Client（测试或高级代理配置时使用）。
func WithHTTPClient(c *http.Client) OpenAIOption {
	return func(p *OpenAIProvider) {
		if c != nil {
			p.httpClient = c
		}
	}
}

// WithResponseHeaderTimeout 配置分层超时中的首字节响应头超时（控制 TTFT 上限）。
// 注意：不对 http.Client 设置短全局 Timeout，以免截断正常的长时间 SSE 流。
func WithResponseHeaderTimeout(d time.Duration) OpenAIOption {
	return func(p *OpenAIProvider) {
		if d <= 0 {
			return
		}
		if tr, ok := p.httpClient.Transport.(*http.Transport); ok {
			cloned := tr.Clone()
			cloned.ResponseHeaderTimeout = d
			p.httpClient.Transport = cloned
		}
	}
}

// NewOpenAIProvider 创建一个 OpenAI 兼容端点 Provider。
func NewOpenAIProvider(baseURL, apiKey, defaultModel string, opts ...OpenAIOption) *OpenAIProvider {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	p := &OpenAIProvider{
		name:         "openai-compat",
		baseURL:      strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiKey:       strings.TrimSpace(apiKey),
		defaultModel: strings.TrimSpace(defaultModel),
		httpClient: &http.Client{
			Transport: tr,
			// 刻意不设置全局 Timeout；流式长度由外部 context 与 ResponseHeaderTimeout 分层控制。
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// Name 返回 Provider 名称。
func (p *OpenAIProvider) Name() string {
	return p.name
}

type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIRequest struct {
	Model          string               `json:"model"`
	Messages       []Message            `json:"messages"`
	Temperature    *float64             `json:"temperature,omitempty"`
	TopP           *float64             `json:"top_p,omitempty"`
	MaxTokens      *int                 `json:"max_tokens,omitempty"`
	Seed           *int                 `json:"seed,omitempty"`
	Stop           []string             `json:"stop,omitempty"`
	ResponseFormat *ResponseFormat      `json:"response_format,omitempty"`
	Tools          []ToolDefinition     `json:"tools,omitempty"`
	ToolChoice     any                  `json:"tool_choice,omitempty"`
	Stream         bool                 `json:"stream,omitempty"`
	StreamOptions  *openAIStreamOptions `json:"stream_options,omitempty"`
}

type openAIPromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

type openAIUsage struct {
	PromptTokens        int                        `json:"prompt_tokens"`
	CompletionTokens    int                        `json:"completion_tokens"`
	TotalTokens         int                        `json:"total_tokens"`
	PromptTokensDetails *openAIPromptTokensDetails `json:"prompt_tokens_details,omitempty"`
}

func (u *openAIUsage) toUsage() Usage {
	if u == nil {
		return Usage{}
	}
	out := Usage{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
	}
	if u.PromptTokensDetails != nil {
		out.CachedTokens = u.PromptTokensDetails.CachedTokens
	}
	return out
}

type openAIErrorPayload struct {
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error,omitempty"`
}

type openAIChatResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int          `json:"index"`
		Message      Message      `json:"message"`
		FinishReason FinishReason `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage,omitempty"`
}

type openAIStreamChunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role      Role       `json:"role,omitempty"`
			Content   string     `json:"content,omitempty"`
			ToolCalls []ToolCall `json:"tool_calls,omitempty"`
		} `json:"delta"`
		FinishReason FinishReason `json:"finish_reason,omitempty"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage,omitempty"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	} `json:"error,omitempty"`
}

func (p *OpenAIProvider) buildHTTPRequest(ctx context.Context, req Request, stream bool) (*http.Request, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = p.defaultModel
	}
	payload := openAIRequest{
		Model:          model,
		Messages:       req.Messages,
		Temperature:    req.Temperature,
		TopP:           req.TopP,
		MaxTokens:      req.MaxTokens,
		Seed:           req.Seed,
		Stop:           req.Stop,
		ResponseFormat: req.ResponseFormat,
		Tools:          req.Tools,
		ToolChoice:     req.ToolChoice,
		Stream:         stream,
	}
	if stream {
		payload.StreamOptions = &openAIStreamOptions{IncludeUsage: true}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("llm(%s): marshal request: %w", p.name, err)
	}

	endpoint := p.baseURL + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("llm(%s): build http request: %w", p.name, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	return httpReq, nil
}

func (p *OpenAIProvider) decodeAPIError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
	reqID := resp.Header.Get("x-request-id")
	apiErr := &APIError{
		Provider:   p.name,
		StatusCode: resp.StatusCode,
		RequestID:  reqID,
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		Retryable:  IsRetryableStatus(resp.StatusCode),
	}

	var parsed openAIErrorPayload
	if json.Unmarshal(raw, &parsed) == nil && parsed.Error != nil {
		apiErr.Message = parsed.Error.Message
		apiErr.Type = parsed.Error.Type
		if parsed.Error.Code != nil {
			apiErr.Code = fmt.Sprint(parsed.Error.Code)
		}
	} else if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
		apiErr.Message = trimmed
	}
	return apiErr
}

// Generate 执行非流式同步调用。
func (p *OpenAIProvider) Generate(ctx context.Context, req Request) (Response, error) {
	start := time.Now()
	httpReq, err := p.buildHTTPRequest(ctx, req, false)
	if err != nil {
		return Response{}, err
	}

	httpResp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return Response{}, err
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return Response{}, p.decodeAPIError(httpResp)
	}

	var decoded openAIChatResponse
	if err := json.NewDecoder(httpResp.Body).Decode(&decoded); err != nil {
		return Response{}, fmt.Errorf("llm(%s): decode response: %w", p.name, err)
	}
	if len(decoded.Choices) == 0 {
		return Response{}, fmt.Errorf("llm(%s): empty choices in response", p.name)
	}

	choice := decoded.Choices[0]
	reqID := decoded.ID
	if reqID == "" {
		reqID = httpResp.Header.Get("x-request-id")
	}
	latency := time.Since(start)
	return Response{
		Message:      choice.Message,
		FinishReason: choice.FinishReason,
		Usage:        decoded.Usage.toUsage(),
		Model:        decoded.Model,
		Latency:      latency,
		RawRequestID: reqID,
	}, nil
}

// Stream 执行流式 SSE 调用。
// 返回的 iter.Seq2 在调用方 goroutine 同步执行，无后台 goroutine 泄漏风险。
func (p *OpenAIProvider) Stream(ctx context.Context, req Request) iter.Seq2[StreamEvent, error] {
	return func(yield func(StreamEvent, error) bool) {
		start := time.Now()
		httpReq, err := p.buildHTTPRequest(ctx, req, true)
		if err != nil {
			yield(StreamEvent{}, err)
			return
		}

		httpResp, err := p.httpClient.Do(httpReq)
		if err != nil {
			yield(StreamEvent{}, err)
			return
		}
		defer httpResp.Body.Close()

		if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
			yield(StreamEvent{}, p.decodeAPIError(httpResp))
			return
		}

		reader := newSSEReader(httpResp.Body)
		var (
			firstTokenAt time.Time
			ttft         time.Duration
			sawDone      bool
			finishReason FinishReason
			lastModel    string
			lastReqID    = httpResp.Header.Get("x-request-id")
			lastUsage    *Usage
		)

		for {
			if err := ctx.Err(); err != nil {
				yield(StreamEvent{}, err)
				return
			}

			ev, err := reader.Next()
			if err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				yield(StreamEvent{}, err)
				return
			}

			data := strings.TrimSpace(ev.Data)
			if data == "" {
				continue
			}
			if data == "[DONE]" {
				sawDone = true
				break
			}

			var chunk openAIStreamChunk
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				yield(StreamEvent{}, fmt.Errorf("llm(%s): decode sse chunk: %w", p.name, err))
				return
			}
			// HTTP 200 流中途也可能下发 error JSON。
			if chunk.Error != nil {
				apiErr := &APIError{
					Provider:   p.name,
					StatusCode: httpResp.StatusCode,
					RequestID:  lastReqID,
					Type:       chunk.Error.Type,
					Message:    chunk.Error.Message,
					Retryable:  false,
				}
				if chunk.Error.Code != nil {
					apiErr.Code = fmt.Sprint(chunk.Error.Code)
				}
				yield(StreamEvent{}, apiErr)
				return
			}

			if chunk.Model != "" {
				lastModel = chunk.Model
			}
			if chunk.ID != "" {
				lastReqID = chunk.ID
			}
			if chunk.Usage != nil {
				u := chunk.Usage.toUsage()
				lastUsage = &u
				if !yield(StreamEvent{
					Type:         StreamEventUsage,
					Usage:        &u,
					Model:        lastModel,
					RawRequestID: lastReqID,
					TTFT:         ttft,
					Latency:      time.Since(start),
				}, nil) {
					return
				}
			}

			for _, ch := range chunk.Choices {
				if ch.Delta.Content != "" {
					if firstTokenAt.IsZero() {
						firstTokenAt = time.Now()
						ttft = firstTokenAt.Sub(start)
					}
					if !yield(StreamEvent{
						Type:         StreamEventDelta,
						TextDelta:    ch.Delta.Content,
						Model:        lastModel,
						RawRequestID: lastReqID,
						TTFT:         ttft,
						Latency:      time.Since(start),
					}, nil) {
						return
					}
				}
				if len(ch.Delta.ToolCalls) > 0 {
					if firstTokenAt.IsZero() {
						firstTokenAt = time.Now()
						ttft = firstTokenAt.Sub(start)
					}
					if !yield(StreamEvent{
						Type:           StreamEventToolCall,
						ToolCallDeltas: ch.Delta.ToolCalls,
						Model:          lastModel,
						RawRequestID:   lastReqID,
						TTFT:           ttft,
						Latency:        time.Since(start),
					}, nil) {
						return
					}
				}
				if ch.FinishReason != "" {
					finishReason = ch.FinishReason
				}
			}
		}

		// 流式响应中途断开既没有 [DONE] 也没有 finish_reason，视为异常中断。
		if !sawDone && finishReason == "" {
			yield(StreamEvent{}, fmt.Errorf("llm(%s): stream ended unexpectedly without finish_reason or [DONE]", p.name))
			return
		}

		yield(StreamEvent{
			Type:         StreamEventDone,
			FinishReason: finishReason,
			Usage:        lastUsage,
			Model:        lastModel,
			RawRequestID: lastReqID,
			TTFT:         ttft,
			Latency:      time.Since(start),
		}, nil)
	}
}
