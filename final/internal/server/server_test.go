package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"learn-agent-with-go/final/internal/llm"
	"learn-agent-with-go/final/internal/longmem"
	"learn-agent-with-go/final/internal/memory"
	"learn-agent-with-go/final/internal/obs"
	"learn-agent-with-go/final/internal/rag"
	"learn-agent-with-go/final/internal/tool"
	"learn-agent-with-go/final/internal/workflow"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newTestServer(authToken string) *Server {
	p := llm.NewOpenAIProvider(
		"http://llm.local/v1",
		"sk-test",
		"deepseek-flash",
		llm.WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			isStream := strings.Contains(string(raw), `"stream":true`)
			h := make(http.Header)
			if isStream {
				h.Set("Content-Type", "text/event-stream")
				sse := "data: {\"id\":\"1\",\"model\":\"deepseek-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好\"},\"finish_reason\":\"stop\"}]}\n\n" +
					"data: {\"id\":\"1\",\"model\":\"deepseek-flash\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n" +
					"data: [DONE]\n\n"
				return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(sse))}, nil
			}
			h.Set("Content-Type", "application/json")
			resp := `{"id":"2","model":"deepseek-flash","choices":[{"index":0,"message":{"role":"assistant","content":"Final Agent 响应成功"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}}`
			return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(resp))}, nil
		})}),
	)
	client := llm.NewClient(p, llm.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))

	embedder := rag.NewHashEmbedder(64)
	vec := rag.NewInMemoryVectorStore(embedder.ModelName(), embedder.Dimensions())
	bm25 := rag.NewBM25Store()
	pipeline := rag.NewPipeline(rag.NewRecursiveChunker(400, 80), embedder, vec, bm25, 8, 1)
	retriever := rag.NewHybridRetriever(embedder, vec, bm25, nil, rag.DefaultHybridConfig())

	reg := tool.NewRegistry()
	tool.RegisterBuiltinDemoTools(reg)
	reg.MustRegister(tool.NewKnowledgeSearchTool(retriever, rag.SearchFilter{TenantID: "learn-agent-with-go"}))

	return New(Config{AuthToken: authToken, Model: "deepseek-flash", ProviderName: "mock"}, Dependencies{
		Client:    client,
		Tracer:    obs.NewTracer(),
		Metrics:   obs.NewMetricsRegistry(),
		Costs:     obs.NewCostTracker(map[string]obs.ModelPrice{"deepseek-flash": {InputPer1M: 0.3, OutputPer1M: 1.2}}),
		Sessions:  memory.NewInMemoryStore(),
		LongMem:   longmem.NewStore(),
		Pipeline:  pipeline,
		Retriever: retriever,
		Registry:  reg,
		Checkpts:  workflow.NewInMemoryCheckpointStore(),
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

func TestFinalServerFullIntegration(t *testing.T) {
	srv := newTestServer("secret-token")
	h := srv.Handler()
	auth := "Bearer secret-token"

	// 1. /healthz
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "learn-agent-with-go-final") {
		t.Fatalf("unexpected healthz: %d %s", rec.Code, rec.Body.String())
	}

	// 2. Auth 401
	recUnauth := httptest.NewRecorder()
	h.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/v1/tools", nil))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", recUnauth.Code)
	}

	// 3. /v1/tools
	reqTools := httptest.NewRequest(http.MethodGet, "/v1/tools", nil)
	reqTools.Header.Set("Authorization", auth)
	recTools := httptest.NewRecorder()
	h.ServeHTTP(recTools, reqTools)
	if recTools.Code != http.StatusOK || !strings.Contains(recTools.Body.String(), "knowledge_search") {
		t.Fatalf("unexpected tools response: %d %s", recTools.Code, recTools.Body.String())
	}

	// 4. RAG ingest & tenant-isolated search
	ingestBody := `{"documents":[{"id":"d1","title":"安全规范","content":"禁止把真实 API Key 提交到 Git 仓库，必须使用 .env 管理。"}]}`
	reqIng := httptest.NewRequest(http.MethodPost, "/v1/rag/ingest", strings.NewReader(ingestBody))
	reqIng.Header.Set("Authorization", auth)
	reqIng.Header.Set("X-Tenant-Id", "learn-agent-with-go")
	recIng := httptest.NewRecorder()
	h.ServeHTTP(recIng, reqIng)
	if recIng.Code != http.StatusOK {
		t.Fatalf("rag ingest failed: %d %s", recIng.Code, recIng.Body.String())
	}

	reqSearch := httptest.NewRequest(http.MethodPost, "/v1/rag/search", strings.NewReader(`{"query":"API Key"}`))
	reqSearch.Header.Set("Authorization", auth)
	reqSearch.Header.Set("X-Tenant-Id", "other-tenant")
	recSearch := httptest.NewRecorder()
	h.ServeHTTP(recSearch, reqSearch)
	if recSearch.Code != http.StatusOK || strings.Contains(recSearch.Body.String(), "禁止把真实") {
		t.Fatalf("tenant isolation violated: %s", recSearch.Body.String())
	}

	// 5. Long-term memory + Agent Run + Session lifecycle
	reqMem := httptest.NewRequest(http.MethodPost, "/v1/memories", strings.NewReader(`{"kind":"semantic","content":"用户偏好用 Go 语言编写服务端"}`))
	reqMem.Header.Set("Authorization", auth)
	reqMem.Header.Set("X-Tenant-Id", "learn-agent-with-go")
	reqMem.Header.Set("X-User-Id", "u1")
	recMem := httptest.NewRecorder()
	h.ServeHTTP(recMem, reqMem)
	if recMem.Code != http.StatusCreated {
		t.Fatalf("add memory failed: %d %s", recMem.Code, recMem.Body.String())
	}

	reqAgent := httptest.NewRequest(http.MethodPost, "/v1/agent/run", strings.NewReader(`{"session_id":"s1","input":"你好"}`))
	reqAgent.Header.Set("Authorization", auth)
	reqAgent.Header.Set("X-Tenant-Id", "learn-agent-with-go")
	reqAgent.Header.Set("X-User-Id", "u1")
	recAgent := httptest.NewRecorder()
	h.ServeHTTP(recAgent, reqAgent)
	if recAgent.Code != http.StatusOK || !strings.Contains(recAgent.Body.String(), "Final Agent 响应成功") {
		t.Fatalf("agent run failed: %d %s", recAgent.Code, recAgent.Body.String())
	}

	reqSess := httptest.NewRequest(http.MethodGet, "/v1/sessions/s1", nil)
	reqSess.Header.Set("Authorization", auth)
	recSess := httptest.NewRecorder()
	h.ServeHTTP(recSess, reqSess)
	if recSess.Code != http.StatusOK || !strings.Contains(recSess.Body.String(), `"count":2`) {
		t.Fatalf("unexpected session history: %d %s", recSess.Code, recSess.Body.String())
	}

	// 6. Workflow HITL start -> CAS 409 -> resume completed
	reqWFStart := httptest.NewRequest(http.MethodPost, "/v1/workflow/approval/start", strings.NewReader(`{"thread_id":"t-1","action":"deploy_prod"}`))
	reqWFStart.Header.Set("Authorization", auth)
	recWFStart := httptest.NewRecorder()
	h.ServeHTTP(recWFStart, reqWFStart)
	var cp workflow.Checkpoint
	if err := json.Unmarshal(recWFStart.Body.Bytes(), &cp); err != nil || cp.Status != workflow.StatusPaused {
		t.Fatalf("expected paused checkpoint, got %d %s", recWFStart.Code, recWFStart.Body.String())
	}

	// 错误版本号触发 409 Conflict
	conflictPayload, _ := json.Marshal(map[string]any{"thread_id": "t-1", "expected_version": cp.Version + 99, "approved": true})
	reqConflict := httptest.NewRequest(http.MethodPost, "/v1/workflow/approval/resume", bytes.NewReader(conflictPayload))
	reqConflict.Header.Set("Authorization", auth)
	recConflict := httptest.NewRecorder()
	h.ServeHTTP(recConflict, reqConflict)
	if recConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 CAS conflict, got %d %s", recConflict.Code, recConflict.Body.String())
	}

	okPayload, _ := json.Marshal(map[string]any{"thread_id": "t-1", "expected_version": cp.Version, "approved": true, "comment": "LGTM"})
	reqResume := httptest.NewRequest(http.MethodPost, "/v1/workflow/approval/resume", bytes.NewReader(okPayload))
	reqResume.Header.Set("Authorization", auth)
	recResume := httptest.NewRecorder()
	h.ServeHTTP(recResume, reqResume)
	var cpDone workflow.Checkpoint
	if err := json.Unmarshal(recResume.Body.Bytes(), &cpDone); err != nil || cpDone.Status != workflow.StatusCompleted {
		t.Fatalf("expected completed checkpoint, got %d %s", recResume.Code, recResume.Body.String())
	}

	// 7. /v1/chat/stream SSE + /metrics
	reqSSE := httptest.NewRequest(http.MethodPost, "/v1/chat/stream", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	reqSSE.Header.Set("Authorization", auth)
	reqSSE.Header.Set("X-Tenant-Id", "learn-agent-with-go")
	recSSE := httptest.NewRecorder()
	h.ServeHTTP(recSSE, reqSSE)
	if recSSE.Code != http.StatusOK || recSSE.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("unexpected SSE headers/code: %d", recSSE.Code)
	}
	if !strings.Contains(recSSE.Body.String(), "event: delta") || !strings.Contains(recSSE.Body.String(), "event: done") {
		t.Fatalf("unexpected SSE body: %s", recSSE.Body.String())
	}

	recM := httptest.NewRecorder()
	h.ServeHTTP(recM, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(recM.Body.String(), `llm_tokens_total{model="deepseek-flash",tenant="learn-agent-with-go",type="input"}`) {
		t.Fatalf("missing metrics: %s", recM.Body.String())
	}
}
