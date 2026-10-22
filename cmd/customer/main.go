// Command customer runs the customer service: profiles and shipping addresses
// over REST for customers, and a gRPC lookup for other services.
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

	"github.com/drew/microservice/internal/customer/app"
	"github.com/drew/microservice/internal/customer/config"
	"github.com/drew/microservice/internal/pkg/env"
	"github.com/drew/microservice/internal/pkg/lifecycle"
	"github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/telemetry"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "customer:", err)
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

	a, err := app.New(ctx, cfg.ServiceName, app.Deps{Telemetry: tel, DB: db, Auth: authn})
	if err != nil {
		return err
	}

	tel.Logger.Info("customer starting",
		slog.String("http_addr", cfg.HTTPAddr), slog.String("grpc_addr", cfg.GRPCAddr),
		slog.Bool("postgres", db != nil), slog.Bool("otlp_export", cfg.OTLPEndpoint != ""))

	return lifecycle.Run(ctx, tel.Logger, cfg.ShutdownTimeout,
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
	)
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
