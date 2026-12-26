package workflow

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Status 表示一次工作流运行实例（thread_id）的生命周期状态。
type Status string

const (
	StatusRunning   Status = "running"
	StatusPaused    Status = "paused" // 等待 HITL 人工审批或外部信号
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
)

// ErrVersionConflict 表示乐观锁（CAS）冲突：另一个并发 Resume 请求已推进该 thread_id。
var ErrVersionConflict = errors.New("workflow: checkpoint version conflict")

// ErrCheckpointNotFound 表示指定 thread_id 不存在Checkpoint。
var ErrCheckpointNotFound = errors.New("workflow: checkpoint not found")

// Checkpoint 是可持久化落盘的完整执行快照（生产中存 PostgreSQL / SQLite / Redis）。
type Checkpoint struct {
	ThreadID         string         `json:"thread_id"`
	Version          int            `json:"version"`
	Status           Status         `json:"status"`
	Superstep        int            `json:"superstep"`
	NextNodes        []string       `json:"next_nodes,omitempty"`
	State            State          `json:"state"`
	InterruptNode    string         `json:"interrupt_node,omitempty"`
	InterruptReason  string         `json:"interrupt_reason,omitempty"`
	InterruptPayload map[string]any `json:"interrupt_payload,omitempty"`
	Error            string         `json:"error,omitempty"`
	UpdatedAt        time.Time      `json:"updated_at"`
}

// CheckpointStore 抽象持久化与乐观锁更新语义。
type CheckpointStore interface {
	Load(ctx context.Context, threadID string) (Checkpoint, error)
	// Save 使用 expectedVersion 执行 Compare-And-Swap：
	// 新建时 expectedVersion 为 0；更新时必须等于存储中的当前 Version。
	Save(ctx context.Context, cp Checkpoint, expectedVersion int) (Checkpoint, error)
}

// InMemoryCheckpointStore 是线程安全、带乐观锁 CAS 的内存 Checkpoint 存储。
type InMemoryCheckpointStore struct {
	mu          sync.RWMutex
	checkpoints map[string]Checkpoint
}

// NewInMemoryCheckpointStore 创建内存 Checkpoint 存储。
func NewInMemoryCheckpointStore() *InMemoryCheckpointStore {
	return &InMemoryCheckpointStore{
		checkpoints: make(map[string]Checkpoint),
	}
}

func (s *InMemoryCheckpointStore) Load(_ context.Context, threadID string) (Checkpoint, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp, ok := s.checkpoints[threadID]
	if !ok {
		return Checkpoint{}, fmt.Errorf("%w: %s", ErrCheckpointNotFound, threadID)
	}
	clonedState, err := cp.State.Clone()
	if err != nil {
		return Checkpoint{}, err
	}
	cp.State = clonedState
	cp.NextNodes = append([]string(nil), cp.NextNodes...)
	return cp, nil
}

func (s *InMemoryCheckpointStore) Save(_ context.Context, cp Checkpoint, expectedVersion int) (Checkpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cur, exists := s.checkpoints[cp.ThreadID]
	if exists && cur.Version != expectedVersion {
		return Checkpoint{}, fmt.Errorf("%w: thread=%s current=%d expected=%d",
			ErrVersionConflict, cp.ThreadID, cur.Version, expectedVersion)
	}
	if !exists && expectedVersion != 0 {
		return Checkpoint{}, fmt.Errorf("%w: thread=%s does not exist (expected version %d)",
			ErrVersionConflict, cp.ThreadID, expectedVersion)
	}

	clonedState, err := cp.State.Clone()
	if err != nil {
		return Checkpoint{}, err
	}
	cp.Version = expectedVersion + 1
	cp.State = clonedState
	cp.NextNodes = append([]string(nil), cp.NextNodes...)
	cp.UpdatedAt = time.Now()
	s.checkpoints[cp.ThreadID] = cp
	return cp, nil
}
