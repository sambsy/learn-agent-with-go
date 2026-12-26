package server

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"learn-agent-with-go/stage6/internal/llm"
	"learn-agent-with-go/stage6/internal/obs"
)

// Config 配置 HTTP/SSE 生产网关。
type Config struct {
	AuthToken         string // 若非空则校验 Bearer Token
	HeartbeatInterval time.Duration
	Model             string
	TenantHeader      string
}

// Server 提供 /healthz、/metrics 与 SSE 流式对话接口 /v1/chat/stream。
type Server struct {
	cfg     Config
	client  *llm.Client
	tracer  *obs.Tracer
	metrics *obs.MetricsRegistry
	costs   *obs.CostTracker
	logger  *slog.Logger
	mux     *http.ServeMux
}

// New 创建 HTTP/SSE 服务实例。
func New(cfg Config, client *llm.Client, tracer *obs.Tracer, metrics *obs.MetricsRegistry, costs *obs.CostTracker, logger *slog.Logger) *Server {
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.TenantHeader == "" {
		cfg.TenantHeader = "X-Tenant-Id"
	}
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		cfg:     cfg,
		client:  client,
		tracer:  tracer,
		metrics: metrics,
		costs:   costs,
		logger:  logger,
		mux:     http.NewServeMux(),
	}
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /metrics", s.handleMetrics)
	s.mux.HandleFunc("POST /v1/chat/stream", s.withAuth(s.handleChatStream))
	return s
}

// Handler 返回挂载了根中间件的 http.Handler。
func (s *Server) Handler() http.Handler {
	return s.withRecover(s.mux)
}

func (s *Server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("http handler panicked", "path", r.URL.Path, "panic", rec)
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.AuthToken != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if got != s.cfg.AuthToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	if s.metrics == nil {
		return
	}
	_, _ = w.Write([]byte(s.metrics.RenderPrometheus()))
}

type chatStreamRequest struct {
	Model    string        `json:"model,omitempty"`
	Messages []llm.Message `json:"messages"`
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request) {
	tenant := strings.TrimSpace(r.Header.Get(s.cfg.TenantHeader))
	if tenant == "" {
		tenant = "default"
	}

	if s.costs != nil {
		if err := s.costs.CheckBudget(tenant); err != nil {
			http.Error(w, err.Error(), http.StatusTooManyRequests)
			return
		}
	}

	var req chatStreamRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
		http.Error(w, "invalid request body: messages required", http.StatusBadRequest)
		return
	}
	if req.Model == "" {
		req.Model = s.cfg.Model
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	// 关键生产 SSE 响应头：禁用 Nginx/反向代理缓冲，防止流式输出卡死后一次性吐出。
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// 以 r.Context() 为根：客户端断连时立刻向下游 LLM 传播取消信号，停止计费。
	ctx := r.Context()
	var span *obs.Span
	if s.tracer != nil {
		ctx, span = s.tracer.StartSpan(ctx, "http.chat.stream")
		span.SetAttribute(obs.AttrTenantID, tenant)
		span.SetAttribute(obs.AttrGenAIRequestModel, req.Model)
		defer span.End()
	}

	w.Header().Set("X-Trace-Id", obs.TraceIDFromContext(ctx))
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, ": keep-alive\n\n")
	flusher.Flush()

	var (
		finishReason llm.FinishReason
		finalUsage   *llm.Usage
	)

	for ev, err := range s.client.Stream(ctx, llm.Request{Model: req.Model, Messages: req.Messages}) {
		if err != nil {
			if span != nil {
				span.RecordError(err)
			}
			if s.metrics != nil {
				s.metrics.RecordAgentRun("error", 1)
			}
			errPayload, _ := json.Marshal(map[string]string{"error": err.Error()})
			_, _ = fmt.Fprintf(w, "event: error\ndata: %s\n\n", errPayload)
			flusher.Flush()
			return
		}

		switch ev.Type {
		case llm.StreamEventDelta:
			b, _ := json.Marshal(map[string]string{"delta": ev.TextDelta})
			_, _ = fmt.Fprintf(w, "event: delta\ndata: %s\n\n", b)
			flusher.Flush()
		case llm.StreamEventUsage:
			finalUsage = ev.Usage
		case llm.StreamEventDone:
			finishReason = ev.FinishReason
			if ev.Usage != nil {
				finalUsage = ev.Usage
			}
			if span != nil {
				span.SetAttribute(obs.AttrTTFTMs, ev.TTFT.Milliseconds())
				span.SetAttribute(obs.AttrGenAIFinishReason, string(ev.FinishReason))
			}
		}
	}

	if finalUsage != nil {
		if span != nil {
			span.SetAttribute(obs.AttrGenAIInputTokens, finalUsage.PromptTokens)
			span.SetAttribute(obs.AttrGenAIOutputTokens, finalUsage.CompletionTokens)
			span.SetAttribute(obs.AttrGenAICachedTokens, finalUsage.CachedTokens)
		}
		if s.metrics != nil {
			s.metrics.RecordTokens(req.Model, "input", tenant, finalUsage.PromptTokens)
			s.metrics.RecordTokens(req.Model, "output", tenant, finalUsage.CompletionTokens)
		}
		if s.costs != nil {
			costUSD := s.costs.Record(tenant, req.Model, *finalUsage)
			if span != nil {
				span.SetAttribute(obs.AttrCostUSD, costUSD)
			}
			if s.metrics != nil {
				s.metrics.RecordCost(req.Model, tenant, costUSD)
			}
		}
	}
	if s.metrics != nil {
		rsn := string(finishReason)
		if rsn == "" {
			rsn = "stop"
		}
		s.metrics.RecordAgentRun(rsn, 1)
	}

	donePayload, _ := json.Marshal(map[string]any{"finish_reason": finishReason, "usage": finalUsage})
	_, _ = fmt.Fprintf(w, "event: done\ndata: %s\n\n", donePayload)
	flusher.Flush()
}
