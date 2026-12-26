package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"learn-agent-with-go/final/internal/agent"
	"learn-agent-with-go/final/internal/llm"
	"learn-agent-with-go/final/internal/longmem"
	"learn-agent-with-go/final/internal/memory"
	"learn-agent-with-go/final/internal/obs"
	"learn-agent-with-go/final/internal/rag"
	"learn-agent-with-go/final/internal/tool"
	"learn-agent-with-go/final/internal/workflow"
)

// Config 配置整合后的 learn-agent-with-go 生产服务网关。
type Config struct {
	AuthToken         string // 若非空则对业务接口校验 Bearer Token
	HeartbeatInterval time.Duration
	Model             string
	ProviderName      string
	SystemPrompt      string
	MaxSteps          int
	TenantHeader      string
	UserHeader        string
}

// Dependencies 注入所有整合的子模块依赖。
type Dependencies struct {
	Client    *llm.Client
	Tracer    *obs.Tracer
	Metrics   *obs.MetricsRegistry
	Costs     *obs.CostTracker
	Sessions  *memory.InMemoryStore
	LongMem   *longmem.Store
	Pipeline  *rag.Pipeline
	Retriever *rag.HybridRetriever
	Registry  *tool.Registry
	Executor  *tool.Executor
	Workflow  *workflow.StateGraph
	Checkpts  workflow.CheckpointStore
	Logger    *slog.Logger
}

// Server 整合全部阶段能力，对外提供统一的 REST + SSE 服务接口。
type Server struct {
	cfg       Config
	client    *llm.Client
	tracer    *obs.Tracer
	metrics   *obs.MetricsRegistry
	costs     *obs.CostTracker
	sessions  *memory.InMemoryStore
	longmem   *longmem.Store
	pipeline  *rag.Pipeline
	retriever *rag.HybridRetriever
	registry  *tool.Registry
	executor  *tool.Executor
	wf        *workflow.StateGraph
	checkpts  workflow.CheckpointStore
	logger    *slog.Logger
	mux       *http.ServeMux
}

// New 创建完整的 learn-agent-with-go HTTP/SSE 服务实例。
func New(cfg Config, deps Dependencies) *Server {
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = 15 * time.Second
	}
	if cfg.TenantHeader == "" {
		cfg.TenantHeader = "X-Tenant-Id"
	}
	if cfg.UserHeader == "" {
		cfg.UserHeader = "X-User-Id"
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 8
	}
	if cfg.SystemPrompt == "" {
		cfg.SystemPrompt = "你是 learn-agent-with-go 智能助手。回答私有知识或项目细节问题时优先调用 knowledge_search；需要计算或查询天气时调用对应工具。"
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.Sessions == nil {
		deps.Sessions = memory.NewInMemoryStore()
	}
	if deps.LongMem == nil {
		deps.LongMem = longmem.NewStore()
	}
	if deps.Registry == nil {
		deps.Registry = tool.NewRegistry()
	}
	if deps.Executor == nil {
		deps.Executor = tool.NewExecutor(deps.Registry, 4, tool.WithLogging(deps.Logger), tool.WithTimeout(10*time.Second), tool.WithPanicRecover(deps.Logger))
	}
	if deps.Checkpts == nil {
		deps.Checkpts = workflow.NewInMemoryCheckpointStore()
	}
	if deps.Workflow == nil {
		deps.Workflow = buildDefaultApprovalGraph(deps.Checkpts)
	}

	s := &Server{
		cfg:       cfg,
		client:    deps.Client,
		tracer:    deps.Tracer,
		metrics:   deps.Metrics,
		costs:     deps.Costs,
		sessions:  deps.Sessions,
		longmem:   deps.LongMem,
		pipeline:  deps.Pipeline,
		retriever: deps.Retriever,
		registry:  deps.Registry,
		executor:  deps.Executor,
		wf:        deps.Workflow,
		checkpts:  deps.Checkpts,
		logger:    deps.Logger,
		mux:       http.NewServeMux(),
	}

	// 运维与可观测端点
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /metrics", s.handleMetrics)

	// 工具与能力自检
	s.mux.HandleFunc("GET /v1/tools", s.withAuth(s.handleListTools))

	// 基础流式对话（SSE）
	s.mux.HandleFunc("POST /v1/chat/stream", s.withAuth(s.handleChatStream))

	// ReAct Agent（整合 Session + LongMem + RAG Tool + Tools + Obs）
	s.mux.HandleFunc("POST /v1/agent/run", s.withAuth(s.handleAgentRun))

	// 会话管理
	s.mux.HandleFunc("GET /v1/sessions/{id}", s.withAuth(s.handleGetSession))
	s.mux.HandleFunc("DELETE /v1/sessions/{id}", s.withAuth(s.handleDeleteSession))

	// 长期记忆管理
	s.mux.HandleFunc("GET /v1/memories", s.withAuth(s.handleListMemories))
	s.mux.HandleFunc("POST /v1/memories", s.withAuth(s.handleAddMemory))

	// RAG 知识库摄取与混合检索
	s.mux.HandleFunc("POST /v1/rag/ingest", s.withAuth(s.handleRAGIngest))
	s.mux.HandleFunc("POST /v1/rag/search", s.withAuth(s.handleRAGSearch))

	// 有状态工作流（HITL 人工审批挂起与 CAS 乐观锁恢复）
	s.mux.HandleFunc("POST /v1/workflow/approval/start", s.withAuth(s.handleWorkflowStart))
	s.mux.HandleFunc("POST /v1/workflow/approval/resume", s.withAuth(s.handleWorkflowResume))

	return s
}

// buildDefaultApprovalGraph 构建默认的人工审批工作流：prepare -> approve(InterruptError) -> execute。
func buildDefaultApprovalGraph(store workflow.CheckpointStore) *workflow.StateGraph {
	g := workflow.NewStateGraph(workflow.WithCheckpointStore(store), workflow.WithMaxSupersteps(10))
	g.SetEntryPoint("prepare")

	g.AddNode("prepare", func(_ context.Context, snap workflow.State) (workflow.State, error) {
		action, _ := snap["action"].(string)
		if action == "" {
			action = "unspecified"
		}
		return workflow.State{
			"prepared": true,
			"summary":  fmt.Sprintf("待审批操作: %s", action),
		}, nil
	})

	g.AddNode("approve", func(_ context.Context, snap workflow.State) (workflow.State, error) {
		if approved, ok := snap["approved"].(bool); ok {
			return workflow.State{"decision_recorded": true, "approved": approved}, nil
		}
		return nil, &workflow.InterruptError{
			Reason: "awaiting human approval",
			Payload: map[string]any{
				"action":  snap["action"],
				"summary": snap["summary"],
			},
		}
	})

	g.AddNode("execute", func(_ context.Context, snap workflow.State) (workflow.State, error) {
		approved, _ := snap["approved"].(bool)
		if !approved {
			return workflow.State{"result": "rejected_by_human"}, nil
		}
		comment, _ := snap["comment"].(string)
		return workflow.State{"result": "executed", "comment": comment}, nil
	})

	g.AddEdge("prepare", "approve")
	g.AddEdge("approve", "execute")
	g.AddEdge("execute", workflow.EndNode)
	return g
}

// Handler 返回挂载了 Panic 恢复中间件的根 http.Handler。
func (s *Server) Handler() http.Handler {
	return s.withRecover(s.mux)
}

func (s *Server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("http handler panicked", "path", r.URL.Path, "panic", rec)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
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
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) tenantAndUser(r *http.Request) (tenant, user string) {
	tenant = strings.TrimSpace(r.Header.Get(s.cfg.TenantHeader))
	if tenant == "" {
		tenant = "default"
	}
	user = strings.TrimSpace(r.Header.Get(s.cfg.UserHeader))
	if user == "" {
		user = "default"
	}
	return tenant, user
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	defs := s.registry.Definitions()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"service":  "learn-agent-with-go-final",
		"model":    s.cfg.Model,
		"provider": s.cfg.ProviderName,
		"tools":    len(defs),
		"rag":      s.retriever != nil && s.pipeline != nil,
		"workflow": s.wf != nil,
	})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if s.metrics == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	s.metrics.Handler().ServeHTTP(w, r)
}

func (s *Server) handleListTools(w http.ResponseWriter, _ *http.Request) {
	defs := s.registry.Definitions()
	type toolInfo struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		RiskLevel   string          `json:"risk_level"`
		Parameters  json.RawMessage `json:"parameters"`
	}
	out := make([]toolInfo, 0, len(defs))
	for _, d := range defs {
		risk := "read"
		if t, ok := s.registry.Get(d.Function.Name); ok {
			risk = string(t.RiskLevel())
		}
		out = append(out, toolInfo{
			Name:        d.Function.Name,
			Description: d.Function.Description,
			RiskLevel:   risk,
			Parameters:  d.Function.Parameters,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tools": out})
}

type chatStreamRequest struct {
	SessionID string        `json:"session_id,omitempty"`
	Model     string        `json:"model,omitempty"`
	Messages  []llm.Message `json:"messages"`
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request) {
	tenant, _ := s.tenantAndUser(r)

	if s.costs != nil {
		if err := s.costs.CheckBudget(tenant); err != nil {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": err.Error()})
			return
		}
	}

	var req chatStreamRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body: messages required"})
		return
	}
	if req.Model == "" {
		req.Model = s.cfg.Model
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}

	// 若提供 session_id，则自动拼入历史会话并在结束时写回
	msgs := req.Messages
	if req.SessionID != "" {
		prior := s.sessions.History(req.SessionID)
		msgs = append(prior, req.Messages...)
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ctx := r.Context()
	var span *obs.Span
	if s.tracer != nil {
		ctx, span = s.tracer.StartSpan(ctx, "http.chat.stream")
		span.SetAttribute(obs.AttrTenantID, tenant)
		span.SetAttribute(obs.AttrGenAIOperationName, "chat")
		span.SetAttribute(obs.AttrGenAIProviderName, s.cfg.ProviderName)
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
		assistantBuf strings.Builder
	)

	for ev, err := range s.client.Stream(ctx, llm.Request{Model: req.Model, Messages: msgs}) {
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
			assistantBuf.WriteString(ev.TextDelta)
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

	if req.SessionID != "" {
		s.sessions.Append(req.SessionID, req.Messages...)
		if assistantBuf.Len() > 0 {
			s.sessions.Append(req.SessionID, llm.Message{Role: llm.RoleAssistant, Content: assistantBuf.String()})
		}
	}

	s.recordUsageAndCost(tenant, req.Model, finalUsage, span, string(finishReason))

	donePayload, _ := json.Marshal(map[string]any{"finish_reason": finishReason, "usage": finalUsage, "session_id": req.SessionID})
	_, _ = fmt.Fprintf(w, "event: done\ndata: %s\n\n", donePayload)
	flusher.Flush()
}

type agentRunRequest struct {
	SessionID string `json:"session_id,omitempty"`
	Input     string `json:"input"`
	Model     string `json:"model,omitempty"`
	MaxSteps  int    `json:"max_steps,omitempty"`
}

func (s *Server) handleAgentRun(w http.ResponseWriter, r *http.Request) {
	tenant, user := s.tenantAndUser(r)

	if s.costs != nil {
		if err := s.costs.CheckBudget(tenant); err != nil {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": err.Error()})
			return
		}
	}

	var req agentRunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Input) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body: input required"})
		return
	}
	if req.Model == "" {
		req.Model = s.cfg.Model
	}
	maxSteps := req.MaxSteps
	if maxSteps <= 0 {
		maxSteps = s.cfg.MaxSteps
	}

	ctx := r.Context()
	var span *obs.Span
	if s.tracer != nil {
		ctx, span = s.tracer.StartSpan(ctx, "http.agent.run")
		span.SetAttribute(obs.AttrTenantID, tenant)
		span.SetAttribute(obs.AttrGenAIOperationName, "invoke_agent")
		span.SetAttribute(obs.AttrGenAIProviderName, s.cfg.ProviderName)
		span.SetAttribute(obs.AttrGenAIRequestModel, req.Model)
		defer span.End()
	}

	// 组合系统提示词：静态核心指令 + 租户用户长期记忆（位于尾部，保护前缀缓存）
	sysPrompt := s.cfg.SystemPrompt
	memText := longmem.FormatForContext(s.longmem.List(tenant, user))
	if memText != "" {
		sysPrompt = sysPrompt + "\n\n" + memText
	}

	var prior []llm.Message
	if req.SessionID != "" {
		prior = s.sessions.History(req.SessionID)
	}

	var toolCalls []string
	ag := agent.New(s.client, s.registry, s.executor, agent.Config{
		Model:        req.Model,
		SystemPrompt: sysPrompt,
		MaxSteps:     maxSteps,
		OnEvent: func(ev agent.Event) {
			if ev.Kind == agent.EventToolDone && ev.ToolResult != nil {
				toolCalls = append(toolCalls, ev.ToolResult.ToolName)
				if s.metrics != nil {
					status := "ok"
					if ev.ToolResult.Result.IsError {
						status = "error"
					}
					s.metrics.RecordToolCall(ev.ToolResult.ToolName, status)
				}
			}
		},
	})

	res, err := ag.Run(ctx, req.Input, prior...)
	if err != nil {
		if span != nil {
			span.RecordError(err)
		}
		if s.metrics != nil {
			s.metrics.RecordAgentRun("error", res.Steps)
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}

	if req.SessionID != "" {
		s.sessions.Replace(req.SessionID, res.Messages)
	}

	usageCopy := res.TotalUsage
	s.recordUsageAndCost(tenant, req.Model, &usageCopy, span, string(res.TerminationReason))
	if s.metrics != nil {
		s.metrics.RecordAgentRun(string(res.TerminationReason), res.Steps)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"trace_id":           obs.TraceIDFromContext(ctx),
		"session_id":         req.SessionID,
		"answer":             res.FinalAnswer,
		"steps":              res.Steps,
		"termination_reason": res.TerminationReason,
		"tools_called":       toolCalls,
		"usage":              res.TotalUsage,
		"duration_ms":        res.Duration.Milliseconds(),
	})
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	history := s.sessions.History(id)
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": id,
		"messages":   history,
		"count":      len(history),
	})
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.sessions.Clear(id)
	writeJSON(w, http.StatusOK, map[string]any{"session_id": id, "cleared": true})
}

func (s *Server) handleListMemories(w http.ResponseWriter, r *http.Request) {
	tenant, user := s.tenantAndUser(r)
	items := s.longmem.List(tenant, user)
	writeJSON(w, http.StatusOK, map[string]any{"memories": items})
}

type addMemoryRequest struct {
	Kind    string `json:"kind"`
	Content string `json:"content"`
	Source  string `json:"source,omitempty"`
}

func (s *Server) handleAddMemory(w http.ResponseWriter, r *http.Request) {
	tenant, user := s.tenantAndUser(r)
	var req addMemoryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Content) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body: content required"})
		return
	}
	entry := s.longmem.Add(tenant, user, longmem.Kind(req.Kind), req.Content, req.Source)
	writeJSON(w, http.StatusCreated, entry)
}

type ragIngestRequest struct {
	Documents []rag.Document `json:"documents"`
}

func (s *Server) handleRAGIngest(w http.ResponseWriter, r *http.Request) {
	if s.pipeline == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "rag pipeline not configured"})
		return
	}
	tenant, _ := s.tenantAndUser(r)
	var req ragIngestRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Documents) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body: documents required"})
		return
	}
	// 强制以请求租户覆写文档 TenantID，杜绝越权注入他人租户知识库
	for i := range req.Documents {
		req.Documents[i].TenantID = tenant
		if req.Documents[i].ID == "" {
			req.Documents[i].ID = "doc-" + uuid.NewString()
		}
	}
	stats, err := s.pipeline.Ingest(r.Context(), req.Documents)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

type ragSearchRequest struct {
	Query string   `json:"query"`
	Roles []string `json:"roles,omitempty"`
}

func (s *Server) handleRAGSearch(w http.ResponseWriter, r *http.Request) {
	if s.retriever == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "rag retriever not configured"})
		return
	}
	tenant, _ := s.tenantAndUser(r)
	var req ragSearchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Query) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body: query required"})
		return
	}
	filter := rag.SearchFilter{
		TenantID:     tenant,
		AllowedRoles: req.Roles,
	}
	hits, err := s.retriever.Retrieve(r.Context(), req.Query, filter)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tenant":    tenant,
		"hits":      hits,
		"formatted": rag.FormatCitations(hits),
	})
}

type workflowStartRequest struct {
	ThreadID string `json:"thread_id"`
	Action   string `json:"action"`
}

func (s *Server) handleWorkflowStart(w http.ResponseWriter, r *http.Request) {
	var req workflowStartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ThreadID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body: thread_id required"})
		return
	}
	cp, err := s.wf.Run(r.Context(), req.ThreadID, workflow.State{
		"action": req.Action,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, cp)
}

type workflowResumeRequest struct {
	ThreadID        string `json:"thread_id"`
	ExpectedVersion int    `json:"expected_version"`
	Approved        bool   `json:"approved"`
	Comment         string `json:"comment,omitempty"`
}

func (s *Server) handleWorkflowResume(w http.ResponseWriter, r *http.Request) {
	var req workflowResumeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ThreadID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body: thread_id required"})
		return
	}
	cp, err := s.wf.Resume(r.Context(), req.ThreadID, req.ExpectedVersion, workflow.State{
		"approved": req.Approved,
		"comment":  req.Comment,
	})
	if err != nil {
		if errors.Is(err, workflow.ErrVersionConflict) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, cp)
}

func (s *Server) recordUsageAndCost(tenant, model string, usage *llm.Usage, span *obs.Span, finishReason string) {
	if usage != nil {
		if span != nil {
			span.SetAttribute(obs.AttrGenAIInputTokens, usage.PromptTokens)
			span.SetAttribute(obs.AttrGenAIOutputTokens, usage.CompletionTokens)
			span.SetAttribute(obs.AttrGenAICacheReadInputTokens, usage.CachedTokens)
		}
		if s.metrics != nil {
			s.metrics.RecordTokens(model, "input", tenant, usage.PromptTokens)
			s.metrics.RecordTokens(model, "output", tenant, usage.CompletionTokens)
		}
		if s.costs != nil {
			costUSD := s.costs.Record(tenant, model, *usage)
			if span != nil {
				span.SetAttribute(obs.AttrCostUSD, costUSD)
			}
			if s.metrics != nil {
				s.metrics.RecordCost(model, tenant, costUSD)
			}
		}
	}
	if s.metrics != nil && finishReason != "" {
		s.metrics.RecordAgentRun(finishReason, 1)
	}
}
