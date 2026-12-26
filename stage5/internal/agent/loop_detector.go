package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// LoopDetector 检测 Agent 是否陷入死循环：
// 1. 连续重复调用同一 (toolName, canonicalArgs) 指纹
// 2. A -> B -> A -> B 周期震荡
type LoopDetector struct {
	windowSize int
	history    []string
}

// NewLoopDetector 创建循环检测器。
func NewLoopDetector(windowSize int) *LoopDetector {
	if windowSize < 4 {
		windowSize = 8
	}
	return &LoopDetector{
		windowSize: windowSize,
		history:    make([]string, 0, windowSize),
	}
}

// Record 记录一轮 tool 调用指纹并返回是否触发循环告警（原因）。
func (d *LoopDetector) Record(toolName, rawArgs string) (looped bool, reason string) {
	fp := fingerprint(toolName, rawArgs)
	d.history = append(d.history, fp)
	if len(d.history) > d.windowSize {
		d.history = d.history[len(d.history)-d.windowSize:]
	}

	n := len(d.history)
	// 1. 连续相同调用：A, A
	if n >= 2 && d.history[n-1] == d.history[n-2] {
		return true, "连续重复调用相同工具与参数"
	}
	// 2. 两步周期震荡：A, B, A, B
	if n >= 4 && d.history[n-1] == d.history[n-3] && d.history[n-2] == d.history[n-4] {
		return true, "检测到 A→B→A→B 周期震荡调用"
	}
	return false, ""
}

// fingerprint 将 JSON 参数规范化（key 自动字典序排序）后计算 SHA-256 指纹，
// 防止 {"a":1,"b":2} 与 {"b":2,"a":1} 绕过检测。
func fingerprint(toolName, rawArgs string) string {
	trimmed := strings.TrimSpace(rawArgs)
	canonical := trimmed
	if trimmed != "" && json.Valid([]byte(trimmed)) {
		var v any
		if err := json.Unmarshal([]byte(trimmed), &v); err == nil {
			if norm, err := json.Marshal(v); err == nil {
				canonical = string(norm)
			}
		}
	}
	sum := sha256.Sum256([]byte(toolName + "\x00" + canonical))
	return hex.EncodeToString(sum[:12])
}
