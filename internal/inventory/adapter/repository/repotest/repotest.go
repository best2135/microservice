// Package repotest is the contract every inventory repository must meet. Each
// adapter's tests call Run, so the in-memory and Postgres repositories are
// held to exactly the same behaviour and can be swapped safely.
package repotest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drew/microservice/internal/inventory/core/domain"
	"github.com/drew/microservice/internal/inventory/core/port"
	"github.com/drew/microservice/internal/pkg/outbox"
)

// Repo is everything inventory needs from storage.
type Repo interface {
	port.ProductRepository
	outbox.Store
}

// NewRepo returns a fresh repository holding exactly seed.
type NewRepo func(t *testing.T, seed ...domain.Product) Repo

var now = time.Date(2026, 3, 14, 15, 9, 26, 0, time.UTC)

// reserve runs the real domain decision through the repository.
func reserve(ctx context.Context, repo Repo, orderID string, lines ...domain.StockLine) error {
	return repo.UpdateForOrder(ctx, orderID, domain.ProductIDs(lines), func(r *domain.Reservation, ps map[string]*domain.Product) (*domain.Reservation, []domain.Event, error) {
		return domain.Reserve(r, orderID, lines, ps, now)
	})
}

func release(ctx context.Context, repo Repo, orderID string) error {
	return repo.UpdateForOrder(ctx, orderID, nil, func(r *domain.Reservation, ps map[string]*domain.Product) (*domain.Reservation, []domain.Event, error) {
		next, err := domain.Release(r, orderID, ps, now)
		return next, nil, err
	})
}

func line(id string, qty int) domain.StockLine { return domain.StockLine{ProductID: id, Quantity: qty} }

// Run executes the contract against repositories from newRepo.
func Run(t *testing.T, newRepo NewRepo) {
	ctx := context.Background()

	t.Run("create and find", func(t *testing.T) {
		repo := newRepo(t)
		want := domain.Product{ID: "kb", Name: "Keyboard", PriceCents: 12999, Stock: 3, LowStockThreshold: 2}
		if err := repo.Create(ctx, want); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if got, err := repo.FindByID(ctx, "kb"); err != nil || got != want {
			t.Fatalf("FindByID = %+v, %v; want %+v", got, err, want)
		}
		if err := repo.Create(ctx, domain.Product{ID: "kb", Name: "Other", PriceCents: 1}); !errors.Is(err, domain.ErrAlreadyExists) {
			t.Fatalf("duplicate Create err = %v, want ErrAlreadyExists", err)
		}
		if _, err := repo.FindByID(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("FindByID(missing) err = %v, want ErrNotFound", err)
		}
	})

	t.Run("find many skips unknown ids", func(t *testing.T) {
		repo := newRepo(t, product("a", "A", 1), product("b", "B", 2))
		got, err := repo.FindMany(ctx, []string{"b", "missing", "a"})
		if err != nil || len(got) != 2 {
			t.Fatalf("FindMany = %+v, %v; want a and b", got, err)
		}
	})

	t.Run("list sorted by name then id", func(t *testing.T) {
		// Byte order: uppercase before lowercase, whatever the locale.
		repo := newRepo(t, product("3", "apple", 1), product("2", "Banana", 1), product("1", "Banana", 1))
		list, err := repo.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, p := range list {
			got = append(got, p.ID)
		}
		if len(got) != 3 || got[0] != "1" || got[1] != "2" || got[2] != "3" {
			t.Fatalf("List order = %v, want [1 2 3]", got)
		}
	})

	t.Run("reserve stores stock, reservation and event together", func(t *testing.T) {
		repo := newRepo(t, product("a", "A", 5), product("b", "B", 5))
		if err := reserve(ctx, repo, "o1", line("a", 2), line("b", 5)); err != nil {
			t.Fatal(err)
		}
		assertStock(t, repo, "a", 3)
		assertStock(t, repo, "b", 0)
		res, err := repo.FindReservation(ctx, "o1")
		if err != nil || res.Status != domain.ReservationReserved || len(res.Lines) != 2 || res.Lines[1] != line("b", 5) {
			t.Fatalf("reservation = %+v, %v", res, err)
		}
		if got := subjects(t, repo); len(got) != 1 || got[0] != "inventory.stock_reserved" {
			t.Fatalf("outbox = %v", got)
		}
	})

	t.Run("fn sees the existing reservation and its products", func(t *testing.T) {
		repo := newRepo(t, product("a", "A", 5))
		_ = reserve(ctx, repo, "o1", line("a", 2))
		var seen *domain.Reservation
		var products map[string]*domain.Product
		_ = repo.UpdateForOrder(ctx, "o1", nil, func(r *domain.Reservation, ps map[string]*domain.Product) (*domain.Reservation, []domain.Event, error) {
			seen, products = r, ps
			return nil, nil, nil
		})
		if seen == nil || seen.Status != domain.ReservationReserved || products["a"] == nil || products["a"].Stock != 3 {
			t.Fatalf("fn saw %+v and %+v; want the reservation and its product locked", seen, products)
		}
	})

	t.Run("an error or nil result stores nothing", func(t *testing.T) {
		repo := newRepo(t, product("a", "A", 5))
		boom := errors.New("boom")
		err := repo.UpdateForOrder(ctx, "o1", []string{"a"}, func(_ *domain.Reservation, ps map[string]*domain.Product) (*domain.Reservation, []domain.Event, error) {
			ps["a"].Stock = 0
			return &domain.Reservation{OrderID: "o1", Status: domain.ReservationReserved}, nil, boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want fn's error", err)
		}
		_ = repo.UpdateForOrder(ctx, "o1", []string{"a"}, func(_ *domain.Reservation, ps map[string]*domain.Product) (*domain.Reservation, []domain.Event, error) {
			ps["a"].Stock = 0
			return nil, nil, nil // "no change"
		})
		assertStock(t, repo, "a", 5)
		if _, err := repo.FindReservation(ctx, "o1"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("reservation stored: %v", err)
		}
	})

	t.Run("release gives stock back once", func(t *testing.T) {
		repo := newRepo(t, product("a", "A", 5))
		_ = reserve(ctx, repo, "o1", line("a", 2))
		_ = release(ctx, repo, "o1")
		_ = release(ctx, repo, "o1") // redelivery
		assertStock(t, repo, "a", 5)
		if res, _ := repo.FindReservation(ctx, "o1"); res.Status != domain.ReservationReleased {
			t.Fatalf("status = %s", res.Status)
		}
	})

	t.Run("cancel before reserve leaves a tombstone", func(t *testing.T) {
		repo := newRepo(t, product("a", "A", 5))
		_ = release(ctx, repo, "o1")               // orders.cancelled overtook orders.placed
		_ = reserve(ctx, repo, "o1", line("a", 2)) // the late orders.placed
		assertStock(t, repo, "a", 5)
		if res, _ := repo.FindReservation(ctx, "o1"); res.Status != domain.ReservationCancelled {
			t.Fatalf("status = %s, want CANCELLED", res.Status)
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		repo := newRepo(t, product("a", "A", 5))
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := reserve(cctx, repo, "o1", line("a", 1)); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	// Run with -race. 150 orders, 100 units: exactly 100 are reserved.
	t.Run("concurrent orders never oversell", func(t *testing.T) {
		repo := newRepo(t, product("a", "A", 100))
		var wg sync.WaitGroup
		for i := range 150 {
			wg.Go(func() {
				if err := reserve(ctx, repo, fmt.Sprint("o", i), line("a", 1)); err != nil {
					t.Errorf("reserve: %v", err)
				}
			})
		}
		wg.Wait()
		assertStock(t, repo, "a", 0)
		var reserved, rejected int
		for i := range 150 {
			res, _ := repo.FindReservation(ctx, fmt.Sprint("o", i))
			switch res.Status {
			case domain.ReservationReserved:
				reserved++
			case domain.ReservationRejected:
				rejected++
			}
		}
		if reserved != 100 || rejected != 50 {
			t.Fatalf("reserved %d, rejected %d; want 100 and 50", reserved, rejected)
		}
	})

	// The same orders.placed delivered to 20 workers at once: one reservation.
	t.Run("concurrent handling of one order applies once", func(t *testing.T) {
		repo := newRepo(t, product("a", "A", 50))
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				if err := reserve(ctx, repo, "same", line("a", 2)); err != nil {
					t.Errorf("reserve: %v", err)
				}
			})
		}
		wg.Wait()
		assertStock(t, repo, "a", 48)
	})

	// Two orders for the same products listed in opposite order: a naive SQL
	// adapter deadlocks here.
	t.Run("opposite lock order does not deadlock", func(t *testing.T) {
		repo := newRepo(t, product("a", "A", 1000), product("b", "B", 1000))
		var failed atomic.Int32
		var wg sync.WaitGroup
		for w := range 8 {
			wg.Go(func() {
				for i := range 25 {
					lines := []domain.StockLine{line("a", 1), line("b", 1)}
					if w%2 == 1 {
						lines = []domain.StockLine{line("b", 1), line("a", 1)}
					}
					if err := reserve(ctx, repo, fmt.Sprintf("w%d-%d", w, i), lines...); err != nil {
						failed.Add(1)
						t.Errorf("reserve: %v", err)
						return
					}
				}
			})
		}
		wg.Wait()
		assertStock(t, repo, "a", 800)
		assertStock(t, repo, "b", 800)
	})
}

func product(id, name string, stock int) domain.Product {
	return domain.Product{ID: id, Name: name, PriceCents: 100, Stock: stock}
}

func assertStock(t *testing.T, repo port.ProductRepository, id string, want int) {
	t.Helper()
	p, err := repo.FindByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if p.Stock != want {
		t.Errorf("%s stock = %d, want %d", id, p.Stock, want)
	}
}

func subjects(t *testing.T, s outbox.Store) []string {
	t.Helper()
	var out []string
	if _, err := s.PublishPending(context.Background(), 100, func(_ context.Context, m outbox.Message) error {
		out = append(out, m.Subject)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}
