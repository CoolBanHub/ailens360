package config

import (
	"strings"
	"testing"
	"time"
)

func TestLoadReadsPricingEnv(t *testing.T) {
	t.Setenv("AILENS360_PRICING_SOURCE_URL", "https://example.test/prices.json")
	t.Setenv("AILENS360_PRICING_REFRESH_INTERVAL", "30m")
	t.Setenv("AILENS360_PRICING_DISABLE", "true")

	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Pricing.SourceURL != "https://example.test/prices.json" {
		t.Fatalf("source url = %q", cfg.Pricing.SourceURL)
	}
	if cfg.Pricing.RefreshInterval != 30*time.Minute {
		t.Fatalf("refresh interval = %s", cfg.Pricing.RefreshInterval)
	}
	if !cfg.Pricing.Disable {
		t.Fatal("pricing disable = false, want true")
	}
}

func TestPricingRegionDefaultAndEnv(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pricing.Region != "cn" {
		t.Fatalf("default region = %q, want cn", cfg.Pricing.Region)
	}

	t.Setenv("AILENS360_PRICING_REGION", "intl")
	cfg, err = Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pricing.Region != "intl" {
		t.Fatalf("region = %q, want intl", cfg.Pricing.Region)
	}
}

func TestValidatePricingRegion(t *testing.T) {
	valid := func(region string) *Config {
		cfg := &Config{}
		cfg.Defaults()
		cfg.DB.DSN = "postgres://localhost/ailens360"
		cfg.Redis.Addr = "localhost:6379"
		cfg.BodyStore.Endpoint = "localhost:9000"
		cfg.BodyStore.AccessKeyID = "ak"
		cfg.BodyStore.SecretAccessKey = "sk"
		cfg.Pricing.Region = region
		return cfg
	}
	for _, region := range []string{"cn", "intl"} {
		if err := valid(region).Validate(RoleCollector); err != nil {
			t.Fatalf("region %q rejected: %v", region, err)
		}
	}
	err := valid("eu").Validate(RoleCollector)
	if err == nil || !strings.Contains(err.Error(), "pricing.region") {
		t.Fatalf("got %v, want a pricing.region error", err)
	}
	// The proxy process never prices anything, so the same config must start.
	if err := valid("eu").Validate(RoleProxy); err != nil {
		t.Fatalf("proxy rejected a config it does not use: %v", err)
	}
}
