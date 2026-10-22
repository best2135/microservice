package memory

import (
	"testing"

	"github.com/drew/microservice/internal/inventory/adapter/repository/repotest"
	"github.com/drew/microservice/internal/inventory/core/domain"
)

func TestProductRepository(t *testing.T) {
	repotest.Run(t, func(_ *testing.T, seed ...domain.Product) repotest.Repo {
		return NewProductRepository(seed...)
	})
}
