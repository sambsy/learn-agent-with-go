package llm

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"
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

// rateLimiter 提供并发信号量 + 可选 QPS 间隔限流（纯标准库实现）。
type rateLimiter struct {
	sem      chan struct{}
	mu       sync.Mutex
	interval time.Duration
	nextTime time.Time
}

func newRateLimiter(maxConcurrent int, rps float64) *rateLimiter {
	var sem chan struct{}
	if maxConcurrent > 0 {
		sem = make(chan struct{}, maxConcurrent)
	}
	var interval time.Duration
	if rps > 0 {
		interval = time.Duration(float64(time.Second) / rps)
	}
	return &rateLimiter{
		sem:      sem,
		interval: interval,
	}
}

// Acquire 获取并发槽位并遵守 QPS 间隔；返回释放函数。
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

	if l.interval > 0 {
		l.mu.Lock()
		now := time.Now()
		wait := time.Duration(0)
		if l.nextTime.After(now) {
			wait = l.nextTime.Sub(now)
			l.nextTime = l.nextTime.Add(l.interval)
		} else {
			l.nextTime = now.Add(l.interval)
		}
		l.mu.Unlock()

		if err := sleepWithContext(ctx, wait); err != nil {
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
