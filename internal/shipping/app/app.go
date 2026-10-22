// Package app is the shipping composition root.
package app

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/nats-io/nats.go/jetstream"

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
	"github.com/drew/microservice/internal/shipping/adapter/courier"
	"github.com/drew/microservice/internal/shipping/adapter/eventconsumer"
	"github.com/drew/microservice/internal/shipping/adapter/httpapi"
	"github.com/drew/microservice/internal/shipping/adapter/repository/memory"
	"github.com/drew/microservice/internal/shipping/adapter/repository/postgres"
	"github.com/drew/microservice/internal/shipping/adapter/tracking"
	"github.com/drew/microservice/internal/shipping/core/port"
	"github.com/drew/microservice/internal/shipping/core/service"
)

// Deps are the connections main opens and hands to the service.
type Deps struct {
	Telemetry *telemetry.Telemetry
	DB        *sql.DB // nil: in-memory storage
	JetStream jetstream.JetStream
	Auth      auth.Authenticator
	// StepDelay is the simulated time per courier step.
	StepDelay time.Duration
}

// App is the tracking API plus the saga workers and the courier.
type App struct {
	HTTPHandler http.Handler
	Workers     []lifecycle.Server
}

type repository interface {
	port.ShipmentRepository
	outbox.Store
}

// New builds the shipping service.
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
	svc := service.New(repo, tracking.Random{}, clock.System{}, d.StepDelay)

	mux := http.NewServeMux()
	httpapi.New(svc, d.Auth, tel.Logger).Register(mux)
	httpx.RegisterHealth(mux, checks...)
	a := &App{HTTPHandler: httpx.NewHandler(mux, httpx.HandlerConfig{
		Service: serviceName, Logger: tel.Logger,
		TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
	})}

	// The courier ticks a few times per step, so parcels move close to on time.
	interval := min(max(d.StepDelay/4, 20*time.Millisecond), time.Second)
	c, err := courier.New(svc, interval, tel.Logger, tel.MeterProvider)
	if err != nil {
		return nil, err
	}
	a.Workers = append(a.Workers, c)

	if d.JetStream == nil {
		tel.Logger.Warn("NATS_URL not set: shipping won't take part in the saga")
		return a, nil
	}
	ntel := natsx.Telemetry{Logger: tel.Logger, TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider}
	publisher, err := natsx.NewPublisher(d.JetStream, events.StreamConfig(events.StreamShipments), ntel)
	if err != nil {
		return nil, err
	}
	relay, err := outbox.NewRelay(repo, publisher, tel.Logger, tel.MeterProvider, outbox.RelayConfig{})
	if err != nil {
		return nil, err
	}
	a.Workers = append(a.Workers, relay)
	for _, cfg := range eventconsumer.Configs() {
		cons, err := natsx.NewConsumer(d.JetStream, cfg, eventconsumer.Handler(svc, tel.Logger), ntel)
		if err != nil {
			return nil, err
		}
		a.Workers = append(a.Workers, cons)
	}
	return a, nil
}
