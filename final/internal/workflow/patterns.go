package workflow

import "context"

// NewEvaluatorOptimizerGraph 构建经典“生成 → 评估 → 达标结束 / 未达标反思重写”有界环工作流。
func NewEvaluatorOptimizerGraph(generator, evaluator NodeFunc, maxRounds int, opts ...GraphOption) *StateGraph {
	if maxRounds <= 0 {
		maxRounds = 3
	}
	g := NewStateGraph(opts...)
	g.SetEntryPoint("generate")
	g.AddNode("generate", func(ctx context.Context, snap State) (State, error) {
		delta, err := generator(ctx, snap)
		if err != nil {
			return nil, err
		}
		if delta == nil {
			delta = State{}
		}
		delta["round"] = snap.GetInt("round") + 1
		return delta, nil
	})
	g.AddNode("evaluate", evaluator)
	g.AddEdge("generate", "evaluate")
	g.AddConditionalEdge("evaluate", func(s State) []string {
		if s.GetBool("approved") || s.GetInt("round") >= maxRounds {
			return []string{EndNode}
		}
		return []string{"generate"}
	})
	return g
}

// NewSupervisorFanOutGraph 构建“Supervisor 拆解 → 多个子 Agent 并行调研（上下文隔离）→ 汇总”模式。
func NewSupervisorFanOutGraph(supervisor NodeFunc, workers map[string]NodeFunc, aggregator NodeFunc, opts ...GraphOption) *StateGraph {
	g := NewStateGraph(opts...)
	g.SetReducer("findings", AppendSliceReducer)
	g.SetEntryPoint("supervisor")
	g.AddNode("supervisor", supervisor)
	g.AddNode("aggregate", aggregator)

	workerNames := make([]string, 0, len(workers))
	for name, fn := range workers {
		g.AddNode(name, fn)
		g.AddEdge(name, "aggregate")
		workerNames = append(workerNames, name)
	}
	g.AddConditionalEdge("supervisor", func(s State) []string {
		if raw, ok := s["dispatch"].([]any); ok && len(raw) > 0 {
			var next []string
			for _, item := range raw {
				if name, ok := item.(string); ok {
					next = append(next, name)
				}
			}
			if len(next) > 0 {
				return next
			}
		}
		return workerNames
	})
	g.AddEdge("aggregate", EndNode)
	return g
}
