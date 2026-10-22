package memory

import (
	"testing"

	"github.com/drew/microservice/internal/order/adapter/repository/repotest"
)

func TestOrderRepository(t *testing.T) {
	repotest.Run(t, func(*testing.T) repotest.Repo { return NewOrderRepository() })
}
