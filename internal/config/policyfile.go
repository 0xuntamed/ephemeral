package config

import (
	"bytes"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// policyFile mirrors policies/environment-policy.yaml. Its values replace the built-in
// defaults; environment variables still take precedence over it.
type policyFile struct {
	Environment struct {
		TTL    string `yaml:"ttl"`
		MaxTTL string `yaml:"max_ttl"`
	} `yaml:"environment"`
	Compute struct {
		CPU       int `yaml:"cpu"`
		Memory    int `yaml:"memory"`
		MaxCPU    int `yaml:"max_cpu"`
		MaxMemory int `yaml:"max_memory"`
	} `yaml:"compute"`
	Database struct {
		Mode string `yaml:"mode"`
	} `yaml:"database"`
	Limits struct {
		MaxEnvironmentsPerUser int `yaml:"max_environments_per_user"`
		MaxEnvironmentsPerRepo int `yaml:"max_environments_per_repo"`
	} `yaml:"limits"`
}

func loadPolicyFile(path string) (policyFile, error) {
	var file policyFile
	if path == "" {
		return file, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return file, fmt.Errorf("POLICY_FILE: %w", err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&file); err != nil {
		return file, fmt.Errorf("POLICY_FILE %s: %w", path, err)
	}
	return file, nil
}

func orInt(value, fallback int) int {
	if value != 0 {
		return value
	}
	return fallback
}

func orString(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

func orDuration(value string, fallback time.Duration) (time.Duration, error) {
	if value == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("POLICY_FILE duration %q: %w", value, err)
	}
	return parsed, nil
}
