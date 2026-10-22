package config

import (
	"slices"
	"testing"
	"time"

	"github.com/drew/microservice/internal/pkg/env"
)

func TestLoad_Defaults(t *testing.T) {
	cfg, err := Load(env.Map(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPAddr != ":8000" || cfg.Upstreams.Order != "http://localhost:8080" || cfg.Upstreams.Shipping != "http://localhost:8086" ||
		cfg.RateLimit != 20 || cfg.RateBurst != 40 || !cfg.GraphQLIntrospection || cfg.GraphQLComplexity != 1000 ||
		cfg.Watch.Resync != 5*time.Second || cfg.RequestTimeout != 30*time.Second || cfg.NATS.URL != "" ||
		!slices.Equal(cfg.CORSOrigins, []string{"http://localhost:5173"}) {
		t.Errorf("defaults = %+v", cfg)
	}
}

func TestLoad_Overrides(t *testing.T) {
	cfg, err := Load(env.Map(map[string]string{
		"ORDER_URL":             "http://order:8080",
		"RATE_LIMIT_RPS":        "0.5",
		"RATE_LIMIT_BURST":      "3",
		"CORS_ALLOWED_ORIGINS":  " https://shop.example , https://admin.example,",
		"GRAPHQL_INTROSPECTION": "false",
		"GRAPHQL_PLAYGROUND":    "0",
		"LIVE_RESYNC_INTERVAL":  "2s",
		"CLIENT_IP_HEADER":      "X-Forwarded-For",
		"NATS_URL":              "nats://nats:4222",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Upstreams.Order != "http://order:8080" || cfg.RateLimit != 0.5 || cfg.RateBurst != 3 ||
		!slices.Equal(cfg.CORSOrigins, []string{"https://shop.example", "https://admin.example"}) ||
		cfg.GraphQLIntrospection || cfg.GraphQLPlayground || cfg.Watch.Resync != 2*time.Second ||
		cfg.ClientIPHeader != "X-Forwarded-For" || cfg.NATS.URL != "nats://nats:4222" || cfg.NATS.Name != "gateway" {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestLoad_Invalid(t *testing.T) {
	for key, value := range map[string]string{
		"RATE_LIMIT_RPS": "fast", "GRAPHQL_PLAYGROUND": "maybe", "LIVE_SETTLE": "soon", "LOG_LEVEL": "loud",
	} {
		if _, err := Load(env.Map(map[string]string{key: value})); err == nil {
			t.Errorf("%s=%s accepted", key, value)
		}
	}
}
