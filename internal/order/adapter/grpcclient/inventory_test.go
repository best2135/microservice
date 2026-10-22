package grpcclient_test

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/drew/microservice/internal/order/adapter/grpcclient"
	"github.com/drew/microservice/internal/order/core/domain"
	inventoryv1 "github.com/drew/microservice/pkg/pb/inventory/v1"
)

// fakeInventoryServer is a scripted gRPC server: each test decides what it
// returns. This tests the client adapter's contract (request mapping, error
// translation, timeouts) without the real inventory service.
type fakeInventoryServer struct {
	inventoryv1.UnimplementedInventoryServiceServer
	err   error
	delay time.Duration
}

func (f *fakeInventoryServer) GetProducts(ctx context.Context, req *inventoryv1.GetProductsRequest) (*inventoryv1.GetProductsResponse, error) {
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	resp := &inventoryv1.GetProductsResponse{}
	for _, id := range req.GetIds() {
		resp.Products = append(resp.Products, &inventoryv1.Product{Id: id, Name: "Product " + id, PriceCents: 12999, Stock: 3})
	}
	return resp, nil
}

func setup(t *testing.T, fake *fakeInventoryServer, timeout time.Duration) (*grpcclient.InventoryClient, *health.Server) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	inventoryv1.RegisterInventoryServiceServer(srv, fake)
	hs := health.NewServer()
	healthpb.RegisterHealthServer(srv, hs)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return grpcclient.New(conn, timeout), hs
}

func TestGetProducts_MapsResponse(t *testing.T) {
	client, _ := setup(t, &fakeInventoryServer{}, time.Second)

	q, err := client.GetProducts(context.Background(), []string{"kb", "mouse"})
	if err != nil {
		t.Fatalf("GetProducts: %v", err)
	}
	if len(q) != 2 || q["kb"] != (domain.ProductQuote{ID: "kb", Name: "Product kb", PriceCents: 12999}) {
		t.Errorf("quotes = %+v", q)
	}
}

func TestErrorTranslation(t *testing.T) {
	tests := []struct {
		code codes.Code
		want error
	}{
		{codes.NotFound, domain.ErrProductNotFound},
		{codes.InvalidArgument, domain.ErrInvalidArgument},
		{codes.Unavailable, domain.ErrInventoryUnavailable},
		{codes.ResourceExhausted, domain.ErrInventoryUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.code.String(), func(t *testing.T) {
			client, _ := setup(t, &fakeInventoryServer{err: status.Error(tt.code, "nope")}, time.Second)
			_, err := client.GetProducts(context.Background(), []string{"kb"})
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}

	t.Run("Internal is not mistaken for a domain error", func(t *testing.T) {
		client, _ := setup(t, &fakeInventoryServer{err: status.Error(codes.Internal, "boom")}, time.Second)
		_, err := client.GetProducts(context.Background(), []string{"kb"})
		if err == nil || errors.Is(err, domain.ErrProductNotFound) || errors.Is(err, domain.ErrInventoryUnavailable) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestTimeoutBecomesUnavailable(t *testing.T) {
	client, _ := setup(t, &fakeInventoryServer{delay: time.Second}, 20*time.Millisecond)

	start := time.Now()
	_, err := client.GetProducts(context.Background(), []string{"kb"})

	if !errors.Is(err, domain.ErrInventoryUnavailable) {
		t.Fatalf("err = %v, want ErrInventoryUnavailable", err)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Errorf("call took %v; timeout not applied", time.Since(start))
	}
}

func TestCallerCancellation(t *testing.T) {
	client, _ := setup(t, &fakeInventoryServer{delay: time.Second}, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := client.GetProducts(ctx, []string{"kb"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestHealthCheck(t *testing.T) {
	client, hs := setup(t, &fakeInventoryServer{}, time.Second)
	svc := inventoryv1.InventoryService_ServiceDesc.ServiceName

	hs.SetServingStatus(svc, healthpb.HealthCheckResponse_SERVING)
	if err := client.Check(context.Background()); err != nil {
		t.Fatalf("Check (serving): %v", err)
	}
	hs.SetServingStatus(svc, healthpb.HealthCheckResponse_NOT_SERVING)
	if err := client.Check(context.Background()); err == nil {
		t.Fatal("Check (not serving): expected error")
	}
}
