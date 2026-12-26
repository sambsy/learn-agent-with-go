package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"
)

// CallRequest 封装单次工具调用上下文，供 Middleware 链读取与传递。
type CallRequest struct {
	CallID    string
	Tool      Tool
	Arguments json.RawMessage
}

// Handler 是单个工具调用的执行函数签名。
type Handler func(ctx context.Context, req CallRequest) Result

// Middleware 采用类似 net/http 的洋葱模型封装横切能力（日志、审批、超时、Panic 恢复、输出截断）。
type Middleware func(Handler) Handler

// Chain 按传入顺序将多个 Middleware 包裹到 base Handler 外层。
// Chain(base, m1, m2) 的执行顺序为：m1(before) -> m2(before) -> base -> m2(after) -> m1(after)。
func Chain(base Handler, mws ...Middleware) Handler {
	h := base
	for i := len(mws) - 1; i >= 0; i-- {
		if mws[i] != nil {
			h = mws[i](h)
		}
	}
	return h
}

// ConfirmHook 是 Human-in-the-Loop（HITL）人工审批回调。
// 返回 approved=false 时，reason 会作为工具错误回喂给模型，让模型改换策略或向用户说明。
type ConfirmHook func(ctx context.Context, req CallRequest) (approved bool, reason string)

// WithLogging 记录每次工具调用的耗时与状态（不打印敏感参数原文长度以外的大字段）。
func WithLogging(logger *slog.Logger) Middleware {
	if logger == nil {
		logger = slog.Default()
	}
	return func(next Handler) Handler {
		return func(ctx context.Context, req CallRequest) Result {
			start := time.Now()
			res := next(ctx, req)
			logger.Info("tool executed",
				"tool", req.Tool.Name(),
				"call_id", req.CallID,
				"risk", req.Tool.RiskLevel(),
				"is_error", res.IsError,
				"truncated", res.Truncated,
				"latency_ms", time.Since(start).Milliseconds(),
				"output_len", len(res.Content),
			)
			return res
		}
	}
}

// WithApproval 对 RiskWrite / RiskDestructive 工具触发人工确认钩子。
func WithApproval(hook ConfirmHook) Middleware {
	return func(next Handler) Handler {
		return func(ctx context.Context, req CallRequest) Result {
			if hook != nil && (req.Tool.RiskLevel() == RiskWrite || req.Tool.RiskLevel() == RiskDestructive) {
				ok, reason := hook(ctx, req)
				if !ok {
					if reason == "" {
						reason = "操作被用户拒绝"
					}
					return Result{
						Content: fmt.Sprintf("工具 %s 未获人工批准：%s。请勿静默重试该高风险操作，请改用其他方案或向用户确认。", req.Tool.Name(), reason),
						IsError: true,
					}
				}
			}
			return next(ctx, req)
		}
	}
}

// WithTimeout 为单个工具调用附加独立超时；超时不会连带杀死同一轮其他并发工具。
func WithTimeout(d time.Duration) Middleware {
	return func(next Handler) Handler {
		return func(ctx context.Context, req CallRequest) Result {
			if d <= 0 {
				return next(ctx, req)
			}
			tctx, cancel := context.WithTimeout(ctx, d)
			defer cancel()

			done := make(chan Result, 1)
			go func() {
				// 内层再做一层 recover，避免工具内部 panic 导致超时子 goroutine 直接 crash 整个进程。
				defer func() {
					if r := recover(); r != nil {
						done <- Result{
							Content: fmt.Sprintf("工具 %s 内部异常崩溃（已捕获）: %v", req.Tool.Name(), r),
							IsError: true,
						}
					}
				}()
				done <- next(tctx, req)
			}()

			select {
			case res := <-done:
				return res
			case <-tctx.Done():
				return Result{
					Content: fmt.Sprintf("工具 %s 执行超时（%v），请缩小查询范围或稍后重试。", req.Tool.Name(), d),
					IsError: true,
				}
			}
		}
	}
}

// WithPanicRecover 捕获工具执行中的 panic，记录堆栈并转为可回喂模型的错误结果。
func WithPanicRecover(logger *slog.Logger) Middleware {
	if logger == nil {
		logger = slog.Default()
	}
	return func(next Handler) Handler {
		return func(ctx context.Context, req CallRequest) (res Result) {
			defer func() {
				if r := recover(); r != nil {
					logger.Error("tool panicked",
						"tool", req.Tool.Name(),
						"call_id", req.CallID,
						"panic", r,
						"stack", string(debug.Stack()),
					)
					res = Result{
						Content: fmt.Sprintf("工具 %s 发生内部错误（panic 已恢复）: %v", req.Tool.Name(), r),
						IsError: true,
					}
				}
			}()
			return next(ctx, req)
		}
	}
}

// WithTruncation 对超长工具返回做 UTF-8 安全截断，并附带可行动提示，防止单次返回撑爆上下文窗口。
func WithTruncation(maxRunes int) Middleware {
	return func(next Handler) Handler {
		return func(ctx context.Context, req CallRequest) Result {
			res := next(ctx, req)
			if maxRunes <= 0 {
				return res
			}
			runes := []rune(res.Content)
			if len(runes) <= maxRunes {
				return res
			}
			res.Truncated = true
			res.Content = fmt.Sprintf(
				"%s\n...[结果共 %d 字符，已截断前 %d 字符。请使用更精确的过滤条件重试。]",
				string(runes[:maxRunes]),
				len(runes),
				maxRunes,
			)
			return res
		}
	}
}
