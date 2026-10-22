// Package httpx contains small, reusable building blocks for net/http
// services: middleware, JSON helpers, RFC 9457 problem responses and health
// endpoints. It deliberately has no framework dependency.
package httpx

import (
	"context"
	"crypto/rand"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

// Middleware is the standard net/http decorator shape.
type Middleware func(http.Handler) http.Handler

// Chain applies middleware so the first one listed is the outermost.
func Chain(h http.Handler, mws ...Middleware) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

// RequestIDHeader is propagated from callers or generated if missing.
const RequestIDHeader = "X-Request-ID"

type ctxKey struct{}

// RequestIDFromContext returns the request ID set by the RequestID middleware.
func RequestIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}

// RequestID ensures every request has an ID, echoes it in the response and
// stores it in the request context.
func RequestID() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.Header.Get(RequestIDHeader)
			if id == "" || len(id) > 128 {
				id = rand.Text()
			}
			w.Header().Set(RequestIDHeader, id)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
		})
	}
}

// Recover turns a panic into a 500 and logs the stack instead of killing the
// connection silently.
func Recover(logger *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if v := recover(); v != nil {
					if v == http.ErrAbortHandler {
						panic(v)
					}
					logger.ErrorContext(r.Context(), "panic recovered",
						slog.Any("panic", v), slog.String("stack", string(debug.Stack())))
					WriteProblem(w, http.StatusInternalServerError, "internal server error")
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// AccessLog writes one structured line per request. Because it runs inside the
// otelhttp handler the record carries trace_id/span_id.
func AccessLog(logger *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)

			level := slog.LevelInfo
			switch {
			case rec.status >= 500:
				level = slog.LevelError
			case rec.status >= 400:
				level = slog.LevelWarn
			}
			logger.LogAttrs(r.Context(), level, "http request",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", rec.status),
				slog.Int("bytes", rec.bytes),
				slog.Duration("duration", time.Since(start)),
				slog.String("request_id", RequestIDFromContext(r.Context())),
			)
		})
	}
}

// Instrument wraps a handler with OpenTelemetry tracing, W3C context
// extraction and the standard http.server.* metrics (request duration, body
// sizes, active requests). Pair it with RouteTagger so spans and metrics are
// labelled with the matched route instead of the raw path.
func Instrument(service string, tp trace.TracerProvider, mp metric.MeterProvider) Middleware {
	return func(next http.Handler) http.Handler {
		return otelhttp.NewHandler(next, service,
			otelhttp.WithTracerProvider(tp),
			otelhttp.WithMeterProvider(mp),
			// Until RouteTagger renames it, keep span names low-cardinality.
			otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method }),
			otelhttp.WithFilter(func(r *http.Request) bool {
				// Probes are noise in traces.
				return r.URL.Path != "/healthz" && r.URL.Path != "/readyz"
			}),
		)
	}
}

// RouteTagger must be the innermost handler. It looks up the ServeMux pattern
// that will serve the request ("GET /v1/orders/{id}") and records it as the
// span name and as the http.route attribute on both the span and the metrics.
//
// otelhttp can only discover the pattern itself when it wraps the mux
// directly; any middleware in between that calls r.WithContext hides it.
func RouteTagger(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern != "" {
			route := semconv.HTTPRoute(pattern)
			span := trace.SpanFromContext(r.Context())
			span.SetName(pattern)
			span.SetAttributes(route)
			if l, ok := otelhttp.LabelerFromContext(r.Context()); ok {
				l.Add(route)
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// HandlerConfig configures NewHandler.
type HandlerConfig struct {
	Service        string
	Logger         *slog.Logger
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
	// Middleware runs after Recover, just before routing (the gateway's
	// CORS, auth and rate limiting), so it is traced, logged and protected
	// from panics like the handlers.
	Middleware []Middleware
}

// NewHandler wraps mux in the standard middleware stack, outermost first:
//
//	Instrument -> RequestID -> AccessLog -> Recover -> [Middleware...] -> RouteTagger -> mux
//
// Instrument is outermost so everything below runs inside the server span
// (log lines get trace IDs); Recover sits inside AccessLog so a recovered
// panic is still logged as a 500.
func NewHandler(mux *http.ServeMux, cfg HandlerConfig) http.Handler {
	return Chain(RouteTagger(mux), append([]Middleware{
		Instrument(cfg.Service, cfg.TracerProvider, cfg.MeterProvider),
		RequestID(),
		AccessLog(cfg.Logger),
		Recover(cfg.Logger),
	}, cfg.Middleware...)...)
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	bytes       int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wroteHeader = true
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// Flush passes flushes through for streaming responses (server-sent
// events). Some handlers check for http.Flusher directly rather than going
// through http.ResponseController, so Unwrap alone isn't enough.
func (r *statusRecorder) Flush() {
	r.wroteHeader = true
	_ = http.NewResponseController(r.ResponseWriter).Flush()
}
