// Package app is the customer composition root.
package app

import (
	"context"
	"database/sql"
	"net/http"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	"github.com/drew/microservice/internal/customer/adapter/grpcserver"
	"github.com/drew/microservice/internal/customer/adapter/httpapi"
	"github.com/drew/microservice/internal/customer/adapter/repository/memory"
	"github.com/drew/microservice/internal/customer/adapter/repository/postgres"
	"github.com/drew/microservice/internal/customer/core/port"
	"github.com/drew/microservice/internal/customer/core/service"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/clock"
	"github.com/drew/microservice/internal/pkg/grpcx"
	"github.com/drew/microservice/internal/pkg/httpx"
	pg "github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/telemetry"
	customerv1 "github.com/drew/microservice/pkg/pb/customer/v1"
)

// Deps are the connections main opens and hands to the service.
type Deps struct {
	Telemetry *telemetry.Telemetry
	DB        *sql.DB // nil: in-memory storage
	Auth      auth.Authenticator
}

// App is the public REST API plus the internal gRPC API, over one core.
type App struct {
	HTTPHandler http.Handler
	GRPCServer  *grpc.Server
}

// New builds the customer service.
func New(ctx context.Context, serviceName string, d Deps) (*App, error) {
	tel := d.Telemetry

	var repo port.CustomerRepository = memory.New()
	var checks []httpx.Checker
	if d.DB != nil {
		if err := pg.Migrate(ctx, d.DB, postgres.Migrations); err != nil {
			return nil, err
		}
		repo = postgres.New(d.DB)
		checks = append(checks, pg.Checker{DB: d.DB})
	}
	svc := service.New(repo, clock.System{})

	grpcSrv := grpcx.NewServer(grpcx.Telemetry{
		Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
	})
	customerv1.RegisterCustomerServiceServer(grpcSrv, grpcserver.New(svc))
	healthSrv := health.NewServer()
	healthSrv.SetServingStatus(customerv1.CustomerService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(grpcSrv, healthSrv)
	reflection.Register(grpcSrv)

	mux := http.NewServeMux()
	httpapi.New(svc, d.Auth, tel.Logger).Register(mux)
	httpx.RegisterHealth(mux, checks...)

	return &App{
		HTTPHandler: httpx.NewHandler(mux, httpx.HandlerConfig{
			Service: serviceName, Logger: tel.Logger,
			TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
		}),
		GRPCServer: grpcSrv,
	}, nil
}
