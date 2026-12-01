package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ListenAddress          string
	DatabaseURL            string
	PreviewDatabaseURL     string
	FileStorePath          string
	APIKey                 string
	CORSAllowedOrigins     []string
	Provider               string
	PreviewDomain          string
	DefaultImage           string
	DefaultTTL             time.Duration
	MaxTTL                 time.Duration
	DefaultCPU             int
	DefaultMemory          int
	DefaultDatabaseMode    string
	MaxEnvironmentsPerUser int
	MaxEnvironmentsPerRepo int
	MaxCPU                 int
	MaxMemory              int
	WorkerEnabled          bool
	WorkerInterval         time.Duration
	WorkerConcurrency      int
	MaxProvisionAttempts   int
	OperationTimeout       time.Duration
	DemoStageDelay         time.Duration
	DemoPreviewBaseURL     string
	TerraformBinary        string
	TerraformDirectory     string
	TerraformDataDirectory string
	TerraformBackendConfig string
}

func Load() (Config, error) {
	cfg := Config{
		ListenAddress:          env("LISTEN_ADDRESS", ":8080"),
		DatabaseURL:            strings.TrimSpace(os.Getenv("DATABASE_URL")),
		PreviewDatabaseURL:     strings.TrimSpace(os.Getenv("PREVIEW_DATABASE_URL")),
		FileStorePath:          env("FILE_STORE_PATH", "data/environments.json"),
		APIKey:                 strings.TrimSpace(os.Getenv("EPHEMERAL_API_KEY")),
		CORSAllowedOrigins:     list("CORS_ALLOWED_ORIGINS"),
		Provider:               strings.ToLower(env("PROVIDER", "demo")),
		PreviewDomain:          env("PREVIEW_DOMAIN", "preview.localhost"),
		DefaultImage:           env("DEFAULT_IMAGE", "demo-service:latest"),
		TerraformBinary:        env("TERRAFORM_BINARY", "terraform"),
		TerraformDirectory:     env("TERRAFORM_DIR", "terraform/live"),
		TerraformDataDirectory: env("TERRAFORM_DATA_DIR", "terraform/runtime-data"),
		TerraformBackendConfig: strings.TrimSpace(os.Getenv("TERRAFORM_BACKEND_CONFIG")),
		DemoPreviewBaseURL:     env("DEMO_PREVIEW_BASE_URL", "http://localhost:8080/preview"),
	}
	file, err := loadPolicyFile(strings.TrimSpace(os.Getenv("POLICY_FILE")))
	if err != nil {
		return Config{}, err
	}
	defaultTTL, err := orDuration(file.Environment.TTL, 6*time.Hour)
	if err != nil {
		return Config{}, err
	}
	maxTTL, err := orDuration(file.Environment.MaxTTL, 24*time.Hour)
	if err != nil {
		return Config{}, err
	}
	if cfg.DefaultTTL, err = duration("DEFAULT_TTL", defaultTTL); err != nil {
		return Config{}, err
	}
	if cfg.MaxTTL, err = duration("MAX_TTL", maxTTL); err != nil {
		return Config{}, err
	}
	if cfg.DefaultCPU, err = integer("DEFAULT_CPU", orInt(file.Compute.CPU, 512)); err != nil {
		return Config{}, err
	}
	if cfg.DefaultMemory, err = integer("DEFAULT_MEMORY", orInt(file.Compute.Memory, 1024)); err != nil {
		return Config{}, err
	}
	cfg.DefaultDatabaseMode = env("DEFAULT_DATABASE_MODE", orString(file.Database.Mode, "shared-schema"))
	if cfg.WorkerInterval, err = duration("WORKER_INTERVAL", 2*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.OperationTimeout, err = duration("OPERATION_TIMEOUT", 20*time.Minute); err != nil {
		return Config{}, err
	}
	if cfg.DemoStageDelay, err = duration("DEMO_STAGE_DELAY", 600*time.Millisecond); err != nil {
		return Config{}, err
	}
	if cfg.MaxEnvironmentsPerUser, err = integer("MAX_ENVIRONMENTS_PER_USER", orInt(file.Limits.MaxEnvironmentsPerUser, 3)); err != nil {
		return Config{}, err
	}
	if cfg.MaxEnvironmentsPerRepo, err = integer("MAX_ENVIRONMENTS_PER_REPO", orInt(file.Limits.MaxEnvironmentsPerRepo, 10)); err != nil {
		return Config{}, err
	}
	if cfg.MaxCPU, err = integer("MAX_CPU", orInt(file.Compute.MaxCPU, 2048)); err != nil {
		return Config{}, err
	}
	if cfg.MaxMemory, err = integer("MAX_MEMORY", orInt(file.Compute.MaxMemory, 4096)); err != nil {
		return Config{}, err
	}
	if cfg.WorkerConcurrency, err = integer("WORKER_CONCURRENCY", 4); err != nil {
		return Config{}, err
	}
	if cfg.MaxProvisionAttempts, err = integer("MAX_PROVISION_ATTEMPTS", 3); err != nil {
		return Config{}, err
	}
	if cfg.WorkerEnabled, err = boolean("RUN_WORKER", true); err != nil {
		return Config{}, err
	}
	if cfg.DefaultTTL <= 0 || cfg.MaxTTL < cfg.DefaultTTL {
		return Config{}, fmt.Errorf("MAX_TTL must be greater than or equal to DEFAULT_TTL")
	}
	if cfg.DefaultCPU > cfg.MaxCPU || cfg.DefaultMemory > cfg.MaxMemory {
		return Config{}, fmt.Errorf("default cpu and memory must not exceed their maximums")
	}
	if cfg.DefaultDatabaseMode != "shared-schema" && cfg.DefaultDatabaseMode != "none" {
		return Config{}, fmt.Errorf("DEFAULT_DATABASE_MODE must be shared-schema or none")
	}
	if cfg.Provider != "demo" && cfg.Provider != "terraform" {
		return Config{}, fmt.Errorf("PROVIDER must be demo or terraform")
	}
	return cfg, nil
}

// ValidateAPI rejects configuration that would serve infrastructure-changing endpoints
// without authentication. Load does not enforce it: the standalone worker serves no HTTP
// and should not need the API secret.
func (c Config) ValidateAPI() error {
	if c.Provider == "terraform" && c.APIKey == "" {
		return fmt.Errorf("EPHEMERAL_API_KEY is required when PROVIDER=terraform; without it anyone who can reach the API can create and destroy cloud infrastructure")
	}
	return nil
}

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func list(key string) []string {
	var values []string
	for _, value := range strings.Split(os.Getenv(key), ",") {
		if value = strings.TrimSpace(value); value != "" {
			values = append(values, value)
		}
	}
	return values
}

func duration(key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	value, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return value, nil
}

func integer(key string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return value, nil
}

func boolean(key string, fallback bool) (bool, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", key)
	}
	return value, nil
}
