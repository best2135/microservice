// Command gateway runs the API gateway: the single public entry point,
// serving the services' REST APIs through a reverse proxy and a GraphQL API
// (with live subscriptions) over all of them.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/drew/microservice/internal/gateway/app"
	"github.com/drew/microservice/internal/gateway/config"
	"github.com/drew/microservice/internal/pkg/env"
	"github.com/drew/microservice/internal/pkg/grpcx"
	"github.com/drew/microservice/internal/pkg/lifecycle"
	"github.com/drew/microservice/internal/pkg/natsx"
	"github.com/drew/microservice/internal/pkg/telemetry"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "gateway:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load(env.OS)
	if err != nil {
		return err
	}

	tel, err := telemetry.Setup(ctx, telemetry.Config{
		ServiceName:    cfg.ServiceName,
		ServiceVersion: cfg.Version,
		Environment:    cfg.Environment,
		OTLPEndpoint:   cfg.OTLPEndpoint,
		LogLevel:       cfg.LogLevel,
	})
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tel.Shutdown(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "telemetry shutdown:", err)
		}
	}()

	authn, err := cfg.Auth.Verifier()
	if err != nil {
		return err
	}

	inventory, err := grpcx.Dial(cfg.InventoryAddr, grpcx.Telemetry{
		Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
	})
	if err != nil {
		return err
	}
	defer inventory.Close()

	var nc *nats.Conn
	if cfg.NATS.URL == "" {
		tel.Logger.Warn("NATS_URL not set: live subscriptions poll instead of reacting to events")
	} else {
		if nc, _, err = natsx.Connect(cfg.NATS, tel.Logger); err != nil {
			return err
		}
		defer nc.Close()
	}

	a, err := app.New(cfg, app.Deps{Telemetry: tel, Auth: authn, Inventory: inventory, NATS: nc})
	if err != nil {
		return err
	}
	defer a.Close()

	// WebSockets are hijacked connections: http.Server.Shutdown neither
	// waits for nor closes them. Cancelling the base context on shutdown
	// ends every subscription, so clients are told to reconnect (to another
	// replica) instead of hanging until the process dies.
	base, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	srv := &http.Server{
		Addr:    cfg.HTTPAddr,
		Handler: a.HTTPHandler,
		// No ReadTimeout/WriteTimeout: they would cut long-lived streams.
		// edge.Deadline applies one per ordinary request instead.
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return base },
		ErrorLog:          slog.NewLogLogger(tel.Logger.Handler(), slog.LevelError),
	}
	srv.RegisterOnShutdown(cancelBase)

	tel.Logger.Info("gateway starting",
		slog.String("http_addr", cfg.HTTPAddr), slog.Bool("live_events", nc != nil),
		slog.Float64("rate_limit_rps", cfg.RateLimit), slog.Bool("otlp_export", cfg.OTLPEndpoint != ""))

	return lifecycle.Run(ctx, tel.Logger, cfg.ShutdownTimeout, lifecycle.HTTPServer{Srv: srv})
}
