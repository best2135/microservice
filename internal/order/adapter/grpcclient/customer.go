package grpcclient

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/drew/microservice/internal/order/core/domain"
	"github.com/drew/microservice/internal/order/core/port"
	customerv1 "github.com/drew/microservice/pkg/pb/customer/v1"
)

// CustomerClient implements port.CustomerClient over gRPC.
type CustomerClient struct {
	rpc     customerv1.CustomerServiceClient
	health  healthpb.HealthClient
	timeout time.Duration
}

var _ port.CustomerClient = (*CustomerClient)(nil)

// NewCustomer builds a client on an existing connection.
func NewCustomer(conn grpc.ClientConnInterface, timeout time.Duration) *CustomerClient {
	return &CustomerClient{
		rpc:     customerv1.NewCustomerServiceClient(conn),
		health:  healthpb.NewHealthClient(conn),
		timeout: timeout,
	}
}

func (c *CustomerClient) ShippingAddress(ctx context.Context, customerID string) (domain.Address, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	resp, err := c.rpc.GetCustomer(ctx, &customerv1.GetCustomerRequest{Id: customerID})
	if err != nil {
		return domain.Address{}, customerError(err)
	}
	a := resp.GetCustomer().GetShippingAddress()
	if a == nil {
		return domain.Address{}, fmt.Errorf("%w: customer %s has none on file", domain.ErrNoShippingAddress, customerID)
	}
	return domain.Address{
		Name: a.GetName(), Line1: a.GetLine1(), Line2: a.GetLine2(),
		City: a.GetCity(), PostalCode: a.GetPostalCode(), Country: a.GetCountry(),
	}, nil
}

// Name implements httpx.Checker.
func (c *CustomerClient) Name() string { return "customer" }

// Check implements httpx.Checker using the standard gRPC health protocol.
func (c *CustomerClient) Check(ctx context.Context) error {
	resp, err := c.health.Check(ctx, &healthpb.HealthCheckRequest{Service: customerv1.CustomerService_ServiceDesc.ServiceName})
	if err != nil {
		return err
	}
	if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		return fmt.Errorf("status %s", resp.GetStatus())
	}
	return nil
}

func customerError(err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return fmt.Errorf("customer: %w", err)
	}
	switch st.Code() {
	case codes.NotFound:
		return fmt.Errorf("%w: no customer profile", domain.ErrNoShippingAddress)
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted:
		return fmt.Errorf("%w: %s", domain.ErrCustomerUnavailable, st.Message())
	case codes.Canceled:
		return errors.Join(context.Canceled, err)
	default:
		return fmt.Errorf("customer: %w", err)
	}
}
