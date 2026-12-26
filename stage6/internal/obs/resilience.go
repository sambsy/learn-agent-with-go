package obs

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"sync"
	"time"

	"learn-agent-with-go/stage6/internal/llm"
)

// BreakerState 表示熔断器状态。
type BreakerState string

const (
	BreakerClosed   BreakerState = "closed"
	BreakerOpen     BreakerState = "open"
	BreakerHalfOpen BreakerState = "half_open"
)

// ErrCircuitOpen 表示主 Provider 熔断器已打开。
var ErrCircuitOpen = errors.New("obs: circuit breaker is open")

// ErrBudgetExceeded 表示租户/会话成本预算已耗尽。
var ErrBudgetExceeded = errors.New("obs: tenant cost budget exceeded")

// CircuitBreaker 是线程安全的轻量级三态熔断器（closed -> open -> half_open）。
type CircuitBreaker struct {
	mu               sync.Mutex
	state            BreakerState
	consecutiveFails int
	failureThreshold int
	resetTimeout     time.Duration
	openedAt         time.Time
	nowFn            func() time.Time
}

// NewCircuitBreaker 创建熔断器。
func NewCircuitBreaker(failureThreshold int, resetTimeout time.Duration) *CircuitBreaker {
	if failureThreshold <= 0 {
		failureThreshold = 3
	}
	if resetTimeout <= 0 {
		resetTimeout = 30 * time.Second
	}
	return &CircuitBreaker{
		state:            BreakerClosed,
		failureThreshold: failureThreshold,
		resetTimeout:     resetTimeout,
		nowFn:            time.Now,
	}
}

func (cb *CircuitBreaker) State() BreakerState {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.state == BreakerOpen && cb.nowFn().Sub(cb.openedAt) >= cb.resetTimeout {
		return BreakerHalfOpen
	}
	return cb.state
}

func (cb *CircuitBreaker) Allow() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	switch cb.state {
	case BreakerClosed:
		return true
	case BreakerOpen:
		if cb.nowFn().Sub(cb.openedAt) >= cb.resetTimeout {
			cb.state = BreakerHalfOpen
			return true
		}
		return false
	case BreakerHalfOpen:
		return true
	default:
		return true
	}
}

func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.consecutiveFails = 0
	cb.state = BreakerClosed
}

func (cb *CircuitBreaker) RecordFailure() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.consecutiveFails++
	if cb.state == BreakerHalfOpen || cb.consecutiveFails >= cb.failureThreshold {
		cb.state = BreakerOpen
		cb.openedAt = cb.nowFn()
	}
}

// FallbackProvider 组合主备两个 llm.Provider + CircuitBreaker，实现自动降级切换。
type FallbackProvider struct {
	primary  llm.Provider
	fallback llm.Provider
	breaker  *CircuitBreaker
	metrics  *MetricsRegistry
}

// NewFallbackProvider 创建带熔断降级的 Provider 包装器。
func NewFallbackProvider(primary, fallback llm.Provider, breaker *CircuitBreaker, metrics *MetricsRegistry) *FallbackProvider {
	if breaker == nil {
		breaker = NewCircuitBreaker(3, 30*time.Second)
	}
	return &FallbackProvider{
		primary:  primary,
		fallback: fallback,
		breaker:  breaker,
		metrics:  metrics,
	}
}

func (p *FallbackProvider) Name() string {
	return p.primary.Name() + "+fallback:" + p.fallback.Name()
}

func (p *FallbackProvider) Generate(ctx context.Context, req llm.Request) (llm.Response, error) {
	if p.breaker.Allow() {
		resp, err := p.primary.Generate(ctx, req)
		if err == nil {
			p.breaker.RecordSuccess()
			p.updateMetric(0)
			return resp, nil
		}
		if llm.IsRetryableError(err) {
			p.breaker.RecordFailure()
			p.updateMetric(p.openFlag())
			if p.fallback != nil {
				return p.fallback.Generate(ctx, req)
			}
		}
		return llm.Response{}, err
	}
	if p.fallback != nil {
		return p.fallback.Generate(ctx, req)
	}
	return llm.Response{}, ErrCircuitOpen
}

func (p *FallbackProvider) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		if !p.breaker.Allow() {
			if p.fallback != nil {
				for ev, err := range p.fallback.Stream(ctx, req) {
					if !yield(ev, err) {
						return
					}
				}
				return
			}
			yield(llm.StreamEvent{}, ErrCircuitOpen)
			return
		}
		emitted := false
		for ev, err := range p.primary.Stream(ctx, req) {
			if err != nil {
				if llm.IsRetryableError(err) {
					p.breaker.RecordFailure()
					p.updateMetric(p.openFlag())
					if !emitted && p.fallback != nil {
						for fev, ferr := range p.fallback.Stream(ctx, req) {
							if !yield(fev, ferr) {
								return
							}
						}
						return
					}
				}
				yield(llm.StreamEvent{}, err)
				return
			}
			emitted = true
			if !yield(ev, nil) {
				return
			}
		}
		p.breaker.RecordSuccess()
		p.updateMetric(0)
	}
}

func (p *FallbackProvider) openFlag() int {
	if p.breaker.State() == BreakerOpen {
		return 1
	}
	return 0
}

func (p *FallbackProvider) updateMetric(open int) {
	if p.metrics != nil {
		p.metrics.SetBreakerState(p.primary.Name(), open)
	}
}

// ModelPrice 定义每百万 Token 的 USD 单价。
type ModelPrice struct {
	InputPer1M    float64
	CachedInput1M float64
	OutputPer1M   float64
}

// CostTracker 按租户累计预估费用并支持预算硬熔断。
type CostTracker struct {
	mu      sync.Mutex
	prices  map[string]ModelPrice
	spent   map[string]float64
	budgets map[string]float64
}

// NewCostTracker 创建费用与预算治理器。
func NewCostTracker(prices map[string]ModelPrice) *CostTracker {
	return &CostTracker{
		prices:  prices,
		spent:   make(map[string]float64),
		budgets: make(map[string]float64),
	}
}

func (c *CostTracker) SetBudget(tenant string, maxUSD float64) {
	c.mu.Lock()
	c.budgets[tenant] = maxUSD
	c.mu.Unlock()
}

func (c *CostTracker) CheckBudget(tenant string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	budget, ok := c.budgets[tenant]
	if !ok || budget <= 0 {
		return nil
	}
	if c.spent[tenant] >= budget {
		return fmt.Errorf("%w: tenant=%s spent=$%.4f budget=$%.4f", ErrBudgetExceeded, tenant, c.spent[tenant], budget)
	}
	return nil
}

func (c *CostTracker) Record(tenant, model string, u llm.Usage) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	price := c.prices[model]
	uncached := max(u.PromptTokens-u.CachedTokens, 0)
	cost := (float64(uncached)/1_000_000.0)*price.InputPer1M +
		(float64(u.CachedTokens)/1_000_000.0)*price.CachedInput1M +
		(float64(u.CompletionTokens)/1_000_000.0)*price.OutputPer1M
	c.spent[tenant] += cost
	return cost
}

func (c *CostTracker) Spent(tenant string) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.spent[tenant]
}
