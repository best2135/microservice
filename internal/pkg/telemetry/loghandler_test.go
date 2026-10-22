package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestTraceContextHandler_AddsTraceIDs(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(NewTraceContextHandler(slog.NewJSONHandler(&buf, nil)))

	tp := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	ctx, span := tp.Tracer("test").Start(context.Background(), "op")
	defer span.End()

	logger.InfoContext(ctx, "hello")

	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal log line: %v", err)
	}
	if got["trace_id"] != span.SpanContext().TraceID().String() {
		t.Errorf("trace_id = %v, want %s", got["trace_id"], span.SpanContext().TraceID())
	}
	if got["span_id"] != span.SpanContext().SpanID().String() {
		t.Errorf("span_id = %v, want %s", got["span_id"], span.SpanContext().SpanID())
	}
}

func TestTraceContextHandler_NoSpan(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(NewTraceContextHandler(slog.NewJSONHandler(&buf, nil))).With("k", "v")

	logger.InfoContext(context.Background(), "hello")

	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal log line: %v", err)
	}
	if _, ok := got["trace_id"]; ok {
		t.Error("trace_id present without an active span")
	}
	if got["k"] != "v" {
		t.Errorf("WithAttrs lost: k = %v", got["k"])
	}
}

func TestSetup_WithoutEndpointIsNoop(t *testing.T) {
	var buf bytes.Buffer
	tel, err := Setup(context.Background(), Config{ServiceName: "svc", LogOutput: &buf})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer tel.Shutdown(context.Background())

	tel.Logger.Info("ready")
	if !bytes.Contains(buf.Bytes(), []byte(`"service":"svc"`)) {
		t.Errorf("log line missing service attribute: %s", buf.String())
	}
}

func TestParseLevel(t *testing.T) {
	tests := map[string]slog.Level{"debug": slog.LevelDebug, "INFO": slog.LevelInfo, "warn": slog.LevelWarn, "error": slog.LevelError}
	for in, want := range tests {
		got, err := ParseLevel(in)
		if err != nil || got != want {
			t.Errorf("ParseLevel(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := ParseLevel("loud"); err == nil {
		t.Error("ParseLevel(loud) expected error")
	}
}

func TestLatencyView_SubMillisecondBuckets(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithView(LatencyView()))
	meter := mp.Meter("test")
	dur, _ := meter.Float64Histogram("http.server.request.duration")
	other, _ := meter.Float64Histogram("orders.value")
	dur.Record(context.Background(), 0.0003)
	other.Record(context.Background(), 0.0003)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, m := range rm.ScopeMetrics[0].Metrics {
		bounds := m.Data.(metricdata.Histogram[float64]).DataPoints[0].Bounds
		switch m.Name {
		case "http.server.request.duration":
			if bounds[0] != LatencyBuckets[0] {
				t.Errorf("duration histogram bounds start at %v, want %v", bounds[0], LatencyBuckets[0])
			}
		case "orders.value":
			if bounds[0] == LatencyBuckets[0] {
				t.Error("view leaked onto a non-duration histogram")
			}
		}
	}
}
