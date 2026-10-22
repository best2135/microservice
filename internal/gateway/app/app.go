// Package app is the gateway composition root.
//
//	client ─▶ CORS ─▶ deadline ─▶ body limit ─▶ Guard ─┬─▶ /v1/*      reverse proxy ─▶ owning service
//	                                                   ├─▶ /graphql   gqlgen ─▶ shopclient ─▶ services
//	                                                   └─▶ /playground (dev)
//	NATS events ─▶ orderevents ─▶ live.Hub ─▶ Watcher ─▶ orderUpdated subscriptions
package app

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/99designs/gqlgen/graphql/playground"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc"

	"github.com/drew/microservice/internal/gateway/adapter/edge"
	"github.com/drew/microservice/internal/gateway/adapter/graphql"
	"github.com/drew/microservice/internal/gateway/adapter/orderevents"
	"github.com/drew/microservice/internal/gateway/adapter/proxy"
	"github.com/drew/microservice/internal/gateway/adapter/shopclient"
	"github.com/drew/microservice/internal/gateway/config"
	"github.com/drew/microservice/internal/gateway/core/domain"
	"github.com/drew/microservice/internal/gateway/core/live"
	"github.com/drew/microservice/internal/gateway/core/ratelimit"
	"github.com/drew/microservice/internal/gateway/core/service"
	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/httpx"
	"github.com/drew/microservice/internal/pkg/telemetry"
	inventoryv1 "github.com/drew/microservice/pkg/pb/inventory/v1"
)

// maxBodyBytes caps request bodies at the edge; the services' own limit is
// the same, so nothing they'd accept is refused here.
const maxBodyBytes = httpx.MaxBodyBytes

// Deps are the connections main opens and hands to the gateway.
type Deps struct {
	Telemetry *telemetry.Telemetry
	Auth      auth.Authenticator
	Inventory *grpc.ClientConn // inventory's gRPC API
	NATS      *nats.Conn       // nil: no live events, subscriptions poll
}

// App is the gateway's HTTP handler and what to close on shutdown.
type App struct {
	HTTPHandler http.Handler
	Close       func() error
}

// New builds the gateway.
func New(cfg config.Config, d Deps) (*App, error) {
	tel := d.Telemetry
	meter := tel.MeterProvider.Meter("github.com/drew/microservice/internal/gateway/app")
	limited, err := meter.Int64Counter("gateway.ratelimited",
		metric.WithDescription("Requests refused with 429, by kind of caller."), metric.WithUnit("{request}"))
	if err != nil {
		return nil, err
	}

	// Outgoing calls carry the trace context, so a trace runs from the
	// client through the gateway into every service it touches.
	transport := otelhttp.NewTransport(newTransport(),
		otelhttp.WithTracerProvider(tel.TracerProvider), otelhttp.WithMeterProvider(tel.MeterProvider))
	shop := shopclient.New(cfg.Upstreams, &http.Client{Transport: transport, Timeout: cfg.RequestTimeout},
		inventoryv1.NewInventoryServiceClient(d.Inventory))

	hub := live.NewHub()
	stopEvents := func() error { return nil }
	if d.NATS != nil {
		if stopEvents, err = orderevents.Listen(d.NATS, func(id string) { hub.Notify(id) }, tel.Logger); err != nil {
			return nil, err
		}
	}

	gql, err := graphql.NewHandler(graphql.ServerConfig{
		Shop: shop, Watcher: service.NewWatcher(shop, hub, cfg.Watch), Auth: d.Auth,
		Logger: tel.Logger, Tracer: tel.TracerProvider, Meter: tel.MeterProvider,
		Introspection: cfg.GraphQLIntrospection, ComplexityLimit: cfg.GraphQLComplexity, AllowedOrigins: cfg.CORSOrigins,
	})
	if err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	upstreams, err := upstreamURLs(cfg.Upstreams)
	if err != nil {
		return nil, err
	}
	if err := proxy.Register(mux, domain.Routes, upstreams, transport, tel.Logger); err != nil {
		return nil, err
	}
	mux.Handle("/graphql", gql)
	if cfg.GraphQLPlayground {
		mux.Handle("GET /playground", playground.Handler("Shop GraphQL", "/graphql"))
	}
	// Readiness checks nothing on purpose: with every service down the
	// gateway can still answer (502s, UNAVAILABLE), and taking it out of
	// the load balancer would turn a partial outage into a total one.
	httpx.RegisterHealth(mux)

	limiter := ratelimit.New(cfg.RateLimit, cfg.RateBurst, time.Now)
	handler := httpx.NewHandler(mux, httpx.HandlerConfig{
		Service: cfg.ServiceName, Logger: tel.Logger,
		TracerProvider: tel.TracerProvider, MeterProvider: tel.MeterProvider,
		Middleware: []httpx.Middleware{
			edge.CORS(cfg.CORSOrigins),
			edge.Deadline(cfg.RequestTimeout),
			edge.MaxBody(maxBodyBytes),
			edge.Guard(edge.GuardConfig{
				Auth: d.Auth, Limiter: limiter, ClientIP: edge.ClientIP(cfg.ClientIPHeader),
				OnLimited: func(ctx context.Context, caller string) {
					limited.Add(ctx, 1, metric.WithAttributes(attribute.String("caller", caller)))
				},
			}),
		},
	})
	return &App{HTTPHandler: handler, Close: stopEvents}, nil
}

// newTransport is http.DefaultTransport with a connection pool sized for a
// gateway: many concurrent requests to the same few hosts.
func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConns = 512
	t.MaxIdleConnsPerHost = 64
	t.IdleConnTimeout = 90 * time.Second
	return t
}

func upstreamURLs(u shopclient.URLs) (map[string]*url.URL, error) {
	out := map[string]*url.URL{}
	for name, raw := range map[string]string{
		"order": u.Order, "inventory": u.Inventory, "cart": u.Cart, "customer": u.Customer,
		"payment": u.Payment, "shipping": u.Shipping, "notification": u.Notification,
	} {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return nil, fmt.Errorf("upstream %s: %q is not an absolute URL", name, raw)
		}
		out[name] = parsed
	}
	return out, nil
}
