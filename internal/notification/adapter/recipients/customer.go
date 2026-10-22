// Package recipients looks customers up in the customer service over gRPC.
package recipients

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/drew/microservice/internal/notification/core/domain"
	"github.com/drew/microservice/internal/notification/core/port"
	customerv1 "github.com/drew/microservice/pkg/pb/customer/v1"
)

// Customer implements port.Recipients with customer.v1.GetCustomer.
type Customer struct {
	rpc     customerv1.CustomerServiceClient
	timeout time.Duration
}

var _ port.Recipients = (*Customer)(nil)

// New builds a client on a connection to the customer service.
func New(conn grpc.ClientConnInterface, timeout time.Duration) *Customer {
	return &Customer{rpc: customerv1.NewCustomerServiceClient(conn), timeout: timeout}
}

func (c *Customer) Lookup(ctx context.Context, customerID string) (domain.Recipient, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	resp, err := c.rpc.GetCustomer(ctx, &customerv1.GetCustomerRequest{Id: customerID})
	switch {
	case status.Code(err) == codes.NotFound:
		return domain.Recipient{}, fmt.Errorf("%w: %s", domain.ErrNoRecipient, customerID)
	case err != nil:
		return domain.Recipient{}, fmt.Errorf("customer service: %w", err)
	}
	return domain.Recipient{Name: resp.GetCustomer().GetName(), Email: resp.GetCustomer().GetEmail()}, nil
}
