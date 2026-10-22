// Package grpcserver is the internal gRPC adapter: other services look up
// customers here. It trusts its callers (see the trade-offs in the docs).
package grpcserver

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/drew/microservice/internal/customer/core/domain"
	"github.com/drew/microservice/internal/customer/core/port"
	customerv1 "github.com/drew/microservice/pkg/pb/customer/v1"
)

// Server implements customerv1.CustomerServiceServer.
type Server struct {
	customerv1.UnimplementedCustomerServiceServer
	svc port.CustomerService
}

var _ customerv1.CustomerServiceServer = (*Server)(nil)

// New returns a gRPC adapter backed by svc.
func New(svc port.CustomerService) *Server { return &Server{svc: svc} }

func (s *Server) GetCustomer(ctx context.Context, req *customerv1.GetCustomerRequest) (*customerv1.GetCustomerResponse, error) {
	c, err := s.svc.Lookup(ctx, req.GetId())
	if err != nil {
		return nil, toStatus(err)
	}
	out := &customerv1.Customer{Id: c.ID, Name: c.Name, Email: c.Email}
	if a := c.ShippingAddress; a != nil {
		out.ShippingAddress = &customerv1.Address{
			Name: a.Name, Line1: a.Line1, Line2: a.Line2, City: a.City, PostalCode: a.PostalCode, Country: a.Country,
		}
	}
	return &customerv1.GetCustomerResponse{Customer: out}, nil
}

// toStatus is the single place domain errors become gRPC codes.
func toStatus(err error) error {
	switch {
	case errors.Is(err, domain.ErrInvalidArgument):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, domain.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	default:
		return status.Error(codes.Internal, "internal error")
	}
}
