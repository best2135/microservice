package memory

import (
	"testing"

	"github.com/drew/microservice/internal/payment/adapter/repository/repotest"
)

func TestRepository(t *testing.T) {
	repotest.Run(t, func(*testing.T) repotest.Repo { return New() })
}
