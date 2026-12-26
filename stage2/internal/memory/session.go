package memory

import (
	"sync"

	"learn-agent-with-go/stage2/internal/llm"
)

// SessionStore 管理按 sessionID 隔离的短期多轮对话历史。
type SessionStore interface {
	Append(sessionID string, msgs ...llm.Message)
	History(sessionID string) []llm.Message
	Replace(sessionID string, msgs []llm.Message)
	Clear(sessionID string)
	Summary(sessionID string) string
	SetSummary(sessionID, summary string)
}

// InMemoryStore 是线程安全的内存会话存储，读写均做深拷贝防止外部篡改内部历史。
type InMemoryStore struct {
	mu        sync.RWMutex
	sessions  map[string][]llm.Message
	summaries map[string]string
}

// NewInMemoryStore 创建内存会话存储。
func NewInMemoryStore() *InMemoryStore {
	return &InMemoryStore{
		sessions:  make(map[string][]llm.Message),
		summaries: make(map[string]string),
	}
}

// Append 追加一条或多条消息到指定会话。
func (s *InMemoryStore) Append(sessionID string, msgs ...llm.Message) {
	if len(msgs) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range msgs {
		s.sessions[sessionID] = append(s.sessions[sessionID], cloneMessage(m))
	}
}

// History 返回指定会话的消息深拷贝。
func (s *InMemoryStore) History(sessionID string) []llm.Message {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneMessages(s.sessions[sessionID])
}

// Replace 替换指定会话的完整历史（常用于持久化裁剪或摘要压缩后）。
func (s *InMemoryStore) Replace(sessionID string, msgs []llm.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[sessionID] = cloneMessages(msgs)
}

// Clear 清空指定会话的历史与滚动摘要。
func (s *InMemoryStore) Clear(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, sessionID)
	delete(s.summaries, sessionID)
}

// Summary 获取指定会话的滚动摘要。
func (s *InMemoryStore) Summary(sessionID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.summaries[sessionID]
}

// SetSummary 更新指定会话的滚动摘要。
func (s *InMemoryStore) SetSummary(sessionID, summary string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.summaries[sessionID] = summary
}

func cloneMessage(m llm.Message) llm.Message {
	cp := m
	if len(m.ToolCalls) > 0 {
		cp.ToolCalls = make([]llm.ToolCall, len(m.ToolCalls))
		copy(cp.ToolCalls, m.ToolCalls)
	}
	return cp
}

func cloneMessages(src []llm.Message) []llm.Message {
	if len(src) == 0 {
		return nil
	}
	dst := make([]llm.Message, len(src))
	for i, m := range src {
		dst[i] = cloneMessage(m)
	}
	return dst
}
