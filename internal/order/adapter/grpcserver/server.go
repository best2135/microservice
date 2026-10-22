// Package grpcserver is order's internal gRPC adapter, used by cart at
// checkout. It's a second driving adapter on the same core as httpapi; the
// caller is the end user, identified by the relayed JWT.
package grpcserver

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
	"github.com/drew/microservice/internal/pkg/auth"
	orderv1 "github.com/drew/microservice/pkg/pb/order/v1"
)

// Server implements orderv1.OrderServiceServer.
type Server struct {
	orderv1.UnimplementedOrderServiceServer
	svc port.OrderService
}

var _ orderv1.OrderServiceServer = (*Server)(nil)

// New returns a gRPC adapter backed by svc. Mount it on a server that runs
// grpcx.AuthUnaryInterceptor, which puts the caller in the context.
func New(svc port.OrderService) *Server { return &Server{svc: svc} }

func (s *Server) PlaceOrder(ctx context.Context, req *orderv1.PlaceOrderRequest) (*orderv1.PlaceOrderResponse, error) {
	p, ok := auth.FromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "no caller")
	}
	in := port.CreateOrderInput{
		CustomerID: p.Subject, CouponCode: req.GetCouponCode(), IdempotencyKey: req.GetIdempotencyKey(),
		Lines: make([]domain.Line, len(req.GetLines())),
	}
	for i, l := range req.GetLines() {
		in.Lines[i] = domain.Line{ProductID: l.GetProductId(), Quantity: int(l.GetQuantity())}
	}
	o, err := s.svc.CreateOrder(ctx, in)
	if err != nil {
		return nil, toStatus(err)
	}
	return &orderv1.PlaceOrderResponse{OrderId: o.ID, Status: string(o.Status), TotalCents: o.TotalCents()}, nil
}

// toStatus is the single place domain errors become gRPC codes.
func toStatus(err error) error {
	switch {
	case errors.Is(err, domain.ErrInvalidArgument):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, domain.ErrProductNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, domain.ErrNoShippingAddress), errors.Is(err, domain.ErrCouponInvalid):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, domain.ErrCouponExhausted):
		return status.Error(codes.ResourceExhausted, err.Error())
	case errors.Is(err, domain.ErrInventoryUnavailable), errors.Is(err, domain.ErrCustomerUnavailable):
		return status.Error(codes.Unavailable, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	default:
		return status.Error(codes.Internal, "internal error")
	}
}
