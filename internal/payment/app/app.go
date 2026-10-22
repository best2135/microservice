// Package app is the payment composition root.
package app

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/drew/microservice/internal/payment/adapter/eventconsumer"
	"github.com/drew/microservice/internal/payment/adapter/httpapi"
	"github.com/drew/microservice/internal/payment/adapter/provider"
	"github.com/drew/microservice/internal/payment/adapter/repository/memory"
	"github.com/drew/microservice/internal/payment/adapter/repository/postgres"
	"github.com/drew/microservice/internal/payment/core/port"
	"github.com/drew/microservice/internal/payment/core/service"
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
)

// Deps are the connections main opens and hands to the service.
type Deps struct {
	Telemetry *telemetry.Telemetry
	DB        *sql.DB // nil: in-memory storage
	JetStream jetstream.JetStream
	Auth      auth.Authenticator
	// Provider is the card processor; the fake unless a test injects one.
	Provider port.PaymentProvider
}

// App is the read API plus the saga workers.
type App struct {
	HTTPHandler http.Handler
	Workers     []lifecycle.Server
}

type repository interface {
	port.PaymentRepository
	outbox.Store
}

// New builds the payment service.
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
	prov, err := provider.Instrument(d.Provider, tel.TracerProvider, tel.MeterProvider)
	if err != nil {
		return nil, err
	}
	svc := service.New(repo, prov, clock.System{})

	mux := http.NewServeMux()
	httpapi.New(svc, d.Auth, tel.Logger).Register(mux)
	httpx.RegisterHealth(mux, checks...)
	a := &App{HTTPHandler: httpx.NewHandler(mux, httpx.HandlerConfig{
		Service: serviceName, Logger: tel.Logger,
		TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
	})}

	if d.JetStream == nil {
		tel.Logger.Warn("NATS_URL not set: payment won't take part in the saga")
		return a, nil
	}
	ntel := natsx.Telemetry{Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider}
	publisher, err := natsx.NewPublisher(d.JetStream, events.StreamConfig(events.StreamPayments), ntel)
	if err != nil {
		return nil, err
	}
	relay, err := outbox.NewRelay(repo, publisher, tel.Logger, tel.MeterProvider, outbox.RelayConfig{})
	if err != nil {
		return nil, err
	}
	a.Workers = append(a.Workers, relay)
	for _, cfg := range eventconsumer.Configs() {
		c, err := natsx.NewConsumer(d.JetStream, cfg, eventconsumer.Handler(svc, tel.Logger), ntel)
		if err != nil {
			return nil, err
		}
		a.Workers = append(a.Workers, c)
	}
	return a, nil
}
