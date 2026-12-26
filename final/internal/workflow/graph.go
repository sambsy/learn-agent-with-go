package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
)

// EndNode 是工作流结束虚拟节点。
const EndNode = "__end__"

// InterruptError 是节点请求挂起并释放 goroutine 等待外部审批（HITL）的特殊信号。
// 绝对不要在节点内用 channel 阻塞等待几小时的人工点击；应返回本错误并由引擎落盘 Checkpoint。
type InterruptError struct {
	Reason  string
	Payload map[string]any
}

func (e *InterruptError) Error() string {
	return fmt.Sprintf("workflow interrupt: %s", e.Reason)
}

// NodeFunc 是工作流节点的统一函数签名：
// 接收只读 State 快照，返回局部 StateDelta（不要直接修改入参 state）。
type NodeFunc func(ctx context.Context, snapshot State) (delta State, err error)

// RouterFunc 根据最新归并后的 State 决定下一批要执行的节点名列表。
type RouterFunc func(state State) []string

// StateGraph 实现灵感源自 Pregel / LangGraph 的轻量级有状态 DAG/图编排引擎。
type StateGraph struct {
	entry         string
	nodes         map[string]NodeFunc
	edges         map[string][]string
	condEdges     map[string]RouterFunc
	reducers      map[string]Reducer
	store         CheckpointStore
	maxSupersteps int
}

// GraphOption 配置 StateGraph 参数。
type GraphOption func(*StateGraph)

// WithCheckpointStore 注入持久化 CheckpointStore。
func WithCheckpointStore(store CheckpointStore) GraphOption {
	return func(g *StateGraph) {
		if store != nil {
			g.store = store
		}
	}
}

// WithMaxSupersteps 设置最大超步上限，防止条件环（Cycle）引发无限循环。
func WithMaxSupersteps(n int) GraphOption {
	return func(g *StateGraph) {
		if n > 0 {
			g.maxSupersteps = n
		}
	}
}

// NewStateGraph 创建空工作流图。
func NewStateGraph(opts ...GraphOption) *StateGraph {
	g := &StateGraph{
		nodes:         make(map[string]NodeFunc),
		edges:         make(map[string][]string),
		condEdges:     make(map[string]RouterFunc),
		reducers:      make(map[string]Reducer),
		store:         NewInMemoryCheckpointStore(),
		maxSupersteps: 20,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(g)
		}
	}
	return g
}

func (g *StateGraph) SetEntryPoint(name string) { g.entry = name }
func (g *StateGraph) AddNode(name string, fn NodeFunc) {
	g.nodes[name] = fn
}
func (g *StateGraph) AddEdge(from, to string) {
	g.edges[from] = append(g.edges[from], to)
}
func (g *StateGraph) AddConditionalEdge(from string, router RouterFunc) {
	g.condEdges[from] = router
}
func (g *StateGraph) SetReducer(field string, r Reducer) {
	g.reducers[field] = r
}

// Run 从入口节点启动一个新的工作流线程（threadID）。
func (g *StateGraph) Run(ctx context.Context, threadID string, initialState State) (Checkpoint, error) {
	if g.entry == "" {
		return Checkpoint{}, errors.New("workflow: entry point not set")
	}
	if _, ok := g.nodes[g.entry]; !ok {
		return Checkpoint{}, fmt.Errorf("workflow: entry node %q not found", g.entry)
	}
	stateCopy, err := initialState.Clone()
	if err != nil {
		return Checkpoint{}, err
	}
	cp, err := g.store.Save(ctx, Checkpoint{
		ThreadID:  threadID,
		Status:    StatusRunning,
		Superstep: 0,
		NextNodes: []string{g.entry},
		State:     stateCopy,
	}, 0)
	if err != nil {
		return Checkpoint{}, err
	}
	return g.executeLoop(ctx, cp)
}

// Resume 从已落盘的 PAUSED Checkpoint 恢复执行：
// 校验 expectedVersion（乐观锁防重复审批提交），将 resumeDelta 归并进 State 后继续推进后续节点。
func (g *StateGraph) Resume(ctx context.Context, threadID string, expectedVersion int, resumeDelta State) (Checkpoint, error) {
	cp, err := g.store.Load(ctx, threadID)
	if err != nil {
		return Checkpoint{}, err
	}
	if cp.Status != StatusPaused {
		return Checkpoint{}, fmt.Errorf("workflow: thread %q is not paused (status=%s)", threadID, cp.Status)
	}
	if err := g.applyDelta(cp.State, resumeDelta); err != nil {
		return Checkpoint{}, err
	}
	cp.Status = StatusRunning
	cp.InterruptNode = ""
	cp.InterruptReason = ""
	cp.InterruptPayload = nil

	updated, err := g.store.Save(ctx, cp, expectedVersion)
	if err != nil {
		return Checkpoint{}, err
	}
	return g.executeLoop(ctx, updated)
}

func (g *StateGraph) executeLoop(ctx context.Context, cp Checkpoint) (Checkpoint, error) {
	for cp.Superstep < g.maxSupersteps {
		if err := ctx.Err(); err != nil {
			cp.Status = StatusFailed
			cp.Error = err.Error()
			saved, _ := g.store.Save(ctx, cp, cp.Version)
			return saved, err
		}

		// 过滤掉 __end__ 并去重排序，确保执行确定性。
		ready := dedupSort(cp.NextNodes)
		if len(ready) == 0 {
			cp.Status = StatusCompleted
			cp.NextNodes = nil
			return g.store.Save(ctx, cp, cp.Version)
		}

		type nodeOutcome struct {
			name  string
			delta State
			err   error
		}
		outcomes := make([]nodeOutcome, len(ready))
		var wg sync.WaitGroup

		// 同一 Superstep 内所有就绪节点并行执行（Fan-out），各自仅持只读 State 快照。
		for i, nodeName := range ready {
			fn, ok := g.nodes[nodeName]
			if !ok {
				cp.Status = StatusFailed
				cp.Error = fmt.Sprintf("unknown node %q", nodeName)
				saved, _ := g.store.Save(ctx, cp, cp.Version)
				return saved, errors.New(cp.Error)
			}
			snap, err := cp.State.Clone()
			if err != nil {
				return cp, err
			}
			wg.Add(1)
			go func(idx int, name string, s State, f NodeFunc) {
				defer wg.Done()
				delta, runErr := f(ctx, s)
				outcomes[idx] = nodeOutcome{name: name, delta: delta, err: runErr}
			}(i, nodeName, snap, fn)
		}
		wg.Wait()

		// 检查是否有节点请求中断挂起（HITL）或失败。
		var paused *InterruptError
		var pausedNode string
		for _, out := range outcomes {
			if out.err == nil {
				continue
			}
			var ie *InterruptError
			if errors.As(out.err, &ie) {
				paused = ie
				pausedNode = out.name
				continue
			}
			cp.Status = StatusFailed
			cp.Error = fmt.Sprintf("node %q failed: %v", out.name, out.err)
			saved, _ := g.store.Save(ctx, cp, cp.Version)
			return saved, out.err
		}

		// 串行归并所有分支返回的 Delta（Fan-in Reduce），彻底消除 Data Race。
		for _, out := range outcomes {
			if len(out.delta) == 0 {
				continue
			}
			if err := g.applyDelta(cp.State, out.delta); err != nil {
				return cp, err
			}
		}

		cp.Superstep++

		// 计算下一批就绪节点。
		var next []string
		for _, nodeName := range ready {
			next = append(next, g.edges[nodeName]...)
			if router, ok := g.condEdges[nodeName]; ok && router != nil {
				next = append(next, router(cp.State)...)
			}
		}
		cp.NextNodes = dedupSort(next)

		if paused != nil {
			cp.Status = StatusPaused
			cp.InterruptNode = pausedNode
			cp.InterruptReason = paused.Reason
			cp.InterruptPayload = paused.Payload
			return g.store.Save(ctx, cp, cp.Version)
		}

		if len(cp.NextNodes) == 0 {
			cp.Status = StatusCompleted
		}
		saved, err := g.store.Save(ctx, cp, cp.Version)
		if err != nil {
			return cp, err
		}
		cp = saved
		if cp.Status == StatusCompleted {
			return cp, nil
		}
	}

	cp.Status = StatusFailed
	cp.Error = fmt.Sprintf("exceeded max_supersteps (%d)", g.maxSupersteps)
	saved, _ := g.store.Save(ctx, cp, cp.Version)
	return saved, errors.New(cp.Error)
}

func (g *StateGraph) applyDelta(dst State, delta State) error {
	for k, v := range delta {
		reducer, ok := g.reducers[k]
		if !ok || reducer == nil {
			reducer = ReplaceReducer
		}
		merged, err := reducer(dst[k], v)
		if err != nil {
			return fmt.Errorf("workflow: reduce field %q: %w", k, err)
		}
		dst[k] = merged
	}
	return nil
}

func dedupSort(nodes []string) []string {
	var out []string
	for _, n := range nodes {
		if n == "" || n == EndNode {
			continue
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}
