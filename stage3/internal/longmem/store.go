package longmem

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Kind 区分长期记忆类别（参考 CoALA 分层记忆框架）。
type Kind string

const (
	KindSemantic   Kind = "semantic"   // 稳定事实与用户偏好（如“偏好使用 Go”）
	KindEpisodic   Kind = "episodic"   // 关键历史事件/解决过的案例
	KindProcedural Kind = "procedural" // 可复用的操作规则与 SOP
)

// Entry 表示单条跨会话长期记忆。
type Entry struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	UserID    string    `json:"user_id"`
	Kind      Kind      `json:"kind"`
	Content   string    `json:"content"`
	Source    string    `json:"source,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Store 管理跨会话长期记忆，强制按 (TenantID, UserID) 隔离。
type Store struct {
	mu      sync.RWMutex
	entries map[string]Entry
	nextSeq int
}

// NewStore 创建线程安全的内存长期记忆存储。
func NewStore() *Store {
	return &Store{entries: make(map[string]Entry)}
}

// Add 新增一条记忆并返回分配的 ID。
func (s *Store) Add(tenantID, userID string, kind Kind, content, source string) Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSeq++
	if kind == "" {
		kind = KindSemantic
	}
	e := Entry{
		ID:        fmt.Sprintf("mem_%d", s.nextSeq),
		TenantID:  tenantID,
		UserID:    userID,
		Kind:      kind,
		Content:   strings.TrimSpace(content),
		Source:    source,
		UpdatedAt: time.Now(),
	}
	s.entries[e.ID] = e
	return e
}

// Update 覆盖指定租户和用户下的旧记忆内容（用于解决冲突，如“搬家到上海”覆盖“住在北京”）。
func (s *Store) Update(tenantID, userID, id, newContent string) (Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	if !ok || e.TenantID != tenantID || e.UserID != userID {
		return Entry{}, false
	}
	e.Content = strings.TrimSpace(newContent)
	e.UpdatedAt = time.Now()
	s.entries[id] = e
	return e, true
}

// Delete 删除指定租户和用户下的记忆。
func (s *Store) Delete(tenantID, userID, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[id]
	if !ok || e.TenantID != tenantID || e.UserID != userID {
		return false
	}
	delete(s.entries, id)
	return true
}

// List 返回指定 (tenantID, userID) 的全部记忆，按更新时间倒序排列。
func (s *Store) List(tenantID, userID string) []Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []Entry
	for _, e := range s.entries {
		if e.TenantID == tenantID && e.UserID == userID {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}

// FormatForContext 将记忆格式化为可注入 System 尾部动态区的文本。
func FormatForContext(entries []Entry) string {
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[用户长期记忆]\n")
	for _, e := range entries {
		fmt.Fprintf(&b, "- (%s/%s) %s\n", e.ID, e.Kind, e.Content)
	}
	return strings.TrimSpace(b.String())
}
