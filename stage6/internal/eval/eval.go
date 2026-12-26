package eval

import (
	"context"
	"fmt"
	"strings"

	"learn-agent-with-go/stage6/internal/agent"
	"learn-agent-with-go/stage6/internal/llm"
)

// EvalCase 表示 Golden Dataset 中的单个回归评测用例。
type EvalCase struct {
	ID             string
	Input          string
	ExpectedTools  []string // L2 轨迹评估：期望至少调用的工具名
	MustContain    []string // L1 确定性断言：最终回答必须包含的子串
	MustNotContain []string // L1 确定性断言：禁止出现的子串（如幻觉/密钥）
	Rubric         string   // L3 LLM-as-a-Judge 评分标准
}

// JudgeResult 描述 L3 裁判模型的打分结果（1–5 分制）。
type JudgeResult struct {
	Score   int
	Passed  bool
	Comment string
}

// LLMJudge 抽象 L3 语义评判能力（建议在生产中使用异构强模型 + 随机互换 A/B 顺序缓解偏差）。
type LLMJudge interface {
	Score(ctx context.Context, ec EvalCase, answer string) (JudgeResult, error)
}

// CaseReport 是单个评测用例的详细诊断结果。
type CaseReport struct {
	CaseID      string
	Passed      bool
	L1Errors    []string
	L2Errors    []string
	Judge       *JudgeResult
	Steps       int
	TotalTokens int
	CalledTools []string
	Answer      string
}

// EvalReport 汇总整批 Golden Dataset 的回归基线指标。
type EvalReport struct {
	Total       int
	Passed      int
	PassRate    float64
	AvgSteps    float64
	TotalTokens int
	Cases       []CaseReport
}

// RunnerFn 执行待评估的 Agent 并返回完整 RunResult（含轨迹 Messages）。
type RunnerFn func(ctx context.Context, input string) (agent.RunResult, error)

// Run 执行三层评估金字塔：L1 确定性断言 -> L2 工具轨迹评估 -> L3 可选 LLM-as-a-Judge。
func Run(ctx context.Context, cases []EvalCase, runFn RunnerFn, judge LLMJudge) (EvalReport, error) {
	report := EvalReport{
		Total: len(cases),
		Cases: make([]CaseReport, 0, len(cases)),
	}
	if len(cases) == 0 {
		return report, nil
	}

	totalSteps := 0
	for _, ec := range cases {
		res, err := runFn(ctx, ec.Input)
		cr := CaseReport{
			CaseID:      ec.ID,
			Steps:       res.Steps,
			TotalTokens: res.TotalUsage.TotalTokens,
			Answer:      res.FinalAnswer,
			CalledTools: extractCalledTools(res.Messages),
		}
		totalSteps += res.Steps
		report.TotalTokens += res.TotalUsage.TotalTokens

		if err != nil {
			cr.L1Errors = append(cr.L1Errors, fmt.Sprintf("agent run error: %v", err))
		} else {
			// L1: 确定性文本断言
			for _, sub := range ec.MustContain {
				if !strings.Contains(res.FinalAnswer, sub) {
					cr.L1Errors = append(cr.L1Errors, fmt.Sprintf("missing required substring %q", sub))
				}
			}
			for _, banned := range ec.MustNotContain {
				if strings.Contains(res.FinalAnswer, banned) {
					cr.L1Errors = append(cr.L1Errors, fmt.Sprintf("contains forbidden substring %q", banned))
				}
			}

			// L2: 轨迹评估（是否调用了期望的工具）
			calledSet := make(map[string]bool, len(cr.CalledTools))
			for _, name := range cr.CalledTools {
				calledSet[name] = true
			}
			for _, want := range ec.ExpectedTools {
				if !calledSet[want] {
					cr.L2Errors = append(cr.L2Errors, fmt.Sprintf("expected tool %q was not called (called=%v)", want, cr.CalledTools))
				}
			}

			// L3: 可选 LLM-as-a-Judge
			if judge != nil && strings.TrimSpace(ec.Rubric) != "" {
				jr, jerr := judge.Score(ctx, ec, res.FinalAnswer)
				if jerr != nil {
					cr.L1Errors = append(cr.L1Errors, fmt.Sprintf("judge error: %v", jerr))
				} else {
					cr.Judge = &jr
				}
			}
		}

		cr.Passed = len(cr.L1Errors) == 0 && len(cr.L2Errors) == 0 && (cr.Judge == nil || cr.Judge.Passed)
		if cr.Passed {
			report.Passed++
		}
		report.Cases = append(report.Cases, cr)
	}

	report.PassRate = float64(report.Passed) / float64(report.Total)
	report.AvgSteps = float64(totalSteps) / float64(report.Total)
	return report, nil
}

func extractCalledTools(msgs []llm.Message) []string {
	var out []string
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			if tc.Function.Name != "" {
				out = append(out, tc.Function.Name)
			}
		}
	}
	return out
}
