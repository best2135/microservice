package graphql

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/lru"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	coderws "github.com/coder/websocket"
	"github.com/vektah/gqlparser/v2/ast"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/drew/microservice/internal/gateway/core/port"
	"github.com/drew/microservice/internal/gateway/core/service"
	"github.com/drew/microservice/internal/pkg/auth"
)

const instrumentationName = "github.com/drew/microservice/internal/gateway/adapter/graphql"

// ServerConfig wires the GraphQL server.
type ServerConfig struct {
	Shop    port.Shop
	Watcher *service.Watcher
	Auth    auth.Authenticator
	Logger  *slog.Logger
	Tracer  trace.TracerProvider
	Meter   metric.MeterProvider

	// Introspection lets clients download the schema (codegen, playgrounds).
	// Often disabled in production, though the schema isn't secret here.
	Introspection bool
	// ComplexityLimit rejects queries that would fan out too far (each
	// field costs 1, a list multiplies its children), so one request can't
	// make the gateway call the services thousands of times.
	ComplexityLimit int
	// AllowedOrigins (as in CORS) may open WebSockets; others are refused,
	// which stops a malicious page from using a visitor's connection
	// (cross-site WebSocket hijacking).
	AllowedOrigins []string
}

// NewHandler returns the /graphql endpoint: queries and mutations over
// POST, subscriptions over WebSocket (graphql-transport-ws) or SSE.
func NewHandler(cfg ServerConfig) (http.Handler, error) {
	meter := cfg.Meter.Meter(instrumentationName)
	subs, err := meter.Int64UpDownCounter("gateway.subscriptions.active",
		metric.WithDescription("Live GraphQL subscriptions."), metric.WithUnit("{subscription}"))
	if err != nil {
		return nil, err
	}
	ops, err := meter.Int64Counter("gateway.graphql.operations",
		metric.WithDescription("GraphQL responses, by operation type and outcome."), metric.WithUnit("{response}"))
	if err != nil {
		return nil, err
	}

	srv := handler.New(NewExecutableSchema(Config{
		Resolvers: &Resolver{Shop: cfg.Shop, Watcher: cfg.Watcher, Subscriptions: subs},
	}))
	srv.AddTransport(transport.Websocket{
		Implementation: transport.CoderWebsocketImplementation{
			AcceptOptions: coderws.AcceptOptions{OriginPatterns: originHosts(cfg.AllowedOrigins)},
		},
		KeepAlivePingInterval: 15 * time.Second,
		InitFunc:              websocketAuth(cfg.Auth),
	})
	srv.AddTransport(transport.Options{})
	srv.AddTransport(transport.SSE{}) // before POST: it claims POSTs that Accept text/event-stream
	srv.AddTransport(transport.POST{})

	srv.SetQueryCache(lru.New[*ast.QueryDocument](1000))
	if cfg.Introspection {
		srv.Use(extension.Introspection{})
	}
	if cfg.ComplexityLimit > 0 {
		srv.Use(extension.FixedComplexityLimit(cfg.ComplexityLimit))
	}
	srv.Use(observer{tracer: cfg.Tracer.Tracer(instrumentationName), ops: ops})
	srv.AroundResponses(func(ctx context.Context, next graphql.ResponseHandler) *graphql.Response {
		return next(withLoaders(ctx, cfg.Shop))
	})
	srv.SetErrorPresenter(presentError(cfg.Logger))
	srv.SetRecoverFunc(recoverPanic(cfg.Logger))
	return srv, nil
}

// websocketAuth reads the token from the connection_init payload: browsers
// can't set headers on a WebSocket, so graphql-transport-ws clients send
// {"Authorization": "Bearer <token>"} as the first message instead. A
// connection without one stays anonymous (and orderUpdated will say
// UNAUTHENTICATED); a bad one is refused.
func websocketAuth(a auth.Authenticator) transport.WebsocketInitFunc {
	return func(ctx context.Context, payload transport.InitPayload) (context.Context, *transport.InitPayload, error) {
		raw := payload.Authorization()
		if raw == "" {
			return ctx, nil, nil // perhaps authenticated by header (Guard)
		}
		token, ok := auth.ParseBearer(raw)
		if !ok {
			token = raw // a bare token is fine too
		}
		p, err := a.Authenticate(token)
		if err != nil {
			return ctx, nil, err
		}
		return auth.WithToken(auth.NewContext(ctx, p), token), nil, nil
	}
}

// originHosts turns CORS origins ("http://localhost:5173") into the host
// patterns the WebSocket library matches ("localhost:5173").
func originHosts(origins []string) []string {
	var hosts []string
	for _, o := range origins {
		if o == "*" {
			return []string{"*"}
		}
		if u, err := url.Parse(o); err == nil && u.Host != "" {
			hosts = append(hosts, u.Host)
		}
	}
	return hosts
}

// observer traces and counts every GraphQL response. A subscription gets a
// span per event it pushes, each with the backend calls it made inside.
// Operation names are client-chosen, so they go on spans (searchable) but
// not on metrics (where unbounded label values would blow up cardinality).
type observer struct {
	tracer trace.Tracer
	ops    metric.Int64Counter
}

var (
	_ graphql.HandlerExtension    = observer{}
	_ graphql.ResponseInterceptor = observer{}
)

func (observer) ExtensionName() string                   { return "Observability" }
func (observer) Validate(graphql.ExecutableSchema) error { return nil }

func (o observer) InterceptResponse(ctx context.Context, next graphql.ResponseHandler) *graphql.Response {
	if !graphql.HasOperationContext(ctx) {
		return next(ctx)
	}
	oc := graphql.GetOperationContext(ctx)
	kind, name := "unknown", oc.OperationName // the request's operationName, if sent
	if oc.Operation != nil {
		kind = string(oc.Operation.Operation)
		if name == "" {
			name = oc.Operation.Name // as written: mutation Checkout { ... }
		}
	}
	if name == "" {
		name = "anonymous"
	}
	ctx, span := o.tracer.Start(ctx, "graphql."+kind+" "+name, trace.WithAttributes(
		attribute.String("graphql.operation.type", kind),
		attribute.String("graphql.operation.name", name),
	))
	defer span.End()

	resp := next(ctx)
	if resp == nil { // a subscription ended
		return nil
	}
	outcome := "ok"
	if len(resp.Errors) > 0 {
		outcome = "error"
		span.SetStatus(codes.Error, resp.Errors[0].Message)
		span.SetAttributes(attribute.Int("graphql.errors", len(resp.Errors)))
	}
	o.ops.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", kind), attribute.String("outcome", outcome)))
	return resp
}
