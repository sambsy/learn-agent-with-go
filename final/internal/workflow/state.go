package workflow

import (
	"encoding/json"
	"fmt"
	"maps"
)

// State 是工作流在节点间流转的可序列化状态字典。
// 设计约束：所有放入 State 的值必须支持 JSON 序列化（切勿放入 http.Client、数据库连接或 func），
// 这样才能在任意节点完成后落盘为 Checkpoint 并跨进程重启恢复。
type State map[string]any

// Reducer 定义同一字段在 Fan-in 并行分支返回时的合并策略。
type Reducer func(current any, delta any) (any, error)

// ReplaceReducer 使用新值覆盖旧值（默认策略）。
func ReplaceReducer(_, delta any) (any, error) {
	return delta, nil
}

// AppendSliceReducer 将并行分支返回的切片或单元素追加到现有切片末尾，
// 避免并发写相互覆盖。
func AppendSliceReducer(current, delta any) (any, error) {
	var out []any
	if current != nil {
		if s, ok := toAnySlice(current); ok {
			out = append(out, s...)
		} else {
			out = append(out, current)
		}
	}
	if delta != nil {
		if s, ok := toAnySlice(delta); ok {
			out = append(out, s...)
		} else {
			out = append(out, delta)
		}
	}
	return out, nil
}

// MergeMapReducer 将并行分支返回的 map 浅合并到现有 map 中。
func MergeMapReducer(current, delta any) (any, error) {
	out := make(map[string]any)
	if cm, ok := current.(map[string]any); ok {
		maps.Copy(out, cm)
	}
	if dm, ok := delta.(map[string]any); ok {
		maps.Copy(out, dm)
	}
	return out, nil
}

func toAnySlice(v any) ([]any, bool) {
	if s, ok := v.([]any); ok {
		return s, true
	}
	if s, ok := v.([]string); ok {
		out := make([]any, len(s))
		for i, x := range s {
			out[i] = x
		}
		return out, true
	}
	return nil, false
}

// Clone 通过 JSON 往返生成不可变深拷贝快照，
// 彻底杜绝并行 Node 共享底层 map/slice 引发的 Go concurrent map writes panic。
func (s State) Clone() (State, error) {
	if s == nil {
		return State{}, nil
	}
	b, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("workflow: state must be JSON-serializable: %w", err)
	}
	var cp State
	if err := json.Unmarshal(b, &cp); err != nil {
		return nil, fmt.Errorf("workflow: clone state unmarshal: %w", err)
	}
	if cp == nil {
		cp = State{}
	}
	return cp, nil
}

// GetString 安全读取字符串字段。
func (s State) GetString(key string) string {
	if v, ok := s[key]; ok {
		if str, ok := v.(string); ok {
			return str
		}
	}
	return ""
}

// GetInt 安全读取整数字段（兼容 JSON Unmarshal 产生的 float64）。
func (s State) GetInt(key string) int {
	v, ok := s[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

// GetBool 安全读取布尔字段。
func (s State) GetBool(key string) bool {
	if v, ok := s[key]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return false
}
