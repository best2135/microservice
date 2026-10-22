// Package config loads the cart service configuration from the environment.
package config

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/env"
	"github.com/drew/microservice/internal/pkg/natsx"
	"github.com/drew/microservice/internal/pkg/telemetry"
)

// Config is everything the cart process needs to start.
type Config struct {
	ServiceName     string
	Version         string
	Environment     string
	HTTPAddr        string
	DatabaseURL     string // empty = in-memory storage
	NATS            natsx.Config
	Auth            auth.Config
	InventoryAddr   string
	OrderAddr       string
	CallTimeout     time.Duration
	OrdersURL       string        // order's public base URL, for Location headers
	TTL             time.Duration // CART_TTL: idle carts are discarded after this
	ExpiryInterval  time.Duration
	OTLPEndpoint    string
	LogLevel        slog.Level
	ShutdownTimeout time.Duration
}

// Load reads configuration through get (use env.OS in main).
func Load(get env.Getter) (Config, error) {
	cfg := Config{
		ServiceName:   get.String("SERVICE_NAME", "cart"),
		Version:       get.String("SERVICE_VERSION", "dev"),
		Environment:   get.String("ENVIRONMENT", "local"),
		HTTPAddr:      get.String("HTTP_ADDR", ":8084"),
		DatabaseURL:   get.String("DATABASE_URL", ""),
		InventoryAddr: get.String("INVENTORY_GRPC_ADDR", "localhost:9091"),
		OrderAddr:     get.String("ORDER_GRPC_ADDR", "localhost:9090"),
		OrdersURL:     get.String("ORDERS_PUBLIC_URL", ""),
		OTLPEndpoint:  get.String("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		Auth:          auth.LoadConfig(get),
	}
	cfg.NATS = natsx.LoadConfig(get, cfg.ServiceName)
	var err error
	if cfg.LogLevel, err = telemetry.ParseLevel(get.String("LOG_LEVEL", "info")); err != nil {
		return Config{}, fmt.Errorf("LOG_LEVEL: %w", err)
	}
	for _, d := range []struct {
		dst *time.Duration
		key string
		def time.Duration
	}{
		{&cfg.ShutdownTimeout, "SHUTDOWN_TIMEOUT", 10 * time.Second},
		{&cfg.CallTimeout, "CALL_TIMEOUT", 3 * time.Second},
		{&cfg.TTL, "CART_TTL", 24 * time.Hour},
		{&cfg.ExpiryInterval, "CART_EXPIRY_INTERVAL", time.Minute},
	} {
		if *d.dst, err = get.Duration(d.key, d.def); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}
