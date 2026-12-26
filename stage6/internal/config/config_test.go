package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestLoadFromEnvDefaultsAndValidation(t *testing.T) {
	env := map[string]string{
		"LLM_API_KEY": "sk-test-1234567890",
	}
	cfg, err := loadFromLookup(func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.BaseURL != DefaultBaseURL {
		t.Fatalf("expected default base url %q, got %q", DefaultBaseURL, cfg.BaseURL)
	}
	if cfg.MaxRetries != 3 {
		t.Fatalf("expected default retries 3, got %d", cfg.MaxRetries)
	}
	if cfg.RequestTimeout != 120*time.Second {
		t.Fatalf("expected default timeout 120s, got %v", cfg.RequestTimeout)
	}
	if got := cfg.MaskedAPIKey(); got != "sk-t****7890" {
		t.Fatalf("unexpected masked key: %q", got)
	}
}

func TestLoadFromEnvMissingAPIKey(t *testing.T) {
	_, err := loadFromLookup(func(string) (string, bool) { return "", false })
	if err == nil || !strings.Contains(err.Error(), "LLM_API_KEY") {
		t.Fatalf("expected missing LLM_API_KEY error, got: %v", err)
	}
}

func TestLoadFromEnvCustomValues(t *testing.T) {
	env := map[string]string{
		"LLM_API_KEY":                 "short",
		"LLM_BASE_URL":                "https://example.com/v1/",
		"LLM_MODEL":                   "custom-model",
		"LLM_REQUEST_TIMEOUT":         "45s",
		"LLM_RESPONSE_HEADER_TIMEOUT": "10s",
		"LLM_MAX_RETRIES":             "5",
		"LLM_RETRY_BASE_DELAY":        "100ms",
		"LLM_RETRY_MAX_DELAY":         "2s",
		"LLM_MAX_CONCURRENT":          "4",
		"LLM_RATE_LIMIT_RPS":          "2.5",
	}
	cfg, err := loadFromLookup(func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.BaseURL != "https://example.com/v1" {
		t.Fatalf("expected trailing slash stripped, got %q", cfg.BaseURL)
	}
	if cfg.MaskedAPIKey() != "****" {
		t.Fatalf("expected short key fully masked, got %q", cfg.MaskedAPIKey())
	}
	if cfg.RateLimitRPS != 2.5 || cfg.MaxConcurrent != 4 || cfg.MaxRetries != 5 {
		t.Fatalf("unexpected numeric config: %+v", cfg)
	}
}

func TestLoadDotEnv(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/.env"
	content := "# comment\nLLM_API_KEY=sk-from-dotenv\nLLM_BASE_URL=\"https://api.deepseek.com\"\nexport LLM_MODEL='deepseek-flash'\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp dotenv: %v", err)
	}

	t.Setenv("LLM_MODEL", "override-model")
	_ = os.Unsetenv("LLM_API_KEY")
	_ = os.Unsetenv("LLM_BASE_URL")
	t.Cleanup(func() {
		_ = os.Unsetenv("LLM_API_KEY")
		_ = os.Unsetenv("LLM_BASE_URL")
	})

	if err := LoadDotEnv(path); err != nil {
		t.Fatalf("unexpected LoadDotEnv error: %v", err)
	}
	if got := os.Getenv("LLM_API_KEY"); got != "sk-from-dotenv" {
		t.Fatalf("expected sk-from-dotenv, got %q", got)
	}
	if got := os.Getenv("LLM_BASE_URL"); got != "https://api.deepseek.com" {
		t.Fatalf("expected https://api.deepseek.com, got %q", got)
	}
	if got := os.Getenv("LLM_MODEL"); got != "override-model" {
		t.Fatalf("expected existing env to take precedence, got %q", got)
	}
	if err := LoadDotEnv(dir + "/missing.env"); err != nil {
		t.Fatalf("expected nil for missing dotenv, got %v", err)
	}
}
