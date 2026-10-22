// Package app is the inventory composition root: the one place that knows
// about every concrete adapter and wires them to the core through ports.
// cmd/inventory stays tiny, and tests can build the exact production graph.
package app

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	"github.com/drew/microservice/internal/inventory/adapter/eventconsumer"
	"github.com/drew/microservice/internal/inventory/adapter/grpcserver"
	"github.com/drew/microservice/internal/inventory/adapter/httpapi"
	"github.com/drew/microservice/internal/inventory/adapter/repository/memory"
	"github.com/drew/microservice/internal/inventory/adapter/repository/postgres"
	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/inventory/core/port"
	"github.com/drew/microservice/internal/inventory/core/service"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/clock"
	"github.com/drew/microservice/internal/pkg/events"
	"github.com/drew/microservice/internal/pkg/grpcx"
	"github.com/drew/microservice/internal/pkg/httpx"
	"github.com/drew/microservice/internal/pkg/id"
	"github.com/drew/microservice/internal/pkg/lifecycle"
	"github.com/drew/microservice/internal/pkg/natsx"
	"github.com/drew/microservice/internal/pkg/outbox"
	"github.com/drew/microservice/internal/pkg/outbox/pgoutbox"
	pg "github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/telemetry"
	inventoryv1 "github.com/drew/microservice/pkg/pb/inventory/v1"
)

// SeedProducts gives a fresh instance something to sell. IDs are fixed so the
// sample requests in test/http work out of the box.
var SeedProducts = []domain.Product{
	{ID: "prod-keyboard", Name: "Mechanical Keyboard", PriceCents: 12999, Stock: 25, LowStockThreshold: 5},
	{ID: "prod-mouse", Name: "Wireless Mouse", PriceCents: 4999, Stock: 50, LowStockThreshold: 10},
	{ID: "prod-monitor", Name: "27in 4K Monitor", PriceCents: 39999, Stock: 5, LowStockThreshold: 2},
}

// Deps are the connections main opens and hands to the service.
type Deps struct {
	Telemetry *telemetry.Telemetry
	// DB is the inventory database, or nil for in-memory storage. With a
	// database, New applies pending migrations and adds any seed products
	// that don't exist yet; existing stock is left alone.
	DB   *sql.DB
	Seed []domain.Product
	// JetStream carries the saga: inventory consumes order and payment
	// events and publishes its own. Nil means stock never moves.
	JetStream jetstream.JetStream
	Auth      auth.Authenticator
}

// App holds the three inbound adapters for the same core: gRPC, REST, and
// the event consumers, plus the outbox relay, running as background workers.
type App struct {
	HTTPHandler http.Handler
	GRPCServer  *grpc.Server
	Workers     []lifecycle.Server
}

// New builds the inventory service.
func New(ctx context.Context, serviceName string, d Deps) (*App, error) {
	tel, db, seed := d.Telemetry, d.DB, d.Seed
	// Driven adapters. Choosing the repository is the only line that differs
	// between storage backends; nothing below it knows which one it got.
	var repo repository
	var checks []httpx.Checker
	if db != nil {
		if err := pg.Migrate(ctx, db, postgres.Migrations, pgoutbox.Migrations); err != nil {
			return nil, err
		}
		pgRepo := postgres.NewProductRepository(db)
		if err := pgRepo.Seed(ctx, seed...); err != nil {
			return nil, err
		}
		repo = pgRepo
		checks = append(checks, pg.Checker{DB: db})
	} else {
		repo = memory.NewProductRepository(seed...)
	}

	// Core.
	svc := service.New(repo, id.Generator{}, clock.System{})

	// Driving adapter #1: gRPC (internal, service-to-service).
	grpcSrv := grpcx.NewServer(grpcx.Telemetry{
		Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
	})
	inventoryv1.RegisterInventoryServiceServer(grpcSrv, grpcserver.New(svc))
	healthSrv := health.NewServer()
	healthSrv.SetServingStatus(inventoryv1.InventoryService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(grpcSrv, healthSrv)
	reflection.Register(grpcSrv) // lets grpcurl/grpcui discover the API

	// Driving adapter #2: REST (admin / external).
	mux := http.NewServeMux()
	httpapi.New(svc, d.Auth, tel.Logger).Register(mux)
	httpx.RegisterHealth(mux, checks...)

	a := &App{
		HTTPHandler: httpx.NewHandler(mux, httpx.HandlerConfig{
			Service: serviceName, Logger: tel.Logger,
			TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
		}),
		GRPCServer: grpcSrv,
	}
	if d.JetStream == nil {
		tel.Logger.Warn("NATS_URL not set: inventory won't take part in the saga, stock never moves")
		return a, nil
	}
	ntel := natsx.Telemetry{Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider}

	// Background worker: outbox -> NATS (stream INVENTORY).
	publisher, err := natsx.NewPublisher(d.JetStream, events.StreamConfig(events.StreamInventory), ntel)
	if err != nil {
		return nil, err
	}
	relay, err := outbox.NewRelay(repo, publisher, tel.Logger, tel.MeterProvider, outbox.RelayConfig{})
	if err != nil {
		return nil, err
	}
	a.Workers = append(a.Workers, relay)

	// Driving adapter #3: saga events (background workers), one consumer per stream.
	for _, cfg := range eventconsumer.Configs() {
		consumer, err := natsx.NewConsumer(d.JetStream, cfg, eventconsumer.Handler(svc, tel.Logger), ntel)
		if err != nil {
			return nil, err
		}
		a.Workers = append(a.Workers, consumer)
	}
	return a, nil
}

// repository is what inventory needs from storage: products and
// reservations, plus the outbox the relay drains.
type repository interface {
	port.ProductRepository
	outbox.Store
}
