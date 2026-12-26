package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config 保存 Stage 0 LLM 客户端运行所需的所有配置。
// 敏感字段（APIKey）在 String() / LogValue() 中自动脱敏，避免误打入日志。
type Config struct {
	APIKey                string
	BaseURL               string
	Model                 string
	RequestTimeout        time.Duration
	ResponseHeaderTimeout time.Duration
	MaxRetries            int
	RetryBaseDelay        time.Duration
	RetryMaxDelay         time.Duration
	MaxConcurrent         int
	RateLimitRPS          float64
	LogLevel              string
}

// DefaultBaseURL 默认 OpenAI 兼容端点。
const DefaultBaseURL = "https://api.openai.com/v1"

// LoadDotEnv 从指定路径加载简单的 KEY=VALUE .env 文件到当前进程环境变量。
// 若文件不存在则返回 nil；若环境变量已存在则不覆盖（系统环境变量优先级更高）。
func LoadDotEnv(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("config: read dotenv %q: %w", path, err)
	}
	for i, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("config: invalid dotenv line %d in %q", i+1, path)
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if key == "" {
			continue
		}
		if _, exists := os.LookupEnv(key); !exists {
			if err := os.Setenv(key, val); err != nil {
				return fmt.Errorf("config: set env %q: %w", key, err)
			}
		}
	}
	return nil
}

// LoadFromEnv 从环境变量读取配置并校验必填项与合理范围。
func LoadFromEnv() (Config, error) {
	return loadFromLookup(os.LookupEnv)
}

func loadFromLookup(lookup func(string) (string, bool)) (Config, error) {
	getStr := func(key, fallback string) string {
		if v, ok := lookup(key); ok {
			trimmed := strings.TrimSpace(v)
			if trimmed != "" {
				return trimmed
			}
		}
		return fallback
	}

	cfg := Config{
		APIKey:                getStr("LLM_API_KEY", ""),
		BaseURL:               strings.TrimRight(getStr("LLM_BASE_URL", DefaultBaseURL), "/"),
		Model:                 getStr("LLM_MODEL", "gpt-4o-mini"),
		RequestTimeout:        120 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxRetries:            3,
		RetryBaseDelay:        500 * time.Millisecond,
		RetryMaxDelay:         10 * time.Second,
		MaxConcurrent:         8,
		RateLimitRPS:          0,
		LogLevel:              strings.ToLower(getStr("LLM_LOG_LEVEL", "info")),
	}

	var err error
	if cfg.RequestTimeout, err = parseDuration(lookup, "LLM_REQUEST_TIMEOUT", cfg.RequestTimeout); err != nil {
		return Config{}, err
	}
	if cfg.ResponseHeaderTimeout, err = parseDuration(lookup, "LLM_RESPONSE_HEADER_TIMEOUT", cfg.ResponseHeaderTimeout); err != nil {
		return Config{}, err
	}
	if cfg.RetryBaseDelay, err = parseDuration(lookup, "LLM_RETRY_BASE_DELAY", cfg.RetryBaseDelay); err != nil {
		return Config{}, err
	}
	if cfg.RetryMaxDelay, err = parseDuration(lookup, "LLM_RETRY_MAX_DELAY", cfg.RetryMaxDelay); err != nil {
		return Config{}, err
	}
	if cfg.MaxRetries, err = parseInt(lookup, "LLM_MAX_RETRIES", cfg.MaxRetries); err != nil {
		return Config{}, err
	}
	if cfg.MaxConcurrent, err = parseInt(lookup, "LLM_MAX_CONCURRENT", cfg.MaxConcurrent); err != nil {
		return Config{}, err
	}
	if cfg.RateLimitRPS, err = parseFloat(lookup, "LLM_RATE_LIMIT_RPS", cfg.RateLimitRPS); err != nil {
		return Config{}, err
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate 校验配置有效性。
func (c Config) Validate() error {
	if strings.TrimSpace(c.APIKey) == "" {
		return errors.New("config: LLM_API_KEY is required")
	}
	if strings.TrimSpace(c.BaseURL) == "" {
		return errors.New("config: LLM_BASE_URL is required")
	}
	if strings.TrimSpace(c.Model) == "" {
		return errors.New("config: LLM_MODEL is required")
	}
	if c.RequestTimeout <= 0 {
		return errors.New("config: LLM_REQUEST_TIMEOUT must be > 0")
	}
	if c.ResponseHeaderTimeout <= 0 {
		return errors.New("config: LLM_RESPONSE_HEADER_TIMEOUT must be > 0")
	}
	if c.MaxRetries < 0 {
		return errors.New("config: LLM_MAX_RETRIES must be >= 0")
	}
	if c.RetryBaseDelay <= 0 || c.RetryMaxDelay < c.RetryBaseDelay {
		return errors.New("config: invalid retry backoff duration range")
	}
	if c.MaxConcurrent < 0 {
		return errors.New("config: LLM_MAX_CONCURRENT must be >= 0")
	}
	if c.RateLimitRPS < 0 {
		return errors.New("config: LLM_RATE_LIMIT_RPS must be >= 0")
	}
	return nil
}

// MaskedAPIKey 返回脱敏后的 API Key，仅保留前 4 位与后 4 位。
func (c Config) MaskedAPIKey() string {
	n := len(c.APIKey)
	if n == 0 {
		return ""
	}
	if n <= 8 {
		return "****"
	}
	return c.APIKey[:4] + "****" + c.APIKey[n-4:]
}

func parseDuration(lookup func(string) (string, bool), key string, fallback time.Duration) (time.Duration, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("config: invalid %s %q: %w", key, raw, err)
	}
	return d, nil
}

func parseInt(lookup func(string) (string, bool), key string, fallback int) (int, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("config: invalid %s %q: %w", key, raw, err)
	}
	return v, nil
}

func parseFloat(lookup func(string) (string, bool), key string, fallback float64) (float64, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return 0, fmt.Errorf("config: invalid %s %q: %w", key, raw, err)
	}
	return v, nil
}
