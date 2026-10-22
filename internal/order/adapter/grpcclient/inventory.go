// Package grpcclient is the driven adapter that implements port.InventoryClient
// by calling the inventory service over gRPC.
package grpcclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
	inventoryv1 "github.com/drew/microservice/pkg/pb/inventory/v1"
)

// InventoryClient adapts the generated gRPC stub to the domain port. Order
// only reads prices from inventory; stock moves through saga events.
type InventoryClient struct {
	rpc     inventoryv1.InventoryServiceClient
	health  healthpb.HealthClient
	timeout time.Duration
}

var _ port.InventoryClient = (*InventoryClient)(nil)

// New builds a client on an existing connection. timeout bounds every call so
// a slow dependency can't hold our HTTP handlers hostage.
func New(conn grpc.ClientConnInterface, timeout time.Duration) *InventoryClient {
	return &InventoryClient{
		rpc:     inventoryv1.NewInventoryServiceClient(conn),
		health:  healthpb.NewHealthClient(conn),
		timeout: timeout,
	}
}

func (c *InventoryClient) GetProducts(ctx context.Context, ids []string) (map[string]domain.ProductQuote, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	resp, err := c.rpc.GetProducts(ctx, &inventoryv1.GetProductsRequest{Ids: ids})
	if err != nil {
		return nil, fromStatus(err)
	}
	out := make(map[string]domain.ProductQuote, len(resp.GetProducts()))
	for _, p := range resp.GetProducts() {
		out[p.GetId()] = domain.ProductQuote{ID: p.GetId(), Name: p.GetName(), PriceCents: p.GetPriceCents()}
	}
	return out, nil
}

// Name implements httpx.Checker.
func (c *InventoryClient) Name() string { return "inventory" }

// Check implements httpx.Checker using the standard gRPC health protocol.
func (c *InventoryClient) Check(ctx context.Context) error {
	resp, err := c.health.Check(ctx, &healthpb.HealthCheckRequest{
		Service: inventoryv1.InventoryService_ServiceDesc.ServiceName,
	})
	if err != nil {
		return err
	}
	if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		return fmt.Errorf("status %s", resp.GetStatus())
	}
	return nil
}

// fromStatus translates gRPC status codes back into order-domain errors, so
// the core never has to know it is talking gRPC.
func fromStatus(err error) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return fmt.Errorf("inventory: %w", err)
	}
	switch st.Code() {
	case codes.NotFound:
		// Inventory's message already starts with "product not found".
		return fmt.Errorf("%w: %s", domain.ErrProductNotFound, strings.TrimPrefix(st.Message(), "product not found: "))
	case codes.InvalidArgument:
		return fmt.Errorf("%w: %s", domain.ErrInvalidArgument, st.Message())
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted:
		return fmt.Errorf("%w: %s", domain.ErrInventoryUnavailable, st.Message())
	case codes.Canceled:
		return errors.Join(context.Canceled, err)
	default:
		return fmt.Errorf("inventory: %w", err)
	}
}
