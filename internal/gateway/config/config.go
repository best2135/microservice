// Package config loads the gateway configuration from the environment.
package config

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/drew/microservice/internal/gateway/adapter/shopclient"
	"github.com/drew/microservice/internal/gateway/core/service"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/env"
	"github.com/drew/microservice/internal/pkg/natsx"
	"github.com/drew/microservice/internal/pkg/telemetry"
)

// Config is everything the gateway process needs to start.
type Config struct {
	ServiceName string
	Version     string
	Environment string
	HTTPAddr    string

	// Upstreams are the services' internal base URLs.
	Upstreams     shopclient.URLs
	InventoryAddr string // gRPC, for batched product lookups
	// RequestTimeout bounds an ordinary request end to end, and each call
	// the gateway makes to a service.
	RequestTimeout time.Duration

	// NATS feeds live subscriptions; empty URL = no events, subscriptions
	// fall back to polling every Watch.Resync.
	NATS  natsx.Config
	Watch service.WatchConfig

	Auth auth.Config
	// RateLimit requests per second per caller, in bursts of up to
	// RateBurst; 0 disables limiting.
	RateLimit float64
	RateBurst int
	// ClientIPHeader names the header a load balancer puts the client's
	// address in (X-Forwarded-For); empty = use the TCP peer.
	ClientIPHeader string
	// CORSOrigins may call the API from a browser (and open WebSockets).
	CORSOrigins []string

	GraphQLIntrospection bool
	GraphQLPlayground    bool // serve a GraphQL IDE at /playground
	GraphQLComplexity    int

	OTLPEndpoint    string
	LogLevel        slog.Level
	ShutdownTimeout time.Duration
}

// Load reads configuration through get (use env.OS in main).
func Load(get env.Getter) (Config, error) {
	cfg := Config{
		ServiceName: get.String("SERVICE_NAME", "gateway"),
		Version:     get.String("SERVICE_VERSION", "dev"),
		Environment: get.String("ENVIRONMENT", "local"),
		HTTPAddr:    get.String("HTTP_ADDR", ":8000"),
		Upstreams: shopclient.URLs{
			Order:        get.String("ORDER_URL", "http://localhost:8080"),
			Inventory:    get.String("INVENTORY_URL", "http://localhost:8081"),
			Notification: get.String("NOTIFICATION_URL", "http://localhost:8082"),
			Customer:     get.String("CUSTOMER_URL", "http://localhost:8083"),
			Cart:         get.String("CART_URL", "http://localhost:8084"),
			Payment:      get.String("PAYMENT_URL", "http://localhost:8085"),
			Shipping:     get.String("SHIPPING_URL", "http://localhost:8086"),
		},
		InventoryAddr:  get.String("INVENTORY_GRPC_ADDR", "localhost:9091"),
		Auth:           auth.LoadConfig(get),
		ClientIPHeader: get.String("CLIENT_IP_HEADER", ""),
		CORSOrigins:    get.List("CORS_ALLOWED_ORIGINS", []string{"http://localhost:5173"}),
		OTLPEndpoint:   get.String("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
	}
	cfg.NATS = natsx.LoadConfig(get, cfg.ServiceName)

	var err error
	if cfg.LogLevel, err = telemetry.ParseLevel(get.String("LOG_LEVEL", "info")); err != nil {
		return Config{}, fmt.Errorf("LOG_LEVEL: %w", err)
	}
	if cfg.RateLimit, err = get.Float("RATE_LIMIT_RPS", 20); err != nil {
		return Config{}, err
	}
	burst, err := get.Int64("RATE_LIMIT_BURST", 40)
	if err != nil {
		return Config{}, err
	}
	cfg.RateBurst = int(burst)
	complexity, err := get.Int64("GRAPHQL_COMPLEXITY_LIMIT", 1000)
	if err != nil {
		return Config{}, err
	}
	cfg.GraphQLComplexity = int(complexity)
	for _, b := range []struct {
		dst *bool
		key string
		def bool
	}{
		{&cfg.GraphQLIntrospection, "GRAPHQL_INTROSPECTION", true},
		{&cfg.GraphQLPlayground, "GRAPHQL_PLAYGROUND", true},
	} {
		if *b.dst, err = get.Bool(b.key, b.def); err != nil {
			return Config{}, err
		}
	}
	for _, d := range []struct {
		dst *time.Duration
		key string
		def time.Duration
	}{
		{&cfg.ShutdownTimeout, "SHUTDOWN_TIMEOUT", 10 * time.Second},
		{&cfg.RequestTimeout, "REQUEST_TIMEOUT", 30 * time.Second},
		{&cfg.Watch.Settle, "LIVE_SETTLE", 500 * time.Millisecond},
		{&cfg.Watch.Resync, "LIVE_RESYNC_INTERVAL", 5 * time.Second},
		{&cfg.Watch.MaxDuration, "LIVE_MAX_DURATION", 30 * time.Minute},
	} {
		if *d.dst, err = get.Duration(d.key, d.def); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}
