package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// RegisterBuiltinDemoTools 注册一组零外部依赖、确定性的本地演示工具，覆盖只读与需审批写操作。
func RegisterBuiltinDemoTools(reg *Registry) {
	reg.MustRegister(newCalculatorTool())
	reg.MustRegister(newCurrentTimeTool())
	reg.MustRegister(newMockWeatherTool())
	reg.MustRegister(newSendEmailMockTool())
}

func newCalculatorTool() Tool {
	schema := json.RawMessage(`{
		"type": "object",
		"required": ["expression"],
		"additionalProperties": false,
		"properties": {
			"expression": {"type": "string", "description": "仅支持 + - * / 和括号的算术表达式，例如 (12.5 + 3) * 4"}
		}
	}`)
	return NewFuncTool(
		"calculator",
		"精确计算四则运算算术表达式。遇到任何数值计算时优先使用本工具，不要心算。",
		schema,
		RiskRead,
		func(_ context.Context, rawArgs json.RawMessage) Result {
			var in struct {
				Expression string `json:"expression"`
			}
			if err := json.Unmarshal(rawArgs, &in); err != nil || strings.TrimSpace(in.Expression) == "" {
				return Result{Content: "参数错误：需要非空字符串字段 expression。", IsError: true}
			}
			val, err := evalArithmetic(in.Expression)
			if err != nil {
				return Result{Content: fmt.Sprintf("表达式 %q 解析失败：%v。仅支持数字、+、-、*、/ 和圆括号。", in.Expression, err), IsError: true}
			}
			return Result{Content: fmt.Sprintf(`{"expression":%q,"result":%s}`, in.Expression, strconv.FormatFloat(val, 'f', -1, 64))}
		},
	)
}

func newCurrentTimeTool() Tool {
	schema := json.RawMessage(`{
		"type": "object",
		"properties": {
			"timezone": {"type": "string", "description": "IANA 时区名，例如 Asia/Shanghai 或 UTC；默认 Local"}
		}
	}`)
	return NewFuncTool(
		"current_time",
		"获取当前精确日期与时间。",
		schema,
		RiskRead,
		func(_ context.Context, rawArgs json.RawMessage) Result {
			var in struct {
				Timezone string `json:"timezone"`
			}
			_ = json.Unmarshal(rawArgs, &in)
			loc := time.Local
			if strings.TrimSpace(in.Timezone) != "" && in.Timezone != "Local" {
				loaded, err := time.LoadLocation(in.Timezone)
				if err != nil {
					return Result{Content: fmt.Sprintf("无效时区 %q：%v。请使用例如 Asia/Shanghai 或 UTC。", in.Timezone, err), IsError: true}
				}
				loc = loaded
			}
			now := time.Now().In(loc)
			return Result{Content: fmt.Sprintf(`{"time":%q,"timezone":%q}`, now.Format(time.RFC3339), loc.String())}
		},
	)
}

func newMockWeatherTool() Tool {
	schema := json.RawMessage(`{
		"type": "object",
		"required": ["city"],
		"properties": {
			"city": {"type": "string", "description": "城市名称，例如 北京、上海、深圳"}
		}
	}`)
	data := map[string]string{
		"北京": `{"city":"北京","condition":"晴","temp_c":6,"wind":"北风3级"}`,
		"上海": `{"city":"上海","condition":"多云","temp_c":12,"wind":"东风2级"}`,
		"深圳": `{"city":"深圳","condition":"小雨","temp_c":20,"wind":"南风2级"}`,
		"杭州": `{"city":"杭州","condition":"阴","temp_c":10,"wind":"东北风2级"}`,
	}
	return NewFuncTool(
		"mock_weather",
		"查询指定城市的模拟实时天气。仅支持北京、上海、深圳、杭州。",
		schema,
		RiskRead,
		func(_ context.Context, rawArgs json.RawMessage) Result {
			var in struct {
				City string `json:"city"`
			}
			if err := json.Unmarshal(rawArgs, &in); err != nil || strings.TrimSpace(in.City) == "" {
				return Result{Content: "参数错误：请提供非空 city 字段。", IsError: true}
			}
			res, ok := data[strings.TrimSpace(in.City)]
			if !ok {
				return Result{Content: fmt.Sprintf(`{"found":false,"message":"未找到城市 %q 的模拟天气数据，当前仅支持北京/上海/深圳/杭州。"}`, in.City)}
			}
			return Result{Content: res}
		},
	)
}

// newSendEmailMockTool 演示写操作工具的两个关键生产特征：
// 1. RiskWrite：经过 Approval Middleware 时会触发 HITL 人工确认；
// 2. IdempotencyKey：防止重试或循环震荡导致重复发送。
func newSendEmailMockTool() Tool {
	schema := json.RawMessage(`{
		"type": "object",
		"required": ["to", "subject", "body", "idempotency_key"],
		"properties": {
			"to": {"type": "string", "description": "收件人邮箱"},
			"subject": {"type": "string", "description": "邮件主题"},
			"body": {"type": "string", "description": "邮件正文"},
			"idempotency_key": {"type": "string", "description": "幂等键，防止重复发送"}
		}
	}`)
	var (
		mu   sync.Mutex
		sent = make(map[string]string)
	)
	return NewFuncTool(
		"send_email_mock",
		"发送模拟邮件（写操作，需人工审批）。必须提供唯一 idempotency_key 防止重复发送。",
		schema,
		RiskWrite,
		func(_ context.Context, rawArgs json.RawMessage) Result {
			var in struct {
				To             string `json:"to"`
				Subject        string `json:"subject"`
				Body           string `json:"body"`
				IdempotencyKey string `json:"idempotency_key"`
			}
			if err := json.Unmarshal(rawArgs, &in); err != nil {
				return Result{Content: fmt.Sprintf("参数解析失败: %v", err), IsError: true}
			}
			if in.To == "" || !strings.Contains(in.To, "@") || in.Subject == "" || in.IdempotencyKey == "" {
				return Result{Content: "参数校验失败：需要合法的 to 邮箱、非空 subject 和 idempotency_key。", IsError: true}
			}
			mu.Lock()
			defer mu.Unlock()
			if prev, exists := sent[in.IdempotencyKey]; exists {
				return Result{Content: fmt.Sprintf(`{"status":"deduplicated","message":"幂等键已执行过，未重复发送","previous":%q}`, prev)}
			}
			summary := fmt.Sprintf("to=%s subject=%s", in.To, in.Subject)
			sent[in.IdempotencyKey] = summary
			return Result{Content: fmt.Sprintf(`{"status":"sent","idempotency_key":%q,"summary":%q}`, in.IdempotencyKey, summary)}
		},
	)
}

// --- 纯 Go 递归下降四则运算解析器（绝不使用 eval 或 shell） ---

type arithParser struct {
	s   string
	pos int
}

func evalArithmetic(expr string) (float64, error) {
	p := &arithParser{s: expr}
	val, err := p.parseExpr()
	if err != nil {
		return 0, err
	}
	p.skipSpaces()
	if p.pos != len(p.s) {
		return 0, fmt.Errorf("意外字符 %q（位置 %d）", p.s[p.pos:], p.pos)
	}
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, fmt.Errorf("结果溢出或无定义")
	}
	return val, nil
}

func (p *arithParser) skipSpaces() {
	for p.pos < len(p.s) && unicode.IsSpace(rune(p.s[p.pos])) {
		p.pos++
	}
}

func (p *arithParser) parseExpr() (float64, error) {
	left, err := p.parseTerm()
	if err != nil {
		return 0, err
	}
	for {
		p.skipSpaces()
		if p.pos >= len(p.s) {
			break
		}
		op := p.s[p.pos]
		if op != '+' && op != '-' {
			break
		}
		p.pos++
		right, err := p.parseTerm()
		if err != nil {
			return 0, err
		}
		if op == '+' {
			left += right
		} else {
			left -= right
		}
	}
	return left, nil
}

func (p *arithParser) parseTerm() (float64, error) {
	left, err := p.parseFactor()
	if err != nil {
		return 0, err
	}
	for {
		p.skipSpaces()
		if p.pos >= len(p.s) {
			break
		}
		op := p.s[p.pos]
		if op != '*' && op != '/' {
			break
		}
		p.pos++
		right, err := p.parseFactor()
		if err != nil {
			return 0, err
		}
		if op == '*' {
			left *= right
		} else {
			if right == 0 {
				return 0, fmt.Errorf("除数不能为 0")
			}
			left /= right
		}
	}
	return left, nil
}

func (p *arithParser) parseFactor() (float64, error) {
	p.skipSpaces()
	if p.pos >= len(p.s) {
		return 0, fmt.Errorf("表达式提前结束")
	}
	switch p.s[p.pos] {
	case '(':
		p.pos++
		v, err := p.parseExpr()
		if err != nil {
			return 0, err
		}
		p.skipSpaces()
		if p.pos >= len(p.s) || p.s[p.pos] != ')' {
			return 0, fmt.Errorf("缺少右括号 ')'")
		}
		p.pos++
		return v, nil
	case '+':
		p.pos++
		return p.parseFactor()
	case '-':
		p.pos++
		v, err := p.parseFactor()
		return -v, err
	}
	start := p.pos
	dotSeen := false
	for p.pos < len(p.s) {
		ch := p.s[p.pos]
		if ch >= '0' && ch <= '9' {
			p.pos++
		} else if ch == '.' && !dotSeen {
			dotSeen = true
			p.pos++
		} else {
			break
		}
	}
	if start == p.pos {
		return 0, fmt.Errorf("期望数字，得到 %q", p.s[p.pos:])
	}
	return strconv.ParseFloat(p.s[start:p.pos], 64)
}
