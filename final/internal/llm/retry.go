package llm

import (
	"context"
	"math"
	"math/rand/v2"
	"time"

	"golang.org/x/time/rate"
)

// RetryPolicy 控制指数退避与 Full Jitter 参数。
type RetryPolicy struct {
	MaxRetries int
	BaseDelay  time.Duration
	MaxDelay   time.Duration
	// randFloat 可在测试中注入固定随机源，默认为 rand.Float64。
	randFloat func() float64
}

// NextDelay 计算第 attempt 次（从 0 开始）失败后的退避等待时间。
// 采用 AWS 推荐的 Full Jitter：random_between(0, min(MaxDelay, BaseDelay * 2^attempt))。
func (p RetryPolicy) NextDelay(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		if p.MaxDelay > 0 && retryAfter > p.MaxDelay {
			return p.MaxDelay
		}
		return retryAfter
	}
	base := p.BaseDelay
	if base <= 0 {
		base = 500 * time.Millisecond
	}
	maxDelay := p.MaxDelay
	if maxDelay <= 0 {
		maxDelay = 10 * time.Second
	}

	// 防止移位溢出
	exp := min(attempt, 30)
	capDelay := base * (1 << exp)
	if capDelay > maxDelay || capDelay <= 0 {
		capDelay = maxDelay
	}

	r := rand.Float64
	if p.randFloat != nil {
		r = p.randFloat
	}
	return time.Duration(r() * float64(capDelay))
}

// sleepWithContext 可被 ctx.Done() 立即打断的等待函数，避免 time.Sleep 阻塞取消。
func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// rateLimiter 组合并发信号量与 golang.org/x/time/rate 标准令牌桶限流器。
type rateLimiter struct {
	sem chan struct{}
	rps *rate.Limiter
}

func newRateLimiter(maxConcurrent int, rps float64) *rateLimiter {
	var sem chan struct{}
	if maxConcurrent > 0 {
		sem = make(chan struct{}, maxConcurrent)
	}
	var limiter *rate.Limiter
	if rps > 0 {
		burst := max(1, int(math.Ceil(rps)))
		limiter = rate.NewLimiter(rate.Limit(rps), burst)
	}
	return &rateLimiter{
		sem: sem,
		rps: limiter,
	}
}

// Acquire 获取并发槽位并等待令牌桶放行；被 ctx 取消时自动释放并发槽位并归还预约。
func (l *rateLimiter) Acquire(ctx context.Context) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	if l.sem != nil {
		select {
		case l.sem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if l.rps != nil {
		if err := l.rps.Wait(ctx); err != nil {
			if l.sem != nil {
				<-l.sem
			}
			return nil, err
		}
	}

	released := false
	return func() {
		if !released && l.sem != nil {
			released = true
			<-l.sem
		}
	}, nil
}
