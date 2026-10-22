package grpcx_test

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/drew/microservice/internal/pkg/auth"
	"github.com/drew/microservice/internal/pkg/auth/authtest"
	"github.com/drew/microservice/internal/pkg/grpcx"
)

// whoAmI is a hand-written one-method service that records the caller.
type whoAmI struct{ seen *string }

var whoAmIDesc = grpc.ServiceDesc{
	ServiceName: "test.WhoAmI",
	HandlerType: (*any)(nil),
	Methods: []grpc.MethodDesc{{
		MethodName: "Ping",
		Handler: func(srv any, ctx context.Context, dec func(any) error, icpt grpc.UnaryServerInterceptor) (any, error) {
			in := new(emptypb.Empty)
			if err := dec(in); err != nil {
				return nil, err
			}
			h := func(ctx context.Context, _ any) (any, error) {
				p, _ := auth.FromContext(ctx)
				*srv.(whoAmI).seen = p.Subject
				return &emptypb.Empty{}, nil
			}
			return icpt(ctx, in, &grpc.UnaryServerInfo{Server: srv, FullMethod: "/test.WhoAmI/Ping"}, h)
		},
	}},
}

func TestTokenRelayAndAuth(t *testing.T) {
	keys := authtest.New()
	var seen string
	lis := bufconn.Listen(1 << 16)
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(grpcx.AuthUnaryInterceptor(keys.Verifier)))
	srv.RegisterService(&whoAmIDesc, whoAmI{seen: &seen})
	healthpb.RegisterHealthServer(srv, health.NewServer())
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///buf", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()), grpcx.TokenRelay())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	call := func(ctx context.Context) error {
		return conn.Invoke(ctx, "/test.WhoAmI/Ping", &emptypb.Empty{}, &emptypb.Empty{})
	}

	if err := call(context.Background()); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no token: %v, want Unauthenticated", err)
	}
	if err := call(auth.WithToken(context.Background(), "forged")); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("bad token: %v, want Unauthenticated", err)
	}
	if err := call(auth.WithToken(context.Background(), keys.Token("alice"))); err != nil || seen != "alice" {
		t.Fatalf("relayed token: err %v, server saw %q", err, seen)
	}
	// Health checks stay open for orchestrators.
	if _, err := healthpb.NewHealthClient(conn).Check(context.Background(), &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatalf("health check needs no token: %v", err)
	}
}
