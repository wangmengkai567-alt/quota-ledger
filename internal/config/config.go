package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Model struct {
	Name                 string
	Provider             string
	ProviderAccountScope string
	BaseURL              string
	APIKey               string
	TokenizerPath        string
	MeteringVersion      string
	BaseOverhead         int64
	SystemOverhead       int64
	UserOverhead         int64
	AssistantOverhead    int64
	ThinkingOverhead     int64
	InputMargin          int64
	OutputMargin         int64
	DefaultOutput        int64
	MaxOutput            int64
}

type Config struct {
	Addr                  string
	AdminAddr             string
	DatabaseURL           string
	BusinessToken         string
	MaintenanceToken      string
	MetricsToken          string
	ProjectID             string
	BudgetTokens          int64
	Models                []Model
	MaxRequestBytes       int64
	MaxResponseBytes      int64
	MaxEventBytes         int
	ConnectTimeout        time.Duration
	ResponseHeaderTimeout time.Duration
	ReadIdleTimeout       time.Duration
	RequestTimeout        time.Duration
	AccountingTimeout     time.Duration
	ReconcileWindow       time.Duration
	FinalizeGrace         time.Duration
	RecoveryInterval      time.Duration
	InstanceLockTimeout   time.Duration
	WriteTimeout          time.Duration
	ReadHeaderTimeout     time.Duration
	ShutdownTimeout       time.Duration
}

func Load() (Config, error) {
	tokenizerPath := env("TALLY_TOKENIZER_PATH", "assets/tokenizers/qwen3.8-flash/tokenizer.json")
	defaultOutput, err := int64Env("TALLY_DEFAULT_OUTPUT_TOKENS", 1024)
	if err != nil {
		return Config{}, err
	}
	maxOutput, err := int64Env("TALLY_MAX_OUTPUT_TOKENS", 32768)
	if err != nil {
		return Config{}, err
	}
	inputMargin, err := int64Env("TALLY_INPUT_MARGIN_TOKENS", 32)
	if err != nil {
		return Config{}, err
	}
	outputMargin, err := int64Env("TALLY_OUTPUT_MARGIN_TOKENS", 10)
	if err != nil {
		return Config{}, err
	}
	whuInputMargin, err := int64Env("TALLY_WHU_INPUT_MARGIN_TOKENS", inputMargin)
	if err != nil {
		return Config{}, err
	}
	whuOutputMargin, err := int64Env("TALLY_WHU_OUTPUT_MARGIN_TOKENS", outputMargin)
	if err != nil {
		return Config{}, err
	}
	budget, err := int64Env("TALLY_BUDGET_TOKENS", 100000)
	if err != nil {
		return Config{}, err
	}
	if defaultOutput <= 0 || maxOutput < defaultOutput {
		return Config{}, fmt.Errorf("invalid output token limits")
	}
	if inputMargin < 0 || outputMargin < 0 || whuInputMargin < 0 || whuOutputMargin < 0 || budget < 0 {
		return Config{}, fmt.Errorf("token margins and budget cannot be negative")
	}

	cfg := Config{
		Addr:             env("TALLY_ADDR", ":8080"),
		AdminAddr:        env("TALLY_ADMIN_ADDR", ":8081"),
		BusinessToken:    env("TALLY_API_KEY", "local"),
		MaintenanceToken: env("TALLY_MAINTENANCE_TOKEN", "maintenance"),
		MetricsToken:     env("TALLY_METRICS_TOKEN", "metrics"),
		DatabaseURL:      env("TALLY_DATABASE_URL", "postgres://tally:tally@127.0.0.1:5432/tally?sslmode=disable"),
		ProjectID:        env("TALLY_PROJECT_ID", "default"),
		BudgetTokens:     budget,
		MaxRequestBytes:  1 << 20,
		MaxResponseBytes: 4 << 20,
		MaxEventBytes:    1 << 20,
		Models: []Model{
			{
				Name: "qwen3.8-flash", Provider: "bailian",
				ProviderAccountScope: env("TALLY_BAILIAN_ACCOUNT_SCOPE", "bailian-beijing-default"),
				BaseURL:              env("TALLY_BAILIAN_BASE_URL", "https://dashscope.aliyuncs.com/compatible-mode/v1"),
				APIKey:               os.Getenv("DASHSCOPE_API_KEY"), TokenizerPath: tokenizerPath,
				MeteringVersion: env("TALLY_METERING_VERSION", "qwen3.8-flash-812d96e-tokcount-0.0.1"),
				BaseOverhead:    3, SystemOverhead: 3, UserOverhead: 3, AssistantOverhead: 3,
				ThinkingOverhead: 0, InputMargin: inputMargin, OutputMargin: outputMargin,
				DefaultOutput: defaultOutput, MaxOutput: maxOutput,
			},
			{
				Name: "mock-qwen", Provider: "mock",
				ProviderAccountScope: env("TALLY_MOCK_ACCOUNT_SCOPE", "mock-local-default"),
				BaseURL:              env("TALLY_MOCK_BASE_URL", "http://127.0.0.1:18081/v1"),
				APIKey:               env("MOCK_API_KEY", "mock-key"), TokenizerPath: tokenizerPath,
				MeteringVersion: env("TALLY_METERING_VERSION", "qwen3.8-flash-812d96e-tokcount-0.0.1"),
				BaseOverhead:    3, SystemOverhead: 3, UserOverhead: 3, AssistantOverhead: 3,
				ThinkingOverhead: 0, InputMargin: inputMargin, OutputMargin: outputMargin,
				DefaultOutput: defaultOutput, MaxOutput: maxOutput,
			},
			{
				Name: "deepseek-flash", Provider: "whu",
				ProviderAccountScope: env("TALLY_WHU_ACCOUNT_SCOPE", "whu-maas-default"),
				BaseURL:              env("TALLY_WHU_BASE_URL", "https://maas.whu.edu.cn/v1"),
				APIKey:               os.Getenv("WHU_MAAS_API_KEY"),
				TokenizerPath:        env("TALLY_WHU_TOKENIZER_PATH", "assets/tokenizers/deepseek-flash/tokenizer.json"),
				MeteringVersion:      env("TALLY_WHU_METERING_VERSION", "deepseek-v4-flash-6821d6a-recipe-935817c-tokcount-0.0.1"),
				BaseOverhead:         3, SystemOverhead: 3, UserOverhead: 3, AssistantOverhead: 3,
				ThinkingOverhead: 0, InputMargin: whuInputMargin, OutputMargin: whuOutputMargin,
				DefaultOutput: defaultOutput, MaxOutput: maxOutput,
			},
		},
	}
	if cfg.ConnectTimeout, err = durationEnv("TALLY_CONNECT_TIMEOUT", 5*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.ResponseHeaderTimeout, err = durationEnv("TALLY_RESPONSE_HEADER_TIMEOUT", 60*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.ReadIdleTimeout, err = durationEnv("TALLY_READ_IDLE_TIMEOUT", 60*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.RequestTimeout, err = durationEnv("TALLY_REQUEST_TIMEOUT", 10*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.AccountingTimeout, err = durationEnv("TALLY_ACCOUNTING_TIMEOUT", 10*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.ReconcileWindow, err = durationEnv("TALLY_RECONCILE_WINDOW", 24*time.Hour); err != nil {
		return Config{}, err
	}
	if cfg.FinalizeGrace, err = durationEnv("TALLY_FINALIZE_GRACE", 30*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.RecoveryInterval, err = durationEnv("TALLY_RECOVERY_INTERVAL", 5*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.InstanceLockTimeout, err = durationEnv("TALLY_INSTANCE_LOCK_TIMEOUT", 15*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.WriteTimeout, err = durationEnv("TALLY_WRITE_TIMEOUT", 15*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.ReadHeaderTimeout, err = durationEnv("TALLY_READ_HEADER_TIMEOUT", 10*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.ShutdownTimeout, err = durationEnv("TALLY_SHUTDOWN_TIMEOUT", 10*time.Second); err != nil {
		return Config{}, err
	}
	for _, model := range cfg.Models {
		if strings.TrimSpace(model.BaseURL) == "" {
			return Config{}, fmt.Errorf("%s: empty upstream base URL", model.Name)
		}
	}
	if strings.TrimSpace(cfg.DatabaseURL) == "" || strings.TrimSpace(cfg.ProjectID) == "" {
		return Config{}, fmt.Errorf("database URL and project ID are required")
	}
	if strings.TrimSpace(cfg.AdminAddr) == "" || cfg.BusinessToken == "" || cfg.MaintenanceToken == "" || cfg.MetricsToken == "" {
		return Config{}, fmt.Errorf("admin address and access tokens are required")
	}
	return cfg, nil
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func int64Env(key string, fallback int64) (int64, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return n, nil
}

func durationEnv(key string, fallback time.Duration) (time.Duration, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", key)
	}
	return d, nil
}
