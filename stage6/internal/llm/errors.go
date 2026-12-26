package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// APIError 表示来自远端 LLM API 的结构化错误。
type APIError struct {
	Provider   string
	StatusCode int
	Code       string
	Type       string
	Message    string
	RequestID  string
	RetryAfter time.Duration
	Retryable  bool
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.StatusCode)
	}
	if e.RequestID != "" {
		return fmt.Sprintf("llm(%s): status=%d code=%s request_id=%s: %s", e.Provider, e.StatusCode, e.Code, e.RequestID, msg)
	}
	return fmt.Sprintf("llm(%s): status=%d code=%s: %s", e.Provider, e.StatusCode, e.Code, msg)
}

// IsRetryableStatus 判断 HTTP 状态码是否属于可重试的临时故障。
// 400 / 401 / 403 / 404 等客户端错误立即失败，不浪费重试次数。
func IsRetryableStatus(statusCode int) bool {
	if statusCode == http.StatusTooManyRequests { // 429
		return true
	}
	return statusCode >= 500 && statusCode <= 599
}

// IsRetryableError 判断错误是否可以安全重试。
// context.Canceled / context.DeadlineExceeded 绝不重试。
func IsRetryableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Retryable
	}
	// 其他网络/临时 EOF 错误默认允许重试（由上层控制最大次数和流式约束）。
	return true
}

// parseRetryAfter 解析 HTTP Retry-After 响应头（支持秒数与 HTTP-date 两种标准格式）。
func parseRetryAfter(val string) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil {
		d := time.Until(t)
		if d > 0 {
			return d
		}
	}
	return 0
}
