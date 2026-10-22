package grpcserver_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"

	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/drew/microservice/internal/inventory/adapter/grpcserver"
	"github.com/drew/microservice/internal/inventory/adapter/repository/memory"
	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/inventory/core/service"
	"github.com/drew/microservice/internal/pkg/clock"
	"github.com/drew/microservice/internal/pkg/grpcx"
	"github.com/drew/microservice/internal/pkg/id"
	inventoryv1 "github.com/drew/microservice/pkg/pb/inventory/v1"
)

// newClient serves the real adapter + service + repo over an in-memory
// bufconn listener, so the tests exercise full protobuf serialisation and the
// interceptor chain without opening a TCP port.
func newClient(t *testing.T, seed ...domain.Product) inventoryv1.InventoryServiceClient {
	t.Helper()
	tel := grpcx.Telemetry{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		TracerProvider: tracenoop.NewTracerProvider(),
		MeterProvider:  metricnoop.NewMeterProvider(),
	}
	lis := bufconn.Listen(1 << 20)
	srv := grpcx.NewServer(tel)
	svc := service.New(memory.NewProductRepository(seed...), id.Generator{}, clock.System{})
	inventoryv1.RegisterInventoryServiceServer(srv, grpcserver.New(svc))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpcx.Dial("passthrough:///bufnet", tel,
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return inventoryv1.NewInventoryServiceClient(conn)
}

func TestGetProduct(t *testing.T) {
	client := newClient(t, domain.Product{ID: "p1", Name: "Desk", PriceCents: 19900, Stock: 2})
	ctx := context.Background()

	resp, err := client.GetProduct(ctx, &inventoryv1.GetProductRequest{Id: "p1"})
	if err != nil {
		t.Fatalf("GetProduct: %v", err)
	}
	if p := resp.GetProduct(); p.GetName() != "Desk" || p.GetPriceCents() != 19900 || p.GetStock() != 2 {
		t.Errorf("product = %v", p)
	}

	tests := []struct {
		id   string
		want codes.Code
	}{
		{"missing", codes.NotFound},
		{"", codes.InvalidArgument},
	}
	for _, tt := range tests {
		_, err := client.GetProduct(ctx, &inventoryv1.GetProductRequest{Id: tt.id})
		if got := status.Code(err); got != tt.want {
			t.Errorf("GetProduct(%q) code = %v, want %v", tt.id, got, tt.want)
		}
	}
}

func TestListProducts(t *testing.T) {
	client := newClient(t, domain.Product{ID: "a", Name: "A"}, domain.Product{ID: "b", Name: "B"})

	resp, err := client.ListProducts(context.Background(), &inventoryv1.ListProductsRequest{})
	if err != nil {
		t.Fatalf("ListProducts: %v", err)
	}
	if len(resp.GetProducts()) != 2 {
		t.Errorf("got %d products", len(resp.GetProducts()))
	}
}

func TestGetProducts(t *testing.T) {
	client := newClient(t,
		domain.Product{ID: "p1", Name: "Keyboard", PriceCents: 100, Stock: 1},
		domain.Product{ID: "p2", Name: "Mouse", PriceCents: 50, Stock: 1})
	ctx := context.Background()

	resp, err := client.GetProducts(ctx, &inventoryv1.GetProductsRequest{Ids: []string{"p2", "p1"}})
	if err != nil {
		t.Fatalf("GetProducts: %v", err)
	}
	if got := resp.GetProducts(); len(got) != 2 || got[0].GetId() != "p2" || got[1].GetId() != "p1" {
		t.Fatalf("products = %v, want p2 then p1 (request order)", got)
	}
	if _, err := client.GetProducts(ctx, &inventoryv1.GetProductsRequest{Ids: []string{"p1", "ghost"}}); status.Code(err) != codes.NotFound {
		t.Fatalf("unknown id: code = %v, want NotFound", status.Code(err))
	}
	if _, err := client.GetProducts(ctx, &inventoryv1.GetProductsRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("no ids: code = %v, want InvalidArgument", status.Code(err))
	}
}
