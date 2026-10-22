package grpcx

import (
	"context"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/drew/microservice/internal/pkg/auth"
)

// Token relay: when service A calls service B on behalf of a user, A forwards
// the user's own JWT and B verifies it exactly as its HTTP API would. B then
// knows who the end user is (not just "some service"), and A can't act for
// anyone who didn't call it.
//
//	browser ──Bearer jwt──▶ cart ──gRPC, metadata authorization: Bearer jwt──▶ order

// AuthUnaryInterceptor requires a valid bearer token in the "authorization"
// metadata of every call, except health checks and reflection (orchestrators
// and grpcurl don't have user tokens). The principal and raw token go in the
// handler's context, as with auth.Require.
func AuthUnaryInterceptor(a auth.Authenticator) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if strings.HasPrefix(info.FullMethod, "/grpc.health.") || strings.HasPrefix(info.FullMethod, "/grpc.reflection.") {
			return handler(ctx, req)
		}
		md, _ := metadata.FromIncomingContext(ctx)
		values := md.Get("authorization")
		if len(values) == 0 {
			return nil, status.Error(codes.Unauthenticated, "missing bearer token")
		}
		token, ok := auth.ParseBearer(values[0])
		if !ok {
			return nil, status.Error(codes.Unauthenticated, "missing bearer token")
		}
		p, err := a.Authenticate(token)
		if err != nil {
			return nil, status.Error(codes.Unauthenticated, "invalid or expired token")
		}
		return handler(auth.WithToken(auth.NewContext(ctx, p), token), req)
	}
}

// TokenRelay is a dial option that forwards the caller's token (stored in the
// context by auth.Require) on every outgoing call.
func TokenRelay() grpc.DialOption {
	return grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if token, ok := auth.TokenFromContext(ctx); ok {
			ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	})
}
