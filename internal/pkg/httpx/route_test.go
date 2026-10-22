package httpx

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestNewHandler_NamesSpansByRoute(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/orders/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	RegisterHealth(mux)

	h := NewHandler(mux, HandlerConfig{
		Service:        "test",
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)),
		MeterProvider:  metricnoop.NewMeterProvider(),
	})

	for _, path := range []string{"/v1/orders/123", "/v1/orders/456", "/unknown", "/healthz"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}

	ended := spans.Ended()
	if len(ended) != 3 {
		t.Fatalf("got %d spans, want 3 (/healthz is filtered)", len(ended))
	}
	// Two different IDs collapse into one low-cardinality span name.
	for i, want := range []string{"GET /v1/orders/{id}", "GET /v1/orders/{id}", "GET"} {
		if got := ended[i].Name(); got != want {
			t.Errorf("span[%d] = %q, want %q", i, got, want)
		}
	}
	var route string
	for _, a := range ended[0].Attributes() {
		if a.Key == "http.route" {
			route = a.Value.AsString()
		}
	}
	if route != "GET /v1/orders/{id}" {
		t.Errorf("http.route = %q", route)
	}
}
