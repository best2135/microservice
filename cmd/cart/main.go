// Command cart runs the shopping cart: customers build a basket, and checkout
// places the order through order's gRPC API on their behalf (token relay).
// A background worker discards carts left idle past CART_TTL.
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

	"github.com/drew/microservice/internal/cart/app"
	"github.com/drew/microservice/internal/cart/config"
	"github.com/drew/microservice/internal/pkg/env"
	"github.com/drew/microservice/internal/pkg/grpcx"
	"github.com/drew/microservice/internal/pkg/lifecycle"
	"github.com/drew/microservice/internal/pkg/natsx"
	"github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/telemetry"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "cart:", err)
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

	gtel := grpcx.Telemetry{Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider}
	inventoryConn, err := grpcx.Dial(cfg.InventoryAddr, gtel)
	if err != nil {
		return fmt.Errorf("dial inventory: %w", err)
	}
	defer inventoryConn.Close()
	orderConn, err := grpcx.Dial(cfg.OrderAddr, gtel, grpcx.TokenRelay())
	if err != nil {
		return fmt.Errorf("dial order: %w", err)
	}
	defer orderConn.Close()

	a, err := app.New(ctx, cfg.ServiceName, app.Deps{
		Telemetry: tel, DB: db, JetStream: js, Auth: authn,
		Inventory: inventoryConn, Orders: orderConn, CallTimeout: cfg.CallTimeout, OrdersURL: cfg.OrdersURL,
		TTL: cfg.TTL, ExpiryInterval: cfg.ExpiryInterval,
	})
	if err != nil {
		return err
	}

	tel.Logger.Info("cart starting",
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
