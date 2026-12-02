package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestValidateAPIRequiresKeyWhenProvisioningRealInfrastructure(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		apiKey   string
		wantErr  bool
	}{
		{name: "terraform without key", provider: "terraform", apiKey: "", wantErr: true},
		{name: "terraform with key", provider: "terraform", apiKey: "secret", wantErr: false},
		{name: "demo without key", provider: "demo", apiKey: "", wantErr: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Config{Provider: tc.provider, APIKey: tc.apiKey}.ValidateAPI()
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateAPI() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestLoadDoesNotRequireAPIKeyForStandaloneWorker(t *testing.T) {
	t.Setenv("PROVIDER", "terraform")
	t.Setenv("EPHEMERAL_API_KEY", "")
	if _, err := Load(); err != nil {
		t.Fatalf("Load() = %v; the worker serves no HTTP and must start without an API key", err)
	}
}

func TestLoadReadsPolicyFileWithEnvironmentOverrides(t *testing.T) {
	t.Setenv("POLICY_FILE", "../../policies/environment-policy.yaml")
	t.Setenv("MAX_ENVIRONMENTS_PER_USER", "5")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxEnvironmentsPerRepo != 10 || cfg.MaxEnvironmentsPerUser != 5 || cfg.DefaultCPU != 512 || cfg.DefaultDatabaseMode != "shared-schema" {
		t.Fatalf("config = %+v", cfg)
	}
}

func TestLoadRejectsUnknownPolicyKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(path, []byte("limits:\n  max_environments_per_owner: 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POLICY_FILE", path)
	if _, err := Load(); err == nil {
		t.Fatal("expected an error for an unknown policy key")
	}
}

func TestLoadAppliesPolicyFileValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(path, []byte("environment:\n  ttl: 2h\n  max_ttl: 8h\nlimits:\n  max_environments_per_repo: 4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POLICY_FILE", path)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultTTL != 2*time.Hour || cfg.MaxTTL != 8*time.Hour || cfg.MaxEnvironmentsPerRepo != 4 {
		t.Fatalf("config = %+v", cfg)
	}
}
