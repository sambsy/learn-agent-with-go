package agent

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"learn-agent-with-go/stage2/internal/llm"
	"learn-agent-with-go/stage2/internal/tool"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mockClient(fn roundTripFunc) *llm.Client {
	p := llm.NewOpenAIProvider(
		"http://llm.local/v1",
		"sk-test",
		"deepseek-flash",
		llm.WithHTTPClient(&http.Client{Transport: fn}),
	)
	return llm.NewClient(p, llm.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
}

func okJSON(body string) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

func TestReActMultiStepAndParallelTools(t *testing.T) {
	var calls atomic.Int32
	client := mockClient(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if n == 1 {
			return okJSON(`{
				"id":"1","model":"deepseek-flash",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{
					"role":"assistant",
					"tool_calls":[
						{"id":"tc1","type":"function","function":{"name":"mock_weather","arguments":"{\"city\":\"北京\"}"}},
						{"id":"tc2","type":"function","function":{"name":"calculator","arguments":"{\"expression\":\"6*2+3\"}"}}
					]
				}}],
				"usage":{"prompt_tokens":20,"completion_tokens":15,"total_tokens":35}
			}`), nil
		}
		// 验证回填消息包含 tc1 和 tc2 的真实结果
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if !strings.Contains(body, "北风3级") || !strings.Contains(body, "15") {
			t.Errorf("expected both tool results fed back to LLM, got: %s", body)
		}
		return okJSON(`{
			"id":"2","model":"deepseek-flash",
			"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"北京晴6°C，算式结果是15。"}}],
			"usage":{"prompt_tokens":40,"completion_tokens":10,"total_tokens":50}
		}`), nil
	})

	reg := tool.NewRegistry()
	tool.RegisterBuiltinDemoTools(reg)
	exec := tool.NewExecutor(reg, 4, tool.WithTimeout(2*time.Second))
	ag := New(client, reg, exec, Config{Model: "deepseek-flash", MaxSteps: 5})

	res, err := ag.Run(context.Background(), "北京天气如何？并计算 6*2+3")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.TerminationReason != TermStop || res.Steps != 2 || res.TotalUsage.TotalTokens != 85 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !strings.Contains(res.FinalAnswer, "15") {
		t.Fatalf("unexpected final answer: %q", res.FinalAnswer)
	}
}

func TestReActLoopDetectionWarnThenTrip(t *testing.T) {
	var calls atomic.Int32
	client := mockClient(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if n <= 3 {
			// 连续重复调用相同工具与参数（即便 JSON key 顺序不同也必须识别）
			args := `{\"city\":\"上海\"}`
			return okJSON(`{
				"id":"loop","model":"deepseek-flash",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{
					"role":"assistant",
					"tool_calls":[{"id":"c` + string(rune('0'+n)) + `","type":"function","function":{"name":"mock_weather","arguments":"` + args + `"}}]
				}}]
			}`), nil
		}
		// 第 4 次是 gracefulWrapUp（无 tools）
		return okJSON(`{"id":"wrap","model":"deepseek-flash","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"已检测到循环并总结：上海多云12°C。"}}]}`), nil
	})

	reg := tool.NewRegistry()
	tool.RegisterBuiltinDemoTools(reg)
	ag := New(client, reg, nil, Config{Model: "deepseek-flash", MaxSteps: 6})

	res, err := ag.Run(context.Background(), "查上海天气")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.TerminationReason != TermLoopDetected {
		t.Fatalf("expected TermLoopDetected, got %q", res.TerminationReason)
	}
	if !strings.Contains(res.FinalAnswer, "总结") {
		t.Fatalf("expected graceful summary, got %q", res.FinalAnswer)
	}
}

func TestReActMaxStepsGracefulWrapUp(t *testing.T) {
	var calls atomic.Int32
	client := mockClient(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if n == 1 {
			return okJSON(`{"id":"1","model":"m","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"t1","type":"function","function":{"name":"calculator","arguments":"{\"expression\":\"1+1\"}"}}]}}]}`), nil
		}
		// wrap-up 不应再携带 tools 字段
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), `"tools"`) {
			t.Errorf("gracefulWrapUp should omit tools definition, got: %s", string(b))
		}
		return okJSON(`{"id":"2","model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"步数已达上限，1+1=2。"}}]}`), nil
	})

	reg := tool.NewRegistry()
	tool.RegisterBuiltinDemoTools(reg)
	ag := New(client, reg, nil, Config{Model: "m", MaxSteps: 1})

	res, err := ag.Run(context.Background(), "算 1+1")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.TerminationReason != TermMaxSteps || !strings.Contains(res.FinalAnswer, "2") {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestToolCallAccumulator(t *testing.T) {
	acc := NewToolCallAccumulator()
	acc.Add([]llm.ToolCall{{Index: 0, ID: "id_0", Type: "function", Function: llm.FunctionCall{Name: "calc", Arguments: `{"ex`}}})
	acc.Add([]llm.ToolCall{{Index: 1, ID: "id_1", Type: "function", Function: llm.FunctionCall{Name: "mock_", Arguments: `{"city":`}}})
	acc.Add([]llm.ToolCall{{Index: 0, Function: llm.FunctionCall{Name: "ulator", Arguments: `pr":"2+2"}`}}})
	acc.Add([]llm.ToolCall{{Index: 1, Function: llm.FunctionCall{Name: "weather", Arguments: `"北京"}`}}})

	built := acc.Build()
	if len(built) != 2 {
		t.Fatalf("expected 2 merged tool calls, got %d", len(built))
	}
	if built[0].Function.Name != "calculator" || built[0].Function.Arguments != `{"expr":"2+2"}` {
		t.Fatalf("unexpected slot 0: %+v", built[0])
	}
	if built[1].Function.Name != "mock_weather" || built[1].Function.Arguments != `{"city":"北京"}` {
		t.Fatalf("unexpected slot 1: %+v", built[1])
	}
}

func TestLoopDetectorCanonicalJSON(t *testing.T) {
	d := NewLoopDetector(6)
	if looped, _ := d.Record("foo", `{"b":2,"a":1}`); looped {
		t.Fatal("first call should not loop")
	}
	if looped, _ := d.Record("foo", `{"a":1,"b":2}`); !looped {
		t.Fatal("same canonical JSON with different key order should trigger loop detection")
	}
}
