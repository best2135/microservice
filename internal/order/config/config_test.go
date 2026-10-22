package config

import (
	"log/slog"
	"testing"
	"time"

	"github.com/drew/microservice/internal/pkg/env"
)

func TestLoad_Defaults(t *testing.T) {
	cfg, err := Load(env.Map(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPAddr != ":8080" || cfg.InventoryAddr != "localhost:9091" ||
		cfg.InventoryTimeout != 2*time.Second || cfg.LogLevel != slog.LevelInfo || cfg.OTLPEndpoint != "" || cfg.DatabaseURL != "" {
		t.Errorf("defaults = %+v", cfg)
	}
}

func TestLoad_Overrides(t *testing.T) {
	cfg, err := Load(env.Map(map[string]string{
		"HTTP_ADDR":                   ":9000",
		"INVENTORY_GRPC_ADDR":         "inventory:9091",
		"INVENTORY_TIMEOUT":           "250ms",
		"LOG_LEVEL":                   "debug",
		"OTEL_EXPORTER_OTLP_ENDPOINT": "collector:4317",
		"DATABASE_URL":                "postgres://db/orders",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPAddr != ":9000" || cfg.InventoryAddr != "inventory:9091" ||
		cfg.InventoryTimeout != 250*time.Millisecond || cfg.LogLevel != slog.LevelDebug || cfg.OTLPEndpoint != "collector:4317" ||
		cfg.DatabaseURL != "postgres://db/orders" {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestLoad_Invalid(t *testing.T) {
	for k, v := range map[string]string{"LOG_LEVEL": "loud", "INVENTORY_TIMEOUT": "soon", "SHUTDOWN_TIMEOUT": "x"} {
		if _, err := Load(env.Map(map[string]string{k: v})); err == nil {
			t.Errorf("%s=%s: expected error", k, v)
		}
	}
}
