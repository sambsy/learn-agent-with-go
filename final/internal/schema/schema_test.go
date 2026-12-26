package schema

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"learn-agent-with-go/final/internal/llm"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func boolPtr(b bool) *bool        { return &b }
func floatPtr(f float64) *float64 { return &f }

func makeClient(fn roundTripFunc) *llm.Client {
	p := llm.NewOpenAIProvider(
		"http://llm.local/v1",
		"sk-test",
		"deepseek-flash",
		llm.WithHTTPClient(&http.Client{Transport: fn}),
	)
	return llm.NewClient(p, llm.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
}

func jsonResp(body string) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

type taskPlan struct {
	Title    string   `json:"title"`
	Priority string   `json:"priority"`
	Score    int      `json:"score"`
	Tags     []string `json:"tags"`
}

func sampleSchema() *Schema {
	return &Schema{
		Type:                 "object",
		Required:             []string{"title", "priority", "score"},
		AdditionalProperties: boolPtr(false),
		Properties: map[string]*Schema{
			"title":    {Type: "string"},
			"priority": {Type: "string", Enum: []any{"low", "medium", "high"}},
			"score":    {Type: "integer", Minimum: floatPtr(1), Maximum: floatPtr(10)},
			"tags":     {Type: "array", Items: &Schema{Type: "string"}},
		},
	}
}

func TestDecodeAndValidateWithCodeFenceAndChecks(t *testing.T) {
	s := sampleSchema()

	raw := "```json\n{\"title\":\"学习 Stage 1\",\"priority\":\"high\",\"score\":9,\"tags\":[\"go\",\"agent\"]}\n```"
	got, err := DecodeAndValidate[taskPlan](raw, s)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Title != "学习 Stage 1" || got.Score != 9 {
		t.Fatalf("unexpected result: %+v", got)
	}

	// 缺失 required 字段必须报错（防止 Go struct 零值静默通过）
	if _, err := DecodeAndValidate[taskPlan](`{"title":"x","priority":"high"}`, s); err == nil || !strings.Contains(err.Error(), "missing properties") || !strings.Contains(err.Error(), "score") {
		t.Fatalf("expected missing required score error, got: %v", err)
	}

	// 非法枚举与额外字段
	if _, err := DecodeAndValidate[taskPlan](`{"title":"x","priority":"urgent","score":5}`, s); err == nil || !strings.Contains(err.Error(), "enum") {
		t.Fatalf("expected enum error, got: %v", err)
	}
	if _, err := DecodeAndValidate[taskPlan](`{"title":"x","priority":"low","score":5,"extra":1}`, s); err == nil || !strings.Contains(err.Error(), "additionalProperties") {
		t.Fatalf("expected additionalProperties error, got: %v", err)
	}

	// 尾随垃圾文本必须拒绝
	if _, err := DecodeAndValidate[taskPlan](`{"title":"x","priority":"low","score":5} trailing text`, s); err == nil || !strings.Contains(err.Error(), "trailing") {
		t.Fatalf("expected trailing content error, got: %v", err)
	}
}

func TestGenerateStructuredRepairLoopRecovers(t *testing.T) {
	var calls atomic.Int32
	client := makeClient(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if n == 1 {
			// 第 1 次返回缺少 score 且 priority 非法
			return jsonResp(`{"id":"1","model":"deepseek-flash","choices":[{"message":{"role":"assistant","content":"{\"title\":\"plan\",\"priority\":\"urgent\"}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`), nil
		}
		// 确认第 2 次请求里已把具体校验报错回喂给了模型
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), "missing properties") {
			t.Errorf("expected repair prompt to contain exact validation error, got body: %s", string(b))
		}
		return jsonResp(`{"id":"2","model":"deepseek-flash","choices":[{"message":{"role":"assistant","content":"{\"title\":\"plan\",\"priority\":\"high\",\"score\":8}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":10,"total_tokens":30}}`), nil
	})

	res, err := GenerateStructured[taskPlan](context.Background(), client, llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "帮我生成学习计划"}},
	}, sampleSchema(), StructuredOptions{
		MaxRepairs:        2,
		UseJSONObjectMode: true,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Attempts != 2 || res.Value.Score != 8 || res.Usage.TotalTokens != 45 {
		t.Fatalf("unexpected structured result: %+v", res)
	}
}

func TestGenerateStructuredNoRetryOnLengthTruncation(t *testing.T) {
	var calls atomic.Int32
	client := makeClient(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return jsonResp(`{"id":"1","model":"deepseek-flash","choices":[{"message":{"role":"assistant","content":"{\"title\":\"cut"},"finish_reason":"length"}]}`), nil
	})

	_, err := GenerateStructured[taskPlan](context.Background(), client, llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "x"}},
	}, sampleSchema(), StructuredOptions{MaxRepairs: 2})
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("expected truncated error, got: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("must NOT retry repair loop on finish_reason=length; got %d calls", calls.Load())
	}
}
