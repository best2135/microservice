package postgres

import (
	"context"
	"testing"

	"github.com/drew/microservice/internal/inventory/adapter/repository/repotest"
	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/pkg/outbox/pgoutbox"
	pg "github.com/drew/microservice/internal/pkg/postgres"
	"github.com/drew/microservice/internal/pkg/postgres/pgtest"
)

func newRepo(t *testing.T, seed ...domain.Product) *ProductRepository {
	t.Helper()
	ctx := context.Background()
	db := pgtest.DB(t)
	if err := pg.Migrate(ctx, db, Migrations, pgoutbox.Migrations); err != nil {
		t.Fatal(err)
	}
	repo := NewProductRepository(db)
	if err := repo.Seed(ctx, seed...); err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestProductRepository(t *testing.T) {
	repotest.Run(t, func(t *testing.T, seed ...domain.Product) repotest.Repo {
		return newRepo(t, seed...)
	})
}

func TestSeed_KeepsExistingStock(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t, domain.Product{ID: "a", Name: "A", PriceCents: 100, Stock: 5})
	if _, err := repo.db.ExecContext(ctx, `UPDATE products SET stock = 3 WHERE id = 'a'`); err != nil {
		t.Fatal(err)
	}
	// A restart seeds again; stock sold in the meantime must stay sold.
	if err := repo.Seed(ctx, domain.Product{ID: "a", Name: "A", PriceCents: 100, Stock: 5}); err != nil {
		t.Fatal(err)
	}
	if p, _ := repo.FindByID(ctx, "a"); p.Stock != 3 {
		t.Fatalf("stock = %d, want 3", p.Stock)
	}
}

func TestStockCheckConstraint(t *testing.T) {
	// Bypass the domain to prove the database refuses negative stock on its own.
	repo := newRepo(t, domain.Product{ID: "a", Name: "A", PriceCents: 100, Stock: 1})
	err := repo.UpdateForOrder(context.Background(), "o1", []string{"a"}, func(_ *domain.Reservation, ps map[string]*domain.Product) (*domain.Reservation, []domain.Event, error) {
		ps["a"].Stock = -1
		return &domain.Reservation{OrderID: "o1", Status: domain.ReservationReserved}, nil, nil
	})
	if err == nil {
		t.Fatal("negative stock was persisted")
	}
}
