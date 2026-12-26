package longmem

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"learn-agent-with-go/stage3/internal/llm"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mockClient(respBody string) *llm.Client {
	p := llm.NewOpenAIProvider(
		"http://llm.local/v1",
		"sk-test",
		"deepseek-flash",
		llm.WithHTTPClient(&http.Client{Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			h := make(http.Header)
			h.Set("Content-Type", "application/json")
			return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(respBody))}, nil
		})}),
	)
	return llm.NewClient(p, llm.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
}

func TestStoreIsolationAndCRUD(t *testing.T) {
	s := NewStore()
	e1 := s.Add("t1", "u1", KindSemantic, "住在北京", "chat-1")
	s.Add("t2", "u1", KindSemantic, "住在深圳", "chat-2")

	// 跨租户更新/删除必须失败
	if _, ok := s.Update("t2", "u1", e1.ID, "恶意篡改"); ok {
		t.Fatal("cross-tenant update must fail")
	}
	if s.Delete("t2", "u1", e1.ID) {
		t.Fatal("cross-tenant delete must fail")
	}

	if _, ok := s.Update("t1", "u1", e1.ID, "搬到了上海"); !ok {
		t.Fatal("expected update to succeed")
	}
	list := s.List("t1", "u1")
	if len(list) != 1 || list[0].Content != "搬到了上海" {
		t.Fatalf("unexpected list: %+v", list)
	}
}

func TestConsolidateAddUpdateDeleteNoop(t *testing.T) {
	s := NewStore()
	cityMem := s.Add("t1", "u1", KindSemantic, "目前住在北京", "s0")
	delMem := s.Add("t1", "u1", KindSemantic, "养过一只猫", "s0")

	mockLLMResp := `{
		"id":"1","model":"deepseek-flash",
		"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"{\"decisions\":[{\"action\":\"UPDATE\",\"target_id\":\"` + cityMem.ID + `\",\"kind\":\"semantic\",\"content\":\"已搬到上海工作\"},{\"action\":\"DELETE\",\"target_id\":\"` + delMem.ID + `\"},{\"action\":\"ADD\",\"kind\":\"semantic\",\"content\":\"偏好用 Golang 开发 Agent\"},{\"action\":\"NOOP\"}]}"}}]
	}`

	report, err := Consolidate(context.Background(), mockClient(mockLLMResp), "deepseek-flash", s, "t1", "u1", "我搬到上海了，以后别提猫了，我喜欢用 Go 写 Agent。", "s1")
	if err != nil {
		t.Fatalf("consolidate failed: %v", err)
	}
	if report.Added != 1 || report.Updated != 1 || report.Deleted != 1 || report.Noop != 1 {
		t.Fatalf("unexpected report: %+v", report)
	}

	list := s.List("t1", "u1")
	if len(list) != 2 {
		t.Fatalf("expected 2 remaining memories, got %+v", list)
	}
	formatted := FormatForContext(list)
	if !strings.Contains(formatted, "上海") || !strings.Contains(formatted, "Golang") || strings.Contains(formatted, "北京") || strings.Contains(formatted, "猫") {
		t.Fatalf("unexpected consolidated memory state:\n%s", formatted)
	}
}
