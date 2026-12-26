package llm

import (
	"bufio"
	"errors"
	"io"
	"strings"
)

// sseEvent 表示从 text/event-stream 中解析出的单条原始事件。
type sseEvent struct {
	Event string
	Data  string
}

// sseReader 使用 bufio.Reader 解析 SSE 流，避免 bufio.Scanner 默认 64KB 单行上限
// 在长 JSON 或 ToolCall 分片下触发 ErrTooLong。
type sseReader struct {
	r *bufio.Reader
}

func newSSEReader(r io.Reader) *sseReader {
	return &sseReader{r: bufio.NewReaderSize(r, 64*1024)}
}

// Next 读取下一条非空 SSE 事件；遇到流结束返回 io.EOF。
func (s *sseReader) Next() (sseEvent, error) {
	var eventName string
	var dataLines []string

	for {
		line, err := s.r.ReadString('\n')
		if len(line) > 0 {
			line = strings.TrimRight(line, "\r\n")
		}

		// 处理空行：空行表示一条 SSE 事件结束。
		if line == "" {
			if len(dataLines) > 0 || eventName != "" {
				return sseEvent{
					Event: eventName,
					Data:  strings.Join(dataLines, "\n"),
				}, nil
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					return sseEvent{}, io.EOF
				}
				return sseEvent{}, err
			}
			continue
		}

		// 以 ':' 开头的行是 SSE 注释/心跳（keep-alive），直接忽略。
		if strings.HasPrefix(line, ":") {
			if err != nil {
				if len(dataLines) > 0 || eventName != "" {
					return sseEvent{
						Event: eventName,
						Data:  strings.Join(dataLines, "\n"),
					}, nil
				}
				return sseEvent{}, err
			}
			continue
		}

		field, value, found := strings.Cut(line, ":")
		if found {
			// SSE 规范：冒号后若紧跟一个空格，仅去掉这一个前导空格。
			value = strings.TrimPrefix(value, " ")
		}

		switch field {
		case "event":
			eventName = value
		case "data":
			dataLines = append(dataLines, value)
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(dataLines) > 0 || eventName != "" {
					return sseEvent{
						Event: eventName,
						Data:  strings.Join(dataLines, "\n"),
					}, nil
				}
				return sseEvent{}, io.EOF
			}
			return sseEvent{}, err
		}
	}
}
