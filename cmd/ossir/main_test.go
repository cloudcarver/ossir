package main

import (
	"strings"
	"testing"

	"github.com/cloudcarver/ossir/internal/app"
)

func TestStoreFlagUsageHidesCredentials(t *testing.T) {
	t.Setenv("OSSIR_OSS_ACCESS_KEY_ID", "test-env-id")
	t.Setenv("OSSIR_OSS_ACCESS_KEY_SECRET", "test-env-secret")
	t.Setenv("OSSIR_OSS_SECURITY_TOKEN", "test-env-token")

	for _, arg := range []string{"--help", "--unknown-flag"} {
		t.Run(arg, func(t *testing.T) {
			cfg := app.ConfigFromEnv()
			var output strings.Builder
			fs := newFlagSet("push")
			fs.SetOutput(&output)
			if _, err := newServiceFromFlags(fs, &cfg, []string{arg}); err == nil {
				t.Fatal("expected parsing to stop")
			}

			for name, value := range map[string]string{
				"-access-key-id":     "test-env-id",
				"-access-key-secret": "test-env-secret",
				"-security-token":    "test-env-token",
			} {
				if !strings.Contains(output.String(), name) {
					t.Errorf("usage is missing %s", name)
				}
				if strings.Contains(output.String(), value) {
					t.Errorf("usage reveals the value of %s", name)
				}
			}
		})
	}
}

func TestStoreCredentialFlagOverrides(t *testing.T) {
	cfg := app.Config{AccessKeyID: "env-id", AccessKeySecret: "env-secret", SecurityToken: "env-token"}
	envConfig := cfg
	fs := newFlagSet("push")
	bindStoreFlags(fs, &cfg)
	if cfg != envConfig {
		t.Fatal("registering flags changed the configured credentials")
	}

	if err := fs.Parse([]string{"--access-key-id=cli-id", "--access-key-secret=cli-secret", "--security-token="}); err != nil {
		t.Fatal(err)
	}
	if cfg.AccessKeyID != "cli-id" || cfg.AccessKeySecret != "cli-secret" || cfg.SecurityToken != "" {
		t.Fatal("credential flags did not override the configured values")
	}
}
