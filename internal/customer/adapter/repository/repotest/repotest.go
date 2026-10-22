// Package repotest is the contract every port.CustomerRepository must meet;
// the memory and Postgres adapters both run it.
package repotest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/drew/microservice/internal/customer/core/domain"
	"github.com/drew/microservice/internal/customer/core/port"
)

var t0 = time.Date(2026, 3, 14, 15, 9, 26, 535_897_000, time.UTC)

func alice() domain.Customer {
	return domain.Customer{
		ID: "alice", Name: "Alice Liddell", Email: "alice@example.com", CreatedAt: t0, UpdatedAt: t0,
		ShippingAddress: &domain.Address{Name: "Alice Liddell", Line1: "1 Rabbit Hole", City: "Oxford", PostalCode: "OX1 1AA", Country: "GB"},
	}
}

// Run executes the contract against fresh repositories from newRepo.
func Run(t *testing.T, newRepo func(t *testing.T) port.CustomerRepository) {
	t.Run("round trip with address", func(t *testing.T) {
		repo := newRepo(t)
		want := alice()
		if err := repo.Save(context.Background(), want); err != nil {
			t.Fatal(err)
		}
		got, err := repo.FindByID(context.Background(), "alice")
		if err != nil {
			t.Fatal(err)
		}
		assertEqual(t, got, want)
	})

	t.Run("round trip without address", func(t *testing.T) {
		repo := newRepo(t)
		want := alice()
		want.ShippingAddress = nil
		_ = repo.Save(context.Background(), want)
		got, _ := repo.FindByID(context.Background(), "alice")
		assertEqual(t, got, want)
	})

	t.Run("save replaces but keeps created_at", func(t *testing.T) {
		repo := newRepo(t)
		_ = repo.Save(context.Background(), alice())
		changed := alice()
		changed.Name, changed.ShippingAddress = "Alice L.", nil
		changed.CreatedAt, changed.UpdatedAt = t0.Add(time.Hour), t0.Add(time.Hour)
		if err := repo.Save(context.Background(), changed); err != nil {
			t.Fatal(err)
		}
		got, _ := repo.FindByID(context.Background(), "alice")
		changed.CreatedAt = t0
		assertEqual(t, got, changed)
	})

	t.Run("stored address is isolated", func(t *testing.T) {
		repo := newRepo(t)
		c := alice()
		_ = repo.Save(context.Background(), c)
		c.ShippingAddress.City = "changed"
		got, _ := repo.FindByID(context.Background(), "alice")
		if got.ShippingAddress.City != "Oxford" {
			t.Fatal("stored address changed through the caller's pointer")
		}
	})

	t.Run("not found", func(t *testing.T) {
		if _, err := newRepo(t).FindByID(context.Background(), "nobody"); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})
}

func assertEqual(t *testing.T, got, want domain.Customer) {
	t.Helper()
	if !got.CreatedAt.Equal(want.CreatedAt) || !got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Errorf("timestamps = %v/%v, want %v/%v", got.CreatedAt, got.UpdatedAt, want.CreatedAt, want.UpdatedAt)
	}
	got.CreatedAt, got.UpdatedAt = want.CreatedAt, want.UpdatedAt
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v %+v\nwant %+v %+v", got, got.ShippingAddress, want, want.ShippingAddress)
	}
}
