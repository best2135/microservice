// Command notification consumes order events from NATS JetStream with a pool
// of background workers, notifies customers, and serves what it sent over
// REST.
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

	"github.com/drew/microservice/internal/notification/app"
	"github.com/drew/microservice/internal/notification/config"
	"github.com/drew/microservice/internal/pkg/env"
	"github.com/drew/microservice/internal/pkg/grpcx"
	"github.com/drew/microservice/internal/pkg/lifecycle"
	"github.com/drew/microservice/internal/pkg/natsx"
	"github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/telemetry"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "notification:", err)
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

	authn, err := cfg.Auth.Verifier()
	if err != nil {
		return err
	}

	var js jetstream.JetStream
	if cfg.NATS.URL != "" {
		var nc *nats.Conn
		if nc, js, err = natsx.Connect(cfg.NATS, tel.Logger); err != nil {
			return err
		}
		defer nc.Close() // after the consumer has stopped
	}

	customerConn, err := grpcx.Dial(cfg.CustomerAddr, grpcx.Telemetry{
		Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
	})
	if err != nil {
		return fmt.Errorf("dial customer: %w", err)
	}
	defer customerConn.Close()

	a, err := app.New(ctx, cfg.ServiceName, app.Deps{
		Telemetry: tel, DB: db, JetStream: js, Auth: authn,
		Customers: customerConn, CustomerTimeout: cfg.CustomerTimeout,
	})
	if err != nil {
		return err
	}

	tel.Logger.Info("notification starting",
		slog.String("http_addr", cfg.HTTPAddr),
		slog.Bool("postgres", db != nil), slog.Bool("nats", js != nil), slog.Bool("otlp_export", cfg.OTLPEndpoint != ""))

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
	return postgres.Open(ctx, url, postgres.Telemetry{TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider})
}
