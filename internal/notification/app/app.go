// Package app is the notification composition root.
package app

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/grpc"

	"github.com/drew/microservice/internal/notification/adapter/eventconsumer"
	"github.com/drew/microservice/internal/notification/adapter/httpapi"
	"github.com/drew/microservice/internal/notification/adapter/recipients"
	"github.com/drew/microservice/internal/notification/adapter/repository/memory"
	"github.com/drew/microservice/internal/notification/adapter/repository/postgres"
	"github.com/drew/microservice/internal/notification/adapter/sender/logsender"
	"github.com/drew/microservice/internal/notification/core/port"
	"github.com/drew/microservice/internal/notification/core/service"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/clock"
	"github.com/drew/microservice/internal/pkg/httpx"
	"github.com/drew/microservice/internal/pkg/lifecycle"
	"github.com/drew/microservice/internal/pkg/natsx"
	pg "github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/telemetry"
)

// Deps are the connections main opens and hands to the service.
type Deps struct {
	Telemetry *telemetry.Telemetry
	DB        *sql.DB // nil: in-memory storage
	// JetStream feeds the consumer. Nil means the service only serves reads.
	JetStream jetstream.JetStream
	Auth      auth.Authenticator
	// Customers is a gRPC connection to the customer service (names, emails).
	Customers       grpc.ClientConnInterface
	CustomerTimeout time.Duration
}

// App is the read API plus the event-consuming workers.
type App struct {
	HTTPHandler http.Handler
	Workers     []lifecycle.Server
}

// New builds the notification service.
func New(ctx context.Context, serviceName string, d Deps) (*App, error) {
	tel := d.Telemetry

	var repo port.NotificationRepository = memory.New()
	var checks []httpx.Checker
	if d.DB != nil {
		if err := pg.Migrate(ctx, d.DB, postgres.Migrations); err != nil {
			return nil, err
		}
		repo = postgres.New(d.DB)
		checks = append(checks, pg.Checker{DB: d.DB})
	}
	svc := service.New(repo, recipients.New(d.Customers, d.CustomerTimeout), logsender.Sender{Logger: tel.Logger}, clock.System{})

	mux := http.NewServeMux()
	httpapi.New(svc, d.Auth, tel.Logger).Register(mux)
	httpx.RegisterHealth(mux, checks...)
	a := &App{HTTPHandler: httpx.NewHandler(mux, httpx.HandlerConfig{
		Service: serviceName, Logger: tel.Logger,
		TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
	})}

	if d.JetStream == nil {
		tel.Logger.Warn("NATS_URL not set: no notifications will be sent")
		return a, nil
	}
	ntel := natsx.Telemetry{Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider}
	for _, cfg := range eventconsumer.Configs() {
		consumer, err := natsx.NewConsumer(d.JetStream, cfg, eventconsumer.Handler(svc, tel.Logger), ntel)
		if err != nil {
			return nil, err
		}
		a.Workers = append(a.Workers, consumer)
	}
	return a, nil
}
