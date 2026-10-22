// Package grpcclient implements the cart's driven ports over gRPC: prices
// from inventory, checkout through order.
package grpcclient

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/drew/microservice/internal/cart/core/domain"
	"github.com/drew/microservice/internal/cart/core/port"
	inventoryv1 "github.com/drew/microservice/pkg/pb/inventory/v1"
	orderv1 "github.com/drew/microservice/pkg/pb/order/v1"
)

// Catalog implements port.Catalog with inventory's GetProducts.
type Catalog struct {
	rpc     inventoryv1.InventoryServiceClient
	timeout time.Duration
}

var _ port.Catalog = (*Catalog)(nil)

// NewCatalog builds a client on a connection to inventory.
func NewCatalog(conn grpc.ClientConnInterface, timeout time.Duration) *Catalog {
	return &Catalog{rpc: inventoryv1.NewInventoryServiceClient(conn), timeout: timeout}
}

// Quotes asks for every product at once. GetProducts fails as a whole if
// any ID is unknown, so on NOT_FOUND it falls back to one call per product
// (rare: only when something left the catalogue) and drops the missing.
func (c *Catalog) Quotes(ctx context.Context, ids []string) (map[string]domain.Quote, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	resp, err := c.rpc.GetProducts(ctx, &inventoryv1.GetProductsRequest{Ids: ids})
	if status.Code(err) == codes.NotFound {
		out := map[string]domain.Quote{}
		for _, id := range ids {
			r, err := c.rpc.GetProduct(ctx, &inventoryv1.GetProductRequest{Id: id})
			switch {
			case status.Code(err) == codes.NotFound:
				continue
			case err != nil:
				return nil, unavailable(err)
			}
			out[id] = domain.Quote{Name: r.GetProduct().GetName(), PriceCents: r.GetProduct().GetPriceCents()}
		}
		return out, nil
	}
	if err != nil {
		return nil, unavailable(err)
	}
	out := make(map[string]domain.Quote, len(resp.GetProducts()))
	for _, p := range resp.GetProducts() {
		out[p.GetId()] = domain.Quote{Name: p.GetName(), PriceCents: p.GetPriceCents()}
	}
	return out, nil
}

// Orders implements port.Orders with order's PlaceOrder. Dial the
// connection with grpcx.TokenRelay(): the order is placed as the shopper,
// not as "the cart service".
type Orders struct {
	rpc     orderv1.OrderServiceClient
	timeout time.Duration
}

var _ port.Orders = (*Orders)(nil)

// NewOrders builds a client on a connection to order.
func NewOrders(conn grpc.ClientConnInterface, timeout time.Duration) *Orders {
	return &Orders{rpc: orderv1.NewOrderServiceClient(conn), timeout: timeout}
}

func (o *Orders) PlaceOrder(ctx context.Context, items []domain.Item, couponCode, idempotencyKey string) (domain.OrderRef, error) {
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	req := &orderv1.PlaceOrderRequest{CouponCode: couponCode, IdempotencyKey: idempotencyKey}
	for _, it := range items {
		req.Lines = append(req.Lines, &orderv1.Line{ProductId: it.ProductID, Quantity: int32(it.Quantity)})
	}
	resp, err := o.rpc.PlaceOrder(ctx, req)
	if err != nil {
		return domain.OrderRef{}, orderError(err)
	}
	return domain.OrderRef{OrderID: resp.GetOrderId(), Status: resp.GetStatus(), TotalCents: resp.GetTotalCents()}, nil
}

// orderError maps order's status codes (documented in order.proto) to cart
// domain errors, keeping order's message for the customer.
func orderError(err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return fmt.Errorf("order: %w", err)
	}
	switch st.Code() {
	case codes.InvalidArgument:
		return fmt.Errorf("%w: %s", domain.ErrInvalidArgument, st.Message())
	case codes.NotFound:
		return fmt.Errorf("%w: %s", domain.ErrProductNotFound, st.Message())
	case codes.FailedPrecondition:
		return fmt.Errorf("%w: %s", domain.ErrCheckoutRejected, st.Message())
	case codes.ResourceExhausted:
		return fmt.Errorf("%w: %s", domain.ErrCouponExhausted, st.Message())
	case codes.Canceled:
		return errors.Join(context.Canceled, err)
	default:
		return unavailable(err)
	}
}

func unavailable(err error) error {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted:
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, status.Convert(err).Message())
	}
	return fmt.Errorf("upstream: %w", err)
}
