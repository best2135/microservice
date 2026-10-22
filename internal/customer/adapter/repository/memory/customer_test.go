package memory

import (
	"testing"

	"github.com/drew/microservice/internal/customer/adapter/repository/repotest"
	"github.com/drew/microservice/internal/customer/core/port"
)

func TestRepository(t *testing.T) {
	repotest.Run(t, func(*testing.T) port.CustomerRepository { return New() })
}
