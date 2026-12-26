package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestFanOutFanInReducerNoRace(t *testing.T) {
	store := NewInMemoryCheckpointStore()
	g := NewSupervisorFanOutGraph(
		func(_ context.Context, _ State) (State, error) {
			return State{"dispatch": []string{"research_a", "research_b"}}, nil
		},
		map[string]NodeFunc{
			"research_a": func(_ context.Context, s State) (State, error) {
				// 并发写本地 delta，绝不会触发 concurrent map writes
				return State{"findings": []string{"A: " + s.GetString("topic")}}, nil
			},
			"research_b": func(_ context.Context, s State) (State, error) {
				return State{"findings": []string{"B: " + s.GetString("topic")}}, nil
			},
		},
		func(_ context.Context, s State) (State, error) {
			items, _ := toAnySlice(s["findings"])
			var parts []string
			for _, it := range items {
				parts = append(parts, fmt.Sprint(it))
			}
			return State{"final": strings.Join(parts, " | ")}, nil
		},
		WithCheckpointStore(store),
	)

	cp, err := g.Run(context.Background(), "t-fan", State{"topic": "Go Agent"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if cp.Status != StatusCompleted {
		t.Fatalf("expected completed, got %s", cp.Status)
	}
	final := cp.State.GetString("final")
	if !strings.Contains(final, "A: Go Agent") || !strings.Contains(final, "B: Go Agent") {
		t.Fatalf("expected both worker findings merged, got: %q", final)
	}
}

func TestInterruptPauseResumeAndOptimisticLock(t *testing.T) {
	store := NewInMemoryCheckpointStore()
	buildGraph := func() *StateGraph {
		g := NewStateGraph(WithCheckpointStore(store))
		g.SetEntryPoint("prepare")
		g.AddNode("prepare", func(_ context.Context, s State) (State, error) {
			return State{"prepared": true, "amount": s.GetInt("amount")}, nil
		})
		g.AddNode("approve", func(_ context.Context, s State) (State, error) {
			if !s.GetBool("manager_approved") {
				return nil, &InterruptError{
					Reason:  "等待经理审批报销",
					Payload: map[string]any{"amount": s.GetInt("amount")},
				}
			}
			return State{"approved_step": "done"}, nil
		})
		g.AddNode("payout", func(_ context.Context, s State) (State, error) {
			if s.GetBool("manager_approved") {
				return State{"result": "已打款"}, nil
			}
			return State{"result": "已驳回"}, nil
		})
		g.AddEdge("prepare", "approve")
		g.AddEdge("approve", "payout")
		g.AddEdge("payout", EndNode)
		return g
	}

	// 1. 首次执行挂起到 PAUSED，释放 goroutine
	g1 := buildGraph()
	paused, err := g1.Run(context.Background(), "reimb-1", State{"amount": 5000})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if paused.Status != StatusPaused || paused.InterruptNode != "approve" {
		t.Fatalf("expected paused at approve, got: %+v", paused)
	}

	// 2. 模拟进程重启后新建引擎实例 g2，凭 thread_id + version 恢复
	g2 := buildGraph()
	done, err := g2.Resume(context.Background(), "reimb-1", paused.Version, State{"manager_approved": true})
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	if done.Status != StatusCompleted || done.State.GetString("result") != "已打款" {
		t.Fatalf("unexpected resumed state: %+v", done)
	}

	// 3. 过期版本号并发 Save 必须触发乐观锁冲突
	_, conflictErr := store.Save(context.Background(), paused, paused.Version)
	if !errors.Is(conflictErr, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict, got: %v", conflictErr)
	}
}

func TestEvaluatorOptimizerAndMaxSupersteps(t *testing.T) {
	g := NewEvaluatorOptimizerGraph(
		func(_ context.Context, s State) (State, error) {
			r := s.GetInt("round") + 1
			return State{"draft": fmt.Sprintf("v%d", r)}, nil
		},
		func(_ context.Context, s State) (State, error) {
			return State{"approved": s.GetInt("round") >= 2}, nil
		},
		3,
	)
	cp, err := g.Run(context.Background(), "eval-1", State{})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if cp.Status != StatusCompleted || cp.State.GetInt("round") != 2 || cp.State.GetString("draft") != "v2" {
		t.Fatalf("unexpected eval-opt checkpoint: %+v", cp)
	}

	// 验证无限环被 max_supersteps 拦截
	cyc := NewStateGraph(WithMaxSupersteps(4))
	cyc.SetEntryPoint("loop")
	cyc.AddNode("loop", func(_ context.Context, s State) (State, error) {
		return State{"n": s.GetInt("n") + 1}, nil
	})
	cyc.AddEdge("loop", "loop")
	failed, err := cyc.Run(context.Background(), "cyc-1", State{})
	if err == nil || failed.Status != StatusFailed || !strings.Contains(err.Error(), "max_supersteps") {
		t.Fatalf("expected max_supersteps error, got cp=%+v err=%v", failed, err)
	}
}
