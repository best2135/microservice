// Package config loads the payment service configuration from the
// environment.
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

// Config is everything the payment process needs to start.
type Config struct {
	ServiceName     string
	Version         string
	Environment     string
	HTTPAddr        string
	DatabaseURL     string // empty = in-memory storage
	NATS            natsx.Config
	Auth            auth.Config
	OTLPEndpoint    string
	LogLevel        slog.Level
	ShutdownTimeout time.Duration
	Provider        ProviderConfig
}

// ProviderConfig tunes the fake card processor.
type ProviderConfig struct {
	DeclineOverCents int64         // FAKE_PAYMENT_DECLINE_OVER_CENTS, default $1000
	FailureRate      float64       // FAKE_PAYMENT_FAILURE_RATE, 0..1
	Latency          time.Duration // FAKE_PAYMENT_LATENCY
}

// Load reads configuration through get (use env.OS in main).
func Load(get env.Getter) (Config, error) {
	cfg := Config{
		ServiceName:  get.String("SERVICE_NAME", "payment"),
		Version:      get.String("SERVICE_VERSION", "dev"),
		Environment:  get.String("ENVIRONMENT", "local"),
		HTTPAddr:     get.String("HTTP_ADDR", ":8085"),
		DatabaseURL:  get.String("DATABASE_URL", ""),
		OTLPEndpoint: get.String("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		Auth:         auth.LoadConfig(get),
	}
	cfg.NATS = natsx.LoadConfig(get, cfg.ServiceName)
	var err error
	if cfg.LogLevel, err = telemetry.ParseLevel(get.String("LOG_LEVEL", "info")); err != nil {
		return Config{}, fmt.Errorf("LOG_LEVEL: %w", err)
	}
	if cfg.ShutdownTimeout, err = get.Duration("SHUTDOWN_TIMEOUT", 10*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.Provider.DeclineOverCents, err = get.Int64("FAKE_PAYMENT_DECLINE_OVER_CENTS", 100_000); err != nil {
		return Config{}, err
	}
	if cfg.Provider.FailureRate, err = get.Float("FAKE_PAYMENT_FAILURE_RATE", 0); err != nil {
		return Config{}, err
	}
	if cfg.Provider.FailureRate < 0 || cfg.Provider.FailureRate > 1 {
		return Config{}, fmt.Errorf("FAKE_PAYMENT_FAILURE_RATE must be between 0 and 1")
	}
	if cfg.Provider.Latency, err = get.Duration("FAKE_PAYMENT_LATENCY", 0); err != nil {
		return Config{}, err
	}
	return cfg, nil
}
