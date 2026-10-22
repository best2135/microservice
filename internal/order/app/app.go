// Package app is the order composition root.
package app

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	"github.com/drew/microservice/internal/order/adapter/eventconsumer"
	"github.com/drew/microservice/internal/order/adapter/grpcclient"
	"github.com/drew/microservice/internal/order/adapter/grpcserver"
	"github.com/drew/microservice/internal/order/adapter/httpapi"
	"github.com/drew/microservice/internal/order/adapter/observability"
	"github.com/drew/microservice/internal/order/adapter/repository/memory"
	"github.com/drew/microservice/internal/order/adapter/repository/postgres"
	"github.com/drew/microservice/internal/order/core/port"
	"github.com/drew/microservice/internal/order/core/service"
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
	orderv1 "github.com/drew/microservice/pkg/pb/order/v1"
)

// Deps are the connections main opens and hands to the service.
type Deps struct {
	Telemetry *telemetry.Telemetry
	// DB is the order database, or nil for in-memory storage. New applies
	// pending migrations.
	DB *sql.DB
	// Inventory is any gRPC connection to the inventory service (TCP in
	// prod, loopback in tests).
	Inventory        grpc.ClientConnInterface
	InventoryTimeout time.Duration
	// Customer is a gRPC connection to the customer service.
	Customer        grpc.ClientConnInterface
	CustomerTimeout time.Duration
	// JetStream publishes events. Nil means events stay in the outbox.
	JetStream jetstream.JetStream
	Auth      auth.Authenticator
}

// App is the public REST API, the internal gRPC API (for cart), and the
// background workers that run beside them.
type App struct {
	HTTPHandler http.Handler
	GRPCServer  *grpc.Server
	Workers     []lifecycle.Server
}

// repository is what the order service needs from storage: orders, coupons,
// and the outbox the relay drains. Both adapters implement all three.
type repository interface {
	port.OrderRepository
	port.CouponRepository
	outbox.Store
}

// New builds the order service.
func New(ctx context.Context, serviceName string, d Deps) (*App, error) {
	tel := d.Telemetry

	// Driven adapters. Choosing the repository is the only line that differs
	// between storage backends; nothing below it knows which one it got.
	var repo repository = memory.NewOrderRepository()
	var checks []httpx.Checker
	if d.DB != nil {
		if err := pg.Migrate(ctx, d.DB, postgres.Migrations, pgoutbox.Migrations); err != nil {
			return nil, err
		}
		repo = postgres.NewOrderRepository(d.DB)
		checks = append(checks, pg.Checker{DB: d.DB})
	}
	inventory := grpcclient.New(d.Inventory, d.InventoryTimeout)
	customers := grpcclient.NewCustomer(d.Customer, d.CustomerTimeout)
	checks = append(checks, inventory, customers)

	// Core, then decorated with business telemetry. Both satisfy the same
	// port, so the HTTP adapter can't tell the difference.
	var svc port.OrderService = service.New(service.Deps{
		Orders: repo, Coupons: repo, Inventory: inventory, Customers: customers,
		IDs: id.Generator{}, Clock: clock.System{},
	})
	svc, err := observability.New(svc, tel.TracerProvider, tel.MeterProvider, tel.Logger)
	if err != nil {
		return nil, err
	}

	// Driving adapter.
	mux := http.NewServeMux()
	httpapi.New(svc, d.Auth, tel.Logger).Register(mux)
	// Ready only when the database, inventory and customer are. NATS is deliberately
	// not checked: while it's down, events wait in the outbox and orders can
	// still be placed and cancelled.
	httpx.RegisterHealth(mux, checks...)

	// Driving adapter #2: gRPC, authenticated with the caller's relayed JWT.
	grpcSrv := grpcx.NewServer(grpcx.Telemetry{
		Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
	}, grpc.ChainUnaryInterceptor(grpcx.AuthUnaryInterceptor(d.Auth)))
	orderv1.RegisterOrderServiceServer(grpcSrv, grpcserver.New(svc))
	healthSrv := health.NewServer()
	healthSrv.SetServingStatus(orderv1.OrderService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(grpcSrv, healthSrv)
	reflection.Register(grpcSrv)

	a := &App{
		HTTPHandler: httpx.NewHandler(mux, httpx.HandlerConfig{
			Service: serviceName, Logger: tel.Logger,
			TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
		}),
		GRPCServer: grpcSrv,
	}

	if d.JetStream == nil {
		tel.Logger.Warn("NATS_URL not set: the saga can't run; orders stay PENDING and events wait in the outbox")
		return a, nil
	}
	ntel := natsx.Telemetry{Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider}

	// Background worker: outbox -> NATS (stream ORDERS).
	publisher, err := natsx.NewPublisher(d.JetStream, events.StreamConfig(events.StreamOrders), ntel)
	if err != nil {
		return nil, err
	}
	relay, err := outbox.NewRelay(repo, publisher, tel.Logger, tel.MeterProvider, outbox.RelayConfig{})
	if err != nil {
		return nil, err
	}
	a.Workers = append(a.Workers, relay)

	// Driving adapter #3: saga events from inventory, payment and shipping.
	for _, cfg := range eventconsumer.Configs() {
		c, err := natsx.NewConsumer(d.JetStream, cfg, eventconsumer.Handler(svc), ntel)
		if err != nil {
			return nil, err
		}
		a.Workers = append(a.Workers, c)
	}
	return a, nil
}
