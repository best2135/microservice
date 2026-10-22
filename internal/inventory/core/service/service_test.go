package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/drew/microservice/internal/inventory/adapter/repository/memory"
	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/inventory/core/port"
	"github.com/drew/microservice/internal/inventory/core/service"
)

type fixedID string

func (f fixedID) NewID() string { return string(f) }

type clock struct{}

func (clock) Now() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }

// failingRepo embeds the real repository and overrides one method: a cheap
// way to inject faults without a mocking library.
type failingRepo struct {
	*memory.ProductRepository
	err error
}

func (f failingRepo) Create(context.Context, domain.Product) error { return f.err }

func newService(seed ...domain.Product) (*service.Service, *memory.ProductRepository) {
	repo := memory.NewProductRepository(seed...)
	return service.New(repo, fixedID("new-id"), clock{}), repo
}

func TestCreateProduct(t *testing.T) {
	ctx := context.Background()
	svc, repo := newService()
	p, err := svc.CreateProduct(ctx, port.CreateProductInput{Name: "Desk", PriceCents: 19900, Stock: 3, LowStockThreshold: 2})
	if err != nil || p.ID != "new-id" || p.LowStockThreshold != 2 {
		t.Fatalf("CreateProduct = %+v, %v", p, err)
	}
	if _, err := repo.FindByID(ctx, "new-id"); err != nil {
		t.Errorf("product not persisted: %v", err)
	}
	if _, err := svc.CreateProduct(ctx, port.CreateProductInput{Name: "", PriceCents: 1}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("invalid err = %v", err)
	}
	boom := errors.New("disk full")
	failing := service.New(failingRepo{memory.NewProductRepository(), boom}, fixedID("x"), clock{})
	if _, err := failing.CreateProduct(ctx, port.CreateProductInput{Name: "Desk", PriceCents: 1}); !errors.Is(err, boom) {
		t.Fatalf("repo err = %v", err)
	}
}

func TestGetProducts(t *testing.T) {
	svc, _ := newService(domain.Product{ID: "a", Name: "A", PriceCents: 1}, domain.Product{ID: "b", Name: "B", PriceCents: 1})
	got, err := svc.GetProducts(context.Background(), []string{"b", "a"})
	if err != nil || len(got) != 2 || got[0].ID != "b" {
		t.Fatalf("GetProducts = %+v, %v (want request order)", got, err)
	}
	if _, err := svc.GetProducts(context.Background(), []string{"a", "ghost"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown err = %v", err)
	}
	if _, err := svc.GetProducts(context.Background(), nil); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("empty err = %v", err)
	}
}

func TestReserveThenRelease(t *testing.T) {
	ctx := context.Background()
	svc, repo := newService(domain.Product{ID: "a", Stock: 5})
	lines := []domain.StockLine{{ProductID: "a", Quantity: 2}}

	res, changed, err := svc.ReserveForOrder(ctx, "o1", lines)
	if err != nil || !changed || res.Status != domain.ReservationReserved {
		t.Fatalf("reserve = %+v %v %v", res, changed, err)
	}
	if res, changed, _ = svc.ReserveForOrder(ctx, "o1", lines); changed || res.Status != domain.ReservationReserved {
		t.Fatalf("redelivery = %+v changed=%v; want unchanged RESERVED", res, changed)
	}
	if p, _ := repo.FindByID(ctx, "a"); p.Stock != 3 {
		t.Fatalf("stock = %d, want 3", p.Stock)
	}

	if res, changed, _ = svc.ReleaseForOrder(ctx, "o1"); !changed || res.Status != domain.ReservationReleased {
		t.Fatalf("release = %+v %v", res, changed)
	}
	if _, changed, _ = svc.ReleaseForOrder(ctx, "o1"); changed {
		t.Fatal("second release changed something")
	}
	if p, _ := repo.FindByID(ctx, "a"); p.Stock != 5 {
		t.Fatalf("stock = %d, want 5", p.Stock)
	}
}

func TestReserve_RejectsBadInput(t *testing.T) {
	svc, _ := newService(domain.Product{ID: "a", Stock: 5})
	if _, _, err := svc.ReserveForOrder(context.Background(), "", []domain.StockLine{{ProductID: "a", Quantity: 1}}); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("no order id err = %v", err)
	}
	if _, _, err := svc.ReserveForOrder(context.Background(), "o1", nil); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Fatalf("no lines err = %v", err)
	}
}
