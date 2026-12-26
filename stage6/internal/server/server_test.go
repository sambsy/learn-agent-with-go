package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"learn-agent-with-go/stage6/internal/llm"
	"learn-agent-with-go/stage6/internal/obs"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newTestServer(authToken string) *Server {
	p := llm.NewOpenAIProvider(
		"http://llm.local/v1",
		"sk-test",
		"deepseek-flash",
		llm.WithHTTPClient(&http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Content-Type", "text/event-stream")
			sse := "data: {\"id\":\"1\",\"model\":\"deepseek-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好\"},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: {\"id\":\"1\",\"model\":\"deepseek-flash\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n" +
				"data: [DONE]\n\n"
			return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(sse))}, nil
		})}),
	)
	client := llm.NewClient(p, llm.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	tr := obs.NewTracer()
	m := obs.NewMetricsRegistry()
	ct := obs.NewCostTracker(map[string]obs.ModelPrice{
		"deepseek-flash": {InputPer1M: 0.3, OutputPer1M: 1.2},
	})
	return New(Config{AuthToken: authToken, Model: "deepseek-flash"}, client, tr, m, ct, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestServerHealthAuthSSEAndMetrics(t *testing.T) {
	srv := newTestServer("secret-token")
	h := srv.Handler()

	// 1. /healthz
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ok") {
		t.Fatalf("unexpected healthz: %d %s", rec.Code, rec.Body.String())
	}

	// 2. Auth 401
	recUnauth := httptest.NewRecorder()
	h.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodPost, "/v1/chat/stream", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`)))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", recUnauth.Code)
	}

	// 3. /v1/chat/stream SSE headers + events
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/stream", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer secret-token")
	req.Header.Set("X-Tenant-Id", "learn-agent-with-go")
	recSSE := httptest.NewRecorder()
	h.ServeHTTP(recSSE, req)
	if recSSE.Code != http.StatusOK {
		t.Fatalf("expected 200 SSE, got %d %s", recSSE.Code, recSSE.Body.String())
	}
	if recSSE.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("expected X-Accel-Buffering: no")
	}
	body := recSSE.Body.String()
	if !strings.Contains(body, "event: delta") || !strings.Contains(body, "你好") || !strings.Contains(body, "event: done") {
		t.Fatalf("unexpected SSE body:\n%s", body)
	}

	// 4. /metrics 应包含刚才记录的 Token 与终态指标
	recM := httptest.NewRecorder()
	h.ServeHTTP(recM, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	prom := recM.Body.String()
	if !strings.Contains(prom, `llm_tokens_total{model="deepseek-flash",type="input",tenant="learn-agent-with-go"} 10`) {
		t.Fatalf("expected input token metric, got:\n%s", prom)
	}
	if !strings.Contains(prom, `agent_termination_reason_total{reason="stop"} 1`) {
		t.Fatalf("expected termination metric, got:\n%s", prom)
	}
}
