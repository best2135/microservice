// Package natsx wraps NATS JetStream with the conventions every service here
// uses: resilient connections, trace context in message headers, a publisher
// for the outbox relay, and a pull consumer that runs a pool of background
// workers with retries and backoff.
package natsx

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/drew/microservice/internal/pkg/env"
)

// Config locates and authenticates against the NATS server.
type Config struct {
	URL      string // nats://host:4222
	User     string
	Password string
	Name     string // client name shown in NATS monitoring, e.g. the service
}

// Telemetry carries the logger and OpenTelemetry providers.
type Telemetry struct {
	Logger         *slog.Logger
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
}

// Connect opens a connection that keeps retrying in the background, so a
// service can start (and keep serving HTTP) while NATS is still coming up or
// temporarily down.
func Connect(cfg Config, logger *slog.Logger) (*nats.Conn, jetstream.JetStream, error) {
	opts := []nats.Option{
		nats.Name(cfg.Name),
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(time.Second),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if err != nil {
				logger.Warn("nats disconnected", slog.Any("error", err))
			}
		}),
		nats.ReconnectHandler(func(c *nats.Conn) {
			logger.Info("nats connected", slog.String("server", c.ConnectedUrlRedacted()))
		}),
	}
	if cfg.User != "" {
		opts = append(opts, nats.UserInfo(cfg.User, cfg.Password))
	}
	nc, err := nats.Connect(cfg.URL, opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("nats: connect: %w", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, nil, fmt.Errorf("nats: jetstream: %w", err)
	}
	return nc, js, nil
}

// Checker reports whether the connection is up (httpx.Checker).
type Checker struct{ Conn *nats.Conn }

func (Checker) Name() string { return "nats" }

func (c Checker) Check(context.Context) error {
	if s := c.Conn.Status(); s != nats.CONNECTED {
		return fmt.Errorf("nats connection is %s", s)
	}
	return nil
}

// ErrPermanent marks a failure that retrying can't fix, such as a payload
// that doesn't decode. The consumer terminates such messages instead of
// redelivering them forever. Wrap it: fmt.Errorf("%w: bad payload", ErrPermanent).
var ErrPermanent = errors.New("permanent failure")

// headerCarrier lets OpenTelemetry propagators read and write NATS headers.
type headerCarrier nats.Header

func (h headerCarrier) Get(key string) string { return nats.Header(h).Get(key) }
func (h headerCarrier) Set(key, value string) { nats.Header(h).Set(key, value) }
func (h headerCarrier) Keys() []string {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	return keys
}

// LoadConfig reads NATS_URL, NATS_USER and NATS_PASSWORD. An empty URL means
// messaging is off.
func LoadConfig(get env.Getter, clientName string) Config {
	return Config{
		URL:      get.String("NATS_URL", ""),
		User:     get.String("NATS_USER", ""),
		Password: get.String("NATS_PASSWORD", ""),
		Name:     clientName,
	}
}
