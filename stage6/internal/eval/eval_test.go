package eval

import (
	"context"
	"testing"

	"learn-agent-with-go/stage6/internal/agent"
	"learn-agent-with-go/stage6/internal/llm"
)

type stubJudge struct{}

func (stubJudge) Score(_ context.Context, _ EvalCase, answer string) (JudgeResult, error) {
	if len(answer) > 0 {
		return JudgeResult{Score: 5, Passed: true, Comment: "accurate"}, nil
	}
	return JudgeResult{Score: 1, Passed: false, Comment: "empty"}, nil
}

func TestEvalThreeLayerHarness(t *testing.T) {
	cases := []EvalCase{
		{
			ID:             "pass-case",
			Input:          "计算 2+2",
			ExpectedTools:  []string{"calculator"},
			MustContain:    []string{"4"},
			MustNotContain: []string{"sk-"},
			Rubric:         "答案准确且简洁",
		},
		{
			ID:            "fail-trajectory",
			Input:         "查天气",
			ExpectedTools: []string{"mock_weather"},
			MustContain:   []string{"晴"},
		},
	}

	runFn := func(_ context.Context, input string) (agent.RunResult, error) {
		if input == "计算 2+2" {
			return agent.RunResult{
				FinalAnswer: "结果是 4。",
				Steps:       2,
				TotalUsage:  llm.Usage{TotalTokens: 100},
				Messages: []llm.Message{{
					Role:      llm.RoleAssistant,
					ToolCalls: []llm.ToolCall{{ID: "1", Function: llm.FunctionCall{Name: "calculator"}}},
				}},
			}, nil
		}
		return agent.RunResult{
			FinalAnswer: "大概是晴天。",
			Steps:       1,
			TotalUsage:  llm.Usage{TotalTokens: 50},
		}, nil
	}

	rep, err := Run(context.Background(), cases, runFn, stubJudge{})
	if err != nil {
		t.Fatalf("unexpected eval err: %v", err)
	}
	if rep.Total != 2 || rep.Passed != 1 || rep.PassRate != 0.5 || rep.TotalTokens != 150 {
		t.Fatalf("unexpected eval report: %+v", rep)
	}
	if !rep.Cases[0].Passed || rep.Cases[0].Judge == nil || !rep.Cases[0].Judge.Passed {
		t.Fatalf("expected case 0 passed with judge, got: %+v", rep.Cases[0])
	}
	if rep.Cases[1].Passed || len(rep.Cases[1].L2Errors) != 1 {
		t.Fatalf("expected case 1 failed L2 trajectory, got: %+v", rep.Cases[1])
	}
}
