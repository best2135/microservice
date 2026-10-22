// Command order runs the public order REST API, which calls the inventory
// service over gRPC and publishes order events to NATS through an outbox.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/drew/microservice/internal/order/app"
	"github.com/drew/microservice/internal/order/config"
	"github.com/drew/microservice/internal/pkg/env"
	"github.com/drew/microservice/internal/pkg/grpcx"
	"github.com/drew/microservice/internal/pkg/lifecycle"
	"github.com/drew/microservice/internal/pkg/natsx"
	"github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/telemetry"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "order:", err)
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

	db, err := openDB(ctx, cfg.DatabaseURL, tel)
	if err != nil {
		return err
	}
	if db != nil {
		defer db.Close()
	}

	conn, err := grpcx.Dial(cfg.InventoryAddr, grpcx.Telemetry{
		Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
	})
	if err != nil {
		return fmt.Errorf("dial inventory: %w", err)
	}
	defer conn.Close()

	customerConn, err := grpcx.Dial(cfg.CustomerAddr, grpcx.Telemetry{
		Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
	})
	if err != nil {
		return fmt.Errorf("dial customer: %w", err)
	}
	defer customerConn.Close()

	authn, err := cfg.Auth.Verifier()
	if err != nil {
		return err
	}

	nc, js, err := connectNATS(cfg.NATS, tel)
	if err != nil {
		return err
	}
	if nc != nil {
		defer nc.Close() // after the relay has stopped
	}

	a, err := app.New(ctx, cfg.ServiceName, app.Deps{
		Telemetry: tel, DB: db, Inventory: conn, InventoryTimeout: cfg.InventoryTimeout,
		Customer: customerConn, CustomerTimeout: cfg.CustomerTimeout,
		JetStream: js, Auth: authn,
	})
	if err != nil {
		return err
	}

	tel.Logger.Info("order starting",
		slog.String("http_addr", cfg.HTTPAddr), slog.String("grpc_addr", cfg.GRPCAddr), slog.String("inventory_addr", cfg.InventoryAddr), slog.String("customer_addr", cfg.CustomerAddr),
		slog.Bool("postgres", db != nil), slog.Bool("nats", nc != nil), slog.Bool("otlp_export", cfg.OTLPEndpoint != ""))

	servers := append([]lifecycle.Server{
		lifecycle.HTTPServer{Srv: &http.Server{
			Addr:              cfg.HTTPAddr,
			Handler:           a.HTTPHandler,
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       10 * time.Second,
			WriteTimeout:      15 * time.Second,
			IdleTimeout:       60 * time.Second,
			ErrorLog:          slog.NewLogLogger(tel.Logger.Handler(), slog.LevelError),
		}},
		lifecycle.GRPCServer{Srv: a.GRPCServer, Addr: cfg.GRPCAddr},
	}, a.Workers...)
	return lifecycle.Run(ctx, tel.Logger, cfg.ShutdownTimeout, servers...)
}

// openDB connects to Postgres, or returns nil (in-memory storage) when no
// DATABASE_URL is configured.
func openDB(ctx context.Context, url string, tel *telemetry.Telemetry) (*sql.DB, error) {
	if url == "" {
		tel.Logger.Warn("DATABASE_URL not set: using in-memory storage, data is lost on restart")
		return nil, nil
	}
	db, err := postgres.Open(ctx, url, postgres.Telemetry{TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider})
	if err != nil {
		return nil, err
	}
	return db, nil
}

// connectNATS returns nil, nil when NATS_URL isn't set. Otherwise it connects
// in the background: the service starts even if NATS is still coming up.
func connectNATS(cfg natsx.Config, tel *telemetry.Telemetry) (*nats.Conn, jetstream.JetStream, error) {
	if cfg.URL == "" {
		return nil, nil, nil
	}
	return natsx.Connect(cfg, tel.Logger)
}
