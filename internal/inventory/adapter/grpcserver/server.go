// Package grpcserver is the driving gRPC adapter for the inventory service. It
// translates protobuf messages to domain types, calls the InventoryService
// port, and maps domain errors to gRPC status codes.
package grpcserver

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/inventory/core/port"
	inventoryv1 "github.com/drew/microservice/pkg/pb/inventory/v1"
)

// Server implements inventoryv1.InventoryServiceServer.
type Server struct {
	inventoryv1.UnimplementedInventoryServiceServer
	svc port.InventoryService
}

var _ inventoryv1.InventoryServiceServer = (*Server)(nil)

// New returns a gRPC adapter backed by svc.
func New(svc port.InventoryService) *Server {
	return &Server{svc: svc}
}

func (s *Server) GetProduct(ctx context.Context, req *inventoryv1.GetProductRequest) (*inventoryv1.GetProductResponse, error) {
	p, err := s.svc.GetProduct(ctx, req.GetId())
	if err != nil {
		return nil, toStatus(err)
	}
	return &inventoryv1.GetProductResponse{Product: toProto(p)}, nil
}

func (s *Server) GetProducts(ctx context.Context, req *inventoryv1.GetProductsRequest) (*inventoryv1.GetProductsResponse, error) {
	products, err := s.svc.GetProducts(ctx, req.GetIds())
	if err != nil {
		return nil, toStatus(err)
	}
	resp := &inventoryv1.GetProductsResponse{Products: make([]*inventoryv1.Product, 0, len(products))}
	for _, p := range products {
		resp.Products = append(resp.Products, toProto(p))
	}
	return resp, nil
}

func (s *Server) ListProducts(ctx context.Context, _ *inventoryv1.ListProductsRequest) (*inventoryv1.ListProductsResponse, error) {
	products, err := s.svc.ListProducts(ctx)
	if err != nil {
		return nil, toStatus(err)
	}
	resp := &inventoryv1.ListProductsResponse{Products: make([]*inventoryv1.Product, 0, len(products))}
	for _, p := range products {
		resp.Products = append(resp.Products, toProto(p))
	}
	return resp, nil
}

// toStatus is the single place domain errors become gRPC codes. Unknown
// errors become Internal with a generic message so internals don't leak.
func toStatus(err error) error {
	switch {
	case errors.Is(err, domain.ErrInvalidArgument):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, domain.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, domain.ErrAlreadyExists):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, domain.ErrInsufficientStock):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	default:
		return status.Error(codes.Internal, "internal error")
	}
}

func toProto(p domain.Product) *inventoryv1.Product {
	return &inventoryv1.Product{
		Id:                p.ID,
		Name:              p.Name,
		PriceCents:        p.PriceCents,
		Stock:             int32(p.Stock),
		LowStockThreshold: int32(p.LowStockThreshold),
	}
}
