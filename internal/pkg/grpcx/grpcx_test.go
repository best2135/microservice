package grpcx

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var info = &grpc.UnaryServerInfo{FullMethod: "/inventory.v1.InventoryService/GetProduct"}

func TestRecoveryUnaryInterceptor(t *testing.T) {
	var logs bytes.Buffer
	icpt := RecoveryUnaryInterceptor(slog.New(slog.NewJSONHandler(&logs, nil)))

	_, err := icpt(context.Background(), nil, info, func(context.Context, any) (any, error) {
		panic("nil map")
	})

	if status.Code(err) != codes.Internal {
		t.Fatalf("code = %v, want Internal", status.Code(err))
	}
	if !strings.Contains(logs.String(), "nil map") {
		t.Errorf("panic not logged: %s", logs.String())
	}
}

func TestLoggingUnaryInterceptor_Levels(t *testing.T) {
	tests := []struct {
		err   error
		level string
	}{
		{nil, "INFO"},
		{status.Error(codes.NotFound, "x"), "WARN"},
		{status.Error(codes.Internal, "x"), "ERROR"},
	}
	for _, tt := range tests {
		var logs bytes.Buffer
		icpt := LoggingUnaryInterceptor(slog.New(slog.NewJSONHandler(&logs, nil)))
		_, _ = icpt(context.Background(), nil, info, func(context.Context, any) (any, error) { return nil, tt.err })

		out := logs.String()
		if !strings.Contains(out, `"level":"`+tt.level+`"`) || !strings.Contains(out, info.FullMethod) {
			t.Errorf("err=%v: log = %s", tt.err, out)
		}
	}
}
