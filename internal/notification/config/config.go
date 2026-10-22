// Package config loads the notification service configuration from the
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

// Config is everything the notification process needs to start.
type Config struct {
	ServiceName     string
	Version         string
	Environment     string
	HTTPAddr        string
	CustomerAddr    string
	CustomerTimeout time.Duration
	DatabaseURL     string // empty = in-memory storage
	NATS            natsx.Config
	Auth            auth.Config
	OTLPEndpoint    string
	LogLevel        slog.Level
	ShutdownTimeout time.Duration
}

// Load reads configuration through get (use env.OS in main).
func Load(get env.Getter) (Config, error) {
	cfg := Config{
		ServiceName:  get.String("SERVICE_NAME", "notification"),
		Version:      get.String("SERVICE_VERSION", "dev"),
		Environment:  get.String("ENVIRONMENT", "local"),
		HTTPAddr:     get.String("HTTP_ADDR", ":8082"),
		CustomerAddr: get.String("CUSTOMER_GRPC_ADDR", "localhost:9093"),
		DatabaseURL:  get.String("DATABASE_URL", ""),
		OTLPEndpoint: get.String("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
		Auth:         auth.LoadConfig(get),
	}
	cfg.NATS = natsx.LoadConfig(get, cfg.ServiceName)
	var err error
	if cfg.LogLevel, err = telemetry.ParseLevel(get.String("LOG_LEVEL", "info")); err != nil {
		return Config{}, fmt.Errorf("LOG_LEVEL: %w", err)
	}
	if cfg.CustomerTimeout, err = get.Duration("CUSTOMER_TIMEOUT", 2*time.Second); err != nil {
		return Config{}, err
	}
	if cfg.ShutdownTimeout, err = get.Duration("SHUTDOWN_TIMEOUT", 10*time.Second); err != nil {
		return Config{}, err
	}
	return cfg, nil
}
