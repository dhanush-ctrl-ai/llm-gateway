package config

import (
	"errors"
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// Config is the single top-level configuration struct loaded from YAML at
// gateway startup. Pass it by pointer to all constructors; never use a global.
type Config struct {
	Server    ServerConfig              `yaml:"server"`
	Postgres  PostgresConfig            `yaml:"postgres"`
	Providers []ProviderConfig          `yaml:"providers"`
	Tenants   []TenantConfig            `yaml:"tenants"`
	// CostRates maps provider name → model name → per-token rates.
	CostRates map[string]map[string]ModelCostRates `yaml:"cost_rates"`
}

type ServerConfig struct {
	Port         int `yaml:"port"`          // default 8080
	ReadTimeout  int `yaml:"read_timeout"`  // seconds
	WriteTimeout int `yaml:"write_timeout"` // seconds
}

type PostgresConfig struct {
	DSN      string `yaml:"dsn"`
	MaxConns int    `yaml:"max_conns"` // default 10
	Workers  int    `yaml:"workers"`   // log-writer worker count, default 4
}

// ProviderConfig configures a single LLM provider backend.
// Priority is determined by slice index — lower index = higher priority.
type ProviderConfig struct {
	Name    string `yaml:"name"`     // "openai" | "anthropic" | "gemini" | "ollama"
	APIKey  string `yaml:"api_key"`  // empty for Ollama
	BaseURL string `yaml:"base_url"` // overrides the default endpoint

	// Circuit breaker settings.
	FailureThreshold int `yaml:"failure_threshold"` // default 5
	OpenTimeoutSec   int `yaml:"open_timeout_sec"`  // seconds before half-open, default 30
}

// TenantConfig identifies a developer and their quota settings.
type TenantConfig struct {
	ID     string `yaml:"id"`      // human-readable name, e.g. "alice"
	APIKey string `yaml:"api_key"` // opaque key the developer uses to authenticate

	// Rate limiting.
	RateTokensPerSec float64 `yaml:"rate_tokens_per_sec"` // bucket refill rate
	Burst            int     `yaml:"burst"`               // max burst size

	// Retry settings (overrides defaults if set).
	MaxRetries     int `yaml:"max_retries"`      // default 3
	InitialDelayMs int `yaml:"initial_delay_ms"` // default 100
	MaxDelayMs     int `yaml:"max_delay_ms"`     // default 30000
}

// ModelCostRates holds input and output cost per 1 000 tokens for one model.
type ModelCostRates struct {
	InputPer1k  float64 `yaml:"input_per_1k"`
	OutputPer1k float64 `yaml:"output_per_1k"`
}

// LoadConfig reads the YAML file at path and validates the result.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file %q: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config file %q: %w", path, err)
	}

	applyDefaults(&cfg)

	if err := validate(&cfg); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	return &cfg, nil
}

func applyDefaults(cfg *Config) {
	if cfg.Server.Port == 0 {
		cfg.Server.Port = 8080
	}
	if cfg.Server.ReadTimeout == 0 {
		cfg.Server.ReadTimeout = 30
	}
	if cfg.Server.WriteTimeout == 0 {
		cfg.Server.WriteTimeout = 30
	}
	if cfg.Postgres.MaxConns == 0 {
		cfg.Postgres.MaxConns = 10
	}
	if cfg.Postgres.Workers == 0 {
		cfg.Postgres.Workers = 4
	}
	for i := range cfg.Providers {
		if cfg.Providers[i].FailureThreshold == 0 {
			cfg.Providers[i].FailureThreshold = 5
		}
		if cfg.Providers[i].OpenTimeoutSec == 0 {
			cfg.Providers[i].OpenTimeoutSec = 30
		}
	}
	for i := range cfg.Tenants {
		if cfg.Tenants[i].MaxRetries == 0 {
			cfg.Tenants[i].MaxRetries = 3
		}
		if cfg.Tenants[i].InitialDelayMs == 0 {
			cfg.Tenants[i].InitialDelayMs = 100
		}
		if cfg.Tenants[i].MaxDelayMs == 0 {
			cfg.Tenants[i].MaxDelayMs = 30_000
		}
		if cfg.Tenants[i].Burst == 0 {
			cfg.Tenants[i].Burst = 100
		}
		if cfg.Tenants[i].RateTokensPerSec == 0 {
			cfg.Tenants[i].RateTokensPerSec = 10
		}
	}
}

func validate(cfg *Config) error {
	if len(cfg.Providers) == 0 {
		return errors.New("providers: at least one provider is required")
	}
	if len(cfg.Tenants) == 0 {
		return errors.New("tenants: at least one tenant is required")
	}
	if cfg.Postgres.DSN == "" {
		return errors.New("postgres.dsn: required")
	}

	// Check for duplicate tenant API keys.
	seen := make(map[string]bool, len(cfg.Tenants))
	for _, t := range cfg.Tenants {
		if seen[t.APIKey] {
			return fmt.Errorf("tenants: duplicate api_key for tenant %q", t.ID)
		}
		seen[t.APIKey] = true
		if t.RateTokensPerSec < 0 {
			return fmt.Errorf("tenant %q: rate_tokens_per_sec must be non-negative", t.ID)
		}
	}

	return nil
}

// TenantByKey returns the TenantConfig with the given API key, or false if not found.
func (c *Config) TenantByKey(apiKey string) (TenantConfig, bool) {
	for _, t := range c.Tenants {
		if t.APIKey == apiKey {
			return t, true
		}
	}
	return TenantConfig{}, false
}

// TenantByID returns the TenantConfig with the given tenant ID, or false if not found.
func (c *Config) TenantByID(id string) (TenantConfig, bool) {
	for _, t := range c.Tenants {
		if t.ID == id {
			return t, true
		}
	}
	return TenantConfig{}, false
}

// CostForModel returns input and output cost per 1k tokens for a provider/model pair.
// Returns zero values when no rate is configured (safe, no panic).
func (c *Config) CostForModel(provider, model string) (inputPer1k, outputPer1k float64) {
	models, ok := c.CostRates[provider]
	if !ok {
		return 0, 0
	}
	rates, ok := models[model]
	if !ok {
		return 0, 0
	}
	return rates.InputPer1k, rates.OutputPer1k
}
