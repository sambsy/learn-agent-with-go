package main

import (
	"context"
	"fmt"
	"os"

	"learn-agent-with-go/stage5/internal/workflow"
)

func main() {
	store := workflow.NewInMemoryCheckpointStore()
	buildGraph := func() *workflow.StateGraph {
		g := workflow.NewStateGraph(workflow.WithCheckpointStore(store))
		g.SetEntryPoint("prepare")
		g.AddNode("prepare", func(_ context.Context, s workflow.State) (workflow.State, error) {
			fmt.Printf("[prepare] 整理报销单，金额=%d 元\n", s.GetInt("amount"))
			return workflow.State{"prepared": true}, nil
		})
		g.AddNode("approve", func(_ context.Context, s workflow.State) (workflow.State, error) {
			if !s.GetBool("manager_approved") {
				return nil, &workflow.InterruptError{
					Reason:  "金额超过 1000 元，需经理审批",
					Payload: map[string]any{"amount": s.GetInt("amount")},
				}
			}
			return workflow.State{"approved_by": "manager"}, nil
		})
		g.AddNode("payout", func(_ context.Context, s workflow.State) (workflow.State, error) {
			return workflow.State{"result": fmt.Sprintf("已向申请单打款 %d 元", s.GetInt("amount"))}, nil
		})
		g.AddEdge("prepare", "approve")
		g.AddEdge("approve", "payout")
		g.AddEdge("payout", workflow.EndNode)
		return g
	}

	ctx := context.Background()
	g1 := buildGraph()
	cp, err := g1.Run(ctx, "expense-demo-001", workflow.State{"amount": 2500})
	if err != nil {
		fmt.Fprintf(os.Stderr, "运行失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("[Checkpoint] status=%s version=%d interrupt_node=%s reason=%q next=%v\n",
		cp.Status, cp.Version, cp.InterruptNode, cp.InterruptReason, cp.NextNodes)

	fmt.Println("\n--- 模拟进程重启后新建 Graph 实例，凭 thread_id + version 恢复 ---")
	g2 := buildGraph()
	done, err := g2.Resume(ctx, "expense-demo-001", cp.Version, workflow.State{"manager_approved": true})
	if err != nil {
		fmt.Fprintf(os.Stderr, "恢复失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("[Completed] status=%s version=%d superstep=%d result=%q\n",
		done.Status, done.Version, done.Superstep, done.State.GetString("result"))
}
