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

	"github.com/drew/microservice/internal/customer/adapter/grpcserver"
	"github.com/drew/microservice/internal/customer/adapter/repository/memory"
	"github.com/drew/microservice/internal/customer/core/domain"
	"github.com/drew/microservice/internal/customer/core/service"
	"github.com/drew/microservice/internal/pkg/clock"
	"github.com/drew/microservice/internal/pkg/grpcx"
	customerv1 "github.com/drew/microservice/pkg/pb/customer/v1"
)

func TestGetCustomer(t *testing.T) {
	tel := grpcx.Telemetry{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		TracerProvider: tracenoop.NewTracerProvider(),
		MeterProvider:  metricnoop.NewMeterProvider(),
	}
	svc := service.New(memory.New(), clock.System{})
	ctx := context.Background()
	if _, err := svc.UpdateProfile(ctx, domain.Actor{ID: "alice"}, domain.Profile{
		Name: "Alice", Email: "alice@example.com",
		ShippingAddress: &domain.Address{Name: "Alice", Line1: "1 Main St", City: "Berlin", PostalCode: "10115", Country: "DE"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateProfile(ctx, domain.Actor{ID: "bob"}, domain.Profile{Name: "Bob", Email: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}

	lis := bufconn.Listen(1 << 20)
	srv := grpcx.NewServer(tel)
	customerv1.RegisterCustomerServiceServer(srv, grpcserver.New(svc))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpcx.Dial("passthrough:///bufnet", tel,
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := customerv1.NewCustomerServiceClient(conn)

	resp, err := client.GetCustomer(ctx, &customerv1.GetCustomerRequest{Id: "alice"})
	if err != nil || resp.GetCustomer().GetEmail() != "alice@example.com" || resp.GetCustomer().GetShippingAddress().GetCity() != "Berlin" {
		t.Fatalf("alice = %v, %v", resp, err)
	}
	resp, err = client.GetCustomer(ctx, &customerv1.GetCustomerRequest{Id: "bob"})
	if err != nil || resp.GetCustomer().GetShippingAddress() != nil {
		t.Fatalf("bob has no address, got %v, %v", resp, err)
	}
	if _, err := client.GetCustomer(ctx, &customerv1.GetCustomerRequest{Id: "nobody"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing code = %v, want NotFound", status.Code(err))
	}
}
