package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newTestProvider(fn roundTripFunc) *OpenAIProvider {
	return NewOpenAIProvider(
		"http://llm.local/v1",
		"sk-unit-test",
		"gpt-4o-mini",
		WithHTTPClient(&http.Client{Transport: fn}),
	)
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func jsonResponse(status int, header http.Header, body string) *http.Response {
	if header == nil {
		header = make(http.Header)
	}
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "application/json")
	}
	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestOpenAIGenerateSuccess(t *testing.T) {
	p := newTestProvider(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer sk-unit-test" {
			t.Errorf("unexpected auth header: %s", r.Header.Get("Authorization"))
		}
		return jsonResponse(http.StatusOK, nil, `{
			"id": "chatcmpl-123",
			"model": "gpt-4o-mini",
			"choices": [{"index": 0, "message": {"role": "assistant", "content": "你好，learn-agent-with-go!"}, "finish_reason": "stop"}],
			"usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15, "prompt_tokens_details": {"cached_tokens": 4}}
		}`), nil
	})
	c := NewClient(p, WithLogger(quietLogger()))

	resp, err := c.Generate(context.Background(), Request{
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Message.Content != "你好，learn-agent-with-go!" {
		t.Fatalf("unexpected content: %q", resp.Message.Content)
	}
	if resp.FinishReason != FinishReasonStop {
		t.Fatalf("unexpected finish reason: %q", resp.FinishReason)
	}
	if resp.Usage.TotalTokens != 15 || resp.Usage.CachedTokens != 4 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	if resp.RawRequestID != "chatcmpl-123" {
		t.Fatalf("unexpected request id: %q", resp.RawRequestID)
	}
}

func TestOpenAIStreamWithCommentsUsageAndLargeLine(t *testing.T) {
	largeText := strings.Repeat("a", 80*1024) // > 64KB，验证不会触发 bufio.Scanner 爆缓冲区

	p := newTestProvider(func(r *http.Request) (*http.Response, error) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request failed: %v", err)
		}
		if req["stream"] != true {
			t.Errorf("expected stream=true")
		}

		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			_, _ = io.WriteString(pw, ": keep-alive\n\n")
			time.Sleep(10 * time.Millisecond)
			chunk1 := fmt.Sprintf(`{"id":"req-1","model":"test-m","choices":[{"index":0,"delta":{"content":%q}}]}`, largeText)
			_, _ = fmt.Fprintf(pw, "data: %s\n\n", chunk1)
			_, _ = io.WriteString(pw, "data: {\"id\":\"req-1\",\"model\":\"test-m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			// 模拟 include_usage=true 在 [DONE] 前发出的 choices: [] usage 事件
			_, _ = io.WriteString(pw, "data: {\"id\":\"req-1\",\"model\":\"test-m\",\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":34,\"total_tokens\":46}}\n\n")
			_, _ = io.WriteString(pw, "data: [DONE]\n\n")
		}()

		h := make(http.Header)
		h.Set("Content-Type", "text/event-stream")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     h,
			Body:       pr,
		}, nil
	})
	c := NewClient(p, WithLogger(quietLogger()))

	var (
		gotText bytes.Buffer
		gotDone StreamEvent
		gotUse  *Usage
	)
	for ev, err := range c.Stream(context.Background(), Request{
		Messages: []Message{{Role: RoleUser, Content: "stream"}},
	}) {
		if err != nil {
			t.Fatalf("unexpected stream error: %v", err)
		}
		switch ev.Type {
		case StreamEventDelta:
			gotText.WriteString(ev.TextDelta)
		case StreamEventUsage:
			gotUse = ev.Usage
		case StreamEventDone:
			gotDone = ev
		}
	}

	if gotText.Len() != len(largeText) {
		t.Fatalf("expected text len %d, got %d", len(largeText), gotText.Len())
	}
	if gotDone.FinishReason != FinishReasonStop {
		t.Fatalf("expected finish_reason stop, got %q", gotDone.FinishReason)
	}
	if gotDone.TTFT <= 0 {
		t.Fatalf("expected positive TTFT, got %v", gotDone.TTFT)
	}
	if gotUse == nil || gotUse.TotalTokens != 46 {
		t.Fatalf("expected total tokens 46, got %+v", gotUse)
	}
}

func TestClientRetryOn429AndNoRetryOn400(t *testing.T) {
	var attempts atomic.Int32
	p := newTestProvider(func(r *http.Request) (*http.Response, error) {
		if attempts.Add(1) == 1 {
			h := make(http.Header)
			h.Set("Retry-After", "0")
			return jsonResponse(http.StatusTooManyRequests, h, `{"error":{"message":"rate limit","type":"rate_limit_error"}}`), nil
		}
		return jsonResponse(http.StatusOK, nil, `{"id":"ok","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"recovered"},"finish_reason":"stop"}]}`), nil
	})

	c := NewClient(p, WithLogger(quietLogger()), WithRetryPolicy(RetryPolicy{
		MaxRetries: 2,
		BaseDelay:  1 * time.Millisecond,
		MaxDelay:   5 * time.Millisecond,
		randFloat:  func() float64 { return 0.5 },
	}))

	resp, err := c.Generate(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "x"}}})
	if err != nil {
		t.Fatalf("expected retry recovery, got err: %v", err)
	}
	if resp.Message.Content != "recovered" || attempts.Load() != 2 {
		t.Fatalf("unexpected content=%q attempts=%d", resp.Message.Content, attempts.Load())
	}

	// 400 不应重试
	var badAttempts atomic.Int32
	badP := newTestProvider(func(r *http.Request) (*http.Response, error) {
		badAttempts.Add(1)
		return jsonResponse(http.StatusBadRequest, nil, `{"error":{"message":"bad param","code":"invalid_request"}}`), nil
	})
	badClient := NewClient(badP, WithLogger(quietLogger()), WithRetryPolicy(RetryPolicy{
		MaxRetries: 3,
		BaseDelay:  1 * time.Millisecond,
		MaxDelay:   5 * time.Millisecond,
	}))
	_, err = badClient.Generate(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "x"}}})
	if err == nil {
		t.Fatal("expected 400 error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 {
		t.Fatalf("expected *APIError with status 400, got: %v", err)
	}
	if badAttempts.Load() != 1 {
		t.Fatalf("expected 1 attempt on 400, got %d", badAttempts.Load())
	}
}

func TestStreamNoRetryAfterFirstChunk(t *testing.T) {
	var attempts atomic.Int32
	p := newTestProvider(func(r *http.Request) (*http.Response, error) {
		attempts.Add(1)
		h := make(http.Header)
		h.Set("Content-Type", "text/event-stream")
		// 故意截断，没有 [DONE] 或 finish_reason
		return jsonResponse(http.StatusOK, h, "data: {\"id\":\"1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n"), nil
	})

	c := NewClient(p, WithLogger(quietLogger()), WithRetryPolicy(RetryPolicy{
		MaxRetries: 3,
		BaseDelay:  1 * time.Millisecond,
		MaxDelay:   5 * time.Millisecond,
	}))

	var gotErr error
	var gotDelta string
	for ev, err := range c.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "x"}}}) {
		if err != nil {
			gotErr = err
			break
		}
		if ev.Type == StreamEventDelta {
			gotDelta += ev.TextDelta
		}
	}
	if gotDelta != "partial" {
		t.Fatalf("expected partial chunk, got %q", gotDelta)
	}
	if gotErr == nil {
		t.Fatal("expected error for truncated stream")
	}
	if attempts.Load() != 1 {
		t.Fatalf("must NOT retry after emitting chunk; got %d attempts", attempts.Load())
	}
}

func TestStreamRetryBeforeFirstChunk(t *testing.T) {
	var attempts atomic.Int32
	p := newTestProvider(func(r *http.Request) (*http.Response, error) {
		if attempts.Add(1) == 1 {
			return jsonResponse(http.StatusServiceUnavailable, nil, `{"error":{"message":"unavailable"}}`), nil
		}
		h := make(http.Header)
		h.Set("Content-Type", "text/event-stream")
		return jsonResponse(http.StatusOK, h, "data: {\"id\":\"2\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"), nil
	})

	c := NewClient(p, WithLogger(quietLogger()), WithRetryPolicy(RetryPolicy{
		MaxRetries: 2,
		BaseDelay:  1 * time.Millisecond,
		MaxDelay:   5 * time.Millisecond,
		randFloat:  func() float64 { return 0.1 },
	}))

	var text string
	for ev, err := range c.Stream(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "x"}}}) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if ev.Type == StreamEventDelta {
			text += ev.TextDelta
		}
	}
	if text != "ok" || attempts.Load() != 2 {
		t.Fatalf("expected ok after 2 attempts, got text=%q attempts=%d", text, attempts.Load())
	}
}

func TestStreamCancelContextStopsImmediately(t *testing.T) {
	started := make(chan struct{})
	p := newTestProvider(func(r *http.Request) (*http.Response, error) {
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			_, _ = io.WriteString(pw, "data: {\"id\":\"c\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"start\"}}]}\n\n")
			close(started)
			<-r.Context().Done()
			_ = pw.CloseWithError(r.Context().Err())
		}()
		h := make(http.Header)
		h.Set("Content-Type", "text/event-stream")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     h,
			Body:       pr,
		}, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := NewClient(p, WithLogger(quietLogger()))

	go func() {
		<-started
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	var gotErr error
	for _, err := range c.Stream(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "x"}}}) {
		if err != nil {
			gotErr = err
			break
		}
	}
	if !errors.Is(gotErr, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", gotErr)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("cancel took too long: %v", time.Since(start))
	}
}
