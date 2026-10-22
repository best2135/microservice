// Package app is the cart composition root.
package app

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/grpc"

	"github.com/drew/microservice/internal/cart/adapter/grpcclient"
	"github.com/drew/microservice/internal/cart/adapter/httpapi"
	"github.com/drew/microservice/internal/cart/adapter/repository/memory"
	"github.com/drew/microservice/internal/cart/adapter/repository/postgres"
	"github.com/drew/microservice/internal/cart/core/port"
	"github.com/drew/microservice/internal/cart/core/service"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/clock"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/httpx"
	"github.com/drew/microservice/internal/pkg/lifecycle"
	"github.com/drew/microservice/internal/pkg/natsx"
	"github.com/drew/microservice/internal/pkg/outbox"
	"github.com/drew/microservice/internal/pkg/outbox/pgoutbox"
	pg "github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/telemetry"
	"github.com/drew/microservice/internal/pkg/worker"
)

// Deps are the connections main opens and hands to the service.
type Deps struct {
	Telemetry *telemetry.Telemetry
	DB        *sql.DB // nil: in-memory storage
	JetStream jetstream.JetStream
	Auth      auth.Authenticator
	// Inventory and Orders are gRPC connections; dial Orders with
	// grpcx.TokenRelay() so checkout acts as the shopper.
	Inventory, Orders grpc.ClientConnInterface
	CallTimeout       time.Duration
	OrdersURL         string
	TTL               time.Duration
	ExpiryInterval    time.Duration
}

// App is the cart API plus its background workers.
type App struct {
	HTTPHandler http.Handler
	Workers     []lifecycle.Server
}

type repository interface {
	port.CartRepository
	outbox.Store
}

// New builds the cart service.
func New(ctx context.Context, serviceName string, d Deps) (*App, error) {
	tel := d.Telemetry

	var repo repository = memory.New()
	var checks []httpx.Checker
	if d.DB != nil {
		if err := pg.Migrate(ctx, d.DB, postgres.Migrations, pgoutbox.Migrations); err != nil {
			return nil, err
		}
		repo = postgres.New(d.DB)
		checks = append(checks, pg.Checker{DB: d.DB})
	}
	svc := service.New(repo, grpcclient.NewCatalog(d.Inventory, d.CallTimeout), grpcclient.NewOrders(d.Orders, d.CallTimeout), clock.System{}, d.TTL)

	mux := http.NewServeMux()
	httpapi.New(svc, d.Auth, tel.Logger, d.OrdersURL).Register(mux)
	httpx.RegisterHealth(mux, checks...)
	a := &App{HTTPHandler: httpx.NewHandler(mux, httpx.HandlerConfig{
		Service: serviceName, Logger: tel.Logger,
		TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
	})}

	// Background worker: discard idle carts (and announce it).
	a.Workers = append(a.Workers, worker.New("cart expiry", d.ExpiryInterval, tel.Logger, func(ctx context.Context) (bool, error) {
		n, err := svc.ExpireIdle(ctx)
		return n == 100, err
	}))

	if d.JetStream == nil {
		tel.Logger.Warn("NATS_URL not set: carts.expired events stay in the outbox")
		return a, nil
	}
	ntel := natsx.Telemetry{Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider}
	publisher, err := natsx.NewPublisher(d.JetStream, events.StreamConfig(events.StreamCarts), ntel)
	if err != nil {
		return nil, err
	}
	relay, err := outbox.NewRelay(repo, publisher, tel.Logger, tel.MeterProvider, outbox.RelayConfig{})
	if err != nil {
		return nil, err
	}
	a.Workers = append(a.Workers, relay)
	return a, nil
}
